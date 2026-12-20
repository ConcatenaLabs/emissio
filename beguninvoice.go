package main

import (
	"encoding/hex"
	"errors"
	"log"
	"strconv"
	"time"
)

// Persist the exact invoice before any wallet command can spend. Old begun
// rows without this identity remain on the reviewer desk.
func (a *App) beginInvoicePayment(slot *paySlot, invoice, asset string, atoms int64) error {
	r, err := a.db.Exec(`UPDATE arca_sends SET state='begun', target=?, asset=?, atoms=?, created_at=? WHERE id=? AND state='reserved'`, invoice, asset, atoms, now(), slot.id)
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

type invoicePaymentRecord struct {
	Invoice string `json:"invoice"`
	Asset   string `json:"asset"`
	Amount  string `json:"amount"`
	State   string `json:"state"`
}

// An absent record is not a negative acknowledgement. Neither failed nor
// returned is sufficient here to establish that a retry cannot pay twice.
func paidInvoiceReference(records map[string]invoicePaymentRecord, invoice, asset string, atoms int64) string {
	ref := ""
	for hash, p := range records {
		if p.Invoice != invoice {
			continue
		}
		amount, err := strconv.ParseInt(p.Amount, 10, 64)
		raw, hashErr := hex.DecodeString(hash)
		if ref != "" || err != nil || hashErr != nil || len(raw) != 32 || p.Asset != asset || amount != atoms || p.State != "paid" {
			return ""
		}
		ref = hash
	}
	return ref
}

func (a *App) reconcileBegunInvoice(id int64) {
	var invoice, asset string
	var atoms int64
	if a.db.QueryRow(`SELECT target,asset,atoms FROM arca_sends WHERE id=? AND state='begun' AND purpose='invoice'`, id).Scan(&invoice, &asset, &atoms) != nil || invoice == "" || asset == "btc" || atoms <= 0 {
		return
	}
	// Native BTC uses a separate wallet; this command lists Sequentia sends.
	var records map[string]invoicePaymentRecord
	if a.arca(time.Minute, &records, "lightning", "payments") != nil {
		return
	}
	ref := paidInvoiceReference(records, invoice, asset, atoms)
	if ref == "" {
		return
	}
	// Preserve the original payment time for accounting and never recreate a
	// row that a reviewer has already reconciled. Claim the reference atomically
	// so replaying a paid invoice cannot credit another account or task.
	_, err := a.db.Exec(`UPDATE arca_sends SET state='paid',ref=? WHERE id=? AND state='begun' AND target=? AND asset=? AND atoms=? AND NOT EXISTS (SELECT 1 FROM arca_sends WHERE ref=? AND id!=?)`, ref, id, invoice, asset, atoms, ref, id)
	if err != nil {
		log.Printf("arca: reconcile invoice payment %d: %v", id, err)
	}
}

// Only the serial wallet worker calls this between jobs, never during a
// payment command. Historical rows without an exact invoice fail closed.
func (a *App) reconcileBegunInvoices() {
	rows, err := a.db.Query(`SELECT id FROM arca_sends WHERE state='begun' AND purpose='invoice' AND created_at<?`, now()-600)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) != nil {
			rows.Close()
			return
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return
	}
	for _, id := range ids {
		a.reconcileBegunInvoice(id)
	}
}
