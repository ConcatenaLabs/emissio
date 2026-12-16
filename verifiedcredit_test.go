package main

// Nothing is credited automatically to an account without a verified social
// account: a task submission whose check passes waits for the account's
// verification, outside the reviewer's queue, and is credited the moment a
// verification is approved, oldest first, with a capped task's places taken
// in the order credits are made. A held account adds nothing to the queue,
// and its pending items are rejected together. The day's automatic credits
// are watched by an alarm that holds nothing back. The honest path is
// credited exactly as before.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gateEnv is a server with a stand-in explorer and a stand-in X that a test
// fills as it goes.
type gateEnv struct {
	t      *testing.T
	app    *App
	srv    *httptest.Server
	ex     *switchExplorer
	xmu    sync.Mutex
	xposts map[string]string
	xBase  string // the stand-in X
	n      int
}

type gateAcct struct {
	c     *http.Client
	email string
	ip    string
	code  string
	id    int64
	csrf  string
}

func newGateEnv(t *testing.T) *gateEnv {
	app, srv, _ := newTestServer(t)
	e := &gateEnv{t: t, app: app, srv: srv, ex: &switchExplorer{txs: map[string]string{}}, xposts: map[string]string{}}
	explorer := httptest.NewServer(e.ex)
	t.Cleanup(explorer.Close)
	x := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.xmu.Lock()
		body, ok := e.xposts[r.URL.Query().Get("id")]
		e.xmu.Unlock()
		if r.URL.Path != "/tweet-result" || !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(x.Close)
	app.cfg.EsploraURL = explorer.URL
	app.cfg.PolicyAsset = policy
	app.cfg.XBase, e.xBase = x.URL, x.URL
	return e
}

// account registers an account of its own: its own browser, network
// address and account code.
func (e *gateEnv) account(name string) *gateAcct {
	return e.accountVia(name, "")
}

func (e *gateEnv) accountVia(name, referrer string) *gateAcct {
	e.n++
	a := &gateAcct{email: name + "@example.com", ip: fmt.Sprintf("10.77.%d.%d", e.n/250, e.n%250+1)}
	a.c = &http.Client{Jar: newJar(), Transport: fromIP(a.ip)}
	if referrer != "" {
		resp, err := a.c.Get(e.srv.URL + "/r/" + referrer)
		if err != nil {
			e.t.Fatal(err)
		}
		resp.Body.Close()
	}
	register(e.t, a.c, e.srv.URL, a.email)
	if err := e.app.db.QueryRow("SELECT id, claim_code FROM users WHERE email = ?", a.email).Scan(&a.id, &a.code); err != nil {
		e.t.Fatalf("register %s: %v", a.email, err)
	}
	a.csrf = csrfOf(e.t, a.c, e.srv.URL+"/account")
	return a
}

// post sends a form and gives the message the page it lands on carries.
func (e *gateEnv) post(a *gateAcct, path string, v url.Values) string {
	e.t.Helper()
	v.Set("csrf", a.csrf)
	resp, err := a.c.PostForm(e.srv.URL+path, v)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	q := resp.Request.URL.Query()
	return q.Get("e") + q.Get("m")
}

// passingTx puts on the explorer a confirmed transaction that passes the
// first-transaction check for a, funded from an address of a's own.
func (e *gateEnv) passingTx(a *gateAcct, n int) string {
	txid := fmt.Sprintf("%016x%08x%040x", a.id, n, 0)
	tag, _ := strconv.ParseInt(proofTag(a.code), 10, 64)
	fund := fmt.Sprintf("tb1qfunding%dfor%d", n, a.id)
	vin := []map[string]any{spend(strings.Repeat("e", 64), n, map[string]any{"scriptpubkey_address": fund, "value": 200000000, "asset": policy})}
	vouts := []map[string]any{vout(100000000+tag, policy, "v0_p2wpkh"), vout(41, policy, "fee")}
	e.ex.set(txid, txJSONid(txid, vin, vouts, true))
	return txid
}

func (e *gateEnv) submit(a *gateAcct, slug string, n int) string {
	return e.post(a, "/tasks/"+slug+"/submit", url.Values{"txid": {e.passingTx(a, n)}})
}

// verifyX publishes a's code from an aged X account and asks for the
// verification.
func (e *gateEnv) verifyX(a *gateAcct) string {
	old := oldXID(a.id) // an X account of its own
	id := strconv.FormatInt(900000+a.id, 10)
	e.xmu.Lock()
	e.xposts[id] = fmt.Sprintf(`{"__typename":"Tweet","text":%q,"user":{"screen_name":%q,"id_str":%q}}`, "me "+a.code, "h"+strconv.FormatInt(a.id, 10), old)
	e.xmu.Unlock()
	return e.post(a, "/account/verify", url.Values{"platform": {"x"}, "post": {"https://x.com/h" + strconv.FormatInt(a.id, 10) + "/status/" + id}})
}

// autoTasks turns the given tasks into first-transaction checks, so one
// kind of evidence passes each, with the rewards and caps given (0 keeps
// them).
func (e *gateEnv) autoTasks(reward, capN int64, slugs ...string) {
	for _, s := range slugs {
		e.app.db.Exec("UPDATE tasks SET check_kind = 'first-transaction', active = 1 WHERE slug = ?", s)
		if reward > 0 {
			e.app.db.Exec("UPDATE tasks SET reward = ? WHERE slug = ?", reward, s)
		}
		if capN > 0 {
			e.app.db.Exec("UPDATE tasks SET cap = ? WHERE slug = ?", capN, s)
		}
	}
}

func (e *gateEnv) admin() *gateAcct {
	a := e.account("desk")
	e.app.db.Exec("UPDATE users SET is_admin = 1 WHERE id = ?", a.id)
	return a
}

func (e *gateEnv) ledgerSum(userID int64, kind string) int64 {
	var s int64
	e.app.db.QueryRow("SELECT COALESCE(SUM(amount), 0) FROM ledger WHERE user_id = ? AND (? = '' OR kind = ?)", userID, kind, kind).Scan(&s)
	return s
}

func (e *gateEnv) statusOf(subID int64) (status, review string) {
	e.app.db.QueryRow("SELECT status, review_note FROM submissions WHERE id = ?", subID).Scan(&status, &review)
	return
}

func (e *gateEnv) subsOf(a *gateAcct) []int64 {
	rows, _ := e.app.db.Query("SELECT id FROM submissions WHERE user_id = ? ORDER BY id", a.id)
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		out = append(out, id)
	}
	return out
}

func (e *gateEnv) queued() int {
	subs, err := pendingSubmissions(e.app.db)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(subs)
}

// A passing submission of an account with no verified social account is
// not credited and takes no capped place; it says so with the link. Once a
// verification is approved automatically, every waiting item is credited,
// oldest first, once, and then the referral pays.
func TestUnverifiedPassWaitsThenCreditsOnVerification(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 5, "first-transaction", "anchor-lookup", "multi-asset-send")
	ref := e.account("referrer")
	e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'referrer_r', 'verified', ?)", ref.id, now())
	e.app.db.Exec("INSERT INTO ledger (user_id, amount, kind, note, created_at) VALUES (?, 60, 'adjustment', 'earned before', ?)", ref.id, now())
	a := e.accountVia("tester", ref.code)

	for i, slug := range []string{"anchor-lookup", "first-transaction", "multi-asset-send"} {
		if m := e.submit(a, slug, i); m != awaitingText {
			t.Fatalf("%s: %q", slug, m)
		}
	}
	if s := e.ledgerSum(a.id, ""); s != 0 {
		t.Fatalf("an unverified account was credited %d", s)
	}
	if e.queued() != 0 {
		t.Fatalf("the reviewer's queue holds %d", e.queued())
	}
	for _, id := range e.subsOf(a) {
		if st, _ := e.statusOf(id); st != statusAwaitingVerification {
			t.Fatalf("submission %d is %s", id, st)
		}
	}
	task, _ := taskBySlug(e.app.db, "first-transaction")
	if task.Awarded != 0 {
		t.Fatalf("a waiting item took a capped place: %d", task.Awarded)
	}
	page := get(t, a.c, e.srv.URL+"/tasks/first-transaction")
	if !strings.Contains(page, "The evidence passed. It is credited when you link one social account to this Emissio account") || !strings.Contains(page, `/account#verified">link one on your account page</a>`) {
		t.Fatal("the task page does not say what the waiting item needs")
	}
	acct := get(t, a.c, e.srv.URL+"/account")
	if strings.Count(acct, "The evidence passed. It is credited when you link one social account") != 3 {
		t.Fatal("the account page does not list each waiting item with the sentence")
	}
	if home := get(t, a.c, e.srv.URL+"/"); !strings.Contains(home, "tasks are credited once it is linked") {
		t.Fatal("the home page's step does not say it")
	}

	if m := e.verifyX(a); !strings.Contains(m, "Verified: your X account is linked") {
		t.Fatalf("verification: %q", m)
	}
	// Each waiting item once, oldest first, before the referral.
	rows, _ := e.app.db.Query("SELECT kind, ref_id, amount FROM ledger WHERE user_id = ? ORDER BY id", a.id)
	var got []string
	for rows.Next() {
		var kind string
		var ref, amt int64
		rows.Scan(&kind, &ref, &amt)
		got = append(got, fmt.Sprintf("%s:%d:%d", kind, ref, amt))
	}
	rows.Close()
	subs := e.subsOf(a)
	var vid int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ?", a.id).Scan(&vid)
	want := []string{fmt.Sprintf("verification:%d:15", vid),
		fmt.Sprintf("submission:%d:20", subs[0]), fmt.Sprintf("submission:%d:20", subs[1]), fmt.Sprintf("submission:%d:20", subs[2]),
		fmt.Sprintf("referral-welcome:%d:%d", a.id, referralBonus)}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("ledger after verification:\n got  %v\n want %v", got, want)
	}
	if e.ledgerSum(ref.id, "referral") != referralBonus {
		t.Fatal("the referrer was not paid after the credits")
	}
	for _, id := range subs {
		if st, _ := e.statusOf(id); st != "approved" {
			t.Fatalf("submission %d is %s after verification", id, st)
		}
	}
	// Again: nothing more.
	e.app.creditAwaiting(a.id)
	if s := e.ledgerSum(a.id, "submission"); s != 60 {
		t.Fatalf("credited twice: %d", s)
	}
}

// The same, when a reviewer approves the verification; and a reviewer can
// decide a waiting item by hand from the account's page.
func TestWaitingItemsCreditedWhenReviewerApprovesVerification(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 0, "first-transaction", "anchor-lookup")
	desk := e.admin()
	a := e.account("reviewed")
	b := e.account("byhand")
	e.submit(a, "first-transaction", 0)
	e.submit(a, "anchor-lookup", 1)
	e.submit(b, "first-transaction", 2)
	// X cannot be reached: the verification waits for a reviewer.
	e.app.cfg.XBase = "http://127.0.0.1:9"
	if m := e.verifyX(a); !strings.Contains(m, "A reviewer confirms it") {
		t.Fatalf("unreachable X: %q", m)
	}
	if e.ledgerSum(a.id, "") != 0 {
		t.Fatal("credited before the verification was approved")
	}
	var vid int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ?", a.id).Scan(&vid)
	// Read without its X account, the row cannot be approved until a
	// Re-check reads the post again.
	if m := e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", vid), url.Values{"action": {"approve"}}); m != errXNoID.Error() {
		t.Fatalf("an approval without the X account's id: %q", m)
	}
	e.app.cfg.XBase = e.xBase
	e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", vid), url.Values{"action": {"recheck"}})
	e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", vid), url.Values{"action": {"approve"}})
	if s := e.ledgerSum(a.id, "submission"); s != 40 {
		t.Fatalf("after the reviewer's approval the tasks credited %d, want 40", s)
	}
	// The queue shows b's item apart, as a count; a reviewer approves it
	// from b's page.
	q := get(t, desk.c, e.srv.URL+"/admin/queue")
	if !strings.Contains(q, "1 passed items wait for 1 accounts to verify") {
		t.Fatal("the desk does not count the waiting items")
	}
	bsub := e.subsOf(b)[0]
	if p := get(t, desk.c, e.srv.URL+fmt.Sprintf("/admin/users/%d", b.id)); !strings.Contains(p, fmt.Sprintf("/admin/submissions/%d/review", bsub)) {
		t.Fatal("the account page offers no decision on the waiting item")
	}
	e.post(desk, fmt.Sprintf("/admin/submissions/%d/review", bsub), url.Values{"action": {"approve"}, "back": {fmt.Sprintf("/admin/users/%d", b.id)}})
	if st, _ := e.statusOf(bsub); st != "approved" || e.ledgerSum(b.id, "submission") != 20 {
		t.Fatalf("approved by hand: %s, %d", st, e.ledgerSum(b.id, "submission"))
	}
}

// Two releases of one account's waiting items at once (two verifications
// approved together) credit each item once.
func TestWaitingItemCreditedOnce(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 0, "first-transaction", "anchor-lookup")
	a := e.account("twice")
	e.submit(a, "first-transaction", 0)
	e.submit(a, "anchor-lookup", 1)
	e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'twice_r', 'verified', ?)", a.id, now())
	var arrived, alone int32
	release := make(chan struct{})
	creditHook = func() {
		if atomic.AddInt32(&arrived, 1) == 2 {
			close(release)
		}
		select {
		case <-release:
		case <-time.After(3 * time.Second):
			atomic.AddInt32(&alone, 1)
		}
	}
	defer func() { creditHook = func() {} }()
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.app.creditAwaiting(a.id)
		}()
	}
	wg.Wait()
	if alone != 0 {
		t.Fatalf("%d credits reached the door alone: the releases did not run at once", alone)
	}
	var rows, approved int64
	e.app.db.QueryRow("SELECT COUNT(*) FROM ledger WHERE user_id = ? AND kind = 'submission'", a.id).Scan(&rows)
	e.app.db.QueryRow("SELECT COUNT(*) FROM submissions WHERE user_id = ? AND status = 'approved' AND auto = 1", a.id).Scan(&approved)
	if rows != 2 || approved != 2 || e.ledgerSum(a.id, "") != 40 {
		t.Fatalf("two releases at once: %d ledger rows, %d approved, %d SEQ", rows, approved, e.ledgerSum(a.id, ""))
	}
}

// A farm whose accounts share nothing: every account its own browser,
// network address, code and funding, each submitting every automatic task.
// The ledger gains nothing and the reviewer's queue gains nothing; the desk
// counts what waits.
func TestFarmOfUnlinkedAccountsCreditsNothing(t *testing.T) {
	e := newGateEnv(t)
	desk := e.admin()
	var slugs []string
	rows, _ := e.app.db.Query("SELECT slug FROM tasks WHERE needs_txid = 1 ORDER BY id")
	for rows.Next() {
		var s string
		rows.Scan(&s)
		slugs = append(slugs, s)
	}
	rows.Close()
	e.autoTasks(0, 0, slugs...)
	const farm = 30
	for i := 0; i < farm; i++ {
		a := e.account(fmt.Sprintf("farm%02d", i))
		for j, slug := range slugs {
			if m := e.submit(a, slug, j); m != awaitingText {
				t.Fatalf("account %d, %s: %q", i, slug, m)
			}
		}
	}
	var credited, waiting int64
	e.app.db.QueryRow("SELECT COALESCE(SUM(amount), 0) FROM ledger").Scan(&credited)
	e.app.db.QueryRow("SELECT COUNT(*) FROM submissions WHERE status = ?", statusAwaitingVerification).Scan(&waiting)
	if credited != 0 || e.queued() != 0 || waiting != int64(farm*len(slugs)) {
		t.Fatalf("farm: ledger %d, queue %d, waiting %d of %d", credited, e.queued(), waiting, farm*len(slugs))
	}
	q := get(t, desk.c, e.srv.URL+"/admin/queue")
	if !strings.Contains(q, fmt.Sprintf("%d passed items wait for %d accounts to verify", farm*len(slugs), farm)) {
		t.Fatal("the desk's count of waiting items is wrong")
	}
	if !strings.Contains(q, "Nothing waiting.") {
		t.Fatal("the ordinary queue is not empty")
	}
	t.Logf("farm: %d accounts x %d automatic tasks = %d passed submissions; ledger %d, queue %d", farm, len(slugs), waiting, credited, e.queued())
}

// A cap of 2 and three accounts whose items wait: places go in the order
// credits are made, and two accounts verifying at once cannot both take the
// last place.
func TestCapPlacesTakenWhenCredited(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 2, "first-transaction")
	accts := []*gateAcct{e.account("c1"), e.account("c2"), e.account("c3")}
	for i, a := range accts {
		e.submit(a, "first-transaction", i)
	}
	task, _ := taskBySlug(e.app.db, "first-transaction")
	if task.Awarded != 0 {
		t.Fatalf("places taken before any credit: %d", task.Awarded)
	}
	// The third to submit verifies first and takes a place.
	e.verifyX(accts[2])
	if e.ledgerSum(accts[2].id, "submission") != 20 {
		t.Fatal("the first to verify was not credited")
	}
	// The other two verify at once; both credits are held at the door of
	// their transactions until both have arrived.
	var arrived, alone int32
	release := make(chan struct{})
	creditHook = func() {
		if atomic.AddInt32(&arrived, 1) == 2 {
			close(release)
		}
		select {
		case <-release:
		case <-time.After(3 * time.Second):
			atomic.AddInt32(&alone, 1)
		}
	}
	defer func() { creditHook = func() {} }()
	var wg sync.WaitGroup
	for _, a := range accts[:2] {
		wg.Add(1)
		go func(a *gateAcct) {
			defer wg.Done()
			e.verifyX(a)
		}(a)
	}
	wg.Wait()
	if arrived != 2 || alone != 0 {
		t.Fatalf("%d credits reached the door, %d of them alone; want 2 together", arrived, alone)
	}
	var approved int64
	e.app.db.QueryRow("SELECT COUNT(*) FROM submissions WHERE task_id = ? AND status = 'approved'", task.ID).Scan(&approved)
	if approved != 2 {
		t.Fatalf("the cap of 2 gave %d places", approved)
	}
	var told int
	for _, a := range accts[:2] {
		if st, note := e.statusOf(e.subsOf(a)[0]); st == "rejected" && note == capFullText {
			told++
			if e.ledgerSum(a.id, "submission") != 0 {
				t.Fatal("the account told the cap filled was credited")
			}
			if p := get(t, a.c, e.srv.URL+"/account"); !strings.Contains(p, capFullText) {
				t.Fatal("the account page does not say the cap filled")
			}
		}
	}
	if told != 1 {
		t.Fatalf("%d accounts were told the cap filled, want 1", told)
	}
}

// A held account adds nothing: its submission and verification request are
// refused with the sentence. Its items filed before the hold are counted
// apart, and one action rejects exactly them, logging each.
func TestHeldAccountAddsNothingAndBulkRejection(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(20, 0, "first-transaction", "anchor-lookup")
	desk := e.admin()
	h1, h2 := e.account("held1"), e.account("held2")
	o1 := e.account("other1")
	// Items filed before the hold: waiting for verification, and a
	// verification that waits for a reviewer (X unreachable).
	e.submit(h1, "first-transaction", 0)
	e.submit(h2, "first-transaction", 1)
	e.submit(h2, "anchor-lookup", 2)
	e.app.cfg.XBase = "http://127.0.0.1:9"
	e.verifyX(h2)
	e.verifyX(o1) // an ordinary account's verification for a reviewer
	for _, h := range []*gateAcct{h1, h2} {
		e.post(desk, fmt.Sprintf("/admin/users/%d/hold", h.id), url.Values{"hold": {"1"}, "note": {"one operator"}})
	}
	var before int64
	e.app.db.QueryRow("SELECT (SELECT COUNT(*) FROM submissions) + (SELECT COUNT(*) FROM verifications)").Scan(&before)
	if m := e.submit(h1, "anchor-lookup", 3); m != heldText {
		t.Fatalf("held submission: %q", m)
	}
	if m := e.verifyX(h1); m != heldText {
		t.Fatalf("held verification: %q", m)
	}
	var after int64
	e.app.db.QueryRow("SELECT (SELECT COUNT(*) FROM submissions) + (SELECT COUNT(*) FROM verifications)").Scan(&after)
	if after != before {
		t.Fatalf("a held account added %d rows", after-before)
	}
	q := get(t, desk.c, e.srv.URL+"/admin/queue")
	if !strings.Contains(q, "3 submissions and 1 verification requests of 2 held accounts") || !strings.Contains(q, "Reject all 4 items of held accounts") {
		t.Fatal("the desk does not count the held accounts' items apart")
	}
	if strings.Contains(q, "X h"+strconv.FormatInt(h2.id, 10)) || !strings.Contains(q, "X h"+strconv.FormatInt(o1.id, 10)) {
		t.Fatal("the ordinary queue lists a held account's verification, or misses the ordinary one")
	}
	// The set the desk showed is the set rejected: one that has changed
	// since rejects nothing.
	seen := heldForm(t, q)
	e.post(desk, fmt.Sprintf("/admin/users/%d/hold", h1.id), url.Values{"hold": {"0"}})
	if m := e.post(desk, "/admin/queue/reject-held", seen); !strings.Contains(m, "nothing was rejected") {
		t.Fatalf("a changed set: %q", m)
	}
	e.post(desk, fmt.Sprintf("/admin/users/%d/hold", h1.id), url.Values{"hold": {"1"}, "note": {"one operator"}})
	seen = heldForm(t, get(t, desk.c, e.srv.URL+"/admin/queue"))
	// An item filed after the desk was shown is not in what it showed: it
	// neither stops the rejection nor is taken by it.
	e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'late_r', 'pending', ?)", h1.id, now())
	if m := e.post(desk, "/admin/queue/reject-held", seen); m != "Rejected 4 pending items of 2 held accounts." {
		t.Fatalf("bulk rejection: %q", m)
	}
	var late int64
	e.app.db.QueryRow("SELECT COUNT(*) FROM verifications WHERE user_id = ? AND handle = 'late_r' AND status = 'pending'", h1.id).Scan(&late)
	if late != 1 {
		t.Fatal("an item filed after the desk was shown was rejected")
	}
	var rejSubs, rejVerifs, logs, live int64
	e.app.db.QueryRow("SELECT COUNT(*) FROM submissions WHERE status = 'rejected' AND review_note = ? AND user_id IN (?, ?)", heldRejectNote, h1.id, h2.id).Scan(&rejSubs)
	e.app.db.QueryRow("SELECT COUNT(*) FROM verifications WHERE status = 'rejected' AND review_note = ? AND user_id = ?", heldRejectNote, h2.id).Scan(&rejVerifs)
	e.app.db.QueryRow("SELECT COUNT(*) FROM admin_log WHERE action LIKE 'reject-held-%' AND admin_id = ? AND ref_id > 0", desk.id).Scan(&logs)
	e.app.db.QueryRow("SELECT COUNT(*) FROM verifications WHERE user_id = ? AND status = 'pending'", o1.id).Scan(&live)
	if rejSubs != 3 || rejVerifs != 1 || logs != 4 || live != 1 {
		t.Fatalf("bulk rejection: %d submissions, %d verifications, %d log rows, other account's pending %d", rejSubs, rejVerifs, logs, live)
	}
	if p := get(t, h2.c, e.srv.URL+"/account"); !strings.Contains(p, heldRejectNote) {
		t.Fatal("the held account does not see why")
	}
}

// heldForm reads the bulk rejection's fields off the desk.
func heldForm(t *testing.T, page string) url.Values {
	t.Helper()
	v := url.Values{}
	for _, k := range []string{"maxsub", "maxverif", "set"} {
		m := regexp.MustCompile(`name="` + k + `" value="([0-9a-f]+)"`).FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("the desk shows no %s", k)
		}
		v.Set(k, m[1])
	}
	return v
}

// No total of a day's credits holds a credit back. Past the alarm, the desk
// says so; credits made after it are credited as before; a revoked credit
// no longer counts; 0 means no alarm.
func TestDailyAutomaticAlarm(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(10, 0, "first-transaction", "anchor-lookup", "multi-asset-send")
	desk := e.admin()
	e.app.cfg.AutoDailyAlarm = 30
	a := e.account("alarm")
	if m := e.verifyX(a); !strings.Contains(m, "Verified") { // 15
		t.Fatalf("verify: %q", m)
	}
	for i, slug := range []string{"first-transaction", "anchor-lookup", "multi-asset-send"} { // 25, 35, 45
		if m := e.submit(a, slug, i); !strings.HasPrefix(m, "Checked and credited") {
			t.Fatalf("%s past the alarm: %q", slug, m)
		}
	}
	line := "Automatic credits today (UTC) stand at 45 SEQ, past the alarm of 30 SEQ."
	q := get(t, desk.c, e.srv.URL+"/admin/queue")
	if !strings.Contains(q, line) || e.queued() != 0 {
		t.Fatalf("past the alarm: the desk line is missing, or the queue holds %d", e.queued())
	}
	if !strings.Contains(q, "Automatic credits, last 7 days: 45 SEQ") || !strings.Contains(q, fmt.Sprintf(`#%d</a></td><td>4</td><td class="amount">45`, a.id)) {
		t.Fatal("the panel does not show who took the automatic credits")
	}
	// Two revoked: what still stands is 25, under the alarm.
	for _, id := range e.subsOf(a)[:2] {
		e.post(desk, fmt.Sprintf("/admin/submissions/%d/revoke", id), url.Values{"note": {"farmed evidence"}})
	}
	if q := get(t, desk.c, e.srv.URL+"/admin/queue"); strings.Contains(q, "past the alarm") {
		t.Fatal("revoked credits still count toward the alarm")
	}
	e.app.cfg.AutoDailyAlarm = 1
	if q := get(t, desk.c, e.srv.URL+"/admin/queue"); !strings.Contains(q, "past the alarm of 1 SEQ") {
		t.Fatal("the alarm does not follow its setting")
	}
	e.app.cfg.AutoDailyAlarm = 0
	if q := get(t, desk.c, e.srv.URL+"/admin/queue"); strings.Contains(q, "past the alarm") {
		t.Fatal("an alarm of 0 still raises")
	}
}

// The honest path, never interrupted: register, verify, submit. Each
// credit is made at once, and the ledger rows are those main makes for the
// same steps (main's rows, read off a run of this test's steps on main).
func TestHonestPathCreditedAsOnMain(t *testing.T) {
	e := newGateEnv(t)
	e.autoTasks(0, 0, "first-transaction", "anchor-lookup")
	a := e.account("honest")
	if m := e.verifyX(a); !strings.Contains(m, "Verified: your X account is linked, and 15 SEQ is in your ledger") {
		t.Fatalf("verify: %q", m)
	}
	if m := e.submit(a, "first-transaction", 0); m != "Checked and credited: 10 SEQ is in your ledger." {
		t.Fatalf("first: %q", m)
	}
	if m := e.submit(a, "anchor-lookup", 1); m != "Checked and credited: 10 SEQ is in your ledger." {
		t.Fatalf("second: %q", m)
	}
	if got, want := honestLedger(e.app, a.id), mainHonestLedger; got != want {
		t.Fatalf("ledger differs from main's:\n got  %s\n want %s", got, want)
	}
}

// mainHonestLedger is what main's ledger holds after the honest path's
// steps (user, amount, kind, ref, note per row).
const mainHonestLedger = "1|15|verification|1|Verified X account; 1|10|submission|1|Task: Make your first testnet transaction; 1|10|submission|2|Task: Find the Bitcoin anchor of your transaction"

func honestLedger(app *App, userID int64) string {
	rows, _ := app.db.Query("SELECT user_id, amount, kind, ref_id, note FROM ledger WHERE user_id = ? ORDER BY id", userID)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u, amt, ref int64
		var kind, note string
		rows.Scan(&u, &amt, &kind, &ref, &note)
		out = append(out, fmt.Sprintf("%d|%d|%s|%d|%s", u, amt, kind, ref, note))
	}
	return strings.Join(out, "; ")
}

// everyAccountVerified gives every account of this test's database,
// present and future, a verified social account: the precondition of an
// automatic credit, for a test whose subject is something else.
func everyAccountVerified(t *testing.T, app *App) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO verifications (user_id, platform, handle, status, created_at)
			SELECT id, 'reddit', 'pre' || id, 'verified', 0 FROM users`,
		`CREATE TRIGGER IF NOT EXISTS test_every_account_verified AFTER INSERT ON users BEGIN
			INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (NEW.id, 'reddit', 'pre' || NEW.id, 'verified', 0);
		END`,
	} {
		if _, err := app.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// everyAccountMayDrawOnWallets gives every account of this test's
// database, present and future, a verified social account and an approved
// wallet link: what Emissio's wallets ask before they pay, for a test whose
// subject is the payment.
func everyAccountMayDrawOnWallets(t *testing.T, app *App) {
	t.Helper()
	everyAccountVerified(t, app)
	for _, q := range []string{
		`INSERT INTO submissions (user_id, task_id, status, created_at, reviewed_at)
			SELECT u.id, t.id, 'approved', 0, 0 FROM users u, tasks t WHERE t.check_kind = 'wallet-link'`,
		`CREATE TRIGGER IF NOT EXISTS test_every_wallet_link_approved AFTER INSERT ON users BEGIN
			INSERT INTO submissions (user_id, task_id, status, created_at, reviewed_at)
				SELECT NEW.id, id, 'approved', 0, 0 FROM tasks WHERE check_kind = 'wallet-link';
		END`,
	} {
		if _, err := app.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}
