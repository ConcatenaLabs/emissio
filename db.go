package main

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY,
	email TEXT UNIQUE NOT NULL,
	pass_hash TEXT NOT NULL,
	display_name TEXT NOT NULL DEFAULT '',
	claim_code TEXT UNIQUE NOT NULL,
	is_admin INTEGER NOT NULL DEFAULT 0,
	mainnet_address TEXT NOT NULL DEFAULT '',
	address_updated_at INTEGER NOT NULL DEFAULT 0,
	referred_by INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash TEXT PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id),
	expires_at INTEGER NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS tasks (
	id INTEGER PRIMARY KEY,
	slug TEXT UNIQUE NOT NULL,
	title TEXT NOT NULL,
	category TEXT NOT NULL DEFAULT 'testnet',
	body TEXT NOT NULL DEFAULT '',
	reward INTEGER NOT NULL,
	cap INTEGER NOT NULL DEFAULT 0,
	needs_txid INTEGER NOT NULL DEFAULT 1,
	active INTEGER NOT NULL DEFAULT 1,
	sort INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS submissions (
	id INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id),
	task_id INTEGER NOT NULL REFERENCES tasks(id),
	txid TEXT NOT NULL DEFAULT '',
	notes TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	chain_note TEXT NOT NULL DEFAULT '',
	review_note TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	reviewed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS submissions_user ON submissions(user_id);
CREATE TABLE IF NOT EXISTS peer_sightings (
	code TEXT NOT NULL,
	seen_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS peer_sightings_code ON peer_sightings(code, seen_at);
CREATE TABLE IF NOT EXISTS peer_observations (
	code TEXT NOT NULL,
	peer_id INTEGER NOT NULL,
	conntime INTEGER NOT NULL,
	host TEXT NOT NULL,
	subver TEXT NOT NULL,
	first_seen INTEGER NOT NULL,
	last_seen INTEGER NOT NULL,
	polls INTEGER NOT NULL,
	first_bytes_recv INTEGER NOT NULL,
	last_bytes_recv INTEGER NOT NULL,
	first_bytes_sent INTEGER NOT NULL,
	last_bytes_sent INTEGER NOT NULL,
	PRIMARY KEY (code, peer_id, conntime)
);
CREATE TABLE IF NOT EXISTS seq_node_hosts (
	host TEXT PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id),
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS submissions_status ON submissions(status);
CREATE TABLE IF NOT EXISTS competitions (
	id INTEGER PRIMARY KEY,
	slug TEXT UNIQUE NOT NULL,
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	prizes TEXT NOT NULL DEFAULT '',
	closes_at INTEGER NOT NULL,
	status TEXT NOT NULL DEFAULT 'open'
);
CREATE TABLE IF NOT EXISTS entries (
	id INTEGER PRIMARY KEY,
	comp_id INTEGER NOT NULL REFERENCES competitions(id),
	user_id INTEGER NOT NULL REFERENCES users(id),
	url TEXT NOT NULL DEFAULT '',
	notes TEXT NOT NULL DEFAULT '',
	place INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	UNIQUE(comp_id, user_id)
);
CREATE TABLE IF NOT EXISTS reports (
	id INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id),
	title TEXT NOT NULL,
	severity TEXT NOT NULL DEFAULT 'low',
	body TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'new',
	award INTEGER NOT NULL DEFAULT 0,
	review_note TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	reviewed_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS ledger (
	id INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id),
	amount INTEGER NOT NULL,
	kind TEXT NOT NULL,
	ref_id INTEGER NOT NULL DEFAULT 0,
	note TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS ledger_user ON ledger(user_id);
CREATE UNIQUE INDEX IF NOT EXISTS ledger_ref ON ledger(kind, ref_id)
	WHERE kind IN ('submission', 'entry', 'report');
CREATE UNIQUE INDEX IF NOT EXISTS ledger_referral ON ledger(kind, ref_id)
	WHERE kind IN ('referral', 'referral-welcome');
CREATE TABLE IF NOT EXISTS verifications (
	id INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id),
	platform TEXT NOT NULL,
	handle TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	check_note TEXT NOT NULL DEFAULT '',
	review_note TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	reviewed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS verifications_user ON verifications(user_id);
-- A social account vouches for exactly one Emissio account, ever.
CREATE UNIQUE INDEX IF NOT EXISTS verifications_unique ON verifications(platform, handle)
	WHERE status = 'verified';
CREATE UNIQUE INDEX IF NOT EXISTS ledger_verification ON ledger(kind, ref_id)
	WHERE kind = 'verification';
`

// mustOpenDB opens the database, or stops the program: a schema guard the
// database cannot take is a refusal to start, naming the rows in the way.
func mustOpenDB(path string) *sql.DB {
	db, err := openDB(path)
	if err != nil {
		log.Fatalf("emissio: not starting: %v", err)
	}
	return db
}

// errGuard is a schema guard the database could not take.
type errGuard struct{ msg string }

func (e errGuard) Error() string { return e.msg }

// openDB opens the database and brings its schema up to date. It panics on
// a schema it cannot write, as before, and returns an error when a guard of
// the ledger cannot be created over rows that already break it.
func openDB(path string) (*sql.DB, error) {
	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		panic(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		panic(err)
	}
	// Migration for databases created before referrals existed. On fresh
	// databases the column is already in CREATE TABLE and this errors, which
	// is fine.
	db.Exec("ALTER TABLE users ADD COLUMN referred_by INTEGER NOT NULL DEFAULT 0")
	db.Exec("ALTER TABLE peer_sightings ADD COLUMN host TEXT NOT NULL DEFAULT ''")
	db.Exec("ALTER TABLE users ADD COLUMN reg_ip TEXT NOT NULL DEFAULT ''")
	db.Exec("ALTER TABLE verifications ADD COLUMN evidence TEXT NOT NULL DEFAULT ''")
	db.Exec("ALTER TABLE entries ADD COLUMN check_note TEXT NOT NULL DEFAULT ''")
	db.Exec("ALTER TABLE entries ADD COLUMN url_key TEXT NOT NULL DEFAULT ''")
	db.Exec("ALTER TABLE reports ADD COLUMN check_note TEXT NOT NULL DEFAULT ''")
	db.Exec("ALTER TABLE reports ADD COLUMN body_hash TEXT NOT NULL DEFAULT ''")
	db.Exec("ALTER TABLE users ADD COLUMN email_verified_at INTEGER NOT NULL DEFAULT 0")
	db.Exec("ALTER TABLE users ADD COLUMN held INTEGER NOT NULL DEFAULT 0")
	db.Exec("ALTER TABLE users ADD COLUMN email_key TEXT NOT NULL DEFAULT ''")
	db.Exec("CREATE INDEX IF NOT EXISTS users_email_key ON users(email_key)")
	backfillEmailKeys(db)
	db.Exec("ALTER TABLE tasks ADD COLUMN surface TEXT NOT NULL DEFAULT ''")
	db.Exec("ALTER TABLE tasks ADD COLUMN check_kind TEXT NOT NULL DEFAULT ''")
	db.Exec("ALTER TABLE submissions ADD COLUMN auto INTEGER NOT NULL DEFAULT 0")
	// The waiting poller's release reads, on every pass, the verified
	// accounts that still have submissions waiting for verification.
	db.Exec("CREATE INDEX IF NOT EXISTS submissions_awaiting ON submissions(user_id) WHERE status = 'awaiting-verification'")
	db.Exec("CREATE INDEX IF NOT EXISTS verifications_verified_user ON verifications(user_id) WHERE status = 'verified'")
	if _, err := db.Exec(counterpartySchema + signalSchema + deskSchema + walletLinkSchema + arcaSchema + arcaCoinSchema + btcNodeSchema); err != nil {
		panic(err)
	}
	db.Exec("ALTER TABLE arca_coins ADD COLUMN swap_provenance INTEGER NOT NULL DEFAULT 0")
	if _, err := db.Exec(tokenSchema); err != nil {
		panic(err)
	}
	if _, err := db.Exec(payoutSchema); err != nil {
		panic(err)
	}
	if _, err := db.Exec(bugSchema); err != nil {
		panic(err)
	}
	if _, err := db.Exec(clearedSchema + referralSchema); err != nil {
		panic(err)
	}
	// One coin pays one code. A database where two codes name one coin
	// cannot take the index, and Emissio does not run without it.
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS arca_codes_paid_leaf
		ON arca_codes(paid_leaf) WHERE paid_leaf != ''`); err != nil {
		found, _ := guardConflicts(db)
		e := errGuard{"arca_codes rows " + rowList(found["arca_codes_paid_leaf"]) +
			" name one coin as the payment of each (arca_codes_paid_leaf cannot be created): give each code its own coin or clear paid_leaf on all but one, then start again"}
		db.Close()
		return nil, e
	}
	if _, err := db.Exec(tgSchema); err != nil {
		panic(err)
	}
	db.Exec("ALTER TABLE tg_messages ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0")
	db.Exec("ALTER TABLE tg_messages ADD COLUMN next_try_at INTEGER NOT NULL DEFAULT 0")
	if err := migrateTelegramIDs(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateXIDs(db); err != nil {
		db.Close()
		return nil, err
	}
	// A day's total no longer holds credits back; its marker has no reader.
	db.Exec("DELETE FROM kv WHERE key = 'auto_ceiling_day'")
	// One live verification per account and platform. A database that
	// already holds two cannot take the index; it is then left without it,
	// loudly, and the per-account lock in handleVerify still serialises
	// every new request.
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS verifications_one_live
		ON verifications(user_id, platform) WHERE status != 'rejected'`); err != nil {
		log.Printf("WARNING: verifications_one_live not created (%v): an account holds two live verifications of one platform; reject one and restart", err)
	}
	return db, nil
}

// guardConflicts lists, for each guard of the ledger, the groups of row ids
// that keep it from being created: one coin recorded as the payment of two
// codes (arca_codes_paid_leaf), one Telegram account verifying two Emissio
// accounts (verifications_telegram_id), one X account verifying two
// (verifications_x_id). A Telegram row's account is its
// recorded id, or the id its check note names as migrateTelegramIDs reads
// it, so the result is the same before the migration as after: the start-up
// refusal and `emissio guard-check` both name rows from here.
func guardConflicts(db *sql.DB) (map[string][][]int64, error) {
	out := map[string][][]int64{}
	group := func(index string, ids map[string][]int64, order []string) {
		for _, k := range order {
			if len(ids[k]) > 1 {
				out[index] = append(out[index], ids[k])
			}
		}
	}
	rows, err := db.Query("SELECT id, paid_leaf FROM arca_codes WHERE paid_leaf != '' ORDER BY id")
	if err != nil {
		return nil, err
	}
	byLeaf, order := map[string][]int64{}, []string{}
	for rows.Next() {
		var id int64
		var leaf string
		if err := rows.Scan(&id, &leaf); err != nil {
			rows.Close()
			return nil, err
		}
		if byLeaf[leaf] == nil {
			order = append(order, leaf)
		}
		byLeaf[leaf] = append(byLeaf[leaf], id)
	}
	rows.Close()
	group("arca_codes_paid_leaf", byLeaf, order)
	rows, err = db.Query("SELECT id, evidence, check_note FROM verifications WHERE platform = 'telegram' AND status = 'verified' ORDER BY id")
	if err != nil {
		return nil, err
	}
	byID, order := map[string][]int64{}, []string{}
	for rows.Next() {
		var id int64
		var evidence, note string
		if err := rows.Scan(&id, &evidence, &note); err != nil {
			rows.Close()
			return nil, err
		}
		if evidence == "" {
			evidence = tgEvidenceFromNote(note)
		}
		if evidence == "" {
			continue
		}
		if byID[evidence] == nil {
			order = append(order, evidence)
		}
		byID[evidence] = append(byID[evidence], id)
	}
	rows.Close()
	group("verifications_telegram_id", byID, order)
	// An X row's account is its recorded id; a database from before the
	// column has none to conflict.
	var hasXID int
	db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('verifications') WHERE name = 'x_id'").Scan(&hasXID)
	if hasXID > 0 {
		rows, err = db.Query("SELECT id, x_id FROM verifications WHERE platform = 'x' AND status = 'verified' AND x_id != '' ORDER BY id")
		if err != nil {
			return nil, err
		}
		byX, xorder := map[string][]int64{}, []string{}
		for rows.Next() {
			var id int64
			var xid string
			if err := rows.Scan(&id, &xid); err != nil {
				rows.Close()
				return nil, err
			}
			if byX[xid] == nil {
				xorder = append(xorder, xid)
			}
			byX[xid] = append(byX[xid], id)
		}
		rows.Close()
		group("verifications_x_id", byX, xorder)
	}
	return out, nil
}

// rowList says groups of row ids as "1, 2; 7, 9".
func rowList(groups [][]int64) string {
	var parts []string
	for _, g := range groups {
		var ids []string
		for _, id := range g {
			ids = append(ids, strconv.FormatInt(id, 10))
		}
		parts = append(parts, strings.Join(ids, ", "))
	}
	return strings.Join(parts, "; ")
}

// guardCheck is `emissio guard-check`: it opens the database read-only,
// changes nothing, and says for each guard of the ledger whether its index
// exists and which rows break it, as the start-up refusal names them. Rows
// that break a guard whose index is missing keep the start from going
// ahead: exit 1. With the index standing the start goes ahead, so such rows
// (legacy rows the backfill could not give an id, which the start logs) are
// a warning: exit 0, as with no conflicts. Exit 2 when the database cannot
// be read. deploy/install-on-box.sh runs it, with the new binary as the
// service's user, before it installs anything.
func guardCheck(path string, w io.Writer) int {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		fmt.Fprintf(w, "cannot open %s: %v\n", path, err)
		return 2
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	found, err := guardConflicts(db)
	if err != nil {
		fmt.Fprintf(w, "cannot read %s: %v\n", path, err)
		return 2
	}
	code := 0
	for _, index := range []string{"arca_codes_paid_leaf", "verifications_telegram_id", "verifications_x_id"} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?", index).Scan(&n)
		g := found[index]
		switch {
		case n > 0 && len(g) == 0:
			fmt.Fprintf(w, "%s: index exists, no conflicts\n", index)
		case n > 0:
			fmt.Fprintf(w, "%s: index exists; warning: rows %s break it, which the start accepts and logs: reject all but one of each group\n", index, rowList(g))
		case len(g) == 0:
			fmt.Fprintf(w, "%s: index missing, no conflicts: the start creates it\n", index)
		default:
			fmt.Fprintf(w, "%s: index missing\n%s: rows %s: the start refuses until they are corrected\n", index, index, rowList(g))
			code = 1
		}
	}
	if code == 0 && len(found) == 0 {
		fmt.Fprintln(w, "no conflicts")
	}
	return code
}

func now() int64 { return clock().Unix() }

// clock is the time now() reads: a test moves it to another day.
var clock = time.Now

type User struct {
	ID               int64
	Email            string
	PassHash         string
	DisplayName      string
	ClaimCode        string
	IsAdmin          bool
	MainnetAddress   string
	AddressUpdatedAt int64
	ReferredBy       int64
	RegIP            string
	CreatedAt        int64
	EmailVerifiedAt  int64
	Held             bool // an admin holds the account: nothing it submits is approved automatically
}

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.PassHash, &u.DisplayName, &u.ClaimCode,
		&u.IsAdmin, &u.MainnetAddress, &u.AddressUpdatedAt, &u.ReferredBy, &u.RegIP, &u.CreatedAt, &u.EmailVerifiedAt, &u.Held)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

const userCols = "id, email, pass_hash, display_name, claim_code, is_admin, mainnet_address, address_updated_at, referred_by, reg_ip, created_at, email_verified_at, held"

func getUserByEmail(db *sql.DB, email string) (*User, error) {
	return scanUser(db.QueryRow("SELECT "+userCols+" FROM users WHERE email = ?", email))
}

func getUserByID(db *sql.DB, id int64) (*User, error) {
	return scanUser(db.QueryRow("SELECT "+userCols+" FROM users WHERE id = ?", id))
}

func getUserByClaimCode(db *sql.DB, code string) (*User, error) {
	return scanUser(db.QueryRow("SELECT "+userCols+" FROM users WHERE claim_code = ?", code))
}

func createUser(db *sql.DB, email, passHash, claimCode, regIP string) (int64, error) {
	res, err := db.Exec("INSERT INTO users (email, email_key, pass_hash, claim_code, reg_ip, created_at) VALUES (?,?,?,?,?,?)",
		email, emailKey(email), passHash, claimCode, regIP, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func balanceOf(db *sql.DB, userID int64) (int64, error) {
	var v sql.NullInt64
	err := db.QueryRow("SELECT SUM(amount) FROM ledger WHERE user_id = ?", userID).Scan(&v)
	return v.Int64, err
}

type LedgerEntry struct {
	ID        int64
	Amount    int64
	Kind      string
	Note      string
	CreatedAt int64
}

func ledgerOf(db *sql.DB, userID int64) ([]LedgerEntry, error) {
	rows, err := db.Query("SELECT id, amount, kind, note, created_at FROM ledger WHERE user_id = ? ORDER BY id DESC LIMIT 200", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LedgerEntry
	for rows.Next() {
		var e LedgerEntry
		if err := rows.Scan(&e.ID, &e.Amount, &e.Kind, &e.Note, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

type Task struct {
	ID        int64
	Slug      string
	Title     string
	Category  string
	Surface   string
	CheckKind string
	Body      string
	Reward    int64
	Cap       int64
	NeedsTxid bool
	Active    bool
	Sort      int64
	Awarded   int64 // approved submissions so far
}

const taskCols = "t.id, t.slug, t.title, t.category, t.surface, t.check_kind, t.body, t.reward, t.cap, t.needs_txid, t.active, t.sort"

func scanTask(row interface{ Scan(...any) error }) (*Task, error) {
	var t Task
	err := row.Scan(&t.ID, &t.Slug, &t.Title, &t.Category, &t.Surface, &t.CheckKind, &t.Body, &t.Reward,
		&t.Cap, &t.NeedsTxid, &t.Active, &t.Sort, &t.Awarded)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func listTasks(db *sql.DB, includeInactive bool) ([]*Task, error) {
	where := "WHERE t.active = 1"
	if includeInactive {
		where = ""
	}
	rows, err := db.Query(`SELECT ` + taskCols + `,
		(SELECT COUNT(*) FROM submissions s WHERE s.task_id = t.id AND s.status = 'approved')
		FROM tasks t ` + where + ` ORDER BY t.sort, t.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func taskBySlug(db *sql.DB, slug string) (*Task, error) {
	return scanTask(db.QueryRow(`SELECT `+taskCols+`,
		(SELECT COUNT(*) FROM submissions s WHERE s.task_id = t.id AND s.status = 'approved')
		FROM tasks t WHERE t.slug = ?`, slug))
}

func taskByID(db *sql.DB, id int64) (*Task, error) {
	return scanTask(db.QueryRow(`SELECT `+taskCols+`,
		(SELECT COUNT(*) FROM submissions s WHERE s.task_id = t.id AND s.status = 'approved')
		FROM tasks t WHERE t.id = ?`, id))
}

type Submission struct {
	ID         int64
	UserID     int64
	TaskID     int64
	Txid       string
	Notes      string
	Status     string
	ChainNote  string
	ReviewNote string
	CreatedAt  int64
	ReviewedAt int64
	// joined
	TaskTitle  string
	TaskSlug   string
	TaskReward int64
	UserEmail  string
	ClaimCode  string
	VerifCount int64  // submitter's verified platforms (pending queue only)
	TaskFull   bool   // the task is capped and every place is taken (submissionsOf only)
	Wallet     string // a web wallet task: what Emissio's wallet holds for it (walletNote)
}

// latestSubmission returns the user's most recent submission for a task, or nil.
func latestSubmission(db *sql.DB, userID, taskID int64) (*Submission, error) {
	var s Submission
	err := db.QueryRow(`SELECT id, user_id, task_id, txid, notes, status, chain_note, review_note, created_at, reviewed_at
		FROM submissions WHERE user_id = ? AND task_id = ? ORDER BY id DESC LIMIT 1`, userID, taskID).
		Scan(&s.ID, &s.UserID, &s.TaskID, &s.Txid, &s.Notes, &s.Status, &s.ChainNote, &s.ReviewNote, &s.CreatedAt, &s.ReviewedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func submissionsOf(db *sql.DB, userID int64) ([]*Submission, error) {
	rows, err := db.Query(`SELECT s.id, s.user_id, s.task_id, s.txid, s.notes, s.status, s.chain_note, s.review_note,
		s.created_at, s.reviewed_at, t.title, t.slug, t.reward,
		t.cap > 0 AND (SELECT COUNT(*) FROM submissions x WHERE x.task_id = t.id AND x.status = 'approved') >= t.cap
		FROM submissions s JOIN tasks t ON t.id = s.task_id
		WHERE s.user_id = ? ORDER BY s.id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Submission
	for rows.Next() {
		var s Submission
		if err := rows.Scan(&s.ID, &s.UserID, &s.TaskID, &s.Txid, &s.Notes, &s.Status, &s.ChainNote, &s.ReviewNote,
			&s.CreatedAt, &s.ReviewedAt, &s.TaskTitle, &s.TaskSlug, &s.TaskReward, &s.TaskFull); err != nil {
			return nil, err
		}
		out = append(out, &s)
	}
	return out, rows.Err()
}

// pendingSubmissionsByVerification lists up to 200 pending task submissions
// of non-held accounts, either verified (verified=true) or unverified
// (verified=false), oldest first. Splitting in SQL before the limit keeps
// unverified accounts from pushing verified accounts' items out of sight.
func pendingSubmissionsByVerification(db *sql.DB, verified bool) ([]*Submission, error) {
	pred := "NOT EXISTS"
	if verified {
		pred = "EXISTS"
	}
	rows, err := db.Query(`SELECT s.id, s.user_id, s.task_id, s.txid, s.notes, s.status, s.chain_note, s.review_note,
		s.created_at, s.reviewed_at, t.title, t.slug, t.reward, u.email, u.claim_code,
		(SELECT COUNT(*) FROM verifications v WHERE v.user_id = s.user_id AND v.status = 'verified')
		FROM submissions s JOIN tasks t ON t.id = s.task_id JOIN users u ON u.id = s.user_id
		WHERE s.status = 'pending' AND u.held = 0
		  AND ` + pred + ` (SELECT 1 FROM verifications v WHERE v.user_id = s.user_id AND v.status = 'verified')
		ORDER BY s.id LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Submission
	for rows.Next() {
		var s Submission
		if err := rows.Scan(&s.ID, &s.UserID, &s.TaskID, &s.Txid, &s.Notes, &s.Status, &s.ChainNote, &s.ReviewNote,
			&s.CreatedAt, &s.ReviewedAt, &s.TaskTitle, &s.TaskSlug, &s.TaskReward, &s.UserEmail, &s.ClaimCode, &s.VerifCount); err != nil {
			return nil, err
		}
		out = append(out, &s)
	}
	return out, rows.Err()
}

// pendingSubmissions lists the queue's task evidence (up to 200 verified
// accounts' rows, then up to 200 unverified accounts' rows). A held
// account's is left out before the limit, and verified accounts' items are
// queried separately so unverified accounts cannot push them out of sight.
func pendingSubmissions(db *sql.DB) ([]*Submission, error) {
	ver, err := pendingSubmissionsByVerification(db, true)
	if err != nil {
		return nil, err
	}
	unver, err := pendingSubmissionsByVerification(db, false)
	if err != nil {
		return nil, err
	}
	return append(ver, unver...), nil
}

// reviewSubmission approves or rejects a pending submission. Approval credits
// the ledger inside the same transaction; the partial unique index on
// ledger(kind, ref_id) makes double-credits impossible.
func reviewSubmission(db *sql.DB, subID int64, approve bool, note string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := reviewSubmissionTx(tx, subID, approve, note); err != nil {
		return err
	}
	return tx.Commit()
}

// errTaskFull refuses an approval past a capped task's last place.
var errTaskFull = errors.New("All rewards for this task have been claimed: raise its cap in the task editor to approve this one.")

// reviewSubmissionTx is reviewSubmission inside a caller's transaction.
func reviewSubmissionTx(tx *sql.Tx, subID int64, approve bool, note string) error {
	var err error
	var userID, taskID int64
	var status string
	err = tx.QueryRow("SELECT user_id, task_id, status FROM submissions WHERE id = ?", subID).
		Scan(&userID, &taskID, &status)
	if err != nil {
		return err
	}
	// A reviewer may decide a submission that waits for its account's
	// verification as one in the queue.
	if status != "pending" && status != statusAwaitingVerification {
		return fmt.Errorf("submission %d is already %s", subID, status)
	}
	newStatus := "rejected"
	if approve {
		// A capped task's places are counted here, in the transaction that
		// credits, however the approval comes: a reviewer who means to pay
		// past the cap raises it in the task editor first.
		if full, err := taskFullTx(tx, subID); err != nil {
			return err
		} else if full {
			return errTaskFull
		}
		newStatus = "approved"
		var reward int64
		var title string
		if err := tx.QueryRow("SELECT reward, title FROM tasks WHERE id = ?", taskID).Scan(&reward, &title); err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO ledger (user_id, amount, kind, ref_id, note, created_at) VALUES (?,?,?,?,?,?)",
			userID, reward, "submission", subID, "Task: "+title, now())
		if err != nil {
			return err
		}
	}
	_, err = tx.Exec("UPDATE submissions SET status = ?, review_note = ?, reviewed_at = ? WHERE id = ?",
		newStatus, note, now(), subID)
	return err
}

type Competition struct {
	ID       int64
	Slug     string
	Title    string
	Body     string
	Prizes   string // comma-separated SEQ amounts for 1st, 2nd, ...
	ClosesAt int64
	Status   string
	Entries  int64
}

const compCols = "c.id, c.slug, c.title, c.body, c.prizes, c.closes_at, c.status"

func scanComp(row interface{ Scan(...any) error }) (*Competition, error) {
	var c Competition
	err := row.Scan(&c.ID, &c.Slug, &c.Title, &c.Body, &c.Prizes, &c.ClosesAt, &c.Status, &c.Entries)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func listCompetitions(db *sql.DB) ([]*Competition, error) {
	rows, err := db.Query(`SELECT ` + compCols + `,
		(SELECT COUNT(*) FROM entries e WHERE e.comp_id = c.id)
		FROM competitions c ORDER BY c.status = 'open' DESC, c.closes_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Competition
	for rows.Next() {
		c, err := scanComp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func compBySlug(db *sql.DB, slug string) (*Competition, error) {
	return scanComp(db.QueryRow(`SELECT `+compCols+`,
		(SELECT COUNT(*) FROM entries e WHERE e.comp_id = c.id)
		FROM competitions c WHERE c.slug = ?`, slug))
}

type Entry struct {
	ID        int64
	CompID    int64
	UserID    int64
	URL       string
	Notes     string
	CheckNote string
	Place     int64
	CreatedAt int64
	UpdatedAt int64
	UserEmail string
}

func entryOf(db *sql.DB, compID, userID int64) (*Entry, error) {
	var e Entry
	err := db.QueryRow(`SELECT id, comp_id, user_id, url, notes, check_note, place, created_at, updated_at
		FROM entries WHERE comp_id = ? AND user_id = ?`, compID, userID).
		Scan(&e.ID, &e.CompID, &e.UserID, &e.URL, &e.Notes, &e.CheckNote, &e.Place, &e.CreatedAt, &e.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func upsertEntry(db *sql.DB, compID, userID int64, url, notes, checkNote string) error {
	_, err := db.Exec(`INSERT INTO entries (comp_id, user_id, url, url_key, notes, check_note, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(comp_id, user_id) DO UPDATE SET url = excluded.url, url_key = excluded.url_key, notes = excluded.notes, check_note = excluded.check_note, updated_at = excluded.updated_at`,
		compID, userID, url, normalizeURL(url), notes, checkNote, now(), now())
	return err
}

func entriesOf(db *sql.DB, compID int64) ([]*Entry, error) {
	rows, err := db.Query(`SELECT e.id, e.comp_id, e.user_id, e.url, e.notes, e.check_note, e.place, e.created_at, e.updated_at, u.email
		FROM entries e JOIN users u ON u.id = e.user_id WHERE e.comp_id = ? ORDER BY e.id`, compID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.CompID, &e.UserID, &e.URL, &e.Notes, &e.CheckNote, &e.Place, &e.CreatedAt, &e.UpdatedAt, &e.UserEmail); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

// awardEntry assigns a place to an entry and credits the prize.
func awardEntry(db *sql.DB, entryID int64, place int64, prize int64, compTitle string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var userID, existing int64
	if err := tx.QueryRow("SELECT user_id, place FROM entries WHERE id = ?", entryID).Scan(&userID, &existing); err != nil {
		return err
	}
	if existing != 0 {
		return fmt.Errorf("entry %d already placed", entryID)
	}
	if _, err := tx.Exec("UPDATE entries SET place = ? WHERE id = ?", place, entryID); err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO ledger (user_id, amount, kind, ref_id, note, created_at) VALUES (?,?,?,?,?,?)",
		userID, prize, "entry", entryID, fmt.Sprintf("Competition: %s (place %d)", compTitle, place), now())
	if err != nil {
		return err
	}
	return tx.Commit()
}

type Report struct {
	ID         int64
	UserID     int64
	Title      string
	Severity   string
	Body       string
	Status     string
	Award      int64
	ReviewNote string
	CheckNote  string
	CreatedAt  int64
	ReviewedAt int64
	UserEmail  string
}

func createReport(db *sql.DB, userID int64, title, severity, body, checkNote string) (int64, error) {
	sum := sha256.Sum256([]byte(strings.TrimSpace(body)))
	res, err := db.Exec("INSERT INTO reports (user_id, title, severity, body, check_note, body_hash, created_at) VALUES (?,?,?,?,?,?,?)",
		userID, title, severity, body, checkNote, fmt.Sprintf("%x", sum[:]), now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func reportsOf(db *sql.DB, userID int64) ([]*Report, error) {
	return queryReports(db, "WHERE r.user_id = ?", userID)
}

func allReports(db *sql.DB) ([]*Report, error) {
	return queryReports(db, "")
}

func queryReports(db *sql.DB, where string, args ...any) ([]*Report, error) {
	rows, err := db.Query(`SELECT r.id, r.user_id, r.title, r.severity, r.body, r.status, r.award, r.review_note, r.check_note,
		r.created_at, r.reviewed_at, u.email
		FROM reports r JOIN users u ON u.id = r.user_id `+where+` ORDER BY r.id DESC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Report
	for rows.Next() {
		var r Report
		if err := rows.Scan(&r.ID, &r.UserID, &r.Title, &r.Severity, &r.Body, &r.Status, &r.Award, &r.ReviewNote, &r.CheckNote,
			&r.CreatedAt, &r.ReviewedAt, &r.UserEmail); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

func reportByID(db *sql.DB, id int64) (*Report, error) {
	rs, err := queryReports(db, "WHERE r.id = ?", id)
	if err != nil {
		return nil, err
	}
	if len(rs) == 0 {
		return nil, sql.ErrNoRows
	}
	return rs[0], nil
}

// reviewReport sets a report's outcome. status "accepted" with award > 0
// credits the ledger in the same transaction.
func reviewReport(db *sql.DB, reportID int64, status string, award int64, note string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var userID int64
	var current, title string
	if err := tx.QueryRow("SELECT user_id, status, title FROM reports WHERE id = ?", reportID).Scan(&userID, &current, &title); err != nil {
		return err
	}
	if current != "new" {
		return fmt.Errorf("report %d is already %s", reportID, current)
	}
	if status == "accepted" && award > 0 {
		_, err = tx.Exec("INSERT INTO ledger (user_id, amount, kind, ref_id, note, created_at) VALUES (?,?,?,?,?,?)",
			userID, award, "report", reportID, "Security report: "+title, now())
		if err != nil {
			return err
		}
	}
	_, err = tx.Exec("UPDATE reports SET status = ?, award = ?, review_note = ?, reviewed_at = ? WHERE id = ?",
		status, award, note, now(), reportID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type Stats struct {
	Users         int64
	Distributed   int64
	Pending       int64
	OpenReports   int64
	PendingVerifs int64
	NewBugs       int64
}

func loadStats(db *sql.DB) (Stats, error) {
	var s Stats
	if err := db.QueryRow("SELECT COUNT(*) FROM users").Scan(&s.Users); err != nil {
		return s, err
	}
	var d sql.NullInt64
	if err := db.QueryRow("SELECT SUM(amount) FROM ledger WHERE amount > 0").Scan(&d); err != nil {
		return s, err
	}
	s.Distributed = d.Int64
	if err := db.QueryRow("SELECT COUNT(*) FROM submissions WHERE status = 'pending'").Scan(&s.Pending); err != nil {
		return s, err
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM reports WHERE status = 'new'").Scan(&s.OpenReports); err != nil {
		return s, err
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM verifications WHERE status = 'pending'").Scan(&s.PendingVerifs); err != nil {
		return s, err
	}
	err := db.QueryRow("SELECT COUNT(*) FROM bugs WHERE status = 'new'").Scan(&s.NewBugs)
	return s, err
}

type UserRow struct {
	User
	Balance    int64
	IPPeers    int64 // accounts registered from the same IP, including this one
	VerifCount int64 // verified platforms; payout needs at least one
}

func listUsers(db *sql.DB, limit int) ([]*UserRow, error) {
	rows, err := db.Query(`SELECT `+userCols+`,
		COALESCE((SELECT SUM(amount) FROM ledger l WHERE l.user_id = users.id), 0),
		CASE WHEN users.reg_ip = '' THEN 1 ELSE
			(SELECT COUNT(*) FROM users u2 WHERE u2.reg_ip = users.reg_ip) END
		FROM users ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*UserRow
	for rows.Next() {
		var u UserRow
		if err := rows.Scan(&u.ID, &u.Email, &u.PassHash, &u.DisplayName, &u.ClaimCode,
			&u.IsAdmin, &u.MainnetAddress, &u.AddressUpdatedAt, &u.ReferredBy, &u.RegIP, &u.CreatedAt, &u.EmailVerifiedAt, &u.Held, &u.Balance, &u.IPPeers); err != nil {
			return nil, err
		}
		out = append(out, &u)
	}
	return out, rows.Err()
}

// allocationRows returns every user with a positive balance for the mainnet
// genesis allocation export, with their verified-platform count: payout
// requires at least one verified platform, so the payout tooling filters on
// that column.
func allocationRows(db *sql.DB) ([]*UserRow, error) {
	rows, err := db.Query(`SELECT ` + userCols + `,
		COALESCE((SELECT SUM(amount) FROM ledger l WHERE l.user_id = users.id), 0) AS bal,
		(SELECT COUNT(*) FROM verifications v WHERE v.user_id = users.id AND v.status = 'verified')
		FROM users WHERE bal > 0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*UserRow
	for rows.Next() {
		var u UserRow
		if err := rows.Scan(&u.ID, &u.Email, &u.PassHash, &u.DisplayName, &u.ClaimCode,
			&u.IsAdmin, &u.MainnetAddress, &u.AddressUpdatedAt, &u.ReferredBy, &u.RegIP, &u.CreatedAt, &u.EmailVerifiedAt, &u.Held,
			&u.Balance, &u.VerifCount); err != nil {
			return nil, err
		}
		out = append(out, &u)
	}
	return out, rows.Err()
}
