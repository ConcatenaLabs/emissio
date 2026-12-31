package main

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T) (*App, *httptest.Server, *http.Client) {
	t.Helper()
	db := mustOpenDB(filepath.Join(t.TempDir(), "test.db"))
	t.Cleanup(func() { db.Close() })
	seedDB(db)
	app := NewApp(Config{BasePath: "", EsploraURL: "",
		RedditBase: "http://127.0.0.1:9", TelegramBase: "http://127.0.0.1:9", XBase: "http://127.0.0.1:9"}, db)
	srv := httptest.NewServer(app.routes())
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	return app, srv, client
}

func get(t *testing.T, c *http.Client, url string) string {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: %d", url, resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`)

func csrfOf(t *testing.T, c *http.Client, pageURL string) string {
	t.Helper()
	body := get(t, c, pageURL)
	m := csrfRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no csrf token on %s", pageURL)
	}
	return m[1]
}

func TestUserFlow(t *testing.T) {
	app, srv, client := newTestServer(t)

	// Public pages render.
	for _, p := range []string{"/", "/tasks", "/tasks/first-transaction", "/competitions",
		"/competitions/artwork-2026", "/security", "/guide", "/rules", "/login", "/register"} {
		body := get(t, client, srv.URL+p)
		if strings.Contains(body, "Something went wrong") {
			t.Fatalf("page %s errored", p)
		}
		// A render error truncates the body mid-template.
		if !strings.Contains(body, "</html>") {
			t.Fatalf("page %s truncated (template error)", p)
		}
	}

	// Register.
	resp, err := client.PostForm(srv.URL+"/register", url.Values{
		"email": {"tester@example.com"}, "password": {"a-long-password"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	acct := get(t, client, srv.URL+"/account")
	if !strings.Contains(acct, "Account code") || !strings.Contains(acct, "/r/") {
		t.Fatal("account page missing account code or referral link after registration")
	}

	// Save a valid mainnet address; then a testnet one, which must be refused.
	csrf := csrfOf(t, client, srv.URL+"/account")
	client.PostForm(srv.URL+"/account/address", url.Values{
		"csrf": {csrf}, "address": {"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"},
	})
	acct = get(t, client, srv.URL+"/account")
	if !strings.Contains(acct, "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4") {
		t.Fatal("valid address not saved")
	}
	client.PostForm(srv.URL+"/account/address", url.Values{
		"csrf": {csrf}, "address": {"tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"},
	})
	acct = get(t, client, srv.URL+"/account")
	if !strings.Contains(acct, "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4") {
		t.Fatal("testnet address overwrote the valid one")
	}

	// Submit task evidence (no explorer configured: chain note is advisory).
	txid := strings.Repeat("ab", 32)
	client.PostForm(srv.URL+"/tasks/first-transaction/submit", url.Values{
		"csrf": {csrf}, "txid": {txid}, "notes": {"claim code test"},
	})
	taskPage := get(t, client, srv.URL+"/tasks/first-transaction")
	if !strings.Contains(taskPage, "pending") {
		t.Fatal("submission not recorded as pending")
	}

	// A second submission for the same task must be refused.
	client.PostForm(srv.URL+"/tasks/first-transaction/submit", url.Values{
		"csrf": {csrf}, "txid": {txid},
	})
	var n int
	app.db.QueryRow("SELECT COUNT(*) FROM submissions").Scan(&n)
	if n != 1 {
		t.Fatalf("expected 1 submission, got %d", n)
	}

	// CSRF: a POST without the token must not create anything.
	client.PostForm(srv.URL+"/security/report", url.Values{
		"title": {"x"}, "severity": {"low"}, "body": {"y"},
	})
	app.db.QueryRow("SELECT COUNT(*) FROM reports").Scan(&n)
	if n != 0 {
		t.Fatal("report created without csrf token")
	}

	// Admin approves the submission and the ledger credits once.
	app.db.Exec("UPDATE users SET is_admin = 1 WHERE email = 'tester@example.com'")
	adminPage := get(t, client, srv.URL+"/admin/submissions")
	if !strings.Contains(adminPage, txid) {
		t.Fatal("pending submission not on admin queue")
	}
	client.PostForm(srv.URL+"/admin/submissions/1/review", url.Values{
		"csrf": {csrf}, "action": {"approve"},
	})
	var bal int64
	app.db.QueryRow("SELECT SUM(amount) FROM ledger WHERE user_id = 1").Scan(&bal)
	if bal != 10 {
		t.Fatalf("expected balance 10 after approval, got %d", bal)
	}
	// Second approval attempt must fail (already reviewed).
	client.PostForm(srv.URL+"/admin/submissions/1/review", url.Values{
		"csrf": {csrf}, "action": {"approve"},
	})
	app.db.QueryRow("SELECT SUM(amount) FROM ledger WHERE user_id = 1").Scan(&bal)
	if bal != 10 {
		t.Fatalf("double credit: balance %d", bal)
	}

	// Competition entry.
	client.PostForm(srv.URL+"/competitions/artwork-2026/enter", url.Values{
		"csrf": {csrf}, "url": {"https://example.com/art.png"}, "notes": {"my entry"},
	})
	app.db.QueryRow("SELECT COUNT(*) FROM entries").Scan(&n)
	if n != 1 {
		t.Fatal("entry not saved")
	}

	// Security report with csrf.
	client.PostForm(srv.URL+"/security/report", url.Values{
		"csrf": {csrf}, "title": {"Test bug"}, "severity": {"medium"}, "body": {"details"},
	})
	app.db.QueryRow("SELECT COUNT(*) FROM reports").Scan(&n)
	if n != 1 {
		t.Fatal("report not saved")
	}

	// Every admin page renders completely.
	for _, p := range []string{"/admin", "/admin/submissions", "/admin/tasks", "/admin/competitions",
		"/admin/competitions/artwork-2026", "/admin/reports", "/admin/reports/1", "/admin/users"} {
		body := get(t, client, srv.URL+p)
		if !strings.Contains(body, "</html>") {
			t.Fatalf("admin page %s truncated (template error)", p)
		}
	}

	// Accept the security report with an award; ledger credits once.
	client.PostForm(srv.URL+"/admin/reports/1/review", url.Values{
		"csrf": {csrf}, "status": {"accepted"}, "award": {"1000"}, "note": {"confirmed"},
	})
	app.db.QueryRow("SELECT SUM(amount) FROM ledger WHERE user_id = 1").Scan(&bal)
	if bal != 1010 {
		t.Fatalf("expected balance 1010 after report award, got %d", bal)
	}

	// Award the competition entry a place.
	client.PostForm(srv.URL+"/admin/competitions/artwork-2026/award", url.Values{
		"csrf": {csrf}, "entry": {"1"}, "place": {"1"},
	})
	app.db.QueryRow("SELECT SUM(amount) FROM ledger WHERE user_id = 1").Scan(&bal)
	if bal != 3010 {
		t.Fatalf("expected balance 3010 after prize, got %d", bal)
	}

	// Allocation export includes the user.
	csv := get(t, client, srv.URL+"/admin/allocations.csv")
	if !strings.Contains(csv, "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4") || !strings.Contains(csv, ",3010") {
		t.Fatalf("allocation csv wrong:\n%s", csv)
	}
}

func TestReferrals(t *testing.T) {
	app, srv, referrer := newTestServer(t)

	// Referrer registers.
	referrer.PostForm(srv.URL+"/register", url.Values{
		"email": {"referrer@example.com"}, "password": {"a-long-password"},
	})
	var refCode string
	if err := app.db.QueryRow("SELECT claim_code FROM users WHERE email = 'referrer@example.com'").Scan(&refCode); err != nil {
		t.Fatal(err)
	}

	// Referee follows the referral link, then registers.
	jar2, _ := cookiejar.New(nil)
	// On a network of its own: two accounts on one address share a
	// signal, which sends their referral to a reviewer (referrals_test).
	referee := &http.Client{Jar: jar2, Transport: fromIP("10.20.0.2")}
	get(t, referee, srv.URL+"/r/"+refCode) // follows redirect to /register
	referee.PostForm(srv.URL+"/register", url.Values{
		"email": {"referee@example.com"}, "password": {"a-long-password"},
	})
	var referredBy int64
	if err := app.db.QueryRow("SELECT referred_by FROM users WHERE email = 'referee@example.com'").Scan(&referredBy); err != nil {
		t.Fatal(err)
	}
	if referredBy != 1 {
		t.Fatalf("referred_by = %d, want 1", referredBy)
	}

	// Promote the referrer to admin so it can make adjustments.
	app.db.Exec("UPDATE users SET is_admin = 1 WHERE id = 1")
	csrf := csrfOf(t, referrer, srv.URL+"/account")

	// Referrer reaches the threshold: no bonus yet (referee has not).
	referrer.PostForm(srv.URL+"/admin/adjust", url.Values{
		"csrf": {csrf}, "user": {"1"}, "amount": {"50"}, "note": {"test credit"},
	})
	var bonuses int64
	app.db.QueryRow("SELECT COUNT(*) FROM ledger WHERE kind IN ('referral','referral-welcome')").Scan(&bonuses)
	if bonuses != 0 {
		t.Fatalf("bonus paid before referee qualified")
	}

	// Referee crosses the threshold too, but neither side is verified yet:
	// still no bonus (verification is required for referral rewards).
	referrer.PostForm(srv.URL+"/admin/adjust", url.Values{
		"csrf": {csrf}, "user": {"2"}, "amount": {"50"}, "note": {"test credit"},
	})
	app.db.QueryRow("SELECT COUNT(*) FROM ledger WHERE kind IN ('referral','referral-welcome')").Scan(&bonuses)
	if bonuses != 0 {
		t.Fatalf("bonus paid without verified accounts")
	}

	// Referrer verifies: still no bonus (referee unverified).
	app.db.Exec("INSERT INTO verifications (user_id, platform, handle, created_at) VALUES (1,'reddit','ref_old',0)")
	referrer.PostForm(srv.URL+"/admin/verifications/1/review", url.Values{
		"csrf": {csrf}, "action": {"approve"},
	})
	app.db.QueryRow("SELECT COUNT(*) FROM ledger WHERE kind IN ('referral','referral-welcome')").Scan(&bonuses)
	if bonuses != 0 {
		t.Fatalf("bonus paid with only one side verified")
	}

	// Referee verifies: both sides now qualify and the bonus pays once.
	app.db.Exec("INSERT INTO verifications (user_id, platform, handle, created_at) VALUES (2,'reddit','fee_old',0)")
	referrer.PostForm(srv.URL+"/admin/verifications/2/review", url.Values{
		"csrf": {csrf}, "action": {"approve"},
	})
	var refBal, refereeBal int64
	app.db.QueryRow("SELECT SUM(amount) FROM ledger WHERE user_id = 1").Scan(&refBal)
	app.db.QueryRow("SELECT SUM(amount) FROM ledger WHERE user_id = 2").Scan(&refereeBal)
	want := 50 + verificationBonus + referralBonus
	if refBal != want || refereeBal != want {
		t.Fatalf("balances after qualification: referrer %d, referee %d, want %d", refBal, refereeBal, want)
	}

	// Another credit must not pay the same referral twice.
	referrer.PostForm(srv.URL+"/admin/adjust", url.Values{
		"csrf": {csrf}, "user": {"2"}, "amount": {"5"}, "note": {"more"},
	})
	app.db.QueryRow("SELECT COUNT(*) FROM ledger WHERE kind IN ('referral','referral-welcome')").Scan(&bonuses)
	if bonuses != 2 {
		t.Fatalf("expected 2 referral ledger rows, got %d", bonuses)
	}

	// Self-referral is ignored: a fresh client using its own future code
	// cannot exist, but a referral cookie pointing at the new account itself
	// must not link. Covered implicitly by attachReferrer's id check.
}

func TestVerifications(t *testing.T) {
	app, srv, alice := newTestServer(t)
	alice.PostForm(srv.URL+"/register", url.Values{
		"email": {"alice@example.com"}, "password": {"a-long-password"},
	})
	csrfA := csrfOf(t, alice, srv.URL+"/account")

	// Request a Reddit verification (checker unreachable in tests: advisory only).
	alice.PostForm(srv.URL+"/account/verify", url.Values{
		"csrf": {csrfA}, "platform": {"reddit"}, "handle": {"@Old_Account"},
	})
	var n int
	app.db.QueryRow("SELECT COUNT(*) FROM verifications WHERE handle = 'old_account' AND status = 'pending'").Scan(&n)
	if n != 1 {
		t.Fatalf("verification not recorded, got %d", n)
	}
	// Second request for the same platform is refused while one is live.
	alice.PostForm(srv.URL+"/account/verify", url.Values{
		"csrf": {csrfA}, "platform": {"reddit"}, "handle": {"other_name"},
	})
	app.db.QueryRow("SELECT COUNT(*) FROM verifications").Scan(&n)
	if n != 1 {
		t.Fatalf("expected 1 verification, got %d", n)
	}
	// Unknown platform is refused.
	alice.PostForm(srv.URL+"/account/verify", url.Values{
		"csrf": {csrfA}, "platform": {"myspace"}, "handle": {"whatever"},
	})
	app.db.QueryRow("SELECT COUNT(*) FROM verifications").Scan(&n)
	if n != 1 {
		t.Fatalf("unknown platform accepted")
	}
	// X takes a post link; the handle is derived from it and stored lowercase.
	alice.PostForm(srv.URL+"/account/verify", url.Values{
		"csrf": {csrfA}, "platform": {"x"}, "post": {"https://twitter.com/Alice_X/status/1234567890?s=20"},
	})
	var handle, evidence string
	if err := app.db.QueryRow("SELECT handle, evidence FROM verifications WHERE platform = 'x'").Scan(&handle, &evidence); err != nil {
		t.Fatalf("x verification not recorded: %v", err)
	}
	if handle != "alice_x" || evidence != "https://x.com/Alice_X/status/1234567890" {
		t.Fatalf("x verification stored %q %q", handle, evidence)
	}
	// A bare handle, or a link that is not a post, is refused for X.
	jarC, _ := cookiejar.New(nil)
	carol := &http.Client{Jar: jarC}
	carol.PostForm(srv.URL+"/register", url.Values{
		"email": {"carol@example.com"}, "password": {"a-long-password"},
	})
	csrfC := csrfOf(t, carol, srv.URL+"/account")
	for _, bad := range []string{"@alice_x", "https://x.com/alice_x"} {
		carol.PostForm(srv.URL+"/account/verify", url.Values{
			"csrf": {csrfC}, "platform": {"x"}, "post": {bad},
		})
	}
	app.db.QueryRow("SELECT COUNT(*) FROM verifications WHERE platform = 'x'").Scan(&n)
	if n != 1 {
		t.Fatalf("bad x evidence accepted, got %d", n)
	}
	// The same post under another handle in the link is recorded but flagged.
	carol.PostForm(srv.URL+"/account/verify", url.Values{
		"csrf": {csrfC}, "platform": {"x"}, "post": {"https://x.com/carol_x/status/1234567890"},
	})
	var note string
	app.db.QueryRow("SELECT check_note FROM verifications WHERE platform = 'x' AND handle = 'carol_x'").Scan(&note)
	if !strings.HasPrefix(note, "WARNING: this post is already attached") {
		t.Fatalf("reused post not flagged: %q", note)
	}

	// Approve: bonus lands once.
	app.db.Exec("UPDATE users SET is_admin = 1 WHERE id = 1")
	alice.PostForm(srv.URL+"/admin/verifications/1/review", url.Values{
		"csrf": {csrfA}, "action": {"approve"},
	})
	var bal int64
	app.db.QueryRow("SELECT SUM(amount) FROM ledger WHERE user_id = 1").Scan(&bal)
	if bal != verificationBonus {
		t.Fatalf("balance after verification: %d", bal)
	}
	alice.PostForm(srv.URL+"/admin/verifications/1/review", url.Values{
		"csrf": {csrfA}, "action": {"approve"},
	})
	app.db.QueryRow("SELECT SUM(amount) FROM ledger WHERE user_id = 1").Scan(&bal)
	if bal != verificationBonus {
		t.Fatalf("double credit on verification: %d", bal)
	}

	// The same social account cannot vouch for a second Emissio account.
	jar2, _ := cookiejar.New(nil)
	bob := &http.Client{Jar: jar2}
	bob.PostForm(srv.URL+"/register", url.Values{
		"email": {"bob@example.com"}, "password": {"a-long-password"},
	})
	csrfB := csrfOf(t, bob, srv.URL+"/account")
	bob.PostForm(srv.URL+"/account/verify", url.Values{
		"csrf": {csrfB}, "platform": {"reddit"}, "handle": {"old_account"},
	})
	app.db.QueryRow("SELECT COUNT(*) FROM verifications WHERE platform = 'reddit'").Scan(&n)
	if n != 1 {
		t.Fatalf("recycled social account accepted: %d verifications", n)
	}
}

func TestTelegramAgeEstimate(t *testing.T) {
	// An ID from early 2016 must estimate to roughly that era and pass the
	// two-year minimum by a wide margin.
	created, weak := tgEstimateCreation(150_000_000)
	if weak {
		t.Fatal("mid-range id flagged as beyond anchors")
	}
	if created.Year() < 2015 || created.Year() > 2017 {
		t.Fatalf("id 150M estimated to %s, want ~2016", created.Format("Jan 2006"))
	}
	first, last := tgAnchors[0], tgAnchors[len(tgAnchors)-1]
	for _, id := range []int64{1000, first.ID} {
		if created, weak := tgEstimateCreation(id); created.UnixMilli() != first.MS || weak {
			t.Errorf("id %d: got %v, weak=%t, want first anchor and weak=false", id, created, weak)
		}
	}
	for _, id := range []int64{last.ID, 9_000_000_000} {
		if created, weak := tgEstimateCreation(id); created.UnixMilli() != last.MS || !weak {
			t.Errorf("id %d: got %v, weak=%t, want last anchor and weak=true", id, created, weak)
		}
	}
	// Anchors must be sorted for interpolation.
	for i := 1; i < len(tgAnchors); i++ {
		prev, cur := tgAnchors[i-1], tgAnchors[i]
		if cur.ID <= prev.ID || (prev.ID >= 1_974_255_900 && cur.MS <= prev.MS) {
			t.Fatalf("anchors out of order at %d: %v then %v", i, prev, cur)
		}
	}
}

func TestTelegramRecentAgeEstimates(t *testing.T) {
	at := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		id   int64
		year int
		old  bool
	}{
		{5_500_000_000, 2022, true},
		{5_520_018_289, 2022, true},
		{6_200_000_000, 2023, true},
		{7_200_000_000, 2024, true},
		{7_550_000_000, 2025, false},
	} {
		created, weak := tgEstimateCreation(tc.id)
		created = created.UTC()
		if weak || created.Year() != tc.year || (tc.year == 2025 && created.Month() > time.March) {
			t.Errorf("id %d: got %v, weak=%t, want %d and weak=false", tc.id, created, weak, tc.year)
		}
		if got := oldEnough(created, at); got != tc.old {
			t.Errorf("id %d: oldEnough on %v = %t, want %t", tc.id, at, got, tc.old)
		}
	}
}

func TestTelegramBeyondAnchorReview(t *testing.T) {
	setTelegramReviewTime(t)
	g := newTgRig(t)
	_, code, _ := g.account(t, "review@example.com", "10.3.0.15")
	g.bot.send(9_000_000_000, "review_tg", code, 0)
	g.poll(t)
	if got := g.app.checkTelegramBot("review_tg", code); got.Verdict != vReview {
		t.Fatalf("expected manual review for id beyond last anchor, got %+v", got)
	}
}

func TestDuplicateTxidRejected(t *testing.T) {
	app, srv, alice := newTestServer(t)
	alice.PostForm(srv.URL+"/register", url.Values{
		"email": {"alice@example.com"}, "password": {"a-long-password"},
	})
	csrfA := csrfOf(t, alice, srv.URL+"/account")
	txid := strings.Repeat("ef", 32)
	alice.PostForm(srv.URL+"/tasks/first-transaction/submit", url.Values{
		"csrf": {csrfA}, "txid": {txid},
	})

	jar2, _ := cookiejar.New(nil)
	bob := &http.Client{Jar: jar2}
	bob.PostForm(srv.URL+"/register", url.Values{
		"email": {"bob@example.com"}, "password": {"a-long-password"},
	})
	csrfB := csrfOf(t, bob, srv.URL+"/account")
	bob.PostForm(srv.URL+"/tasks/first-transaction/submit", url.Values{
		"csrf": {csrfB}, "txid": {txid},
	})
	var n int
	app.db.QueryRow("SELECT COUNT(*) FROM submissions").Scan(&n)
	if n != 1 {
		t.Fatalf("recycled txid accepted: %d submissions", n)
	}
}

// A refused submission keeps its txid in the form, and no refusal suggests
// asking a reviewer.
func TestRefusalKeepsTxid(t *testing.T) {
	app, srv, client := newTestServer(t)
	txid := strings.Repeat("cd", 32)
	explorer := fakeExplorer(t, map[string]string{
		txid: txJSONid(txid, []map[string]any{{"is_coinbase": false}}, []map[string]any{vout(100000000, policy, "v0_p2wpkh")}, true),
	}, nil, nil)
	defer explorer.Close()
	app.cfg.EsploraURL = explorer.URL
	client.PostForm(srv.URL+"/register", url.Values{"email": {"eve@example.com"}, "password": {"a-long-password"}})
	csrf := csrfOf(t, client, srv.URL+"/account")
	resp, err := client.PostForm(srv.URL+"/tasks/first-transaction/submit", url.Values{"csrf": {csrf}, "txid": {txid}})
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(resp)
	q := resp.Request.URL.Query()
	if q.Get("txid") != txid || !strings.Contains(page, `value="`+txid+`"`) {
		t.Fatalf("the refused txid is not back in the form: %s", resp.Request.URL)
	}
	if e := q.Get("e"); !strings.Contains(e, "NOT found") || strings.Contains(e, "reviewer") {
		t.Fatalf("refusal: %q", e)
	}
}

func TestBasePath(t *testing.T) {
	db := mustOpenDB(filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	seedDB(db)
	app := NewApp(Config{BasePath: "/emissio"}, db)
	srv := httptest.NewServer(app.routes())
	defer srv.Close()
	client := &http.Client{}
	// Both prefixed (direct) and unprefixed (proxy-stripped) paths must work.
	for _, p := range []string{"/emissio/tasks", "/tasks", "/emissio/", "/"} {
		body := get(t, client, srv.URL+p)
		if !strings.Contains(body, "</html>") {
			t.Fatalf("path %s truncated", p)
		}
		if !strings.Contains(body, `href="/emissio/static/style.css"`) {
			t.Fatalf("path %s: links not prefixed with base path", p)
		}
	}
}

func TestAnonymousCannotSubmit(t *testing.T) {
	app, srv, client := newTestServer(t)
	client.PostForm(srv.URL+"/tasks/first-transaction/submit", url.Values{
		"txid": {strings.Repeat("cd", 32)},
	})
	var n int
	app.db.QueryRow("SELECT COUNT(*) FROM submissions").Scan(&n)
	if n != 0 {
		t.Fatal("anonymous submission accepted")
	}
	// Admin pages are hidden from anonymous users.
	resp, err := client.Get(srv.URL + "/admin")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("anonymous /admin: got %d, want 404", resp.StatusCode)
	}
}
