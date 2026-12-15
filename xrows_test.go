package main

// A verified X row without the X account's id can vouch for no second
// account; a reviewer can withdraw a verification; what an unverified
// account leaves for a reviewer is shown apart; the wallet intake answers a
// held account's code as any other; and each guard's regression fails a
// test.

import (
	"bytes"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// postAs publishes text as a post by the X account authorID named handle.
func (e *gateEnv) postAs(postID, handle, authorID, text string, extra string) {
	e.xmu.Lock()
	defer e.xmu.Unlock()
	e.xposts[postID] = fmt.Sprintf(`{"__typename":"Tweet","text":%q,"user":{"screen_name":%q,"id_str":%q}%s}`, text, handle, authorID, extra)
}

func (e *gateEnv) verifyPost(a *gateAcct, handle, postID string) string {
	return e.post(a, "/account/verify", url.Values{"platform": {"x"}, "post": {"https://x.com/" + handle + "/status/" + postID}})
}

// While a verified X row records no id, a new X verification waits for a
// reviewer; an X row is never approved without an id; withdrawing the
// id-less row lets new X verifications be automatic again.
func TestXRowWithoutAnIDCannotVouchTwice(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 0, "first-transaction")
	desk := e.admin()
	old := e.account("oldrow")
	author := oldXID(31)
	// A row verified before the id was kept: no x_id, its post now gone.
	e.app.db.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, review_note, created_at, reviewed_at)
		VALUES (?, 'x', 'oldname', 'https://x.com/oldname/status/310001', 'verified', 'Checked automatically.', 0, 0)`, old.id)
	e.app.db.Exec("INSERT INTO ledger (user_id, amount, kind, ref_id, note, created_at) SELECT ?, 15, 'verification', id, 'Verified X account', 0 FROM verifications WHERE user_id = ?", old.id, old.id)
	// The same X account, renamed, posts a second account's code.
	b := e.account("second")
	e.submit(b, "first-transaction", 0)
	e.postAs("310002", "newname", author, "me "+b.code, "")
	if m := e.verifyPost(b, "newname", "310002"); !strings.Contains(m, "A reviewer confirms it") {
		t.Fatalf("a new X account beside an id-less row: %q", m)
	}
	var st, note, xid string
	e.app.db.QueryRow("SELECT status, check_note, x_id FROM verifications WHERE user_id = ?", b.id).Scan(&st, &note, &xid)
	if st != "pending" || !strings.Contains(note, "1 verified X accounts record no X account id") || xid != author || e.ledgerSum(b.id, "") != 0 {
		t.Fatalf("the second account: %s %q x_id %q, ledger %d", st, note, xid, e.ledgerSum(b.id, ""))
	}
	if q := get(t, desk.c, e.srv.URL+"/admin/queue"); !strings.Contains(q, "1 verified X accounts record no X account id, so a new X account cannot be told apart from them") {
		t.Fatal("the desk does not say why new X verifications wait")
	}
	// The backfill cannot fill it (its post is gone): a reviewer withdraws it.
	var out bytes.Buffer
	if stored, listed, err := backfillXIDs(e.app.db, e.app.cfg.XBase, &out); err != nil || stored != 0 || listed != 1 {
		t.Fatalf("backfill: %d stored, %d listed, err=%v\n%s", stored, listed, err, out.String())
	}
	var oldVid int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ?", old.id).Scan(&oldVid)
	before := e.ledgerSum(old.id, "")
	if m := e.post(desk, fmt.Sprintf("/admin/verifications/%d/withdraw", oldVid), url.Values{"note": {"post gone, cannot be matched"}}); !strings.Contains(m, "withdrawn") {
		t.Fatalf("withdraw: %q", m)
	}
	after := e.ledgerSum(old.id, "")
	if before-after != 15 {
		t.Fatalf("the withdrawal revoked %d, want 15", before-after)
	}
	// Now a new X account is automatic again.
	c := e.account("third")
	if m := e.verifyX(c); !strings.Contains(m, "Verified: your X account is linked") {
		t.Fatalf("after the withdrawal: %q", m)
	}
	// A pending X row without an id cannot be approved until Re-check.
	d := e.account("unreadable")
	e.app.cfg.XBase = "http://127.0.0.1:9"
	e.verifyX(d)
	e.app.cfg.XBase = e.xBase
	var dv int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ?", d.id).Scan(&dv)
	if p := get(t, desk.c, e.srv.URL+"/admin/verifications"); !strings.Contains(p, "No X account id is recorded yet, so this cannot be approved") {
		t.Fatal("the verifications page does not say the row cannot be approved")
	}
	if m := e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", dv), url.Values{"action": {"approve"}}); m != errXNoID.Error() {
		t.Fatalf("approving without an id: %q", m)
	}
	e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", dv), url.Values{"action": {"recheck"}})
	if m := e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", dv), url.Values{"action": {"approve"}}); !strings.Contains(m, "approved") {
		t.Fatalf("approving after Re-check: %q", m)
	}
}

// Withdrawing a verification revokes its bonus once, is logged, is the
// desk's alone, and leaves the account's next automatic credit waiting.
func TestWithdrawVerification(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 0, "first-transaction", "anchor-lookup")
	desk := e.admin()
	a := e.account("withdrawn")
	e.verifyX(a)
	e.submit(a, "first-transaction", 0)
	var vid int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ?", a.id).Scan(&vid)
	if m := e.post(a, fmt.Sprintf("/admin/verifications/%d/withdraw", vid), url.Values{"note": {"not an admin here"}}); m != "" {
		t.Fatalf("a tester withdrew: %q", m)
	}
	if m := e.post(desk, fmt.Sprintf("/admin/verifications/%d/withdraw", vid), url.Values{"note": {"short"}}); !strings.Contains(m, "Say why") {
		t.Fatalf("no reason: %q", m)
	}
	e.post(desk, fmt.Sprintf("/admin/verifications/%d/withdraw", vid), url.Values{"note": {"the X account was sold"}})
	if m := e.post(desk, fmt.Sprintf("/admin/verifications/%d/withdraw", vid), url.Values{"note": {"the X account was sold"}}); !strings.Contains(m, "not verified") {
		t.Fatalf("a second withdrawal: %q", m)
	}
	var revs, logs int64
	var st string
	e.app.db.QueryRow("SELECT COUNT(*) FROM ledger WHERE kind = 'verification-revocation' AND ref_id = ? AND amount = -15", vid).Scan(&revs)
	e.app.db.QueryRow("SELECT COUNT(*) FROM admin_log WHERE action = 'withdraw-verification' AND ref_id = ?", vid).Scan(&logs)
	e.app.db.QueryRow("SELECT status FROM verifications WHERE id = ?", vid).Scan(&st)
	if revs != 1 || logs != 1 || st != "rejected" || e.ledgerSum(a.id, "submission") != 20 {
		t.Fatalf("withdrawal: %d revocations, %d log rows, %s, tasks %d", revs, logs, st, e.ledgerSum(a.id, "submission"))
	}
	if m := e.submit(a, "anchor-lookup", 1); m != awaitingText {
		t.Fatalf("the next credit after the withdrawal: %q", m)
	}
	if p := get(t, a.c, e.srv.URL+"/account"); !strings.Contains(p, "Withdrawn: the X account was sold") {
		t.Fatal("the account does not read why")
	}
}

// The id is canonical, and only the account's own words count.
func TestXIDCanonicalAndOwnWords(t *testing.T) {
	for in, want := range map[string]string{"123": "123", "00123": "123", " 123": "", "12a": "", "0": "", "": "", "123456789012345678901": "", "0000000000000000000000123": "123", "-5": ""} {
		if got, ok := canonicalXID(in); got != want || ok != (want != "") {
			t.Errorf("canonicalXID(%q) = %q, %v", in, got, ok)
		}
	}
	e := newGateEnv(t)
	a, b := e.account("leading"), e.account("zeros")
	author := oldXID(41)
	e.postAs("410001", "first41", author, "me "+a.code, "")
	if m := e.verifyPost(a, "first41", "410001"); !strings.Contains(m, "Verified") {
		t.Fatalf("first: %q", m)
	}
	e.postAs("410002", "second41", "00"+author, "me "+b.code, "")
	if m := e.verifyPost(b, "second41", "410002"); m != xTakenText {
		t.Fatalf("the same id with leading zeros: %q", m)
	}
	// A repost of a post carrying the code, and a quote of one, verify
	// nothing: the code must be in the account's own words.
	c := e.account("reposter")
	e.postAs("410003", "reposter", oldXID(42), "RT @someone: me "+c.code, "")
	if m := e.verifyPost(c, "reposter", "410003"); !strings.Contains(m, "repost of another account's post") {
		t.Fatalf("a repost: %q", m)
	}
	e.postAs("410004", "reposter", oldXID(42), "me "+c.code, `,"retweeted_status":{"text":"x"}`)
	if m := e.verifyPost(c, "reposter", "410004"); !strings.Contains(m, "repost of another account's post") {
		t.Fatalf("a repost by its field: %q", m)
	}
	e.postAs("410005", "reposter", oldXID(42), "look at this", fmt.Sprintf(`,"quoted_tweet":{"text":"me %s"}`, c.code))
	if m := e.verifyPost(c, "reposter", "410005"); !strings.Contains(m, "code NOT found in the post") {
		t.Fatalf("a quote: %q", m)
	}
}

// Two real requests with posts of one X account, held together where the
// id has been read: one is verified and the other refused, with no row
// left behind.
func TestXIDLockUnderConcurrentRequests(t *testing.T) {
	e := newGateEnv(t)
	author := oldXID(51)
	a, b := e.account("racea"), e.account("raceb")
	e.postAs("510001", "racea51", author, "me "+a.code, "")
	e.postAs("510002", "raceb51", author, "me "+b.code, "")
	var arrived, together int32
	release := make(chan struct{})
	xVerifyHook = func() {
		if atomic.AddInt32(&arrived, 1) == 2 {
			atomic.StoreInt32(&together, 1)
			close(release)
		}
		select {
		case <-release:
		case <-time.After(time.Second):
		}
	}
	defer func() { xVerifyHook = func() {} }()
	var wg sync.WaitGroup
	msgs := make([]string, 2)
	for i, x := range []struct {
		a      *gateAcct
		handle string
		post   string
	}{{a, "racea51", "510001"}, {b, "raceb51", "510002"}} {
		wg.Add(1)
		go func(i int, a *gateAcct, handle, post string) {
			defer wg.Done()
			msgs[i] = e.verifyPost(a, handle, post)
		}(i, x.a, x.handle, x.post)
	}
	wg.Wait()
	var verified, others int64
	e.app.db.QueryRow("SELECT COUNT(*) FROM verifications WHERE x_id = ? AND status = 'verified'", author).Scan(&verified)
	e.app.db.QueryRow("SELECT COUNT(*) FROM verifications WHERE x_id = ? AND status != 'verified'", author).Scan(&others)
	if verified != 1 || others != 0 || together != 0 {
		t.Fatalf("two requests of one X account: %d verified, %d other rows, met inside the lock %v; %q", verified, others, together == 1, msgs)
	}
}

// A database where one X account vouches for two verified rows cannot take
// the index, and the start says which rows.
func TestStartRefusesTwoRowsOfOneXAccount(t *testing.T) {
	e := newGateEnv(t)
	a, b := e.account("dupa"), e.account("dupb")
	e.app.db.Exec("DROP INDEX verifications_x_id")
	for _, x := range []*gateAcct{a, b} {
		e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, x_id, created_at) VALUES (?, 'x', ?, 'verified', '777', 0)", x.id, x.email)
	}
	err := migrateXIDs(e.app.db)
	if _, ok := err.(errGuard); !ok || !strings.Contains(err.Error(), "verifications_x_id cannot be created") {
		t.Fatalf("the start over two rows of one X account: %v", err)
	}
}

// The start releases what a verification left waiting, without waiting
// for the poller's first pass.
func TestStartReleasesWaitingItems(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 0, "first-transaction")
	a := e.account("atstart")
	e.submit(a, "first-transaction", 0)
	e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'atstart_r', 'verified', 0)", a.id)
	e.app.startWaitPoller()
	deadline := time.Now().Add(5 * time.Second)
	for e.ledgerSum(a.id, "submission") == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if e.ledgerSum(a.id, "submission") != 20 {
		t.Fatal("the start did not release the waiting item")
	}
}

// The Telegram form releases the account's waiting items itself.
func TestTelegramFormReleases(t *testing.T) {
	g := newTgRig(t)
	c, code, id := g.account(t, "formrel@example.com", "10.4.2.1")
	g.app.db.Exec(`INSERT INTO submissions (user_id, task_id, txid, status, created_at)
		SELECT ?, id, 'aa', ?, 0 FROM tasks WHERE slug = 'first-transaction'`, id, statusAwaitingVerification)
	// The bot's message meets a held account: nothing is filed, and the
	// message is kept for the form.
	g.app.db.Exec("UPDATE users SET held = 1 WHERE id = ?", id)
	g.bot.send(oldTG+7, "form_tg", code, 0)
	g.poll(t)
	g.app.db.Exec("UPDATE users SET held = 0 WHERE id = ?", id)
	csrf := csrfOf(t, c, g.srv.URL+"/account")
	if m := from(t, c, "10.4.2.1", g.srv.URL+"/account/verify", url.Values{"csrf": {csrf}, "platform": {"telegram"}, "handle": {"form_tg"}}); !strings.Contains(m, "Verified") {
		t.Fatalf("the form: %q", m)
	}
	var n int
	g.app.db.QueryRow("SELECT COUNT(*) FROM ledger l JOIN submissions s ON s.id = l.ref_id WHERE l.kind = 'submission' AND s.user_id = ?", id).Scan(&n)
	if n != 1 {
		t.Fatal("the form's verification did not release the waiting item")
	}
}

// What an account with no verified social account leaves for a reviewer
// is listed apart, below the queue; security reports and verification
// requests stay in it; a held account's requests are in neither list.
func TestUnverifiedItemsShownApart(t *testing.T) {
	e := newGateEnv(t)
	desk := e.admin()
	u := e.account("newcomer")
	v := e.account("verifiedone")
	e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'v_r', 'verified', 0)", v.id)
	bug := url.Values{"surface": {"explorer"}, "title": {"Explorer page blank"}, "steps": {"s"}, "actual": {"a"}}
	e.post(u, "/bugs", bug)
	e.post(u, "/competitions/artwork-2026/enter", url.Values{"url": {"https://example.com/n.png"}})
	e.app.db.Exec("UPDATE competitions SET closes_at = ? WHERE slug = 'artwork-2026'", now()-1) // entries reach the desk once it closes
	e.post(u, "/security/report", url.Values{"title": {"Newcomer security"}, "severity": {"low"}, "body": {"b"}})
	e.post(v, "/bugs", url.Values{"surface": {"faucet"}, "title": {"Faucet answers slowly"}, "steps": {"s"}, "actual": {"a"}})
	intake(t, e.srv.URL, "10.0.0.20", "application/json", report("Wallet report with no account", ""))
	q := get(t, desk.c, e.srv.URL+"/admin/queue")
	apart := q[strings.Index(q, "data-apart"):]
	main := q[:strings.Index(q, "data-apart")]
	if !strings.Contains(q, "3 items from accounts with no verified social account, 1 of them wallet reports with no account") {
		t.Fatal("the desk does not count what is shown apart")
	}
	for _, want := range []string{"Explorer page blank", "Wallet report with no account", "https://example.com/n.png"} {
		if !strings.Contains(apart, want) || strings.Contains(main, want) {
			t.Errorf("%q is not shown apart", want)
		}
	}
	for _, want := range []string{"Newcomer security", "Faucet answers slowly"} {
		if !strings.Contains(main, want) {
			t.Errorf("%q is not in the queue", want)
		}
	}
}

// The intake's per-code allowance is counted per sending address: a
// stranger with someone's public code cannot use it up. A security report
// has the bug form's daily limit.
func TestReportAllowances(t *testing.T) {
	e := newGateEnv(t)
	victim := e.account("victim")
	for i := 0; i < 10; i++ {
		ip := fmt.Sprintf("10.0.%d.1", i/4+30) // 4 an hour from each address, under its own limit
		if s, out, _ := intake(t, e.srv.URL, ip, "application/json", report(fmt.Sprintf("stranger %d", i), victim.code)); s != 201 {
			t.Fatalf("stranger report %d: %d %v", i, s, out)
		}
	}
	if s, _, _ := intake(t, e.srv.URL, "10.0.9.9", "application/json", report("the owner's own", victim.code)); s != 201 {
		t.Fatalf("the owner, after a stranger sent 10 with the code: %d", s)
	}
	for i := 0; i < 10; i++ {
		e.post(victim, "/security/report", url.Values{"title": {fmt.Sprintf("r%d", i)}, "severity": {"low"}, "body": {fmt.Sprintf("b%d", i)}})
	}
	if m := e.post(victim, "/security/report", url.Values{"title": {"r11"}, "severity": {"low"}, "body": {"b11"}}); !strings.Contains(m, "daily limit") {
		t.Fatalf("the eleventh security report: %q", m)
	}
}

// Each sentence is true in its state.
func TestSentencesInEachState(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 1, "first-transaction")
	desk := e.admin()
	u, v := e.account("waits"), e.account("fills")
	// Evidence not arrived yet, unverified: kept, credited when it links.
	txid := e.passingTx(u, 0)
	e.ex.mu.Lock()
	body := e.ex.txs[txid]
	e.ex.mu.Unlock()
	e.ex.set(txid, strings.Replace(body, `"confirmed":true`, `"confirmed":false`, 1))
	e.post(u, "/tasks/first-transaction/submit", url.Values{"txid": {txid}})
	if p := get(t, u.c, e.srv.URL+"/tasks/first-transaction"); !strings.Contains(p, "keeps it for your account the moment it passes, to be credited when you link one social account") {
		t.Fatal("the waiting line does not say what an unverified account waits for")
	}
	// The task fills meanwhile: the waiting line says so, with no form.
	e.verifyX(v)
	e.submit(v, "first-transaction", 1)
	p := get(t, u.c, e.srv.URL+"/tasks/first-transaction")
	if !strings.Contains(p, "rewards for this task have been claimed meanwhile, so it can no longer be credited") || strings.Contains(p, "Submit evidence") {
		t.Fatal("a waiting item on a full task still promises a credit or offers the form")
	}
	// An awaiting item on a full task: the task list and home page say the rewards are claimed.
	e.autoTasks(20, 1, "anchor-lookup", "link-web-wallet")
	w := e.account("listed")
	e.submit(w, "anchor-lookup", 2)
	e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) SELECT ?, id, 'approved', 0 FROM tasks WHERE slug = 'anchor-lookup'", v.id)
	if l := get(t, w.c, e.srv.URL+"/tasks"); !strings.Contains(l, "Rewards all claimed") || strings.Contains(l, "Passed, waiting for your verification") {
		t.Fatal("the task list still shows a full task's item as waiting for verification")
	}
	e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) SELECT ?, id, 'awaiting-verification', 0 FROM tasks WHERE slug = 'link-web-wallet'", w.id)
	e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) SELECT ?, id, 'approved', 0 FROM tasks WHERE slug = 'link-web-wallet'", v.id)
	if home := get(t, w.c, e.srv.URL+"/"); !strings.Contains(home, "Rewards all claimed") || strings.Contains(home, "Passed, waiting for your verification") {
		t.Fatal("the home page still shows a full task's item as waiting for verification")
	}
	// A doubled leading @ is rejected as a handle.
	if m := e.post(w, "/account/verify", url.Values{"platform": {"reddit"}, "handle": {"@@doubleat"}}); !strings.Contains(m, "Enter the handle only") {
		t.Fatalf("a doubled @ handle: %q", m)
	}
	// A held account is not told it can submit again.
	h := e.account("heldsays")
	e.app.cfg.XBase = "http://127.0.0.1:9"
	e.verifyX(h)
	e.app.cfg.XBase = e.xBase
	var hv int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ?", h.id).Scan(&hv)
	e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", hv), url.Values{"action": {"reject"}, "note": {"no code"}})
	e.post(desk, fmt.Sprintf("/admin/users/%d/hold", h.id), url.Values{"hold": {"1"}, "note": {"one operator"}})
	if a := get(t, h.c, e.srv.URL+"/account"); strings.Contains(a, "You can submit again") {
		t.Fatal("a held account is told it can submit again")
	}
	// A verified account whose wallet link waits: the web wallet page says
	// so instead of offering a payment that is refused.
	r := newArcaRig(t)
	r.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (1, 'reddit', 'rec_r', 'verified', 0)")
	if p := get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip"); !strings.Contains(p, "Emissio's wallet pays once your") || strings.Contains(p, "Ask Emissio to pay") {
		t.Fatal("the web wallet page offers a payment before the link is approved")
	}
}

// The held filter of the verifications list is in its query.
func TestHeldVerificationsLeftOutOfTheList(t *testing.T) {
	e := newGateEnv(t)
	desk := e.admin()
	h := e.account("heldlist")
	e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'heldlist_r', 'pending', 0)", h.id)
	e.app.db.Exec("UPDATE users SET held = 1 WHERE id = ?", h.id)
	if p := get(t, desk.c, e.srv.URL+"/admin/verifications"); strings.Contains(p, "heldlist_r") {
		t.Fatal("a held account's request is listed for review")
	}
}
