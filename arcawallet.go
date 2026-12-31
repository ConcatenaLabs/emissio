package main

// Emissio's own web-wallet-grade wallet: the `arca` command line on a
// directory of its own (EMISSIO_ARCA, EMISSIO_ARCA_DATADIR), as the faucet
// runs its leaf wallet. With it Emissio is the counterparty of the web
// wallet tasks:
//
//   - each account gets its own receive code from Emissio,
//     bitcoin:<address>?ark=<a Bitcoin ark address of its own>&sequentia=<a
//     receive request of its own>, so whatever arrives at either part is
//     known to come from that account's wallet;
//   - Emissio pays an account's receive code an amount it does not show,
//     and the account sends back what arrived, which only a wallet
//     that received it can know;
//   - Emissio pays an invoice in the linked wallet's receive code and
//     checks the return to a separate code for that account;
//   - Emissio pays the wallet at its payment name, through the name service
//     (EMISSIO_LNADDR), and the account sends back what arrived.
//
// Every arca call is serialised: the wallet's store is not safe for two
// processes at once, and its Bitcoin side takes an exclusive lock. A
// follower syncs on the wallet's own schedule, reads each coin the mailbox
// accepted and attributes it to the request whose owner and nonce its record
// carries.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const arcaSchema = arcaJobSchema + `
CREATE TABLE IF NOT EXISTS arca_codes (
	id INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id),
	purpose TEXT NOT NULL,
	request TEXT NOT NULL,
	owner TEXT NOT NULL,
	owner_nonce TEXT NOT NULL,
	ark_address TEXT NOT NULL DEFAULT '',
	want_asset TEXT NOT NULL DEFAULT '',
	want_atoms INTEGER NOT NULL DEFAULT 0,
	paid_leaf TEXT NOT NULL DEFAULT '',
	paid_asset TEXT NOT NULL DEFAULT '',
	paid_atoms INTEGER NOT NULL DEFAULT 0,
	paid_at INTEGER NOT NULL DEFAULT 0,
	btc_sats INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS arca_codes_user ON arca_codes(user_id, purpose);
CREATE TABLE IF NOT EXISTS arca_sends (
	id INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id),
	purpose TEXT NOT NULL,
	target TEXT NOT NULL,
	asset TEXT NOT NULL,
	atoms INTEGER NOT NULL,
	state TEXT NOT NULL,
	ref TEXT NOT NULL DEFAULT '',
	ip TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS arca_sends_user ON arca_sends(user_id, purpose);
`

const (
	arcaSendsDay = 3 // payments per network address per day
)

func (a *App) arcaOn() bool { return a.cfg.ArcaBin != "" && a.cfg.ArcaDatadir != "" }

// arca runs one arca command under the wallet's lock and decodes its JSON.
// A refusal comes back as an error carrying the wallet's own message.
func (a *App) arca(timeout time.Duration, out any, args ...string) error {
	if a.arcaWorker != nil {
		return errors.New("wallet commands belong to the worker")
	}
	if a.arcaYield != nil {
		a.arcaYield()
	}
	a.arcaMu.Lock()
	defer a.arcaMu.Unlock()
	ctx, cancel := context.WithTimeout(a.walletContext(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.cfg.ArcaBin, append([]string{"--datadir", a.cfg.ArcaDatadir}, args...)...)
	raw, err := cmd.Output()
	var refusal struct {
		Error *struct {
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &refusal) == nil && refusal.Error != nil {
		return fmt.Errorf("%s", refusal.Error.Message)
	}
	if err != nil {
		msg := ""
		if ee, ok := err.(*exec.ExitError); ok {
			lines := strings.Split(strings.TrimSpace(string(ee.Stderr)), "\n")
			msg = lines[len(lines)-1]
		}
		return fmt.Errorf("arca %s: %v %s", args[0], err, msg)
	}
	if out == nil {
		return nil
	}
	if s, ok := out.(*string); ok {
		*s = strings.TrimSpace(string(raw))
		return nil
	}
	return json.Unmarshal(raw, out)
}

// requestDetails is what a receive request names.
type requestDetails struct {
	Kind       string `json:"kind"`
	Operator   string `json:"operator"`
	Genesis    string `json:"genesis_hash"`
	Owner      string `json:"owner"`
	OwnerNonce string `json:"owner_nonce"`
	Until      int64  `json:"until"`
	Asset      string `json:"asset"`
	Value      string `json:"value"`
}

// decodeRequest reads an arca:<hex of JSON> receive request.
func decodeRequest(req string) (*requestDetails, error) {
	h, ok := strings.CutPrefix(strings.TrimSpace(req), "arca:")
	if !ok {
		return nil, errors.New("not a receive request")
	}
	b, err := hex.DecodeString(h)
	if err != nil {
		return nil, errors.New("not a receive request")
	}
	var d requestDetails
	if json.Unmarshal(b, &d) != nil || d.Kind != "request" || len(d.Owner) != 64 || len(d.OwnerNonce) != 64 {
		return nil, errors.New("not a receive request")
	}
	return &d, nil
}

// codeParts splits a receive code into its address, ark, sequentia and
// lightning parts (receivecode.go). A bare receive request is its sequentia
// part, and anything else its address.
func codeParts(code string) (addr, ark, req, invoice string) {
	code = strings.TrimSpace(code)
	if c, ok := readReceiveCode(code); ok {
		return c.Address, c.Ark, c.Sequentia, c.Lightning
	}
	if strings.HasPrefix(code, "arca:") || strings.HasPrefix(strings.ToLower(code), "sqr1") {
		return "", "", code, ""
	}
	return code, "", "", ""
}

// newCode makes an account's receive code for one purpose: a fresh receive
// request and, when the Bitcoin side is set up, a Bitcoin ark address of
// its own. A request may name the asset and amount it asks for.
func (a *App) newCode(userID int64, purpose, asset string, atoms int64) (string, error) {
	if a.arcaWorker != nil {
		return "", a.enqueueCode(userID, purpose, asset, atoms)
	}
	wantArk := purpose == "btc" || (purpose == "invoice" && asset == "btc")
	if purpose == "invoice" {
		// The asset selects the return route. Leave the amount open for fees.
		asset, atoms = "", 0
	}
	args := []string{"receive"}
	if asset != "" {
		args = append(args, "--asset", asset, "--amount", strconv.FormatInt(atoms, 10))
	}
	var r struct {
		Request string         `json:"request"`
		Details requestDetails `json:"details"`
	}
	if err := a.arca(2*time.Minute, &r, args...); err != nil {
		return "", err
	}
	var ark string
	if wantArk {
		if err := a.arca(2*time.Minute, &ark, "bitcoin", "--quiet", "address"); err != nil {
			return "", err
		}
	}
	_, err := a.db.Exec(`INSERT INTO arca_codes (user_id, purpose, request, owner, owner_nonce, ark_address, want_asset, want_atoms, created_at)
		VALUES (?,?,?,?,?,?,?,?,?)`, userID, purpose, r.Request, r.Details.Owner, r.Details.OwnerNonce, ark, asset, atoms, now())
	return r.Request, err
}

// Only the latest payment with a known outcome determines the return.
type arcaSend struct {
	State, Asset     string
	Atoms, CreatedAt int64
}

func (a *App) latestArcaSend(uid int64, purpose string) *arcaSend {
	var s arcaSend
	err := a.db.QueryRow(`SELECT state, asset, atoms, created_at FROM arca_sends
		WHERE user_id=? AND purpose=? AND state NOT IN ('reserved','begun','released')
		ORDER BY id DESC LIMIT 1`, uid, purpose).Scan(&s.State, &s.Asset, &s.Atoms, &s.CreatedAt)
	if err != nil {
		return nil
	}
	return &s
}

// A payment settling late must not replace a newer invoice's return code.
func (a *App) ensureInvoiceCode(uid int64) {
	s := a.latestArcaSend(uid, "invoice")
	if s == nil || s.State != "paid" {
		return
	}
	if c := a.codeOf(uid, "invoice"); c != nil && c.CreatedAt >= s.CreatedAt && (s.Asset != "btc" || c.Ark != "") {
		return
	}
	if _, err := a.newCode(uid, "invoice", s.Asset, 0); err != nil {
		log.Printf("arca: invoice return code for user %d: %v", uid, err)
	}
}

type arcaCode struct {
	ID                int64
	Purpose, Request  string
	Owner, OwnerNonce string
	Ark               string
	WantAsset         string
	WantAtoms         int64
	PaidLeaf          string
	PaidAsset         string
	PaidAtoms, PaidAt int64
	BtcSats           int64
	CreatedAt         int64
}

func (a *App) codeOf(userID int64, purpose string) *arcaCode {
	var c arcaCode
	err := a.db.QueryRow(`SELECT id, purpose, request, owner, owner_nonce, ark_address, want_asset, want_atoms, paid_leaf, paid_asset, paid_atoms, paid_at, btc_sats, created_at
		FROM arca_codes WHERE user_id = ? AND purpose = ? ORDER BY id DESC LIMIT 1`, userID, purpose).
		Scan(&c.ID, &c.Purpose, &c.Request, &c.Owner, &c.OwnerNonce, &c.Ark, &c.WantAsset, &c.WantAtoms, &c.PaidLeaf, &c.PaidAsset, &c.PaidAtoms, &c.PaidAt, &c.BtcSats, &c.CreatedAt)
	if err != nil {
		return nil
	}
	return &c
}

// codesOf lists the account's codes for one purpose made at or after
// since, newest first.
func (a *App) codesOf(userID int64, purpose string, since int64) []*arcaCode {
	rows, err := a.db.Query(`SELECT id, purpose, request, owner, owner_nonce, ark_address, want_asset, want_atoms, paid_leaf, paid_asset, paid_atoms, paid_at, btc_sats, created_at
		FROM arca_codes WHERE user_id = ? AND purpose = ? AND created_at >= ? ORDER BY id DESC`, userID, purpose, since)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*arcaCode
	for rows.Next() {
		var c arcaCode
		if rows.Scan(&c.ID, &c.Purpose, &c.Request, &c.Owner, &c.OwnerNonce, &c.Ark, &c.WantAsset, &c.WantAtoms, &c.PaidLeaf, &c.PaidAsset, &c.PaidAtoms, &c.PaidAt, &c.BtcSats, &c.CreatedAt) == nil {
			out = append(out, &c)
		}
	}
	return out
}

// Which code counts. Every code is the account's own: its owner key was made
// for that account and task alone, so a payment to any of them shows the
// account's wallet paid Emissio, and the newest is only the one the page
// shows. A tester who paid a code and then asked for a new one (because the
// page had not seen the payment yet, or the wallet would not pay the old
// one) keeps the credit. For the round trip the return is of the newest
// payment Emissio made, so the codes made since that payment count.
const (
	codeRenewAfter = 10 * 60 // seconds an unpaid code is kept before a new one can be had
	codesPerDay    = 5       // codes per account and task per day
)

// renewable says whether an unpaid code can be replaced now, or from when.
func (a *App) renewable(userID int64, purpose string, c *arcaCode) (ok bool, from int64) {
	if c == nil {
		return true, 0
	}
	var today int64
	a.db.QueryRow("SELECT COUNT(*) FROM arca_codes WHERE user_id = ? AND purpose = ? AND created_at > ?", userID, purpose, now()-86400).Scan(&today)
	if today >= codesPerDay {
		var oldest int64
		a.db.QueryRow("SELECT MIN(created_at) FROM (SELECT created_at FROM arca_codes WHERE user_id = ? AND purpose = ? AND created_at > ? ORDER BY created_at DESC LIMIT ?)",
			userID, purpose, now()-86400, codesPerDay).Scan(&oldest)
		return false, oldest + 86400
	}
	if c.PaidAt == 0 && c.BtcSats == 0 && now()-c.CreatedAt < codeRenewAfter {
		return false, c.CreatedAt + codeRenewAfter
	}
	return true, 0
}

// receiveCode is the code shown to the account: Emissio's on-chain address
// first, as any Bitcoin wallet reads it, then the ark and Sequentia parts.
func (a *App) receiveCode(c *arcaCode) string {
	addr := a.arcaAddress()
	q := url.Values{}
	if c.Ark != "" {
		q.Set("ark", c.Ark)
	}
	q.Set("sequentia", c.Request)
	return "bitcoin:" + addr + "?" + q.Encode()
}

// ---------- the follower ----------

// followArca syncs the wallet and attributes what arrived.
func (a *App) followArca() time.Duration {
	var s struct {
		Mailbox struct {
			Accepted []struct {
				LeafID string `json:"leaf_id"`
			} `json:"accepted"`
		} `json:"mailbox"`
		Schedule struct {
			Now        int64  `json:"now"`
			NextSyncAt *int64 `json:"next_sync_at"`
		} `json:"schedule"`
	}
	wait := time.Minute
	var first []string
	if err := a.arca(10*time.Minute, &s, "sync"); err != nil {
		// What another command accepted is reconciled all the same.
		log.Printf("arca: sync: %v", err)
	} else {
		for _, c := range s.Mailbox.Accepted {
			first = append(first, c.LeafID)
		}
	}
	a.reconcileCoins(first)
	a.followArk()
	a.followInvoices()
	if a.arcaContext != nil {
		a.reconcileBegunRows(600)
	}
	if s.Schedule.NextSyncAt != nil {
		if d := time.Duration(*s.Schedule.NextSyncAt-s.Schedule.Now) * time.Second; d > wait {
			wait = d
		}
	}
	if wait > 5*time.Minute {
		wait = 5 * time.Minute // a tester waits on the credit
	}
	return wait
}

// The reconciliation. Whichever command accepted a coin (the follower's own
// sync, a send's, a sync run by hand) and whenever, the coin is in the
// wallet's list of every coin it holds or held. A follow reads that list
// (`arca coins`), and each coin not read before has its record read (`arca
// record`) and kept in arca_coins with the code it pays: the code whose
// owner key and nonce are those of the coin's own leaf, read from the record
// field by field (arcarecord.go), never found by searching it, since a
// transfer's record carries every coin of its history ahead of its own leaf.
// A code takes the first coin that pays it, and a coin pays one code, once
// (arca_codes_paid_leaf). The coin's read and its code's payment are one
// write. A record the wallet does not give, or that this reader cannot
// read, is asked for again on later follows for as long as it takes, less
// often as its failures grow, and the desk names it meanwhile.
//
// Per follow: one listing, and at most reconcileBatch records, those the
// follow's own sync accepted first, then reconcileOldest of the oldest
// unread and the newest for the rest, so a payment is read in the follow
// it arrives in and no backlog keeps an older one waiting. The listing is
// the wallet's whole history, with work per coin in the wallet, so a follow
// with no code open, nothing unread and nothing accepted lists it at most
// once an hour.
const arcaCoinSchema = `
CREATE TABLE IF NOT EXISTS arca_coins (
	leaf_id TEXT PRIMARY KEY,
	code_id INTEGER NOT NULL DEFAULT 0,
	counted INTEGER NOT NULL DEFAULT 0,
	swap_provenance INTEGER NOT NULL DEFAULT 0,
	asset TEXT NOT NULL DEFAULT '',
	atoms INTEGER NOT NULL DEFAULT 0,
	tries INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT '',
	next_at INTEGER NOT NULL DEFAULT 0,
	read_at INTEGER NOT NULL DEFAULT 0,
	seen_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS arca_coins_code ON arca_coins(code_id) WHERE code_id != 0;
CREATE INDEX IF NOT EXISTS arca_coins_unread ON arca_coins(read_at) WHERE read_at = 0;
`

const (
	reconcileBatch  = 50         // records read per follow
	reconcileOldest = 10         // of them, the oldest unread
	recordBackoff   = 15 * 60    // seconds, the longest wait before a failed record is asked for again
	codeLife        = 30 * 86400 // seconds a code is followed as open (a code works for 20 days)
	quietListing    = 3600       // seconds between listings when nothing can be owed
)

// recordWait is how long to wait after a coin's record failed n times: a
// minute, doubling up to recordBackoff.
func recordWait(n int) int64 {
	return min(int64(60)<<min(max(n-1, 0), 20), recordBackoff)
}

// owedNow says whether a coin may be owed to a code: a code open, a coin
// unread at the last listing, or a coin this follow accepted.
func (a *App) owedNow(first []string) bool {
	if _, unread := a.reconciled(); len(first) > 0 || unread > 0 {
		return true
	}
	var n int64
	a.db.QueryRow(`SELECT (SELECT COUNT(*) FROM arca_coins WHERE read_at = 0)
		+ (SELECT COUNT(*) FROM arca_codes WHERE paid_at = 0 AND created_at > ?)`, now()-codeLife).Scan(&n)
	return n > 0
}

// codeLeaves includes paid codes because Emissio can spend their coins
// in later payouts. Close the rows before attribution needs the connection.
func (a *App) codeLeaves() (map[recLeaf]bool, error) {
	rows, err := a.db.Query("SELECT owner, owner_nonce FROM arca_codes")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	leaves := make(map[recLeaf]bool)
	for rows.Next() {
		var owner, nonce string
		if err := rows.Scan(&owner, &nonce); err != nil {
			return nil, err
		}
		leaves[recLeaf{strings.ToLower(owner), strings.ToLower(nonce)}] = true
	}
	return leaves, rows.Err()
}

// reconcileCoins matches the wallet's coins not read before to the codes
// they pay. first are the coins this follow's own sync accepted.
func (a *App) reconcileCoins(first []string) {
	var listed int64
	a.db.QueryRow("SELECT CAST(value AS INTEGER) FROM kv WHERE key = 'arca_listed'").Scan(&listed)
	if !a.owedNow(first) && now()-listed < quietListing {
		return
	}
	var coins []struct {
		LeafID string `json:"leaf_id"`
		Asset  string `json:"asset"`
		Value  string `json:"value"`
	}
	if err := a.arca(5*time.Minute, &coins, "coins"); err != nil {
		log.Printf("arca: coins: %v", err)
		return
	}
	a.db.Exec("INSERT INTO kv (key, value) VALUES ('arca_listed', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", strconv.FormatInt(now(), 10))
	type state struct {
		read   bool
		tries  int
		nextAt int64
	}
	known := map[string]state{}
	rows, err := a.db.Query("SELECT leaf_id, read_at, tries, next_at FROM arca_coins")
	if err != nil {
		return
	}
	for rows.Next() {
		var leaf string
		var readAt, nextAt int64
		var n int
		rows.Scan(&leaf, &readAt, &n, &nextAt)
		known[leaf] = state{readAt != 0, n, nextAt}
	}
	rows.Close()
	type coin struct{ leaf, asset, value string }
	var unread []coin // oldest first, as the wallet lists them
	inList := map[string]bool{}
	for _, c := range coins {
		if c.LeafID == "" || inList[c.LeafID] || known[c.LeafID].read {
			continue
		}
		inList[c.LeafID] = true
		unread = append(unread, coin{c.LeafID, c.Asset, c.Value})
	}
	due := func(c coin) bool { return known[c.leaf].nextAt <= now() }
	var batch []coin
	taken := map[string]bool{}
	add := func(c coin) {
		if len(batch) < reconcileBatch && !taken[c.leaf] && due(c) {
			taken[c.leaf] = true
			batch = append(batch, c)
		}
	}
	byLeaf := map[string]coin{}
	for _, c := range unread {
		byLeaf[c.leaf] = c
	}
	for _, l := range first {
		if len(batch) >= reconcileBatch-reconcileOldest {
			break // the oldest keep their places whatever the sync accepted
		}
		if c, ok := byLeaf[l]; ok {
			add(c)
		}
	}
	for i, n := 0, 0; i < len(unread) && n < reconcileOldest; i++ {
		if !taken[unread[i].leaf] && due(unread[i]) {
			add(unread[i])
			n++
		}
	}
	for i := len(unread) - 1; i >= 0; i-- {
		add(unread[i])
	}
	left := len(unread)
	saveUnread := func() {
		a.db.Exec("INSERT INTO kv (key, value) VALUES ('arca_reconciled', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
			fmt.Sprintf("%d %d", now(), left))
	}
	var emissioLeaves map[recLeaf]bool
	if len(batch) > 0 {
		emissioLeaves, err = a.codeLeaves()
		if err != nil {
			log.Printf("arca: reading code leaves: %v", err)
			saveUnread() // Retry next follow even if no codes are open.
			return
		}
	}
	reset := func(l recLeaf) bool { return emissioLeaves[l] }
	for _, c := range batch {
		atoms, _ := strconv.ParseInt(c.value, 10, 64)
		a.db.Exec("INSERT OR IGNORE INTO arca_coins (leaf_id, asset, atoms, seen_at) VALUES (?,?,?,?)", c.leaf, c.asset, atoms, now())
		var rec struct {
			Record string `json:"record"`
		}
		err := a.arca(time.Minute, &rec, "record", c.leaf)
		var raw []byte
		if err == nil {
			if raw, err = hex.DecodeString(rec.Record); err != nil {
				err = errors.New("the wallet gave a record that is not hex")
			}
		}
		if err == nil {
			var own recLeaf
			var named, swapped bool
			if own, named, swapped, err = inspectRecordExcluding(raw, reset); err == nil {
				if err = a.attribute(c.leaf, c.asset, atoms, own, named, swapped, func(l string) bool { return inList[l] }); err == nil {
					left--
					continue
				}
			} else {
				err = errors.New("a record in a format this Emissio does not read: update Emissio")
			}
		}
		n := known[c.leaf].tries + 1
		msg := err.Error()
		if len(msg) > 200 {
			msg = msg[:200]
		}
		a.db.Exec("UPDATE arca_coins SET tries = ?, error = ?, next_at = ? WHERE leaf_id = ? AND read_at = 0", n, msg, now()+recordWait(n), c.leaf)
		if n&(n-1) == 0 { // the 1st, 2nd, 4th, 8th... failure
			log.Printf("arca: coin %s not read (%d times so far, asked for again later): %s", c.leaf, n, msg)
		}
	}
	saveUnread()
}

// reconciled says when the wallet's coins were last read, and how many it
// had then whose records were still to read.
func (a *App) reconciled() (at int64, unread int64) {
	var v string
	a.db.QueryRow("SELECT value FROM kv WHERE key = 'arca_reconciled'").Scan(&v)
	fmt.Sscanf(v, "%d %d", &at, &unread)
	return at, unread
}

// attribute keeps, in one write, that a coin's record was read and the code
// its own leaf pays, if any. A code takes its first coin only. Two cases
// move a code's record of its payment, and only its record: the code stays
// paid as it was, so nothing is un-paid and nothing is credited, here or
// again (a credit is a ledger row of the submission, made once).
//   - A code whose recorded coin is not a coin read from the wallet whose own
//     leaf pays it (a code marked paid by hand, or by an earlier matcher that
//     searched the record) takes the coin that does pay it, unless its
//     recorded coin is still listed by the wallet and unread
//     (unreadListed): that coin may yet prove to be its payment, and a
//     second payment read first must not take its place.
//   - A coin that a paid code records as its payment, whose own leaf pays
//     another code or none, is released from that code: the code's record
//     moves to a coin read from the wallet that does pay it, or to none, and
//     the coin pays the code its own leaf names, in the same write, so the
//     one-coin-one-code guard never holds it unread.
func (a *App) attribute(leaf, asset string, atoms int64, own recLeaf, named, swapped bool, unreadListed func(string) bool) error {
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	if named && own.Owner != "" {
		tx.QueryRow("SELECT id FROM arca_codes WHERE lower(owner) = ? AND lower(owner_nonce) = ? ORDER BY id LIMIT 1", own.Owner, own.Nonce).Scan(&id)
	}
	var released []string
	rows, err := tx.Query("SELECT id FROM arca_codes WHERE paid_leaf = ? AND id != ?", leaf, id)
	if err != nil {
		return err
	}
	var holders []int64
	for rows.Next() {
		var h int64
		rows.Scan(&h)
		holders = append(holders, h)
	}
	rows.Close()
	for _, h := range holders {
		// The record moves with the coin's own amount and asset, or, to no
		// coin, with none: never the amount of a coin that pays another code.
		var alt, altAsset string
		var altAtoms int64
		tx.QueryRow("SELECT leaf_id, asset, atoms FROM arca_coins WHERE code_id = ? AND read_at != 0 AND leaf_id != ? ORDER BY read_at, leaf_id LIMIT 1", h, leaf).Scan(&alt, &altAsset, &altAtoms)
		if _, err := tx.Exec("UPDATE arca_codes SET paid_leaf = ?, paid_asset = ?, paid_atoms = ? WHERE id = ?", alt, altAsset, altAtoms, h); err != nil {
			return err
		}
		if alt != "" {
			if _, err := tx.Exec("UPDATE arca_coins SET counted = 1 WHERE leaf_id = ?", alt); err != nil {
				return err
			}
		}
		released = append(released, fmt.Sprintf("code %d (its record now names coin %q)", h, alt))
	}
	counted := false
	if id != 0 {
		res, err := tx.Exec("UPDATE arca_codes SET paid_leaf = ?, paid_asset = ?, paid_atoms = ?, paid_at = ? WHERE id = ? AND paid_at = 0",
			leaf, asset, atoms, now(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			counted = true
		} else {
			var paidLeaf string
			var genuine int
			tx.QueryRow("SELECT paid_leaf FROM arca_codes WHERE id = ?", id).Scan(&paidLeaf)
			tx.QueryRow("SELECT COUNT(*) FROM arca_coins WHERE leaf_id = ? AND code_id = ? AND read_at != 0", paidLeaf, id).Scan(&genuine)
			switch {
			case paidLeaf == leaf:
				counted = true
			case genuine == 0 && !(paidLeaf != "" && unreadListed(paidLeaf)):
				if _, err := tx.Exec("UPDATE arca_codes SET paid_leaf = ?, paid_asset = ?, paid_atoms = ? WHERE id = ?", leaf, asset, atoms, id); err != nil {
					return err
				}
				if paidLeaf != "" {
					if _, err := tx.Exec("UPDATE arca_coins SET counted = 0 WHERE leaf_id = ?", paidLeaf); err != nil {
						return err
					}
				}
				counted = true
			}
		}
	}
	if _, err := tx.Exec("UPDATE arca_coins SET code_id = ?, counted = ?, swap_provenance = ?, read_at = ?, error = '', next_at = 0 WHERE leaf_id = ?",
		id, counted, swapped, now(), leaf); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, r := range released {
		log.Printf("arca: coin %s was recorded as the payment of %s, but pays code %d: that code stays paid", leaf, r, id)
	}
	switch {
	case id == 0 && named:
		log.Printf("arca: coin %s (%d atoms of %s) paid no code", leaf, atoms, short(asset))
	case id != 0 && !counted:
		log.Printf("arca: coin %s paid code %d, which another coin paid or may pay: not counted", leaf, id)
	}
	return nil
}

// followArk matches received Bitcoin payments from one synced wallet history.
func (a *App) followArk() {
	// Renewal does not expire an Ark address. Keep the latest code even when
	// old (it is still displayed), plus replaced codes for a 30-day grace period.
	rows, err := a.db.Query(`SELECT c.id, c.ark_address, c.btc_sats FROM arca_codes c
		WHERE ((c.purpose = 'btc' AND c.btc_sats = 0) OR c.purpose = 'invoice') AND c.ark_address != ''
		AND (c.created_at >= ? OR NOT EXISTS (
			SELECT 1 FROM arca_codes newer WHERE newer.user_id = c.user_id
			AND newer.purpose = c.purpose AND newer.id > c.id))
		AND NOT EXISTS (SELECT 1 FROM submissions s JOIN tasks t ON t.id = s.task_id
			WHERE s.user_id = c.user_id AND s.status = 'approved'
			AND t.check_kind = CASE c.purpose WHEN 'btc' THEN 'arca-pay-btc' ELSE 'arca-invoice' END)`, now()-30*86400)
	if err != nil {
		return
	}
	type openCode struct {
		id, btcSats int64
	}
	opens := make(map[string][]openCode)
	for rows.Next() {
		var c openCode
		var addr string
		if err := rows.Scan(&c.id, &addr, &c.btcSats); err != nil {
			rows.Close()
			return
		}
		opens[addr] = append(opens[addr], c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(opens) == 0 {
		return
	}
	var moves []struct {
		Status     string `json:"status"`
		ReceivedOn []struct {
			Destination struct {
				Value string `json:"value"`
			} `json:"destination"`
			AmountSat int64 `json:"amount_sat"`
		} `json:"received_on"`
	}
	if err := a.arca(5*time.Minute, &moves, "bitcoin", "--quiet", "history"); err != nil {
		log.Printf("arca: bitcoin history: %v", err)
		return
	}
	totals := make(map[string]int64)
	for _, m := range moves {
		if m.Status != "successful" {
			continue
		}
		for _, r := range m.ReceivedOn {
			if len(opens[r.Destination.Value]) > 0 {
				totals[r.Destination.Value] += r.AmountSat
			}
		}
	}
	for addr, sats := range totals {
		for _, c := range opens[addr] {
			if sats > c.btcSats {
				a.db.Exec("UPDATE arca_codes SET btc_sats = ? WHERE id = ? AND btc_sats < ?", sats, c.id, sats)
			}
		}
	}
}

// followInvoices checks accepted payments that have yet to settle.
func (a *App) followInvoices() {
	a.followBitcoinInvoices()
	rows, err := a.db.Query(`SELECT user_id, id, ref FROM arca_sends WHERE purpose = 'invoice' AND asset != 'btc' AND ref != ''
		AND `+activeSend+` AND state NOT IN ('begun', 'paid') AND created_at > ?`, now()-7*24*3600)
	if err != nil {
		return
	}
	type open struct {
		uid, id int64
		hash    string
	}
	var opens []open
	for rows.Next() {
		var o open
		rows.Scan(&o.uid, &o.id, &o.hash)
		opens = append(opens, o)
	}
	rows.Close()
	if len(opens) == 0 {
		return
	}
	type payment struct {
		State string `json:"state"`
	}
	var pays map[string]payment
	if err := a.arca(time.Minute, &pays, "lightning", "payments"); err != nil {
		log.Printf("arca: lightning payments: %v", err)
		return
	}
	paysLower := make(map[string]payment, len(pays))
	for k, v := range pays {
		paysLower[strings.ToLower(k)] = v
	}
	for _, o := range opens {
		if p, ok := paysLower[strings.ToLower(o.hash)]; ok && p.State != "" {
			res, err := a.db.Exec("UPDATE arca_sends SET state = ? WHERE id = ? AND state != 'released'", p.State, o.id)
			if err != nil || p.State != "paid" {
				continue
			}
			if n, err := res.RowsAffected(); err == nil && n == 1 {
				a.ensureInvoiceCode(o.uid)
			}
		}
	}
}

func (a *App) followBitcoinInvoices() {
	rows, err := a.db.Query(`SELECT user_id, id, target, atoms, ref, state FROM arca_sends WHERE purpose = 'invoice' AND asset = 'btc'
		AND `+activeSend+` AND state NOT IN ('begun', 'paid') AND created_at > ?`, now()-7*24*3600)
	if err != nil {
		return
	}
	type open struct {
		uid, id, atoms     int64
		target, ref, state string
	}
	var opens []open
	for rows.Next() {
		var o open
		if err := rows.Scan(&o.uid, &o.id, &o.target, &o.atoms, &o.ref, &o.state); err != nil {
			rows.Close()
			return
		}
		opens = append(opens, o)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(opens) == 0 {
		return
	}
	var moves []bitcoinMovement
	if err := a.arca(5*time.Minute, &moves, "bitcoin", "--quiet", "history"); err != nil {
		log.Printf("arca: bitcoin history: %v", err)
		return
	}
	for _, o := range opens {
		result := bitcoinInvoiceOutcome(moves, o.target, o.atoms)
		switch {
		case result.paid && result.ref != "":
			if o.ref != "" && !strings.EqualFold(o.ref, result.ref) {
				continue
			}
			res, err := a.db.Exec(`UPDATE arca_sends SET state='paid', ref=?
				WHERE id=? AND state=? AND `+activeSend+` AND NOT EXISTS (`+invoiceClaim+`)`,
				result.ref, o.id, o.state, o.id, result.ref, o.target, o.id)
			if err != nil {
				log.Printf("arca: settle Bitcoin invoice %d: %v", o.id, err)
				continue
			}
			if n, err := res.RowsAffected(); err == nil && n == 1 {
				a.ensureInvoiceCode(o.uid)
			}
		case result.failed:
			if _, err := a.db.Exec(`UPDATE arca_sends SET state='released' WHERE id=? AND state=? AND `+activeSend, o.id, o.state); err != nil {
				log.Printf("arca: release Bitcoin invoice %d: %v", o.id, err)
			}
		}
	}
}

// ---------- invoices ----------

var bolt11Re = regexp.MustCompile(`(?i)^ln([a-z]+?)(\d+)([munp]?)1[02-9ac-hj-np-z]+$`)

// invoiceAmount reads the amount an invoice names, in sats (atoms for an
// asset invoice), from its human-readable part. An invoice naming no
// amount is refused: Emissio pays only a known amount.
func invoiceAmount(inv string) (int64, error) {
	m := bolt11Re.FindStringSubmatch(strings.TrimSpace(inv))
	if m == nil {
		return 0, errors.New("not an invoice that names an amount")
	}
	n, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil || n <= 0 {
		return 0, errors.New("not an invoice that names an amount")
	}
	// amount in whole coins times the multiplier, in units of 1e-8
	var scale int64
	switch strings.ToLower(m[3]) {
	case "":
		scale = 100_000_000
	case "m":
		scale = 100_000
	case "u":
		scale = 100
	case "n":
		if n%10 != 0 {
			return 0, errors.New("an invoice for a fraction of a sat")
		}
		return n / 10, nil
	case "p":
		if n%10_000 != 0 {
			return 0, errors.New("an invoice for a fraction of a sat")
		}
		return n / 10_000, nil
	}
	if scale == 0 || n > math.MaxInt64/scale {
		return 0, errors.New("invoice amount out of range")
	}
	return n * scale, nil
}

// ---------- the request handler ----------

// handleArcaRequest serves the web wallet tasks' buttons: make the
// account's receive code, pay the account's receive code, or pay its
// invoice.
func (a *App) handleArcaRequest(w http.ResponseWriter, r *http.Request) {
	user, ok := a.postGuard(w, r)
	if !ok {
		return
	}
	task, err := taskBySlug(a.db, r.PathValue("slug"))
	if err != nil || !isArcaTask(task.CheckKind) {
		http.NotFound(w, r)
		return
	}
	back := "/tasks/" + task.Slug
	if !a.gate(w, r, user, back) {
		return
	}
	if a.refuseHeld(w, r, user, back) {
		return
	}
	if !task.Active || (task.Cap > 0 && task.Awarded >= task.Cap) {
		a.redirect(w, r, back, "", "This task is closed.")
		return
	}
	if !a.arcaOn() {
		a.redirect(w, r, back, "", "Emissio's wallet is not taking part on this site right now.")
		return
	}
	if walletLinkOf(a.db, user.ID) == nil {
		a.redirect(w, r, back, "", "Link your web wallet first (the Link your web wallet task).")
		return
	}
	var done int64
	a.db.QueryRow("SELECT COUNT(*) FROM submissions WHERE user_id = ? AND task_id = ? AND status = 'approved'", user.ID, task.ID).Scan(&done)
	if done > 0 {
		a.redirect(w, r, back, "", "You have completed this task.")
		return
	}
	purpose := arcaPurpose(task.CheckKind)
	// One request of an account's task at a time, from its limits' check to
	// the code or payment it makes; and one paying request of a network
	// address at a time, for the address's daily limit.
	defer a.claims.lock(fmt.Sprintf("arca:%d:%s", user.ID, purpose))()
	if a.arcaWorker != nil && a.pendingArca(user.ID, purpose, r.FormValue("code"), w, r, back) {
		return
	}
	switch task.CheckKind {
	case "arca-pay-code", "arca-pay-btc", "arca-swap":
		if ok, from := a.renewable(user.ID, purpose, a.codeOf(user.ID, purpose)); !ok {
			a.redirect(w, r, back, "", "Your receive code from Emissio is below. A new one can be had from "+time.Unix(from, 0).UTC().Format("15:04 UTC")+"; a payment to any of your codes for this task counts.")
			return
		}
		if _, err := a.newCode(user.ID, purpose, "", 0); err != nil {
			log.Printf("arca: code for user %d: %v", user.ID, err)
			a.redirect(w, r, back, "", "Emissio could not make a receive code just now. Try again later.")
			return
		}
		a.redirect(w, r, back, a.codeMessage("Your receive code from Emissio is below."), "")
	case "arca-roundtrip", "arca-invoice", "arca-name":
		// Emissio's wallet pays only a verified account whose wallet link
		// is approved, not merely stored by its check.
		if !hasVerified(a.db, user.ID) {
			a.redirect(w, r, back, "", walletUnverifiedText)
			return
		}
		if !walletLinkApproved(a.db, user.ID) {
			a.redirect(w, r, back, "", walletLinkUnapprovedText)
			return
		}
		if r.FormValue("renew") == "1" {
			a.renewReturnCode(w, r, user, back, purpose)
			return
		}
		// The address's limit is checked and the payment's place taken under
		// the address's lock, which is released before the wallet calls: those
		// queue behind the follower's sync, and must not hold up the next
		// request from the same address. Every place counts, however long its
		// request waits behind the wallet. One whose request was never begun
		// is given back by that request, or, if a stop ended it, by the next
		// start of the service (clearReservations); one whose payment was
		// begun counts until reconciliation proves it can be released.
		unlockIP := a.claims.lock("arca-ip:" + clientIP(r))
		var mine, ipToday int64
		a.db.QueryRow("SELECT COUNT(*) FROM arca_sends WHERE user_id = ? AND purpose = ? AND state != 'released'", user.ID, purpose).Scan(&mine)
		a.db.QueryRow("SELECT COUNT(*) FROM arca_sends WHERE ip = ? AND created_at > ? AND state != 'released'", clientIP(r), now()-86400).Scan(&ipToday)
		if mine >= paymentsPerTask {
			unlockIP()
			a.redirect(w, r, back, "", fmt.Sprintf("Emissio has paid you %d times for this task, the most it pays one account.", paymentsPerTask))
			return
		}
		if ipToday >= arcaSendsDay {
			unlockIP()
			a.redirect(w, r, back, "", "Emissio has paid enough accounts from your network today. Try again tomorrow.")
			return
		}
		res, err := a.db.Exec("INSERT INTO arca_sends (id, user_id, purpose, target, asset, atoms, state, ref, ip, created_at) SELECT 1 + MAX(id), ?, ?, '', '', 0, 'reserved', '', ?, ? FROM (SELECT COALESCE(MAX(id),0) AS id FROM arca_sends UNION ALL SELECT COALESCE(MAX(send_id),0) FROM arca_jobs)",
			user.ID, purpose, clientIP(r), now())
		unlockIP()
		if err != nil {
			a.serverError(w, err)
			return
		}
		id, _ := res.LastInsertId()
		slot := &paySlot{id: id, userID: user.ID, purpose: purpose, ip: clientIP(r)}
		// This cleanup only releases unused reservations.
		defer a.releaseArcaReservation(slot.id)
		switch task.CheckKind {
		case "arca-roundtrip":
			a.payCode(w, r, user, back, purpose, r.FormValue("code"), "Emissio has paid your receive code. Send back what arrived, to Emissio's code below.", slot)
		case "arca-name":
			a.payName(w, r, user, back, purpose, slot)
		default:
			a.payInvoice(w, r, user, back, purpose, slot)
		}
	}
}

// renewReturnCode makes a new code to return Emissio's newest payment to,
// for a wallet that will not pay the one shown. No new payment is made.
func (a *App) renewReturnCode(w http.ResponseWriter, r *http.Request, user *User, back, purpose string) {
	send := a.latestArcaSend(user.ID, purpose)
	if send == nil || (purpose == "invoice" && send.State != "paid") {
		a.redirect(w, r, back, "", "Emissio has not paid you yet for this task.")
		return
	}
	if ok, from := a.renewable(user.ID, purpose, a.codeOf(user.ID, purpose)); !ok {
		a.redirect(w, r, back, "", "A new code can be had from "+time.Unix(from, 0).UTC().Format("15:04 UTC")+"; a return to any of your codes since Emissio's payment counts.")
		return
	}
	var asset string
	if purpose == "invoice" {
		asset = send.Asset
	}
	if _, err := a.newCode(user.ID, purpose, asset, 0); err != nil {
		log.Printf("arca: return code for user %d: %v", user.ID, err)
		a.redirect(w, r, back, "", "Emissio could not make a code just now. Try again later.")
		return
	}
	a.redirect(w, r, back, a.codeMessage("Your new code is below. Send back what arrived to it; a return to the earlier one still counts."), "")
}

// paySlot is the place a paying request took in arca_sends.
type paySlot struct {
	id      int64
	userID  int64
	purpose string
	ip      string
}

// clearReservations removes the payment places that requests a stop ended
// left behind before they began a payment. Only the process about to serve
// calls it, immediately before it listens: one process serves a database,
// so nothing can still hold one of them. A one-shot command (createadmin,
// reseed-tasks) runs beside the serving process and never does, as a request
// in flight there holds its place. Queued and running jobs retain their
// reservations. Only reconciliation may release a begun payment.
func clearReservations(db *sql.DB) {
	if res, err := db.Exec("DELETE FROM arca_sends WHERE state = 'reserved' AND id NOT IN (SELECT send_id FROM arca_jobs WHERE state IN ('queued', 'running'))"); err != nil {
		log.Printf("arca: reserved payment places not cleared: %v", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("arca: %d payment places left by a stop cleared", n)
	}
}

// A send marks its inputs as sending before submitting a transfer. Only
// identical, nonempty listings on both sides of an error rule out a spend.
type coinState struct {
	State   string `json:"state"`
	SpentBy string `json:"spent_by"`
}

func (a *App) sendCoins(asset string) map[string]coinState {
	var coins []struct {
		LeafID string `json:"leaf_id"`
		Asset  string `json:"asset"`
		coinState
	}
	if err := a.arca(5*time.Minute, &coins, "coins"); err != nil {
		return nil
	}
	snapshot := make(map[string]coinState)
	for _, c := range coins {
		if c.Asset == "" {
			return nil
		}
		if c.Asset != asset {
			continue
		}
		if _, duplicate := snapshot[c.LeafID]; duplicate || c.LeafID == "" || c.State == "" {
			return nil
		}
		snapshot[c.LeafID] = c.coinState
	}
	return snapshot
}

// fillSlot records a payment Emissio made in its `begun` row. If the row
// cannot be written, it stays `begun`, counted and shown on the desk, and
// the log line carries the row's id and what was paid; if it is gone,
// whatever removed it, the payment is written anew.
func (a *App) fillSlot(slot *paySlot, target, asset string, atoms int64, state, ref string) {
	what := fmt.Sprintf("%d atoms of %s, state %s, ref %s", atoms, asset, state, ref)
	res, err := a.db.Exec("UPDATE arca_sends SET target = ?, asset = ?, atoms = ?, state = ?, ref = ?, created_at = ? WHERE id = ? AND state = 'begun'",
		target, asset, atoms, state, ref, now(), slot.id)
	if err != nil {
		log.Printf("arca: payment %d made but not recorded (%v): %s; its row stays begun, to reconcile by hand", slot.id, err, what)
		return
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return
	}
	log.Printf("arca: payment %d made, and its row was gone: %s; recording it anew", slot.id, what)
	a.recordAnew(slot, target, asset, atoms, state, ref, what)
}

// recordAnew writes a payment the wallet made in a new row, when its own row
// is gone. When even that fails, the log line is its record.
func (a *App) recordAnew(slot *paySlot, target, asset string, atoms int64, state, ref, what string) {
	res, err := a.db.Exec("INSERT INTO arca_sends (id, user_id, purpose, target, asset, atoms, state, ref, ip, created_at) SELECT 1 + MAX(id),?,?,?,?,?,?,?,?,? FROM (SELECT COALESCE(MAX(id),0) AS id FROM arca_sends UNION ALL SELECT COALESCE(MAX(send_id),0) FROM arca_jobs)",
		slot.userID, slot.purpose, target, asset, atoms, state, ref, slot.ip, now())
	if err != nil {
		log.Printf("arca: payment %d not recorded anywhere (%v): account %d, %s, %s: reconcile it by hand", slot.id, err, slot.userID, slot.purpose, what)
		return
	}
	id, _ := res.LastInsertId()
	log.Printf("arca: payment %d recorded anew as row %d (%s)", slot.id, id, state)
}

func isArcaTask(kind string) bool {
	switch kind {
	case "arca-pay-code", "arca-pay-btc", "arca-roundtrip", "arca-invoice", "arca-swap", "arca-name":
		return true
	}
	return false
}

func arcaPurpose(kind string) string {
	switch kind {
	case "arca-pay-btc":
		return "btc"
	case "arca-pay-code":
		return "code"
	}
	return strings.TrimPrefix(kind, "arca-")
}

// paymentRequest checks the Sequentia part of a pasted or resolved code.
func (a *App) paymentRequest(req string) (string, *requestDetails, string) {
	op, genesis := a.arcaChain()
	if (a.arcaWorker != nil || a.arcaContext != nil) && op == "" {
		return "", nil, "Wallet metadata is updating. Try again shortly."
	}
	req, err := expandRequest(req, op, genesis)
	if err != nil {
		return "", nil, "That receive code cannot be paid here: " + err.Error() + "."
	}
	d, err := decodeRequest(req)
	if err != nil {
		return "", nil, "Paste the receive code your web wallet shows under Receive."
	}
	if op != "" && !strings.EqualFold(op, d.Operator) {
		return "", nil, "That receive code is for another server than Emissio's."
	}
	if genesis != "" && d.Genesis != "" && !strings.EqualFold(genesis, d.Genesis) {
		return "", nil, "That receive code is for another chain."
	}
	var mine bool
	if err := a.db.QueryRow("SELECT EXISTS(SELECT 1 FROM arca_codes WHERE owner = ? COLLATE NOCASE)", d.Owner).Scan(&mine); err != nil {
		return "", nil, "Emissio could not check that receive code. Try again later."
	}
	if mine {
		return "", nil, "That is one of Emissio's own receive codes. Paste the receive code your web wallet shows under Receive."
	}
	return req, d, ""
}

// payCode pays a receive code of the account's wallet a random amount of an
// asset Emissio holds, and makes the code the account returns it to.
func (a *App) payCode(w http.ResponseWriter, r *http.Request, user *User, back, purpose, code, done string, slot *paySlot) {
	_, _, req, _ := codeParts(code)
	if req == "" {
		a.redirect(w, r, back, "", "Paste the receive code your web wallet shows under Receive.")
		return
	}
	req, d, why := a.paymentRequest(req)
	if why != "" {
		a.redirect(w, r, back, "", why)
		return
	}
	if d.Until != 0 && d.Until < time.Now().Unix()+3600 {
		a.redirect(w, r, back, "", "That receive code has lapsed: show a new one in your wallet and paste it.")
		return
	}
	if a.arcaWorker != nil {
		a.queuePayment(w, r, back, slot, "send", req)
		return
	}
	asset, atoms, err := a.arcaPick()
	if err != nil {
		log.Printf("arca: pick for user %d: %v", user.ID, err)
		a.redirect(w, r, back, "", "Emissio could not pay just now. Try again later.")
		return
	}
	var sent struct {
		Transfer struct {
			TransferID string `json:"transfer_id"`
		} `json:"transfer"`
	}
	if err := a.beginSendPayment(slot, d.Owner, asset, atoms); err != nil {
		log.Printf("arca: payment %d not begun: %v", slot.id, err)
		a.redirect(w, r, back, "", "Emissio could not pay just now. Try again later.")
		return
	}
	before := a.sendCoins(asset)
	if err := a.arca(3*time.Minute, &sent, "send", req, "--amount", strconv.FormatInt(atoms, 10), "--asset", asset, "--route", "leaf"); err != nil {
		if after := a.sendCoins(asset); len(before) > 0 && maps.Equal(before, after) {
			if _, dbErr := a.db.Exec(`UPDATE arca_sends SET state='released'
				WHERE id=? AND state='begun' AND target=? AND asset=? AND atoms=?`, slot.id, d.Owner, asset, atoms); dbErr != nil {
				log.Printf("arca: release payment %d: %v", slot.id, dbErr)
			}
		}
		log.Printf("arca: send to user %d (payment %d): %v", user.ID, slot.id, err)
		a.redirect(w, r, back, "", "Emissio could not pay that code: "+err.Error())
		return
	}
	a.fillSlot(slot, d.Owner, asset, atoms, "sent", sent.Transfer.TransferID)
	if _, err := a.newCode(user.ID, purpose, "", 0); err != nil {
		log.Printf("arca: return code for user %d: %v", user.ID, err)
	}
	a.redirect(w, r, back, done, "")
}

// wordsOnly is a wallet's refusal without the record it may carry after
// its sentence (`...: {"amount":...}`), which says nothing to a person.
func wordsOnly(msg string) string {
	if i := strings.Index(msg, ": {"); i > 0 {
		return msg[:i] + "."
	}
	return msg
}

// nameRe is what a payment name may be (the web wallet's lnaddr.js).
var nameRe = regexp.MustCompile(`^[a-z0-9_-]{3,32}$`)

// payName pays the account's wallet at its payment name: the name service
// gives the receive code the wallet makes while it is open, and Emissio pays
// it as it pays a pasted code. Only the wallet holding the name sees what
// arrived, which is what the account sends back.
func (a *App) payName(w http.ResponseWriter, r *http.Request, user *User, back, purpose string, slot *paySlot) {
	if a.cfg.LnaddrURL == "" {
		a.redirect(w, r, back, "", "Payment names are not taking part on this site right now.")
		return
	}
	name := strings.ToLower(strings.TrimSpace(r.FormValue("code")))
	if i := strings.LastIndex(name, "@"); i >= 0 {
		if dom := name[i+1:]; a.cfg.LnaddrDomain != "" && dom != a.cfg.LnaddrDomain {
			a.redirect(w, r, back, "", "Emissio pays names ending in @"+a.cfg.LnaddrDomain+".")
			return
		}
		name = name[:i]
	}
	if !nameRe.MatchString(name) {
		a.redirect(w, r, back, "", "A name has 3 to 32 characters: lowercase letters, digits, - and _.")
		return
	}
	if a.arcaWorker != nil {
		a.queuePayment(w, r, back, slot, "pay_lnaddr", name)
		return
	}
	code, err := a.resolveName(name)
	if err != nil {
		a.redirect(w, r, back, "", err.Error())
		return
	}
	a.payCode(w, r, user, back, purpose, code, "Emissio has paid you at "+name+"@"+a.cfg.LnaddrDomain+". Send back what arrived, to Emissio's code below.", slot)
}

// resolveName asks the name service for the receive code of the wallet
// holding a name. A wallet that is not open gives none Emissio can pay.
func (a *App) resolveName(name string) (string, error) {
	ctx, cancel := context.WithTimeout(a.walletContext(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.LnaddrURL+"/lnaddr/"+name, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("lnaddr: %s: %v", name, err)
		return "", errors.New("The payment name service did not answer. Try again later.")
	}
	defer resp.Body.Close()
	var out struct {
		Code   string `json:"code"`
		Fresh  bool   `json:"fresh"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return "", errors.New("The payment name service did not answer. Try again later.")
	}
	switch {
	case resp.StatusCode == http.StatusNotFound || (resp.StatusCode != http.StatusOK && out.Reason != ""):
		if out.Reason == "" {
			out.Reason = "No wallet goes by that name."
		}
		return "", errors.New(out.Reason)
	case resp.StatusCode != http.StatusOK:
		return "", errors.New("The payment name service did not answer. Try again later.")
	case !out.Fresh || out.Code == "":
		return "", errors.New("Your web wallet is not open: open it, keep it open, and ask again.")
	}
	return out.Code, nil
}

const paidInvoiceMessage = "Emissio paid your invoice. Send back what arrived to Emissio's receive code below."

// payInvoice pays an invoice the account's wallet made, in BTC or a
// Sequentia asset, up to a small amount (invoicelimit.go).
func (a *App) payInvoice(w http.ResponseWriter, r *http.Request, user *User, back, purpose string, slot *paySlot) {
	raw := strings.TrimSpace(r.FormValue("code"))
	c, ok := readReceiveCode(raw)
	if !ok || c.Address == "" {
		a.redirect(w, r, back, "", "Paste the whole receive code from the web wallet's Receive tab, not a bare invoice.")
		return
	}
	if c.Lightning == "" {
		a.redirect(w, r, back, "", "That receive code carries no invoice yet. Enter an amount in Receive, wait for the invoice to appear, then copy the whole code.")
		return
	}
	link := walletLinkOf(a.db, user.ID)
	if link == nil || !strings.EqualFold(c.Address, link.Address) {
		a.redirect(w, r, back, "", "That address does not match your linked web wallet. Copy the whole receive code from that wallet.")
		return
	}
	if c.Sequentia != "" {
		if _, _, why := a.paymentRequest(c.Sequentia); why != "" {
			a.redirect(w, r, back, "", why)
			return
		}
	}
	inv := strings.ToLower(strings.TrimSpace(c.Lightning))
	hash, err := invoicePaymentHash(inv)
	if err != nil {
		a.redirect(w, r, back, "", "That invoice is invalid. Copy a new receive code with an amount from your linked web wallet.")
		return
	}
	amt, err := invoiceAmount(inv)
	if err != nil {
		a.redirect(w, r, back, "", "Paste an invoice for an amount: in the web wallet, Receive, an amount, then copy the code.")
		return
	}
	asset, err := invoiceAsset(inv)
	if err != nil {
		a.redirect(w, r, back, "", "Paste an invoice for an amount: in the web wallet, Receive, an amount, then copy the code.")
		return
	}
	if why := a.invoiceRefusal(asset, amt); why != "" {
		a.redirect(w, r, back, "", why)
		return
	}
	payee, err := invoicePayeePubkey(inv)
	if err != nil {
		a.redirect(w, r, back, "", "That invoice has an invalid signature or payee. Copy a new receive code from your linked web wallet.")
		return
	}
	if len(a.cfg.InvoiceNodes) > 0 && !slices.Contains(a.cfg.InvoiceNodes, payee) {
		a.redirect(w, r, back, "", "That invoice is for a payment node Emissio does not accept. Use your linked web wallet.")
		return
	}
	if a.arcaWorker != nil {
		// Give immediate feedback on known replays. The worker claims the
		// invoice atomically after rechecking the full code and live funds.
		var used bool
		if err := a.db.QueryRow("SELECT EXISTS("+invoiceReplay+")", inv, hash).Scan(&used); err != nil {
			a.serverError(w, err)
			return
		}
		if used {
			a.redirect(w, r, back, "", invoiceUsed)
			return
		}
		a.queuePayment(w, r, back, slot, "pay_invoice", raw)
		return
	}
	if a.arcaContext != nil && asset == "btc" {
		var bal struct {
			Spendable int64 `json:"spendable_sat"`
		}
		if err := a.arca(time.Minute, &bal, "bitcoin", "--quiet", "balance"); err != nil || bal.Spendable < amt {
			a.redirect(w, r, back, "", "Emissio has insufficient live funds. Try again later.")
			return
		}
	}
	if a.arcaContext != nil && asset != "btc" {
		var bal struct {
			Arca map[string]map[string]string `json:"arca"`
		}
		err := a.arca(time.Minute, &bal, "balance", "--without-bitcoin")
		live, _ := strconv.ParseInt(bal.Arca[asset]["live"], 10, 64)
		if err != nil || live < amt {
			a.redirect(w, r, back, "", "Emissio has insufficient live funds. Try again later.")
			return
		}
	}
	var out struct {
		Payment *struct {
			State string `json:"state"`
		} `json:"payment"`
	}
	if err := a.beginInvoicePayment(slot, inv, hash, asset, amt); err != nil {
		if errors.Is(err, errInvoiceUsed) {
			a.redirect(w, r, back, "", invoiceUsed)
			return
		}
		log.Printf("arca: payment %d not begun: %v", slot.id, err)
		a.redirect(w, r, back, "", "Emissio could not pay just now. Try again later.")
		return
	}
	if err := a.arca(3*time.Minute, &out, "lightning", "pay", inv); err != nil {
		duplicate := strings.Contains(err.Error(), "is paying this invoice already")
		if duplicate {
			// A refusal can precede the wallet listing the original payment.
			_, dbErr := a.db.Exec(`UPDATE arca_sends SET state='released'
				WHERE id=? AND state='begun' AND purpose='invoice' AND target=? COLLATE NOCASE AND asset=? AND atoms=?
				AND EXISTS (SELECT 1 FROM arca_sends WHERE id!=? AND purpose='invoice'
					AND target=? COLLATE NOCASE AND asset=? AND atoms=? AND `+activeSend+`)`,
				slot.id, inv, asset, amt, slot.id, inv, asset, amt)
			if dbErr != nil {
				log.Printf("arca: release duplicate invoice %d: %v", slot.id, dbErr)
			}
		}
		a.reconcileBegun(slot.id)
		// A Sequentia payment can settle even if the command lost its reply.
		if asset != "btc" {
			var state string
			if a.db.QueryRow("SELECT state FROM arca_sends WHERE id=?", slot.id).Scan(&state) == nil && state == "paid" {
				a.redirect(w, r, back, paidInvoiceMessage, "")
				return
			}
		}
		log.Printf("arca: invoice for user %d (payment %d; unresolved rows stay begun): %v", user.ID, slot.id, err)
		if duplicate {
			a.redirect(w, r, back, "", "Emissio is already paying that invoice, or has paid it: asking again pays nothing more. Keep your web wallet open, its tab in front or behind, and the payment completes there. To be paid again, make a new receive code.")
			return
		}
		a.redirect(w, r, back, "", "Emissio could not pay that invoice: "+wordsOnly(err.Error()))
		return
	}
	state := "unknown"
	if out.Payment != nil {
		state = out.Payment.State
	}
	// Keep the signed payment hash even when the wallet omits it.
	a.fillSlot(slot, inv, asset, amt, state, hash)
	if state != "paid" {
		a.redirect(w, r, back, "Emissio's payment is on its way. Keep your web wallet open until it arrives, then send it back.", "")
		return
	}
	a.ensureInvoiceCode(user.ID)
	a.redirect(w, r, back, paidInvoiceMessage, "")
}

// arcaAddress is the on-chain address of Emissio's arca wallet, made once
// and kept: the part of its receive codes any wallet reads.
func (a *App) arcaAddress() string {
	var addr string
	if a.db.QueryRow("SELECT value FROM kv WHERE key = 'arca_address'").Scan(&addr) == nil && addr != "" {
		return addr
	}
	if a.arcaWorker != nil {
		return ""
	}
	var raw string
	if a.arca(time.Minute, &raw, "address") != nil {
		return ""
	}
	var obj struct {
		Address string `json:"address"`
	}
	if json.Unmarshal([]byte(raw), &obj) == nil && obj.Address != "" {
		addr = obj.Address
	} else {
		json.Unmarshal([]byte(raw), &addr)
		if addr == "" {
			addr = strings.Trim(raw, "\" \n")
		}
	}
	if addr != "" {
		a.db.Exec("INSERT INTO kv (key, value) VALUES ('arca_address', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", addr)
	}
	return addr
}

// arcaChain is the operator key and the chain's genesis hash of Emissio's
// wallet, or empty strings when the wallet does not answer.
func (a *App) arcaChain() (operator, genesis string) {
	if a.arcaWorker != nil {
		a.arcaWorker.mu.RLock()
		defer a.arcaWorker.mu.RUnlock()
		return a.arcaWorker.operator, a.arcaWorker.genesis
	}
	var info struct {
		Operator string `json:"operator"`
		Genesis  string `json:"genesis_hash"`
	}
	if a.arca(time.Minute, &info, "info") != nil {
		return "", ""
	}
	return info.Operator, info.Genesis
}

// arcaPick chooses a random asset Emissio holds enough of, and a random
// amount of it.
func (a *App) arcaPick() (string, int64, error) {
	var bal struct {
		Arca map[string]map[string]string `json:"arca"`
	}
	if err := a.arca(2*time.Minute, &bal, "balance", "--without-bitcoin"); err != nil {
		return "", 0, err
	}
	var cands []string
	for asset, st := range bal.Arca {
		v, _ := strconv.ParseInt(st["live"], 10, 64)
		if v >= minPaymentAtoms+paymentAtomsRange+proofAtoms {
			cands = append(cands, asset)
		}
	}
	if len(cands) == 0 {
		return "", 0, errors.New("no asset with enough live coins")
	}
	return cands[randInt(int64(len(cands)))], minPaymentAtoms + randInt(paymentAtomsRange), nil
}

// ---------- the checks ----------

func (a *App) arcaCheck(kind string, user *User) checkResult {
	if !a.arcaOn() {
		return review("Emissio's wallet is not set up here; manual review")
	}
	purpose := arcaPurpose(kind)
	switch kind {
	case "arca-invoice", "arca-roundtrip", "arca-name":
		send := a.latestArcaSend(user.ID, purpose)
		if send == nil {
			if kind == "arca-invoice" {
				return fail("Emissio has not paid an invoice of yours yet: paste your receive code with an amount above")
			}
			return fail("Emissio has not paid your receive code yet: paste it above and ask Emissio to pay you")
		}
		if kind == "arca-invoice" && send.State != "paid" {
			return wait("Emissio's payment of your invoice is %s, not yet paid: keep your wallet open", send.State)
		}
		asset, atoms := send.Asset, send.Atoms
		codes := a.codesOf(user.ID, purpose, send.CreatedAt)
		if kind == "arca-invoice" && asset == "btc" {
			minReturn := atoms - min(int64(1000), atoms/5)
			var received bool
			for _, c := range codes {
				if c.BtcSats > 0 {
					if c.BtcSats >= minReturn && c.BtcSats <= atoms {
						return pass("Emissio received %d sats back after paying your BTC invoice (OK)", c.BtcSats)
					}
					received = true
				}
			}
			if received {
				return fail("the BTC return does not match your invoice amount within the fee allowance")
			}
			return wait("Emissio paid your BTC invoice. Now send back what arrived to Emissio's receive code below. Emissio checks every few minutes")
		}
		maxShort := int64(returnShortAtoms)
		if kind == "arca-invoice" {
			maxShort = min(maxShort, atoms/5)
		}
		var wrong *arcaCode
		for _, c := range codes {
			switch {
			case c.PaidAt == 0:
			case c.PaidAsset != asset || c.PaidAtoms <= 0 || c.PaidAtoms > atoms || atoms-c.PaidAtoms > maxShort:
				if wrong == nil {
					wrong = c
				}
			case c.PaidAtoms < atoms:
				return pass("received what Emissio paid and sent %s of %s back, %s short for the transfer's fees (OK)", amountText(c.PaidAtoms), short(asset), amountText(atoms-c.PaidAtoms))
			default:
				return pass("received what Emissio paid and sent exactly %s of %s back (OK)", amountText(atoms), short(asset))
			}
		}
		if wrong != nil {
			return fail("Emissio's code received %s of %s, not what Emissio sent you (a return may fall short by up to %s, what a wallet keeps back for its transfer's fees)",
				amountText(wrong.PaidAtoms), short(wrong.PaidAsset), amountText(maxShort))
		}
		if kind == "arca-invoice" {
			return wait("Emissio paid your invoice. Send back what arrived to Emissio's receive code below. Emissio checks every few minutes")
		}
		return wait("nothing has reached Emissio's code yet; Emissio checks every few minutes")
	case "arca-pay-btc":
		codes := a.codesOf(user.ID, purpose, 0)
		if len(codes) == 0 {
			return fail("ask Emissio for your receive code above first")
		}
		for _, c := range codes {
			if c.BtcSats > 0 {
				return pass("%d sats reached this account's own Bitcoin ark address at Emissio (OK)", c.BtcSats)
			}
		}
		return wait("no BTC has reached your code's Bitcoin part yet; Emissio checks every few minutes")
	case "arca-pay-code", "arca-swap":
		codes := a.codesOf(user.ID, purpose, 0)
		if len(codes) == 0 {
			return fail("ask Emissio for your receive code above first")
		}
		var refusal *checkResult
		for _, c := range codes {
			if c.PaidAt == 0 {
				continue
			}
			if kind == "arca-swap" && c.PaidAsset == "" {
				// Paid, with its coin not found yet among the wallet's coins
				// (its record moved off a coin that pays another code): the
				// amount to judge is not known yet, so the check waits.
				continue
			}
			if kind == "arca-swap" {
				want, _ := strconv.ParseInt(proofTag(user.ClaimCode), 10, 64)
				var why checkResult
				switch {
				case c.PaidAtoms%proofAtoms != want:
					why = fail("received %s of %s, which does not end in your proof decimals .%s", amountText(c.PaidAtoms), short(c.PaidAsset), proofTag(user.ClaimCode))
				case strings.EqualFold(strings.TrimSpace(c.PaidAsset), a.cfg.PolicyAsset):
					why = fail("paid in tSEQ: pay in the asset your swap got you")
				case a.faucetAsset[strings.ToLower(strings.TrimSpace(c.PaidAsset))]:
					var swapped int
					if c.PaidLeaf != "" {
						err := a.db.QueryRow("SELECT swap_provenance FROM arca_coins WHERE leaf_id = ?", c.PaidLeaf).Scan(&swapped)
						if err != nil && err != sql.ErrNoRows {
							return wait("Emissio could not check this payment's swap history just now")
						}
					}
					if swapped == 0 {
						why = fail("received %s of faucet asset %s without a swap in its record: swap in the Swap tab first, then send what you got to a new receive code", amountText(c.PaidAtoms), short(c.PaidAsset))
					}
				}
				if why.Verdict == vFail {
					if refusal == nil {
						refusal = &why
					}
					continue
				}
			}
			return pass("this account's own Emissio code received %s of %s (OK)", amountText(c.PaidAtoms), short(c.PaidAsset))
		}
		if refusal != nil {
			return *refusal
		}
		return wait("nothing has reached your Emissio code yet; Emissio checks every few minutes")
	}
	return review("reviewed by hand")
}

// arcaView is what a web wallet task's page shows.
type arcaView struct {
	Kind           string
	Code           string // Emissio's receive code for this account and task
	Spent          bool   // that code was paid already: it takes no other payment
	Sent           bool   // Emissio has paid the account (the amount is not shown)
	SentAt         int64
	InvoicePending bool
	Ready          bool   // the task's check passes now, so the submission form opens
	Next           string // what the check still misses, when not Ready
	Linked         bool
	Available      bool
	JobStatus      string
	SnapshotStatus string
	Caps           string // the invoice task: the most Emissio pays, in each asset
	Renew          bool   // a new code can be had now
	RenewAt        int64  // or from when, while the code shown is unpaid
	// What Emissio's wallet asks before it pays the account: a verified
	// social account, and the wallet link approved, not merely stored.
	Verified, LinkApproved bool
	LinkStatus             string // latest link-web-wallet submission status, when LinkApproved is false
	LinkFull               bool   // true when link-web-wallet has reached its reward cap
}

func (a *App) arcaViewFor(user *User, task *Task) *arcaView {
	if !isArcaTask(task.CheckKind) {
		return nil
	}
	v := &arcaView{Kind: task.CheckKind, Available: a.arcaOn()}
	if task.CheckKind == "arca-invoice" {
		v.Caps = capsText(a.shownCaps())
	}
	if user == nil {
		return v
	}
	v.Linked = walletLinkOf(a.db, user.ID) != nil
	v.Verified, v.LinkApproved = hasVerified(a.db, user.ID), walletLinkApproved(a.db, user.ID)
	if v.Linked && !v.LinkApproved {
		var tid, capN, awarded int64
		if a.db.QueryRow(`SELECT t.id, t.cap, (SELECT COUNT(*) FROM submissions s WHERE s.task_id = t.id AND s.status = 'approved')
			FROM tasks t WHERE t.check_kind = 'wallet-link' LIMIT 1`).Scan(&tid, &capN, &awarded) == nil {
			v.LinkFull = capN > 0 && awarded >= capN
			if sub, err := latestSubmission(a.db, user.ID, tid); err == nil && sub != nil {
				v.LinkStatus = sub.Status
			}
		}
	}
	purpose := arcaPurpose(task.CheckKind)
	if a.arcaWorker != nil {
		var state, result, why string
		// A failed job may have since been confirmed paid by wallet history.
		if a.db.QueryRow(`SELECT state,result,CASE WHEN kind='pay_invoice' AND EXISTS (
			SELECT 1 FROM arca_sends WHERE id=arca_jobs.send_id AND state='paid'
		) THEN '' ELSE error END FROM arca_jobs WHERE user_id=? AND purpose=? ORDER BY id DESC LIMIT 1`, user.ID, purpose).Scan(&state, &result, &why) == nil {
			// A completed invoice job may still say "on its way" after
			// settlement. The invoice panel shows the current state.
			if purpose != "invoice" || state != "done" {
				v.JobStatus = result
			}
			if why != "" {
				v.JobStatus = why
			}
			if state == "queued" || state == "running" {
				v.JobStatus = arcaPending
			}
		}
		_, at := a.balanceSnapshot()
		if at.IsZero() {
			v.SnapshotStatus = "Wallet balances are updating. Payments are checked when processed."
		} else if time.Since(at) > capsFresh {
			v.SnapshotStatus = "Wallet balances are out of date. Payments are checked when processed."
		}
	}
	if send := a.latestArcaSend(user.ID, purpose); send != nil {
		v.Sent, v.SentAt = true, send.CreatedAt
		v.InvoicePending = purpose == "invoice" && send.State != "paid"
	}
	c := a.codeOf(user.ID, purpose)
	orig := c
	if purpose == "invoice" && (v.InvoicePending || (c != nil && c.CreatedAt < v.SentAt)) {
		c = nil
	}
	if c != nil {
		v.Code = a.receiveCode(c)
		v.Spent = c.PaidAt != 0 || c.BtcSats > 0
		v.Renew, v.RenewAt = a.renewable(user.ID, purpose, c)
	} else if purpose == "invoice" && v.Sent && !v.InvoicePending {
		// Code generation may have been interrupted after payment.
		v.Renew, v.RenewAt = a.renewable(user.ID, purpose, orig)
	}
	if v.Linked && v.Available {
		res := a.arcaCheck(task.CheckKind, user)
		v.Ready = res.Verdict == vPass
		if !v.Ready {
			v.Next = res.Note
		}
	}
	return v
}

// ---------- what a reviewer sees ----------

// walletNote says what Emissio's wallet holds for an account's web wallet
// task, from the wallet's own coins as the follower last read them: each of
// the account's codes for the task, the coin that paid it, any coin that
// names one of them and is not counted, and when the coins were read. A
// reviewer reads it beside a waiting, rejected or queued submission, so
// "nothing arrived" is never said from an old note. Empty for a task that
// takes no payment to a code.
func (a *App) walletNote(userID int64, kind string) string {
	switch kind {
	case "arca-pay-code", "arca-pay-btc", "arca-swap", "arca-roundtrip", "arca-name", "arca-invoice":
	default:
		return ""
	}
	when := func(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02 15:04 UTC") }
	codes := a.codesOf(userID, arcaPurpose(kind), 0)
	if len(codes) == 0 {
		return "Emissio's wallet: no code made for this account and task."
	}
	var parts []string
	ids := map[int64]bool{}
	for i := len(codes) - 1; i >= 0; i-- {
		c := codes[i]
		ids[c.ID] = true
		p := fmt.Sprintf("code #%d made %s", c.ID, when(c.CreatedAt))
		switch {
		case (kind == "arca-pay-btc" || kind == "arca-invoice") && c.BtcSats > 0:
			p += fmt.Sprintf(": %d sats at its Bitcoin part", c.BtcSats)
		case c.PaidAt != 0:
			leaf := c.PaidLeaf
			switch {
			case leaf == "" && c.PaidAsset == "":
				p += fmt.Sprintf(": paid %s, its coin not found yet among the wallet's coins", when(c.PaidAt))
			case leaf == "":
				p += fmt.Sprintf(": paid %s (%s of %s), its coin not found yet among the wallet's coins", when(c.PaidAt), amountText(c.PaidAtoms), short(c.PaidAsset))
			default:
				p += fmt.Sprintf(": paid %s by coin %s, %s of %s", when(c.PaidAt), short(leaf), amountText(c.PaidAtoms), short(c.PaidAsset))
			}
		default:
			p += ": unpaid"
		}
		parts = append(parts, p)
	}
	note := "Emissio's wallet: " + strings.Join(parts, "; ") + "."
	var extra []string
	rows, err := a.db.Query("SELECT leaf_id, code_id, asset, atoms FROM arca_coins WHERE code_id != 0 AND counted = 0")
	if err == nil {
		for rows.Next() {
			var leaf, asset string
			var id, atoms int64
			if rows.Scan(&leaf, &id, &asset, &atoms) == nil && ids[id] {
				extra = append(extra, fmt.Sprintf("coin %s, %s of %s, names code #%d, which another coin paid", short(leaf), amountText(atoms), short(asset), id))
			}
		}
		rows.Close()
	}
	if len(extra) > 0 {
		note += " Not counted: " + strings.Join(extra, "; ") + "."
	}
	if rows, err := a.db.Query("SELECT leaf_id, tries, error FROM arca_coins WHERE read_at = 0 AND tries > 0 ORDER BY seen_at LIMIT 10"); err == nil {
		var bad []string
		for rows.Next() {
			var leaf, why string
			var n int
			if rows.Scan(&leaf, &n, &why) == nil {
				bad = append(bad, fmt.Sprintf("coin %s (%d tries: %s)", leaf, n, why))
			}
		}
		rows.Close()
		if len(bad) > 0 {
			var all int
			a.db.QueryRow("SELECT COUNT(*) FROM arca_coins WHERE read_at = 0 AND tries > 0").Scan(&all)
			note += fmt.Sprintf(" %d coins' records could not be read yet and are asked for again: %s. Any of them may be this account's payment: do not say that nothing arrived.",
				all, strings.Join(bad, "; "))
		}
	}
	at, unread := a.reconciled()
	switch {
	case at == 0:
		note += " The wallet's coins have not been read yet: do not say that nothing arrived."
	case unread > 0:
		note += fmt.Sprintf(" The wallet's coins were read %s, with %d records still to read: do not say that nothing arrived until they are.", when(at), unread)
	default:
		note += fmt.Sprintf(" The wallet's coins were all read %s.", when(at))
	}
	return note
}

// withWalletNotes fills the wallet note of each web wallet submission.
func (a *App) withWalletNotes(subs []*Submission) {
	kinds := map[int64]string{}
	for _, s := range subs {
		k, ok := kinds[s.TaskID]
		if !ok {
			a.db.QueryRow("SELECT check_kind FROM tasks WHERE id = ?", s.TaskID).Scan(&k)
			kinds[s.TaskID] = k
		}
		s.Wallet = a.walletNote(s.UserID, k)
	}
}
