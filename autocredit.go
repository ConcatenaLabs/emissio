package main

// The automatic credit boundary. Every credit a check makes without a
// person (a task submission that passes at once, one the waiting poller
// sees pass, one released when its account verifies, a verification that
// passes) goes through here, and here what a reviewer would weigh is read
// inside the approval's own transaction: whether an admin holds the
// account; for a task submission, whether the account has a verified social
// account at all; whether it shares a network address, a browser or a chain
// address with another account that no reviewer has cleared; and whether
// the day's automatic credits have reached their ceiling. A hold, a shared
// signal or the ceiling leaves the item pending, in the queue. A task
// submission of an account with no verified social account waits for the
// account instead (status awaiting-verification, outside the queue) and
// goes through this boundary again, oldest first, when a verification of
// the account is approved (creditAwaiting). A clearance is of one signal,
// between one pair of accounts: this network address, this browser, this
// chain address. Any other value they come to share is weighed again. The
// database has one connection (mustOpenDB), so nothing else can write
// between those reads and the approval: a hold, a shared signal, a capped
// task's last place or the ceiling that changed while the check was running
// is honoured.

import (
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
)

const clearedSchema = `
CREATE TABLE IF NOT EXISTS cleared_signals (
	user_id INTEGER NOT NULL REFERENCES users(id),
	other_id INTEGER NOT NULL REFERENCES users(id),
	kind TEXT NOT NULL,
	value TEXT NOT NULL,
	admin_id INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (user_id, other_id, kind, value)
);
`

// The kinds of shared signal, as cleared_signals names them.
const (
	sigIP     = "ip"
	sigDevice = "device"
	sigChain  = "chain"
)

// sharedSignal is one value an account shares with another.
type sharedSignal struct {
	Other       int64
	Kind, Value string
}

// rowsQuerier is what both a database and a transaction answer.
type rowsQuerier interface {
	querier
	Query(query string, args ...any) (*sql.Rows, error)
}

// sharedSignals lists every value this account shares with another
// account: each network address, browser and chain address, the chain
// addresses including those that funded the evidence being credited
// (funding).
func sharedSignals(q rowsQuerier, userID int64, funding []string) []sharedSignal {
	var out []sharedSignal
	seen := map[sharedSignal]bool{}
	collect := func(kind, query string, args ...any) {
		rows, err := q.Query(query, args...)
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			sg := sharedSignal{Kind: kind}
			if rows.Scan(&sg.Other, &sg.Value) == nil && sg.Other != userID && !seen[sg] {
				seen[sg] = true
				out = append(out, sg)
			}
		}
	}
	collect(sigIP, `SELECT b.user_id, a.ip FROM user_ips a JOIN user_ips b ON a.ip = b.ip WHERE a.user_id = ? AND b.user_id != ?`, userID, userID)
	collect(sigDevice, `SELECT b.user_id, a.device FROM user_devices a JOIN user_devices b ON a.device = b.device WHERE a.user_id = ? AND b.user_id != ?`, userID, userID)
	collect(sigChain, `SELECT b.user_id, a.address FROM chain_links a JOIN chain_links b ON a.address = b.address WHERE a.user_id = ? AND b.user_id != ?`, userID, userID)
	for _, ad := range funding {
		collect(sigChain, "SELECT user_id, address FROM chain_links WHERE address = ? AND user_id != ?", ad, userID)
	}
	return out
}

// unclearedSignals is what an automatic credit weighs: the accounts this one
// shares a value with that no reviewer has cleared for this pair, counted
// by kind.
func unclearedSignals(q rowsQuerier, userID int64, funding []string) signals {
	cleared := map[sharedSignal]bool{}
	if rows, err := q.Query("SELECT other_id, kind, value FROM cleared_signals WHERE user_id = ?", userID); err == nil {
		for rows.Next() {
			var sg sharedSignal
			if rows.Scan(&sg.Other, &sg.Kind, &sg.Value) == nil {
				cleared[sg] = true
			}
		}
		rows.Close()
	}
	by := map[string]map[int64]bool{sigIP: {}, sigDevice: {}, sigChain: {}}
	for _, sg := range sharedSignals(q, userID, funding) {
		if !cleared[sg] {
			by[sg.Kind][sg.Other] = true
		}
	}
	return signals{SharedIPs: int64(len(by[sigIP])), SharedDevices: int64(len(by[sigDevice])), SharedFunding: int64(len(by[sigChain]))}
}

// fundingOf gives the addresses that funded the transaction a check read,
// less those everyone shares (the faucet's and Emissio's own), as
// recordFunding keeps them. They come from the very transaction the check
// judged, never from a second read. ok is false when the evidence is a
// transaction the check did not hand over: the funding is then unknown, and
// the credit must not go ahead on what is known so far.
func (a *App) fundingOf(kind, txid string, res checkResult) (addrs []string, ok bool) {
	if txid == "" || !readsTx(kind) {
		return nil, true
	}
	if res.Tx == nil {
		return nil, false
	}
	ret := ""
	a.db.QueryRow("SELECT value FROM kv WHERE key = 'return_address'").Scan(&ret)
	for _, in := range res.Tx.Vin {
		if in.Prevout == nil || in.Prevout.Address == "" {
			continue
		}
		ad := strings.ToLower(strings.TrimSpace(in.Prevout.Address))
		if a.faucetAddr[ad] || ad == strings.ToLower(ret) {
			continue
		}
		addrs = append(addrs, ad)
	}
	return addrs, true
}

// statusAwaitingVerification is a task submission whose check passed, of
// an account with no verified social account: nothing is credited and no
// capped place is taken until the account verifies (creditAwaiting). It is
// not in the reviewer's queue; the desk counts it apart.
const statusAwaitingVerification = "awaiting-verification"

// The reasons whyNotAuto gives that are not the hold or a shared signal.
const (
	whyUnverified = "the account has no verified social account"
	whyCeiling    = "the day's automatic credits reached their ceiling"
)

// What a person reads. awaitingText answers a passing submission of an
// account with no verified social account (the task page and the account
// page add the link to the place it is done); heldText refuses a held
// account's submission and verification request.
const (
	awaitingText = "Checked: the evidence passes. It is credited as soon as you link one social account to this Emissio account."
	heldText     = "This account is held for review."
)

// autoNote is the review note of every automatic credit, which is how a
// verification credited without a person is told apart.
const autoNote = "Checked automatically."

// creditHook runs where an automatic credit of a task submission is about
// to open its transaction: a test holds two credits there at once.
var creditHook = func() {}

// whyNotAuto says, inside the approval's transaction, why an automatic
// credit of amount whole SEQ must wait: the account is held, or (for a task
// submission, needsVerified) has no verified social account, or shares a
// signal no reviewer has cleared, or the credit would take the day's
// automatic credits past their ceiling. whyUnverified waits for the
// account's verification; every other reason waits for a reviewer. Empty:
// nothing stands in the way.
func (a *App) whyNotAuto(tx *sql.Tx, userID int64, funding []string, amount int64, needsVerified bool) string {
	var held bool
	if err := tx.QueryRow("SELECT held FROM users WHERE id = ?", userID).Scan(&held); err != nil {
		return "the account could not be read"
	}
	if held {
		return "the account is held"
	}
	if needsVerified {
		var n int64
		if err := tx.QueryRow("SELECT COUNT(*) FROM verifications WHERE user_id = ? AND status = 'verified'", userID).Scan(&n); err != nil {
			return "the account could not be read"
		}
		if n == 0 {
			return whyUnverified
		}
	}
	if sig := unclearedSignals(tx, userID, funding); sig.Any() {
		return "this account " + sig.Words()
	}
	if ceiling := a.cfg.AutoDailyCeiling; ceiling > 0 {
		day := utcDay(now())
		given, err := autoCreditedSince(tx, day)
		if err != nil {
			return "the day's automatic credits could not be read"
		}
		if given+amount > ceiling {
			tx.Exec("INSERT INTO kv (key, value) VALUES ('auto_ceiling_day', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
				strconv.FormatInt(day, 10))
			return whyCeiling
		}
	}
	return ""
}

// utcDay is the start of the UTC day ts falls in.
func utcDay(ts int64) int64 { return ts - ts%86400 }

// autoCreditedSince sums what was credited without a person since the
// time given: task submissions approved automatically and verifications
// approved by their check.
func autoCreditedSince(q querier, since int64) (int64, error) {
	var sum int64
	err := q.QueryRow(`SELECT COALESCE(SUM(l.amount), 0) FROM ledger l WHERE l.created_at >= ? AND (
		(l.kind = 'submission' AND l.ref_id IN (SELECT id FROM submissions WHERE auto = 1))
		OR (l.kind = 'verification' AND l.ref_id IN (SELECT id FROM verifications WHERE review_note = ?)))`,
		since, autoNote).Scan(&sum)
	return sum, err
}

// autoApproveSubmission credits a pending submission whose check passed,
// unless whyNotAuto finds a reason, which it then adds to the check's note
// and returns. Either way the addresses that funded the evidence become the
// account's chain links, so a reviewer sees the account it shares them with
// and can clear that link. credited says whether the ledger gained the
// reward; a capped task whose places are all taken rejects the submission
// (why then says so).
func (a *App) autoApproveSubmission(subID, userID int64, funding []string) (why string, credited bool, err error) {
	creditHook()
	tx, err := a.db.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	why, credited, err = a.autoCreditSubmissionTx(tx, subID, userID, funding)
	if err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	a.recordChainLinks(userID, "funded-by", funding)
	if credited {
		a.processReferrals(userID)
	}
	return why, credited, nil
}

// capFullText is what a submission is told when the capped task's last
// place was taken before it could be credited.
const capFullText = "All rewards for this task were claimed before this submission could be credited."

// autoCreditSubmissionTx is autoApproveSubmission inside a caller's
// transaction, on a submission that is pending. A capped task's places are
// counted here, in the transaction that inserts the credit, so two credits
// cannot both take the last place: the place goes to the credit made first,
// and an item waiting for its account's verification holds none.
func (a *App) autoCreditSubmissionTx(tx *sql.Tx, subID, userID int64, funding []string) (why string, credited bool, err error) {
	var taskID, reward, capN, awarded int64
	if err := tx.QueryRow(`SELECT t.id, t.reward, t.cap,
		(SELECT COUNT(*) FROM submissions x WHERE x.task_id = t.id AND x.status = 'approved')
		FROM submissions s JOIN tasks t ON t.id = s.task_id WHERE s.id = ?`, subID).Scan(&taskID, &reward, &capN, &awarded); err != nil {
		return "", false, err
	}
	why = a.whyNotAuto(tx, userID, funding, reward, true)
	switch {
	case why == whyUnverified:
		_, err := tx.Exec("UPDATE submissions SET status = ?, chain_note = chain_note || ? WHERE id = ? AND status = 'pending'",
			statusAwaitingVerification, "; waiting for the account's verification", subID)
		return why, false, err
	case capN > 0 && awarded >= capN:
		_, err := tx.Exec("UPDATE submissions SET status = 'rejected', review_note = ?, reviewed_at = ? WHERE id = ? AND status = 'pending'",
			capFullText, now(), subID)
		return capFullText, false, err
	case why != "":
		_, err := tx.Exec("UPDATE submissions SET chain_note = chain_note || ? WHERE id = ? AND status = 'pending'",
			"; waiting for a reviewer: "+why, subID)
		return why, false, err
	}
	if err := reviewSubmissionTx(tx, subID, true, autoNote); err != nil {
		return "", false, err
	}
	if _, err := tx.Exec("UPDATE submissions SET auto = 1 WHERE id = ?", subID); err != nil {
		return "", false, err
	}
	return "", true, nil
}

// creditAwaiting runs every submission of this account that waits for its
// verification through the boundary again, oldest first, each in its own
// transaction, then the referrals the credits may qualify. It is called
// once a verification of the account is approved, automatically or by a
// reviewer, so the tester never submits again. An item the boundary still
// holds back is sent on as at submission (to a reviewer, or rejected when
// the capped task filled meanwhile, with that note); one whose account is
// somehow still unverified keeps waiting.
func (a *App) creditAwaiting(userID int64) {
	rows, err := a.db.Query("SELECT id FROM submissions WHERE user_id = ? AND status = ? ORDER BY id", userID, statusAwaitingVerification)
	if err != nil {
		log.Printf("awaiting submissions of %d: %v", userID, err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if err := a.creditOneAwaiting(id, userID); err != nil {
			log.Printf("awaiting submission %d: %v", id, err)
		}
	}
	a.processReferrals(userID)
}

func (a *App) creditOneAwaiting(subID, userID int64) error {
	creditHook()
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Taken out of the wait in the transaction that credits it: an item
	// another run already took is no longer awaiting, and is left alone.
	res, err := tx.Exec(`UPDATE submissions SET status = 'pending',
		chain_note = REPLACE(chain_note, '; waiting for the account''s verification', '')
		WHERE id = ? AND user_id = ? AND status = ?`, subID, userID, statusAwaitingVerification)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil
	}
	if _, _, err := a.autoCreditSubmissionTx(tx, subID, userID, nil); err != nil {
		return err
	}
	return tx.Commit()
}

// autoApproveVerification is the same for a verification whose check
// passed. Once it is credited, the account's submissions that waited for
// it are credited (creditAwaiting), and then its referrals.
func (a *App) autoApproveVerification(verifID, userID int64) (string, error) {
	tx, err := a.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	why, err := a.autoApproveVerificationTx(tx, verifID, userID)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if why == "" {
		a.creditAwaiting(userID)
	}
	return why, nil
}

// autoApproveVerificationTx is autoApproveVerification inside a caller's
// transaction, which the caller commits (then running creditAwaiting after
// a credit) or rolls back. A verification is the gate itself, so only the
// hold, the shared signals and the ceiling stand in its way.
func (a *App) autoApproveVerificationTx(tx *sql.Tx, verifID, userID int64) (string, error) {
	if why := a.whyNotAuto(tx, userID, nil, verificationBonus, false); why != "" {
		if _, err := tx.Exec("UPDATE verifications SET check_note = check_note || ? WHERE id = ? AND status = 'pending'",
			"; waiting for a reviewer: "+why, verifID); err != nil {
			return "", err
		}
		return why, nil
	}
	return "", reviewVerificationTx(tx, verifID, true, autoNote)
}

// ceilingHolds says whether the day's automatic credits have met their
// ceiling today: then a credit waited for a reviewer for it, and the desk
// says so.
func (a *App) ceilingHolds() (given int64, holds bool) {
	if a.cfg.AutoDailyCeiling <= 0 {
		return 0, false
	}
	day := utcDay(now())
	given, _ = autoCreditedSince(a.db, day)
	var hit string
	a.db.QueryRow("SELECT value FROM kv WHERE key = 'auto_ceiling_day'").Scan(&hit)
	return given, hit == strconv.FormatInt(day, 10)
}

// handleAdminClearLinks records a reviewer's judgment that what this
// account shares with others now is not one person farming: each network
// address, browser and chain address it shares with each account, for both
// accounts of each pair. Automatic credits stop weighing exactly those; a
// value the pair comes to share later, or any value shared with another
// account, sends the next credit to a reviewer again.
func (a *App) handleAdminClearLinks(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	back := fmt.Sprintf("/admin/users/%d", id)
	note := strings.TrimSpace(r.FormValue("note"))
	if len(note) < minAdjustmentNote {
		a.redirect(w, r, back, "", "Say why these accounts are not one person farming.")
		return
	}
	admin, _, _ := a.currentUser(r)
	var adminID int64
	if admin != nil {
		adminID = admin.ID
	}
	shared := sharedSignals(a.db, id, nil)
	others := map[int64]bool{}
	for _, sg := range shared {
		for _, pair := range [][2]int64{{id, sg.Other}, {sg.Other, id}} {
			a.db.Exec("INSERT OR IGNORE INTO cleared_signals (user_id, other_id, kind, value, admin_id, created_at) VALUES (?,?,?,?,?,?)",
				pair[0], pair[1], sg.Kind, sg.Value, adminID, now())
		}
		others[sg.Other] = true
	}
	a.logAdmin(r, "clear-links", id, 0, fmt.Sprintf("%d signals with %d accounts: %s", len(shared), len(others), note))
	a.redirect(w, r, back, fmt.Sprintf("Cleared %d shared signals with %d accounts: those no longer hold back this account's automatic credits; anything they come to share next does.", len(shared), len(others)), "")
}
