package main

// An X verification is keyed on the X account, not on its name. An X
// account can be renamed at will, so a handle says nothing of which account
// it is: one aged account renamed between posts would otherwise vouch for
// any number of Emissio accounts. The post's author id, which the check
// reads from X, is the account; it is stored with the verification
// (verifications.x_id) and unique among verified X rows
// (verifications_x_id), as a Telegram account's numeric id is
// (verifications_telegram_id). A verified X row made before the id was kept
// has none until `emissio backfill-x-ids` reads it from the row's post; the
// desk counts such rows, since no new request can be matched against them.

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// xVerifyHook runs in handleVerify once an X account's id is read and
// found free: a test holds two requests there at once.
var xVerifyHook = func() {}

// xTakenText refuses an X account that already vouches for another Emissio
// account, in the words the Telegram case uses.
const xTakenText = "That X account already vouches for another Emissio account."

// errXTaken is an approval refused because the X account vouches already.
var errXTaken = errors.New(xTakenText)

// errXNoID is an approval refused because the row records no X account.
var errXNoID = errors.New("This X verification records no X account id, so it cannot be told apart from the X accounts that already vouch: press Re-check, which reads the id from the post, then approve it.")

// whyXRowsWithoutID is why a new X verification waits for a reviewer while
// a verified X row records no id: it could be that row's X account renamed.
func whyXRowsWithoutID(n int64) string {
	return fmt.Sprintf("%d verified X accounts record no X account id, so a new X account cannot be told apart from them", n)
}

// migrateXIDs adds the column and the guard. A database where one id
// vouches for two verified rows cannot take the index, and Emissio does not
// start until a reviewer has rejected all but one (the error names them).
func migrateXIDs(db *sql.DB) error {
	db.Exec("ALTER TABLE verifications ADD COLUMN x_id TEXT NOT NULL DEFAULT ''")
	if _, err := db.Exec(withdrawSchema); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS verifications_x_id ON verifications(x_id)
		WHERE platform = 'x' AND status = 'verified' AND x_id != ''`); err != nil {
		found, _ := guardConflicts(db)
		return errGuard{"verifications rows " + rowList(found["verifications_x_id"]) +
			" are verified by one X account each (verifications_x_id cannot be created): reject all but one of each group, then start again"}
	}
	return nil
}

// xIDVouches gives the verified X row other than except that the X account
// xid vouches with, or 0 when none vouches. Any real DB error is returned.
func xIDVouches(q querier, xid string, except int64) (int64, error) {
	if xid == "" {
		return 0, nil
	}
	var id int64
	err := q.QueryRow("SELECT id FROM verifications WHERE platform = 'x' AND status = 'verified' AND x_id = ? AND id != ? LIMIT 1", xid, except).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return id, nil
}

// xRowsWithoutID counts the verified X rows that record no X account.
func xRowsWithoutID(q querier) (int64, error) {
	var n int64
	if err := q.QueryRow("SELECT COUNT(*) FROM verifications WHERE platform = 'x' AND status = 'verified' AND x_id = ''").Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// backfillXIDs is `emissio backfill-x-ids`: for each verified X row with no
// id, it reads the row's post again through the check's own fetch and
// stores the author's id. A row whose post X no longer serves, or whose id
// already vouches for another row, is listed for a reviewer and left as it
// is. It changes nothing else, and running it again does only what is left.
// A non-nil error means reading or updating the database failed; listed rows
// return a nil error.
func backfillXIDs(db *sql.DB, base string, w io.Writer) (stored, listed int, err error) {
	rows, err := db.Query("SELECT id, evidence FROM verifications WHERE platform = 'x' AND status = 'verified' AND x_id = '' ORDER BY id")
	if err != nil {
		fmt.Fprintf(w, "cannot read the verifications: %v\n", err)
		return 0, 0, err
	}
	type row struct {
		id       int64
		evidence string
	}
	var todo []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.evidence); err != nil {
			rows.Close()
			fmt.Fprintf(w, "cannot read the verifications: %v\n", err)
			return 0, 0, err
		}
		todo = append(todo, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		fmt.Fprintf(w, "cannot read the verifications: %v\n", err)
		return 0, 0, err
	}
	rows.Close()
	for _, r := range todo {
		if r.evidence == "" {
			fmt.Fprintf(w, "verification %d: no post recorded: a reviewer must look\n", r.id)
			listed++
			continue
		}
		post, res, ok := fetchXPost(base, xPostID(r.evidence))
		xid, idOK := canonicalXID(post.User.ID)
		if !ok || !idOK {
			note := res.Note
			if ok {
				note = "X gives no readable author id for the post"
			}
			fmt.Fprintf(w, "verification %d: %s: a reviewer must look (re-run backfill-x-ids later, or withdraw it)\n", r.id, note)
			listed++
			continue
		}
		other, err := xIDVouches(db, xid, r.id)
		if err != nil {
			fmt.Fprintf(w, "verification %d: cannot check existing X accounts: %v\n", r.id, err)
			return stored, listed, err
		}
		if other != 0 {
			fmt.Fprintf(w, "verification %d: X account %s already vouches for verification %d: a reviewer must look (withdraw one of them)\n", r.id, xid, other)
			listed++
			continue
		}
		if _, err := db.Exec("UPDATE verifications SET x_id = ? WHERE id = ? AND x_id = ''", xid, r.id); err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: verifications.x_id") {
				fmt.Fprintf(w, "verification %d: X account %s already vouches for another verification (%v): a reviewer must look\n", r.id, xid, err)
				listed++
				continue
			}
			fmt.Fprintf(w, "verification %d: cannot store X account %s: %v\n", r.id, xid, err)
			return stored, listed, err
		}
		fmt.Fprintf(w, "verification %d: X account %s stored\n", r.id, xid)
		stored++
	}
	left, err := xRowsWithoutID(db)
	if err != nil {
		fmt.Fprintf(w, "cannot count remaining X rows without an id: %v\n", err)
		return stored, listed, err
	}
	fmt.Fprintf(w, "%d stored, %d for a reviewer, %d verified X rows without an id\n", stored, listed, left)
	return stored, listed, nil
}

// withdrawSchema guards the withdrawal's revocation of a verification
// bonus: once per verification.
const withdrawSchema = `
CREATE UNIQUE INDEX IF NOT EXISTS ledger_verification_revocation ON ledger(kind, ref_id)
	WHERE kind = 'verification-revocation';
`

// withdrawVerification takes back a verified verification, of any
// platform: the row becomes rejected with the reviewer's note, and its
// bonus is revoked by one ledger row the account sees (once: the index
// above). It is the way to clear a row whose X account cannot be read or
// vouches for another row. The account has one verification fewer, so if
// none is left its next automatic credits wait again; credits already
// made stay (the reviewer revokes those one by one if they mean to).
func withdrawVerification(db *sql.DB, verifID int64, note string) (userID int64, err error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var status, platform, handle string
	if err := tx.QueryRow("SELECT user_id, status, platform, handle FROM verifications WHERE id = ?", verifID).Scan(&userID, &status, &platform, &handle); err != nil {
		return 0, err
	}
	if status != "verified" {
		return 0, fmt.Errorf("verification %d is %s, not verified", verifID, status)
	}
	var bonus int64
	tx.QueryRow("SELECT COALESCE(SUM(amount), 0) FROM ledger WHERE kind = 'verification' AND ref_id = ?", verifID).Scan(&bonus)
	if bonus > 0 {
		if _, err := tx.Exec("INSERT INTO ledger (user_id, amount, kind, ref_id, note, created_at) VALUES (?,?,?,?,?,?)",
			userID, -bonus, "verification-revocation", verifID, "Withdrawn: verified "+platformName(platform)+" account ("+note+")", now()); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec("UPDATE verifications SET status = 'rejected', review_note = ?, reviewed_at = ? WHERE id = ?",
		"Withdrawn: "+note, now(), verifID); err != nil {
		return 0, err
	}
	return userID, tx.Commit()
}

// handleAdminWithdrawVerification is the desk's withdrawal, with the
// reviewer's reason, logged.
func (a *App) handleAdminWithdrawVerification(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	note := strings.TrimSpace(r.FormValue("note"))
	back := "/admin/verifications"
	if b := r.FormValue("back"); strings.HasPrefix(b, "/admin/users/") {
		back = b
	}
	if len(note) < minAdjustmentNote {
		a.redirect(w, r, back, "", "Say why the verification is withdrawn: the account reads it.")
		return
	}
	userID, err := withdrawVerification(a.db, id, note)
	if err != nil {
		a.redirect(w, r, back, "", err.Error())
		return
	}
	a.logAdmin(r, "withdraw-verification", userID, id, note)
	a.redirect(w, r, back, fmt.Sprintf("Verification %d withdrawn; its bonus is revoked in the account's ledger.", id), "")
}
