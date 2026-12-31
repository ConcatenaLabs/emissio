package main

import (
	"encoding/hex"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"
)

// Persist the payment identity before any wallet command can spend.
func (a *App) beginSendPayment(slot *paySlot, target, asset string, atoms int64) error {
	r, err := a.db.Exec(`UPDATE arca_sends SET state='begun', target=?, asset=?, atoms=?, created_at=? WHERE id=? AND state='reserved'`, target, asset, atoms, now(), slot.id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("the payment's place is gone")
	}
	return nil
}

const invoiceUsed = "Emissio has already seen that invoice or payment hash. Make a new receive code in your linked web wallet."

var errInvoiceUsed = errors.New(invoiceUsed)

// Even a released attempt blocks replay. Wallet history cannot distinguish
// two attempts to pay the same invoice.
const invoiceReplay = `SELECT 1 FROM arca_sends WHERE state != 'reserved'
	AND ((purpose = 'invoice' AND target = ? COLLATE NOCASE) OR ref = ? COLLATE NOCASE)`

func (a *App) beginInvoicePayment(slot *paySlot, invoice, hash, asset string, atoms int64) error {
	invoice = strings.ToLower(strings.TrimSpace(invoice))
	hash = strings.ToLower(strings.TrimSpace(hash))
	// Claim both identifiers across all accounts before the wallet can spend.
	r, err := a.db.Exec(`UPDATE arca_sends SET state='begun', target=?, ref=?, asset=?, atoms=?, created_at=?
		WHERE id=? AND purpose='invoice' AND state='reserved' AND NOT EXISTS (`+invoiceReplay+`)`,
		invoice, hash, asset, atoms, now(), slot.id, invoice, hash)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errInvoiceUsed
	}
	return nil
}

func (a *App) releaseBegun(id int64, target, asset string, atoms int64) {
	_, err := a.db.Exec(`UPDATE arca_sends SET state='released'
		WHERE id=? AND state='begun' AND purpose='invoice' AND target=? COLLATE NOCASE AND asset=? AND atoms=?
		AND NOT EXISTS (SELECT 1 FROM arca_sends WHERE id!=? AND purpose='invoice'
			AND target=? COLLATE NOCASE AND state='released')`, id, target, asset, atoms, id, target)
	if err != nil {
		log.Printf("arca: release payment %d: %v", id, err)
	}
}

type invoicePaymentRecord struct {
	Invoice string `json:"invoice"`
	Asset   string `json:"asset"`
	Amount  string `json:"amount"`
	State   string `json:"state"`
}

type bitcoinMovement struct {
	Subsystem struct {
		Name string `json:"name"`
	} `json:"subsystem"`
	Status   string `json:"status"`
	Intended int64  `json:"intended_balance_sat"`
	Metadata struct {
		PaymentHash string `json:"payment_hash"`
	} `json:"metadata"`
	SentTo []struct {
		Destination struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"destination"`
	} `json:"sent_to"`
}

func (m *bitcoinMovement) pays(invoice string) bool {
	if m.Subsystem.Name != "bark.lightning_send" {
		return false
	}
	for _, to := range m.SentTo {
		if to.Destination.Type == "invoice" && strings.EqualFold(to.Destination.Value, invoice) {
			return true
		}
	}
	return false
}

// A pending payment can only identify a duplicate if another row has
// already claimed its hash or invoice. A success must stand alone, while several
// attempts can all prove terminal failure.
type invoiceOutcome struct {
	ref    string
	paid   bool
	failed bool
}

func validPaymentHash(hash string) bool {
	raw, err := hex.DecodeString(hash)
	return err == nil && len(raw) == 32
}

func assetInvoiceOutcome(records map[string]invoicePaymentRecord, invoice, asset string, atoms int64) invoiceOutcome {
	var result invoiceOutcome
	for hash, p := range records {
		if !strings.EqualFold(p.Invoice, invoice) {
			continue
		}
		amount, err := strconv.ParseInt(p.Amount, 10, 64)
		if result.ref != "" || err != nil || amount != atoms || p.Asset != asset || !validPaymentHash(hash) {
			return invoiceOutcome{}
		}
		switch p.State {
		case "paid", "paying", "requested", "unknown":
			if result.failed {
				return invoiceOutcome{}
			}
			result.ref, result.paid = hash, p.State == "paid"
		case "returned":
			result.failed = true
		default:
			return invoiceOutcome{}
		}
	}
	return result
}

func paidInvoiceReference(records map[string]invoicePaymentRecord, invoice, asset string, atoms int64) string {
	if result := assetInvoiceOutcome(records, invoice, asset, atoms); result.paid {
		return result.ref
	}
	return ""
}

func bitcoinInvoiceOutcome(moves []bitcoinMovement, invoice string, atoms int64) invoiceOutcome {
	var result invoiceOutcome
	for i := range moves {
		m := &moves[i]
		if !m.pays(invoice) {
			continue
		}
		hash := m.Metadata.PaymentHash
		if result.ref != "" || m.Intended != -atoms || (hash != "" && !validPaymentHash(hash)) {
			return invoiceOutcome{}
		}
		switch m.Status {
		case "successful", "pending":
			if result.failed || hash == "" {
				return invoiceOutcome{}
			}
			result.ref, result.paid = hash, m.Status == "successful"
		case "failed", "canceled", "cancelled":
			result.failed = true
		default:
			return invoiceOutcome{}
		}
	}
	return result
}

type begunInvoice struct {
	id, uid, atoms int64
	target, asset  string
}

const activeSend = `state NOT IN ('reserved','released','failed','returned','canceled','cancelled')`
const invoiceClaim = `SELECT 1 FROM arca_sends WHERE id!=? AND ` + activeSend + `
	AND (ref=? COLLATE NOCASE OR (purpose='invoice' AND target=? COLLATE NOCASE AND (state!='begun' OR id<?)))`

func (a *App) settleBegun(p begunInvoice, result invoiceOutcome, releaseClaimed bool) {
	if result.failed {
		a.releaseBegun(p.id, p.target, p.asset, p.atoms)
		return
	}
	ref := result.ref
	if ref == "" {
		return
	}
	if result.paid {
		// Keep the original payment time. Recheck the identity and reference
		// at write time in case a reviewer already reconciled the payment.
		r, err := a.db.Exec(`UPDATE arca_sends SET state='paid',ref=?
			WHERE id=? AND state='begun' AND purpose='invoice' AND target=? COLLATE NOCASE AND asset=? AND atoms=?
			AND (ref='' OR ref=? COLLATE NOCASE) AND NOT EXISTS (`+invoiceClaim+`)`,
			ref, p.id, p.target, p.asset, p.atoms, ref, p.id, ref, p.target, p.id)
		if err != nil {
			log.Printf("arca: reconcile invoice payment %d: %v", p.id, err)
			return
		}
		if n, err := r.RowsAffected(); err != nil {
			return
		} else if n == 1 {
			a.ensureInvoiceCode(p.uid)
			return
		}
	}
	if !releaseClaimed {
		return
	}
	_, err := a.db.Exec(`UPDATE arca_sends SET state='released'
		WHERE id=? AND state='begun' AND purpose='invoice' AND target=? COLLATE NOCASE AND asset=? AND atoms=?
		AND (ref='' OR ref=? COLLATE NOCASE) AND EXISTS (`+invoiceClaim+`)`, p.id, p.target, p.asset, p.atoms, ref, p.id, ref, p.target, p.id)
	if err != nil {
		log.Printf("arca: release duplicate invoice %d: %v", p.id, err)
	}
}

type duplicatePolicy int

const keepClaimed duplicatePolicy = 1

// The original entry point leaves replayed references for manual review.
func (a *App) reconcileBegunInvoice(id int64) {
	a.reconcileBegun(id, keepClaimed)
}

func (a *App) reconcileBegun(id int64, policy ...duplicatePolicy) {
	if id <= 0 {
		return
	}
	a.reconcileInvoices(id, 0, len(policy) == 0 || policy[0] != keepClaimed)
}

func (a *App) reconcileBegunRows(minAge int64) {
	a.reconcileInvoices(0, minAge, true)
}

// Read each wallet history at most once per pass, after closing the query
// on the single database connection. Sends have no snapshots after restart.
func (a *App) reconcileInvoices(id, minAge int64, releaseClaimed bool) {
	rows, err := a.db.Query(`SELECT id,user_id,target,asset,atoms FROM arca_sends
		WHERE state='begun' AND purpose='invoice' AND target!='' AND asset!='' AND atoms>0
		AND (?=0 OR id=?) AND (?=0 OR created_at<=?) ORDER BY id`, id, id, minAge, now()-minAge)
	if err != nil {
		return
	}
	var btc, assets []begunInvoice
	for rows.Next() {
		var p begunInvoice
		if rows.Scan(&p.id, &p.uid, &p.target, &p.asset, &p.atoms) != nil {
			rows.Close()
			return
		}
		if p.asset == "btc" {
			btc = append(btc, p)
		} else {
			assets = append(assets, p)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return
	}
	var records map[string]invoicePaymentRecord
	if len(assets) > 0 && a.arca(time.Minute, &records, "lightning", "payments") == nil {
		for _, p := range assets {
			a.settleBegun(p, assetInvoiceOutcome(records, p.target, p.asset, p.atoms), releaseClaimed)
		}
	}
	var moves []bitcoinMovement
	if len(btc) > 0 && a.arca(5*time.Minute, &moves, "bitcoin", "--quiet", "history") == nil {
		for _, p := range btc {
			a.settleBegun(p, bitcoinInvoiceOutcome(moves, p.target, p.atoms), releaseClaimed)
		}
	}
}
