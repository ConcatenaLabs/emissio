package main

// What the desk shows that no signal catches, and the one bulk action on
// held accounts. A farm whose accounts share nothing passes every signal,
// so the desk shows the shape of what is credited without a person: bursts
// of registrations, accounts that take many automatic credits in their
// first day, and who took the most automatic credit this week. Counts and
// account numbers only. Beside the queue it counts what waits outside it:
// passed submissions waiting for their accounts to verify, and the pending
// items of held accounts, which one action rejects together.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

type regDay struct {
	Day  string
	N    int64
	Over bool
}

type accountFigure struct {
	UserID, Credits, Amount int64
}

// watchPanel is the desk's read-only panel.
type watchPanel struct {
	RegBurst, AutoBurst int64
	Days                []regDay        // the last 14 UTC days, newest first
	Fast                []accountFigure // credited automatically more than AutoBurst times within their first 24 hours
	FastTotal           int64
	FastMore            bool // more than Fast lists
	WeekTotal           int64
	WeekTop             []accountFigure // the twenty accounts that took the most automatic credit in the last 7 days
}

func (a *App) watch() *watchPanel {
	p := &watchPanel{RegBurst: a.cfg.RegBurst, AutoBurst: a.cfg.AutoBurst}
	if p.RegBurst <= 0 {
		p.RegBurst = 20
	}
	if p.AutoBurst <= 0 {
		p.AutoBurst = 8
	}
	today := utcDay(now())
	counts := map[int64]int64{}
	if rows, err := a.db.Query("SELECT created_at - created_at % 86400, COUNT(*) FROM users WHERE created_at >= ? GROUP BY 1", today-13*86400); err == nil {
		for rows.Next() {
			var d, n int64
			if rows.Scan(&d, &n) == nil {
				counts[d] = n
			}
		}
		rows.Close()
	}
	for i := int64(0); i < 14; i++ {
		d := today - i*86400
		p.Days = append(p.Days, regDay{time.Unix(d, 0).UTC().Format("2006-01-02"), counts[d], counts[d] > p.RegBurst})
	}
	fast := `SELECT l.user_id, COUNT(*), SUM(l.amount) FROM ledger l JOIN users u ON u.id = l.user_id
		WHERE ` + autoLedger + ` AND l.created_at < u.created_at + 86400 GROUP BY l.user_id HAVING COUNT(*) > ?`
	a.db.QueryRow("SELECT COUNT(*) FROM ("+fast+")", p.AutoBurst).Scan(&p.FastTotal)
	p.Fast = figures(a.db, fast+" ORDER BY l.user_id DESC LIMIT 50", p.AutoBurst)
	p.FastMore = p.FastTotal > int64(len(p.Fast))
	week := now() - 7*86400
	p.WeekTotal, _ = autoCreditedSince(a.db, week)
	p.WeekTop = figures(a.db, `SELECT l.user_id, COUNT(*), SUM(l.amount) FROM ledger l
		WHERE `+autoLedger+` AND l.created_at >= ? GROUP BY l.user_id ORDER BY SUM(l.amount) DESC, l.user_id LIMIT 20`, week)
	return p
}

func figures(db *sql.DB, q string, args ...any) []accountFigure {
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []accountFigure
	for rows.Next() {
		var f accountFigure
		if rows.Scan(&f.UserID, &f.Credits, &f.Amount) == nil {
			out = append(out, f)
		}
	}
	return out
}

// outsideQueue is what waits outside the reviewer's queue: passed
// submissions waiting for their accounts' verification, and the pending
// items of held accounts.
type outsideQueue struct {
	AwaitItems, AwaitAccounts                     int64
	HeldSubs, HeldVerifs, HeldItems, HeldAccounts int64
	// The set of held items the desk shows: the highest id of each kind,
	// and a digest of every id, which the bulk rejection checks again.
	HeldMaxSub, HeldMaxVerif int64
	HeldSet                  string
}

// heldItems are the live items of held accounts that the bulk rejection
// takes: submissions pending, waiting for their evidence or waiting for
// their account's verification, and pending verification requests.
const (
	heldSubsWhere   = "status IN ('pending', 'waiting', '" + statusAwaitingVerification + "') AND user_id IN (SELECT id FROM users WHERE held = 1)"
	heldVerifsWhere = "status = 'pending' AND user_id IN (SELECT id FROM users WHERE held = 1)"
)

func countOutside(q querier) outsideQueue {
	var o outsideQueue
	q.QueryRow("SELECT COUNT(*), COUNT(DISTINCT user_id) FROM submissions WHERE status = ? AND user_id NOT IN (SELECT id FROM users WHERE held = 1)",
		statusAwaitingVerification).Scan(&o.AwaitItems, &o.AwaitAccounts)
	q.QueryRow("SELECT COUNT(*) FROM submissions WHERE " + heldSubsWhere).Scan(&o.HeldSubs)
	q.QueryRow("SELECT COUNT(*) FROM verifications WHERE " + heldVerifsWhere).Scan(&o.HeldVerifs)
	q.QueryRow(`SELECT COUNT(*) FROM (SELECT user_id FROM submissions WHERE ` + heldSubsWhere + `
		UNION SELECT user_id FROM verifications WHERE ` + heldVerifsWhere + `)`).Scan(&o.HeldAccounts)
	o.HeldItems = o.HeldSubs + o.HeldVerifs
	q.QueryRow("SELECT COALESCE(MAX(id), 0) FROM submissions WHERE " + heldSubsWhere).Scan(&o.HeldMaxSub)
	q.QueryRow("SELECT COALESCE(MAX(id), 0) FROM verifications WHERE " + heldVerifsWhere).Scan(&o.HeldMaxVerif)
	items, _ := heldItemsUpTo(q, o.HeldMaxSub, o.HeldMaxVerif)
	o.HeldSet = heldSetDigest(items)
	return o
}

// heldItem is one live item of a held account.
type heldItem struct {
	id, user int64
	kind     string // submission or verification
}

// heldItemsUpTo lists the live items of held accounts whose ids are at or
// below the given ones.
func heldItemsUpTo(q querier, maxSub, maxVerif int64) ([]heldItem, error) {
	rq, ok := q.(rowsQuerier)
	if !ok {
		return nil, fmt.Errorf("cannot list rows")
	}
	var items []heldItem
	for _, k := range []struct {
		kind, query string
		max         int64
	}{
		{"submission", "SELECT id, user_id FROM submissions WHERE " + heldSubsWhere + " AND id <= ? ORDER BY id", maxSub},
		{"verification", "SELECT id, user_id FROM verifications WHERE " + heldVerifsWhere + " AND id <= ? ORDER BY id", maxVerif},
	} {
		rows, err := rq.Query(k.query, k.max)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			it := heldItem{kind: k.kind}
			if err := rows.Scan(&it.id, &it.user); err != nil {
				rows.Close()
				return nil, err
			}
			items = append(items, it)
		}
		rows.Close()
	}
	return items, nil
}

// heldSetDigest names a set of held items in a few characters.
func heldSetDigest(items []heldItem) string {
	h := sha256.New()
	for _, it := range items {
		fmt.Fprintf(h, "%s:%d,", it.kind, it.id)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// heldRejectNote is what each rejected item of a held account says.
const heldRejectNote = "Rejected: " + heldText

// handleAdminRejectHeld rejects, in one transaction, the live items of
// held accounts that the desk showed when the reviewer confirmed: those at
// or below the highest id of each kind it showed. If that set is not the
// one the desk showed (an item decided, an account held or released since,
// told by the digest), nothing is rejected and the desk is shown again.
// Each rejected item gets an admin_log row.
func (a *App) handleAdminRejectHeld(w http.ResponseWriter, r *http.Request) {
	maxSub, _ := strconv.ParseInt(r.FormValue("maxsub"), 10, 64)
	maxVerif, _ := strconv.ParseInt(r.FormValue("maxverif"), 10, 64)
	seen := r.FormValue("set")
	admin, _, _ := a.currentUser(r)
	var adminID int64
	if admin != nil {
		adminID = admin.ID
	}
	tx, err := a.db.Begin()
	if err != nil {
		a.serverError(w, err)
		return
	}
	defer tx.Rollback()
	items, err := heldItemsUpTo(tx, maxSub, maxVerif)
	if err != nil {
		a.serverError(w, err)
		return
	}
	if heldSetDigest(items) != seen {
		a.redirect(w, r, "/admin/queue", "", "The held accounts' items have changed since the desk showed them: nothing was rejected. Look again and confirm.")
		return
	}
	accounts := map[int64]bool{}
	for _, it := range items {
		accounts[it.user] = true
	}
	at := now()
	for _, it := range items {
		table := "submissions"
		if it.kind == "verification" {
			table = "verifications"
		}
		if _, err := tx.Exec("UPDATE "+table+" SET status = 'rejected', review_note = ?, reviewed_at = ? WHERE id = ?", heldRejectNote, at, it.id); err != nil {
			a.serverError(w, err)
			return
		}
		if _, err := tx.Exec("INSERT INTO admin_log (admin_id, action, user_id, ref_id, note, created_at) VALUES (?,?,?,?,?,?)",
			adminID, "reject-held-"+it.kind, it.user, it.id, heldRejectNote, at); err != nil {
			a.serverError(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		a.serverError(w, err)
		return
	}
	a.redirect(w, r, "/admin/queue", fmt.Sprintf("Rejected %d pending items of %d held accounts.", len(items), len(accounts)), "")
}

// alarmLine is the desk's line while the UTC day's automatic credits that
// still stand have passed EMISSIO_AUTO_DAILY_ALARM. It holds nothing back:
// it asks a person to look.
func (a *App) alarmLine() *deskLine {
	if a.cfg.AutoDailyAlarm <= 0 {
		return nil
	}
	given, err := autoCreditedSince(a.db, utcDay(now()))
	if err != nil || given <= a.cfg.AutoDailyAlarm {
		return nil
	}
	return &deskLine{fmt.Sprintf("Automatic credits today (UTC) stand at %s SEQ, past the alarm of %s SEQ. Look at who took them in the panel below the queue, and revoke what was farmed.",
		formatSEQ(given), formatSEQ(a.cfg.AutoDailyAlarm)), true}
}
