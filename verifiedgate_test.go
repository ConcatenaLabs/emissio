package main

// The gate's edges: an X account vouches once, whatever it is named; a held
// account asks for nothing and files nothing; Emissio's wallets pay only a
// verified account; no waiting item is stranded; the queue is not hidden
// by held accounts; and each sentence is true in the state it is shown in.

import (
	"bytes"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// oldXID is an X account id from three years ago.
func oldXID(n int64) string {
	return strconv.FormatUint(uint64(time.Now().AddDate(-3, 0, 0).UnixMilli()-xSnowflakeEpoch)<<22+uint64(n), 10)
}

// verifyXAs publishes a's code as a post by the X account authorID named
// handle, and asks for the verification.
func (e *gateEnv) verifyXAs(a *gateAcct, handle, authorID, postID string) string {
	e.xmu.Lock()
	e.xposts[postID] = fmt.Sprintf(`{"__typename":"Tweet","text":%q,"user":{"screen_name":%q,"id_str":%q}}`, "me "+a.code, handle, authorID)
	e.xmu.Unlock()
	return e.post(a, "/account/verify", url.Values{"platform": {"x"}, "post": {"https://x.com/" + handle + "/status/" + postID}})
}

// One X account renamed between posts vouches for the first Emissio account
// only; the others are refused and nothing of theirs is released.
func TestOneXAccountVouchesOnceWhateverItsName(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 0, "first-transaction")
	author := oldXID(7)
	var accts []*gateAcct
	for i := 0; i < 4; i++ {
		a := e.account(fmt.Sprintf("renamed%d", i))
		e.submit(a, "first-transaction", i)
		accts = append(accts, a)
	}
	if m := e.verifyXAs(accts[0], "samefarmer0", author, "70000"); !strings.Contains(m, "Verified: your X account is linked") {
		t.Fatalf("first name: %q", m)
	}
	for i, a := range accts[1:] {
		if m := e.verifyXAs(a, fmt.Sprintf("samefarmer%d", i+1), author, fmt.Sprintf("7000%d", i+1)); m != xTakenText {
			t.Fatalf("name %d: %q", i+1, m)
		}
		if e.ledgerSum(a.id, "") != 0 {
			t.Fatalf("a renamed X account released %d SEQ", e.ledgerSum(a.id, ""))
		}
		var rows int64
		e.app.db.QueryRow("SELECT COUNT(*) FROM verifications WHERE user_id = ?", a.id).Scan(&rows)
		if rows != 0 {
			t.Fatal("a refused X account left a verification row")
		}
	}
	var stored string
	e.app.db.QueryRow("SELECT x_id FROM verifications WHERE user_id = ?", accts[0].id).Scan(&stored)
	if stored != author || e.ledgerSum(accts[0].id, "submission") != 20 {
		t.Fatalf("the vouching row: x_id %q, credited %d", stored, e.ledgerSum(accts[0].id, "submission"))
	}
	// The approval itself refuses a second row of the same X account, as a
	// reviewer's would: X unreachable, the request waits with its id.
	b := e.account("byreviewer")
	desk := e.admin()
	e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, evidence, x_id, created_at) VALUES (?, 'x', 'samefarmer9', 'https://x.com/samefarmer9/status/70009', ?, ?)", b.id, author, now())
	var vid int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ?", b.id).Scan(&vid)
	if m := e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", vid), url.Values{"action": {"approve"}}); m != xTakenText {
		t.Fatalf("a reviewer's approval: %q", m)
	}
}

// The backfill reads each verified X row's post again: three stored, one
// post gone and one id that vouches already listed for a reviewer; a second
// run does nothing more. The guard-check names two verified rows of one X
// account where the index is missing.
func TestBackfillXIDs(t *testing.T) {
	e := newGateEnv(t)
	desk := e.admin()
	ids := []string{oldXID(1), oldXID(2), oldXID(3), oldXID(2)}
	for i := 0; i < 5; i++ {
		a := e.account(fmt.Sprintf("legacy%d", i))
		post := strconv.Itoa(80000 + i)
		e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, evidence, status, review_note, created_at, reviewed_at) VALUES (?, 'x', ?, ?, 'verified', 'Checked automatically.', 0, 0)",
			a.id, fmt.Sprintf("legacy%d", i), "https://x.com/legacy"+strconv.Itoa(i)+"/status/"+post)
		if i == 3 {
			continue // its post is gone
		}
		author := ids[0]
		switch i {
		case 1:
			author = ids[1]
		case 2:
			author = ids[2]
		case 4:
			author = ids[3] // the same X account as row 2's
		}
		e.xmu.Lock()
		e.xposts[post] = fmt.Sprintf(`{"__typename":"Tweet","text":"x","user":{"screen_name":"renamed%d","id_str":%q}}`, i, author)
		e.xmu.Unlock()
	}
	if q := get(t, desk.c, e.srv.URL+"/admin/queue"); !strings.Contains(q, "5 verified X accounts record no X account id") {
		t.Fatal("the desk does not count X rows without an id")
	}
	var out bytes.Buffer
	stored, listed := backfillXIDs(e.app.db, e.app.cfg.XBase, &out)
	os.WriteFile(evidencePath("backfill_stub.txt"), out.Bytes(), 0o644)
	t.Logf("backfill:\n%s", out.String())
	if stored != 3 || listed != 2 || !strings.Contains(out.String(), "post NOT FOUND") || !strings.Contains(out.String(), "already vouches for verification") {
		t.Fatalf("backfill: %d stored, %d listed", stored, listed)
	}
	out.Reset()
	if stored, listed = backfillXIDs(e.app.db, e.app.cfg.XBase, &out); stored != 0 || listed != 2 {
		t.Fatalf("second run: %d stored, %d listed", stored, listed)
	}
	if q := get(t, desk.c, e.srv.URL+"/admin/queue"); !strings.Contains(q, "2 verified X accounts record no X account id") {
		t.Fatal("the desk's count after the backfill is wrong")
	}
	// Guard-check: two verified rows of one X account, the index missing.
	e.app.db.Exec("DROP INDEX verifications_x_id")
	e.app.db.Exec("UPDATE verifications SET x_id = ? WHERE handle = 'legacy4'", ids[1])
	var gc bytes.Buffer
	var file string
	e.app.db.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file)
	code := guardCheck(file, &gc)
	if code != 1 || !strings.Contains(gc.String(), "verifications_x_id: index missing") {
		t.Fatalf("guard-check: exit %d\n%s", code, gc.String())
	}
}

// evidencePath is where a test leaves what the hand-back quotes, when
// EG_EVIDENCE names a directory; otherwise a throwaway path.
func evidencePath(name string) string {
	if d := os.Getenv("EG_EVIDENCE"); d != "" {
		return d + "/" + name
	}
	return os.DevNull
}

// A held account asks Emissio's wallets for nothing and files nothing a
// reviewer must judge, and is told so with the contact the site gives.
func TestHeldAccountAsksForNothing(t *testing.T) {
	e := newGateEnv(t)
	e.app.cfg.Contact = "reviews@example.com"
	desk := e.admin()
	h := e.account("heldall")
	e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'heldall_r', 'verified', 0)", h.id)
	e.post(desk, fmt.Sprintf("/admin/users/%d/hold", h.id), url.Values{"hold": {"1"}, "note": {"one operator"}})
	want := "This account is held for review. Contact: reviews@example.com"
	count := func() (n int64) {
		e.app.db.QueryRow(`SELECT (SELECT COUNT(*) FROM bugs WHERE status != 'withheld') + (SELECT COUNT(*) FROM reports) + (SELECT COUNT(*) FROM entries)
			+ (SELECT COUNT(*) FROM emissio_payments) + (SELECT COUNT(*) FROM arca_codes) + (SELECT COUNT(*) FROM submissions)`).Scan(&n)
		return
	}
	before := count()
	for _, c := range []struct {
		path string
		v    url.Values
	}{
		{"/tasks/emissio-return/request", url.Values{}},
		{"/tasks/emissio-unblind/request", url.Values{}},
		{"/tasks/web-wallet-roundtrip/wallet", url.Values{"code": {"arca:00"}}},
		{"/tasks/web-wallet-pay/wallet", url.Values{}},
		{"/tasks/web-wallet-invoice/wallet", url.Values{}},
		{"/bugs", url.Values{"surface": {"explorer"}, "title": {"t"}, "steps": {"s"}, "actual": {"a"}}},
		{"/security/report", url.Values{"title": {"t"}, "severity": {"low"}, "body": {"b"}}},
		{"/competitions/artwork-2026/enter", url.Values{"url": {"https://example.com/a.png"}}},
		{"/account/verify", url.Values{"platform": {"x"}, "post": {"https://x.com/h/status/1"}}},
		{"/tasks/first-transaction/submit", url.Values{"txid": {strings.Repeat("ab", 32)}}},
	} {
		if m := e.post(h, c.path, c.v); m != want {
			t.Errorf("%s: %q", c.path, m)
		}
	}
	// The wallet's intake answers a held account's code exactly as it
	// answers another's, and keeps the report out of the queue.
	other := e.account("notheld")
	status, out, _ := intake(t, e.srv.URL, "10.0.0.9", "application/json", report("held from the wallet", h.code))
	ostatus, oout, _ := intake(t, e.srv.URL, "10.0.0.10", "application/json", report("not held, from the wallet", other.code))
	if status != ostatus || out["account"] != oout["account"] || len(out) != len(oout) || out["error"] != nil {
		t.Errorf("intake: held %d %v, another %d %v", status, out, ostatus, oout)
	}
	var withheld, queued int64
	e.app.db.QueryRow("SELECT COUNT(*) FROM bugs WHERE user_id = ? AND status = 'withheld'", h.id).Scan(&withheld)
	e.app.db.QueryRow("SELECT COUNT(*) FROM bugs WHERE user_id = ? AND status = 'new'", h.id).Scan(&queued)
	if withheld != 1 || queued != 0 {
		t.Errorf("the held account's report: %d withheld, %d in the queue", withheld, queued)
	}
	before++ // the other account's report
	if after := count(); after != before {
		t.Fatalf("a held account added %d rows", after-before)
	}
	acct := get(t, h.c, e.srv.URL+"/account")
	if !strings.Contains(acct, want) || strings.Contains(acct, `action="/account/verify"`) {
		t.Fatal("the account page does not say it is held, or still offers a verification form")
	}
	if a := tgWords("held", &tgOutcome{Code: h.code, Handle: "old_tg"}); strings.Contains(a, "sign in to Emissio and, under Verified accounts") {
		t.Fatalf("the bot still sends a held account to the form: %q", a)
	}
}

// Emissio's wallets pay only an account with a verified social account and,
// for the web wallet, an approved wallet link: a link its check stored is
// not enough.
func TestWalletPaysOnlyAVerifiedLinkedAccount(t *testing.T) {
	e := newGateEnv(t)
	u := e.account("nolink")
	if m := e.post(u, "/tasks/emissio-return/request", url.Values{}); m != walletUnverifiedText {
		t.Fatalf("node wallet, unverified: %q", m)
	}
	if p := get(t, u.c, e.srv.URL+"/tasks/emissio-return"); !strings.Contains(p, "Emissio's wallets pay, once this account has one linked social account") {
		t.Fatal("the task page does not say what the account lacks")
	}

	r := newArcaRig(t) // account 1, a wallet link stored by its check
	det, _ := json.Marshal(map[string]any{"kind": "request", "operator": strings.Repeat("aa", 32), "owner": strings.Repeat("0c", 32), "owner_nonce": strings.Repeat("0d", 32), "until": 9999999999})
	code := "arca:" + hex.EncodeToString(det)
	if m := r.post("web-wallet-roundtrip", "wallet", url.Values{"code": {code}}); m != walletUnverifiedText {
		t.Fatalf("arca, unverified: %q", m)
	}
	r.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (1, 'reddit', 'rec_r', 'verified', 0)")
	if m := r.post("web-wallet-roundtrip", "wallet", url.Values{"code": {code}}); m != walletLinkUnapprovedText {
		t.Fatalf("arca, link stored not approved: %q", m)
	}
	if r.calls("send") != 0 {
		t.Fatalf("the wallet paid %d times before the account qualified", r.calls("send"))
	}
	approveLink(t, r.app.db, 1)
	if m := r.post("web-wallet-roundtrip", "wallet", url.Values{"code": {code}}); !strings.Contains(m, "Emissio has paid your receive code") {
		t.Fatalf("arca, qualified: %q", m)
	}
}

// approveLink records an account's Link your web wallet task as approved.
func approveLink(t *testing.T, db *sql.DB, userID int64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO submissions (user_id, task_id, status, created_at, reviewed_at)
		SELECT ?, id, 'approved', 0, 0 FROM tasks WHERE check_kind = 'wallet-link'`, userID); err != nil {
		t.Fatal(err)
	}
}

// 210 pending items of held accounts do not hide an honest one.
func TestHeldItemsDoNotHideTheQueue(t *testing.T) {
	e := newGateEnv(t)
	desk := e.admin()
	honest := e.account("honestq")
	var heldIDs []int64
	for i := 0; i < 7; i++ {
		h := e.account(fmt.Sprintf("heldq%d", i))
		heldIDs = append(heldIDs, h.id)
	}
	tx, _ := e.app.db.Begin()
	for i := 0; i < 210; i++ {
		tx.Exec("INSERT INTO submissions (user_id, task_id, txid, status, chain_note, created_at) SELECT ?, id, ?, 'pending', 'held item', ? FROM tasks WHERE slug = 'first-transaction'",
			heldIDs[i%7], fmt.Sprintf("%064x", i+1), now())
	}
	tx.Exec("UPDATE users SET held = 1 WHERE id IN (?,?,?,?,?,?,?)", heldIDs[0], heldIDs[1], heldIDs[2], heldIDs[3], heldIDs[4], heldIDs[5], heldIDs[6])
	tx.Exec("INSERT INTO submissions (user_id, task_id, txid, status, chain_note, created_at) SELECT ?, id, ?, 'pending', 'the honest one', ? FROM tasks WHERE slug = 'first-transaction'",
		honest.id, strings.Repeat("f", 64), now())
	tx.Commit()
	for _, page := range []string{"/admin/queue", "/admin/submissions"} {
		p := get(t, desk.c, e.srv.URL+page)
		if !strings.Contains(p, "the honest one") || strings.Contains(p, "held item") {
			t.Fatalf("%s hides the honest item or lists held ones", page)
		}
	}
	if q := get(t, desk.c, e.srv.URL+"/admin/queue"); !strings.Contains(q, "210 submissions and 0 verification requests of 7 held accounts") {
		t.Fatal("the desk does not count the held items apart")
	}
}

// No waiting item is stranded: a stop between the bot's verification and
// its release, and a release that fails once, are both made good by the
// next pass of the poller. The bot's own release, uninterrupted, credits at
// once.
func TestNoWaitingItemIsStranded(t *testing.T) {
	g := newTgRig(t)
	park := func(userID int64, slug string) int64 {
		res, err := g.app.db.Exec(`INSERT INTO submissions (user_id, task_id, txid, status, chain_note, created_at)
			SELECT ?, id, ?, ?, 'passed; waiting for the account''s verification', ? FROM tasks WHERE slug = ?`,
			userID, fmt.Sprintf("%064x", userID*100+int64(len(slug))), statusAwaitingVerification, now(), slug)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	credited := func(subID int64) bool {
		var n int
		g.app.db.QueryRow("SELECT COUNT(*) FROM ledger WHERE kind = 'submission' AND ref_id = ?", subID).Scan(&n)
		return n == 1
	}

	// The bot's verification, then its release, uninterrupted.
	_, code, id := g.account(t, "botpath@example.com", "10.4.1.1")
	sub := park(id, "first-transaction")
	g.bot.send(oldTG, "old_tg", code, 0)
	g.poll(t)
	if !credited(sub) {
		t.Fatal("the bot's verification did not release the waiting item")
	}

	// A stop between the bot's verification and its release.
	saved := tgCreditWork
	tgCreditWork = func(*App, int64) {}
	_, code2, id2 := g.account(t, "stopped@example.com", "10.4.1.2")
	sub2 := park(id2, "anchor-lookup")
	g.bot.send(oldTG+1, "old_tg2", code2, 0)
	g.poll(t)
	tgCreditWork = saved
	if st, _, _ := g.verif(id2); st != "verified" || credited(sub2) {
		t.Fatalf("the stop: verification %s, credited %v", st, credited(sub2))
	}
	g.app.recheckWaiting(time.Now())
	if !credited(sub2) {
		t.Fatal("the poller did not release what the stop left")
	}

	// A release that fails once.
	_, code3, id3 := g.account(t, "faulty@example.com", "10.4.1.3")
	sub3 := park(id3, "multi-asset-send")
	failed := 0
	releaseFault = func(subID int64) error {
		if subID == sub3 && failed == 0 {
			failed++
			return fmt.Errorf("disk full")
		}
		return nil
	}
	defer func() { releaseFault = func(int64) error { return nil } }()
	g.bot.send(oldTG+2, "old_tg3", code3, 0)
	g.poll(t)
	var st string
	g.app.db.QueryRow("SELECT status FROM submissions WHERE id = ?", sub3).Scan(&st)
	if failed != 1 || st != statusAwaitingVerification || credited(sub3) {
		t.Fatalf("the failed release: %d failures, %s, credited %v", failed, st, credited(sub3))
	}
	g.app.recheckWaiting(time.Now())
	if !credited(sub3) {
		t.Fatal("the poller did not release what the failure left")
	}
}

// The poller's pass of an unverified account's evidence waits for the
// account; a released item still weighs what the account shares; and the
// next task skips a waiting one.
func TestPollerAndReleaseGoThroughTheBoundary(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 0, "first-transaction", "anchor-lookup")
	a := e.account("polled")
	// Not confirmed yet: it waits for the evidence; confirmed, it waits for
	// the account.
	txid := e.passingTx(a, 0)
	var body string
	e.ex.mu.Lock()
	body = e.ex.txs[txid]
	e.ex.mu.Unlock()
	e.ex.set(txid, strings.Replace(body, `"confirmed":true`, `"confirmed":false`, 1))
	if m := e.post(a, "/tasks/first-transaction/submit", url.Values{"txid": {txid}}); !strings.Contains(m, "to be credited once you link one social account") {
		t.Fatalf("waiting for the evidence: %q", m)
	}
	e.ex.set(txid, body)
	e.app.recheckWaiting(time.Now())
	sub := e.subsOf(a)[0]
	if st, _ := e.statusOf(sub); st != statusAwaitingVerification || e.ledgerSum(a.id, "") != 0 {
		t.Fatalf("the poller's pass: %s, ledger %d", st, e.ledgerSum(a.id, ""))
	}
	if home := get(t, a.c, e.srv.URL+"/"); strings.Contains(home, `Next: <a href="/tasks/first-transaction"`) {
		t.Fatal("the home page's next task is the one waiting")
	}
	if tasks := get(t, a.c, e.srv.URL+"/tasks"); strings.Contains(tasks, `Next: <a href="/tasks/first-transaction"`) || !strings.Contains(tasks, "Passed, waiting for your verification") {
		t.Fatal("the task list's next task is the one waiting, or does not show its state")
	}

	// Two accounts whose evidence was funded from one address: the release
	// sends the first one's to a reviewer, not to the ledger.
	b, c := e.account("fundb"), e.account("fundc")
	for i, x := range []*gateAcct{b, c} {
		txid := fmt.Sprintf("%016x%08x%040x", x.id, 50+i, 0)
		tag, _ := strconv.ParseInt(proofTag(x.code), 10, 64)
		vin := []map[string]any{spend(strings.Repeat("e", 64), 50+i, map[string]any{"scriptpubkey_address": "tb1qsharedfunding", "value": 200000000, "asset": policy})}
		e.ex.set(txid, txJSONid(txid, vin, []map[string]any{vout(100000000+tag, policy, "v0_p2wpkh"), vout(41, policy, "fee")}, true))
		e.post(x, "/tasks/anchor-lookup/submit", url.Values{"txid": {txid}})
	}
	// b's verification weighs the shared address too, so a reviewer
	// approves it; the release that follows still weighs it for the item.
	if m := e.verifyX(b); !strings.Contains(m, "A reviewer confirms it") {
		t.Fatalf("a verification that shares funding: %q", m)
	}
	desk := e.admin()
	var vid int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ?", b.id).Scan(&vid)
	e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", vid), url.Values{"action": {"approve"}})
	bsub := e.subsOf(b)[0]
	var st, note string
	e.app.db.QueryRow("SELECT status, chain_note FROM submissions WHERE id = ?", bsub).Scan(&st, &note)
	if st != "pending" || !strings.Contains(note, "waiting for a reviewer: this account shares a chain address") || e.ledgerSum(b.id, "submission") != 0 {
		t.Fatalf("a released item that shares funding: %s %q", st, note)
	}
}

// The cap is read before the account's verification: an unverified
// account's evidence on a task that has filled is told so, and its page
// says the rewards are claimed rather than to verify, with no form to
// submit again. A reviewer's approval reads the cap too.
func TestCapComesBeforeVerificationAndIsTold(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 1, "first-transaction")
	desk := e.admin()
	a, b := e.account("capa"), e.account("capb")
	e.submit(a, "first-transaction", 0)
	e.verifyX(b)
	if m := e.submit(b, "first-transaction", 1); !strings.HasPrefix(m, "Checked and credited") {
		t.Fatalf("the place: %q", m)
	}
	page := get(t, a.c, e.srv.URL+"/tasks/first-transaction")
	if !strings.Contains(page, "All rewards for this task have been claimed, so this evidence can no longer be credited.") || strings.Contains(page, "It is credited when you link") {
		t.Fatal("a waiting item on a full task still promises a credit")
	}
	if acct := get(t, a.c, e.srv.URL+"/account"); !strings.Contains(acct, "can no longer be credited") {
		t.Fatal("the account page still promises a credit on a full task")
	}
	e.verifyX(a)
	page = get(t, a.c, e.srv.URL+"/tasks/first-transaction")
	if !strings.Contains(page, capFullText) || strings.Contains(page, "You can submit again") || strings.Contains(page, "Submit evidence") {
		t.Fatal("after the cap rejection the page offers to submit again")
	}
	// At the credit itself: the place taken while the check ran, the
	// unverified account is told the task filled, not to verify.
	e.autoTasks(20, 1, "anchor-lookup")
	c := e.account("capc")
	creditHook = func() {
		e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) SELECT ?, id, 'approved', 0 FROM tasks WHERE slug = 'anchor-lookup'", b.id)
	}
	m := e.submit(c, "anchor-lookup", 2)
	creditHook = func() {}
	if m != capFullText {
		t.Fatalf("the cap read after the verification: %q", m)
	}
	// A reviewer's approval past the cap is refused.
	e.autoTasks(20, 1, "multi-asset-send")
	d := e.account("capd")
	e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) SELECT ?, id, 'pending', 0 FROM tasks WHERE slug = 'multi-asset-send'", d.id)
	e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) SELECT ?, id, 'approved', 0 FROM tasks WHERE slug = 'multi-asset-send'", b.id)
	dsub := e.subsOf(d)[0]
	if m := e.post(desk, fmt.Sprintf("/admin/submissions/%d/review", dsub), url.Values{"action": {"approve"}}); m != errTaskFull.Error() {
		t.Fatalf("a reviewer past the cap: %q", m)
	}
	if e.ledgerSum(d.id, "") != 0 {
		t.Fatal("a reviewer's approval paid past the cap")
	}
}
