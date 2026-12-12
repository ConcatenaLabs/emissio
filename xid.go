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
)

// xTakenText refuses an X account that already vouches for another Emissio
// account, in the words the Telegram case uses.
const xTakenText = "That X account already vouches for another Emissio account."

// errXTaken is an approval refused because the X account vouches already.
var errXTaken = errors.New(xTakenText)

// migrateXIDs adds the column and the guard. A database where one id
// vouches for two verified rows cannot take the index, and Emissio does not
// start until a reviewer has rejected all but one (the error names them).
func migrateXIDs(db *sql.DB) error {
	db.Exec("ALTER TABLE verifications ADD COLUMN x_id TEXT NOT NULL DEFAULT ''")
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS verifications_x_id ON verifications(x_id)
		WHERE platform = 'x' AND status = 'verified' AND x_id != ''`); err != nil {
		found, _ := guardConflicts(db)
		return errGuard{"verifications rows " + rowList(found["verifications_x_id"]) +
			" are verified by one X account each (verifications_x_id cannot be created): reject all but one of each group, then start again"}
	}
	return nil
}

// xIDVouches gives the verified X row other than except that the X account
// xid vouches with, or 0.
func xIDVouches(q querier, xid string, except int64) int64 {
	if xid == "" {
		return 0
	}
	var id int64
	q.QueryRow("SELECT id FROM verifications WHERE platform = 'x' AND status = 'verified' AND x_id = ? AND id != ? LIMIT 1", xid, except).Scan(&id)
	return id
}

// xRowsWithoutID counts the verified X rows that record no X account.
func xRowsWithoutID(q querier) int64 {
	var n int64
	q.QueryRow("SELECT COUNT(*) FROM verifications WHERE platform = 'x' AND status = 'verified' AND x_id = ''").Scan(&n)
	return n
}

// backfillXIDs is `emissio backfill-x-ids`: for each verified X row with no
// id, it reads the row's post again through the check's own fetch and
// stores the author's id. A row whose post X no longer serves, or whose id
// already vouches for another row, is listed for a reviewer and left as it
// is. It changes nothing else, and running it again does only what is left.
func backfillXIDs(db *sql.DB, base string, w io.Writer) (stored, listed int) {
	rows, err := db.Query("SELECT id, evidence FROM verifications WHERE platform = 'x' AND status = 'verified' AND x_id = '' ORDER BY id")
	if err != nil {
		fmt.Fprintf(w, "cannot read the verifications: %v\n", err)
		return 0, 0
	}
	type row struct {
		id       int64
		evidence string
	}
	var todo []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.id, &r.evidence) == nil {
			todo = append(todo, r)
		}
	}
	rows.Close()
	for _, r := range todo {
		if r.evidence == "" {
			fmt.Fprintf(w, "verification %d: no post recorded: a reviewer must look\n", r.id)
			listed++
			continue
		}
		post, res, ok := fetchXPost(base, xPostID(r.evidence))
		if !ok || post.User.ID == "" {
			note := res.Note
			if ok {
				note = "X gives no author id for the post"
			}
			fmt.Fprintf(w, "verification %d: %s: a reviewer must look\n", r.id, note)
			listed++
			continue
		}
		if other := xIDVouches(db, post.User.ID, r.id); other != 0 {
			fmt.Fprintf(w, "verification %d: X account %s already vouches for verification %d: a reviewer must look\n", r.id, post.User.ID, other)
			listed++
			continue
		}
		if _, err := db.Exec("UPDATE verifications SET x_id = ? WHERE id = ? AND x_id = ''", post.User.ID, r.id); err != nil {
			fmt.Fprintf(w, "verification %d: X account %s not stored (%v): a reviewer must look\n", r.id, post.User.ID, err)
			listed++
			continue
		}
		fmt.Fprintf(w, "verification %d: X account %s stored\n", r.id, post.User.ID)
		stored++
	}
	fmt.Fprintf(w, "%d stored, %d for a reviewer, %d verified X rows without an id\n", stored, listed, xRowsWithoutID(db))
	return stored, listed
}
