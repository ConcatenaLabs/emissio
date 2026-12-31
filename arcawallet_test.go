package main

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestInvoiceAmount(t *testing.T) {
	for inv, want := range map[string]int64{"lntb100u1pjxyz": 10_000, "lntb1m1pjxyz": 100_000, "lntbs25000n1pqq": 2_500, "lntb2500u1qq": 250_000} {
		if got, err := invoiceAmount(inv); err != nil || got != want {
			t.Errorf("%s: %d %v", inv, got, err)
		}
	}
	for _, bad := range []string{"lntb1pjxyz", "lntb15p1qq", "hello", "lntb0u1qq"} {
		if _, err := invoiceAmount(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestFaucetAssets(t *testing.T) {
	t.Setenv("EMISSIO_FAUCET_ASSETS", "")
	cfg := loadConfig()
	if len(cfg.FaucetAssets) != 6 {
		t.Fatalf("default faucet assets: %v", cfg.FaucetAssets)
	}
	for _, s := range cfg.FaucetAssets {
		if id, err := hex.DecodeString(s); err != nil || len(id) != 32 {
			t.Errorf("invalid faucet asset %q", s)
		}
	}
	other := strings.Repeat("ab", 32)
	t.Setenv("EMISSIO_FAUCET_ASSETS", " "+strings.ToUpper(other)+" , "+testnetUSDXAsset)
	db := mustOpenDB(filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	app := NewApp(loadConfig(), db)
	if len(app.faucetAsset) != 2 || !app.faucetAsset[other] || !app.faucetAsset[testnetUSDXAsset] {
		t.Fatalf("configured faucet assets: %v", app.faucetAsset)
	}
}

func TestParseFaucetAssets(t *testing.T) {
	for _, raw := range []string{" ", ",", strings.Repeat("gg", 32), strings.Repeat("ab", 31), strings.Repeat("ab", 33), testnetUSDXAsset + ", ", testnetUSDXAsset + ",bad"} {
		if _, err := parseFaucetAssets(raw); err == nil {
			t.Errorf("accepted invalid faucet assets %q", raw)
		}
	}
	got, err := parseFaucetAssets(" " + strings.ToUpper(testnetUSDXAsset) + " , " + testnetPolicyAsset + " ")
	if err != nil || len(got) != 2 || got[0] != testnetUSDXAsset || got[1] != testnetPolicyAsset {
		t.Fatalf("parsed faucet assets %v, err = %v", got, err)
	}
}

func TestSwapCopyMigration(t *testing.T) {
	app, _, _ := newTestServer(t)
	current, err := taskBySlug(app.db, "web-wallet-swap")
	if err != nil || current.Body == oldSwapBody {
		t.Fatalf("expected updated swap instructions, got %+v, err = %v", current, err)
	}
	for _, tc := range []struct{ before, want string }{
		{oldSwapBody, current.Body},
		{"custom instructions", "custom instructions"},
	} {
		if _, err := app.db.Exec("UPDATE tasks SET body = ? WHERE slug = 'web-wallet-swap'", tc.before); err != nil {
			t.Fatal(err)
		}
		seedDB(app.db)
		got, err := taskBySlug(app.db, "web-wallet-swap")
		if err != nil || got.Body != tc.want {
			t.Fatalf("after migration got %+v, want body %q, err = %v", got, tc.want, err)
		}
	}
}

func TestSwapHistoryLookup(t *testing.T) {
	r := newArcaRig(t)
	user, err := getUserByID(r.app.db, 1)
	if err != nil {
		t.Fatal(err)
	}
	c := r.addCode("swap", randHex(32), randHex(32))
	if _, err := r.app.db.Exec("UPDATE arca_codes SET paid_leaf = 'paid', paid_at = 1, paid_asset = ?, paid_atoms = ? WHERE id = ?",
		" "+strings.ToUpper(testnetUSDXAsset)+" ", "1"+proofTag(user.ClaimCode), c.ID); err != nil {
		t.Fatal(err)
	}
	if got := r.app.arcaCheck("arca-swap", user); got.Verdict != vFail || !strings.Contains(got.Note, "without a swap in its record") {
		t.Fatalf("missing coin: %+v", got)
	}
	if _, err := r.app.db.Exec("ALTER TABLE arca_coins DROP COLUMN swap_provenance"); err != nil {
		t.Fatal(err)
	}
	if got := r.app.arcaCheck("arca-swap", user); got.Verdict != vWait {
		t.Fatalf("failed lookup: %+v", got)
	}
}

func TestArcaTasks(t *testing.T) {
	app, srv, client := newTestServer(t)
	everyAccountMayDrawOnWallets(t, app) // Emissio's wallets pay a verified account with an approved link
	dir := t.TempDir()
	bin, _ := filepath.Abs("testdata/fake-arca.py")
	app.cfg.ArcaBin, app.cfg.ArcaDatadir = bin, dir
	register(t, client, srv.URL, "ww@x.io")
	app.db.Exec("UPDATE users SET claim_code = '0123456789' WHERE id = 1")
	csrf := csrfOf(t, client, srv.URL+"/account")
	post := func(slug string, v url.Values) string {
		v.Set("csrf", csrf)
		return from(t, client, "10.9.9.9", srv.URL+"/tasks/"+slug+"/"+map[bool]string{true: "submit", false: "wallet"}[v.Get("_submit") == "1"], v)
	}
	submit := func(slug string) string { return post(slug, url.Values{"_submit": {"1"}}) }
	// Without a linked wallet, Emissio pays nobody.
	if m := post("web-wallet-pay", url.Values{}); !strings.Contains(m, "Link your web wallet first") {
		t.Fatalf("unlinked: %q", m)
	}
	app.db.Exec("INSERT INTO wallet_links (user_id, address, pubkey, created_at) VALUES (1, 'tb1qlinked', '02ab', 0)")
	// The account's own code; a payment reaching it is attributed by the coin's record.
	if m := post("web-wallet-pay", url.Values{}); !strings.Contains(m, "Your receive code from Emissio is below") {
		t.Fatalf("code: %q", m)
	}
	page := get(t, client, srv.URL+"/tasks/web-wallet-pay")
	if !strings.Contains(page, "bitcoin:tb1qemissio") || !strings.Contains(page, "sequentia=arca%3A") {
		t.Fatal("the task page does not show the receive code")
	}
	if m := submit("web-wallet-pay"); !strings.Contains(m, "nothing has reached your Emissio code yet") {
		t.Fatalf("early submit: %q", m)
	}
	c := app.codeOf(1, "code")
	pay := func(leaf, asset, value string, c *arcaCode) {
		mb := []map[string]string{{"leaf_id": leaf, "asset": asset, "value": value}}
		b, _ := json.Marshal(mb)
		os.WriteFile(filepath.Join(dir, "mailbox.json"), b, 0o600)
		rec := synthRecord(t, nil, randHex(32), randHex(32), nil)
		if c != nil {
			rec = synthRecord(t, nil, c.Owner, c.OwnerNonce, nil)
		}
		b, _ = json.Marshal(rec)
		os.WriteFile(filepath.Join(dir, "rec-"+leaf+".json"), b, 0o600)
		app.followArca()
	}
	pay("stray", strings.Repeat("ab", 32), "100000000", nil) // a coin of nobody's request
	pay("leaf1", strings.Repeat("ab", 32), "100000000", c)
	if m := submit("web-wallet-pay"); !strings.Contains(m, "Checked and credited") {
		t.Fatalf("paid code: %q", m)
	}

	// The round trip: Emissio pays the tester's code, the tester sends back exactly that.
	det, _ := json.Marshal(map[string]any{"kind": "request", "operator": strings.Repeat("aa", 32), "owner": strings.Repeat("0c", 32), "owner_nonce": strings.Repeat("0d", 32), "until": 9999999999})
	theirs := "bitcoin:tb1qtester?sequentia=" + url.QueryEscape("arca:"+hex.EncodeToString(det))
	other, _ := json.Marshal(map[string]any{"kind": "request", "operator": strings.Repeat("ee", 32), "owner": strings.Repeat("0c", 32), "owner_nonce": strings.Repeat("0d", 32), "until": 9999999999})
	if m := post("web-wallet-roundtrip", url.Values{"code": {"arca:" + hex.EncodeToString(other)}}); !strings.Contains(m, "another server") {
		t.Fatalf("other operator: %q", m)
	}
	if m := post("web-wallet-roundtrip", url.Values{"code": {theirs}}); !strings.Contains(m, "Emissio has paid your receive code") {
		t.Fatalf("roundtrip pay: %q", m)
	}
	var asset string
	var atoms int64
	app.db.QueryRow("SELECT asset, atoms FROM arca_sends WHERE purpose = 'roundtrip'").Scan(&asset, &atoms)
	if page := get(t, client, srv.URL+"/tasks/web-wallet-roundtrip"); strings.Contains(page, amountText(atoms)) || !strings.Contains(page, "send back what arrived") {
		t.Fatal("the round trip page shows the amount, or no code to return it to")
	}
	page = get(t, client, srv.URL+"/tasks/web-wallet-roundtrip")
	if !strings.Contains(page, "Now send it back") || !strings.Contains(page, "nothing has reached Emissio&#39;s code yet") {
		t.Fatal("the round trip page does not say the return is the next step")
	}
	if strings.Contains(page, "Submit evidence") || !strings.Contains(page, "Submit and keep checking") || strings.Contains(page, "Send it to a reviewer") {
		t.Fatal("the submission form is open before anything came back")
	}
	if !strings.Contains(page, "Ask for a new payment") || strings.Contains(page, ">Ask again<") {
		t.Fatal("asking again is not behind its warning")
	}
	back := app.codeOf(1, "roundtrip")
	pay("leaf2", asset, "1", back) // the wrong amount
	if page := get(t, client, srv.URL+"/tasks/web-wallet-roundtrip"); !strings.Contains(page, "not what Emissio sent you") || strings.Contains(page, "Submit evidence") {
		t.Fatal("a wrong return is not shown, or opens the form")
	}
	if m := submit("web-wallet-roundtrip"); !strings.Contains(m, "not what Emissio sent you") {
		t.Fatalf("wrong amount: %q", m)
	}
	app.db.Exec("UPDATE arca_codes SET paid_at = 0 WHERE id = ?", back.ID)
	// Short by more than a transfer's margins: refused.
	pay("leaf2b", asset, strconv.FormatInt(atoms-returnShortAtoms-1, 10), back)
	if m := submit("web-wallet-roundtrip"); !strings.Contains(m, "not what Emissio sent you") {
		t.Fatalf("far short: %q", m)
	}
	app.db.Exec("UPDATE arca_codes SET paid_at = 0 WHERE id = ?", back.ID)
	// Short by what a wallet keeps back for its transfer's fees: accepted.
	pay("leaf3", asset, strconv.FormatInt(atoms-704, 10), back)
	if page := get(t, client, srv.URL+"/tasks/web-wallet-roundtrip"); !strings.Contains(page, "Emissio got back what it paid you") || !strings.Contains(page, "Submit evidence") {
		t.Fatal("the right return does not open the form")
	}
	if m := submit("web-wallet-roundtrip"); !strings.Contains(m, "Checked and credited") {
		t.Fatalf("right amount: %q", m)
	}

	// BTC at the account's own ark address.
	post("web-wallet-btc", url.Values{})
	bc := app.codeOf(1, "btc")
	if bc == nil || bc.Ark == "" {
		t.Fatal("no ark address in the BTC code")
	}
	if page := get(t, client, srv.URL+"/tasks/web-wallet-btc"); strings.Contains(page, "Submit evidence") || !strings.Contains(page, "no BTC has reached") {
		t.Fatal("the BTC task opens the form before any BTC arrived")
	}
	moves, _ := json.Marshal([]map[string]any{{"status": "successful", "received_on": []map[string]any{{"destination": map[string]string{"type": "ark", "value": bc.Ark}, "amount_sat": 1500}}}})
	os.WriteFile(filepath.Join(dir, "btc-history.json"), moves, 0o600)
	app.followArca()
	if page := get(t, client, srv.URL+"/tasks/web-wallet-btc"); !strings.Contains(page, "Submit evidence") {
		t.Fatal("the BTC task stays closed after the BTC arrived")
	}
	if m := submit("web-wallet-btc"); !strings.Contains(m, "Checked and credited") {
		t.Fatalf("btc: %q", m)
	}

	// An invoice: too large is refused, a small one is paid.
	if page := get(t, client, srv.URL+"/tasks/web-wallet-invoice"); !strings.Contains(page, "Emissio pays an invoice of up to 0.0001 BTC (10,000 sats)") {
		t.Fatal("the invoice task does not show the limit")
	}
	if m := post("web-wallet-invoice", url.Values{"code": {"bitcoin:tb1qx?ark=tark1q&sequentia=sqr1q"}}); !strings.Contains(m, "carries no invoice yet") {
		t.Fatalf("code without invoice: %q", m)
	}
	if m := post("web-wallet-invoice", url.Values{"code": {"tsqb1qconfidential"}}); !strings.Contains(m, "transparent or confidential") {
		t.Fatalf("an address: %q", m)
	}
	if m := post("web-wallet-invoice", url.Values{"code": {"lntb1m1pjxyzacd"}}); !strings.Contains(m, "in BTC of up to 0.0001 BTC") {
		t.Fatalf("large invoice: %q", m)
	}
	if m := post("web-wallet-invoice", url.Values{"code": {"bitcoin:tb1qx?amount=0.0001&lightning=lntb100u1pjxyzacd"}}); !strings.Contains(m, "Emissio paid your invoice") {
		t.Fatalf("invoice: %q", m)
	}
	if m := submit("web-wallet-invoice"); !strings.Contains(m, "Checked and credited") {
		t.Fatalf("invoice submit: %q", m)
	}

	// The swap: the payment needs the proof decimals, in an asset other than tSEQ.
	post("web-wallet-swap", url.Values{})
	sc := app.codeOf(1, "swap")
	pay("leaf4", strings.Repeat("ab", 32), "100000000", sc)
	if m := submit("web-wallet-swap"); !strings.Contains(m, "does not end in your proof decimals") {
		t.Fatalf("swap without tag: %q", m)
	}
	// A code takes one payment: the page offers a new one, and only the newest counts.
	if page := get(t, client, srv.URL+"/tasks/web-wallet-swap"); !strings.Contains(page, "Get a new receive code") {
		t.Fatal("a spent code offers no new one")
	}
	if m := post("web-wallet-swap", url.Values{}); !strings.Contains(m, "Your receive code from Emissio is below.") {
		t.Fatalf("new code: %q", m)
	}
	sc2 := app.codeOf(1, "swap")
	if sc2.ID == sc.ID || sc2.Request == sc.Request {
		t.Fatal("the new code is the spent one")
	}
	if page := get(t, client, srv.URL+"/tasks/web-wallet-swap"); strings.Contains(page, "Get a new receive code") {
		t.Fatal("an unpaid code offers a new one")
	}
	pay("leaf5", strings.Repeat("ab", 32), "186718345", sc2)
	if m := submit("web-wallet-swap"); !strings.Contains(m, "Checked and credited") {
		t.Fatalf("swap: %q", m)
	}
	var bal int64
	app.db.QueryRow("SELECT SUM(amount) FROM ledger WHERE user_id = 1").Scan(&bal)
	if bal != 15+25+20+20+25 {
		t.Fatalf("balance %d", bal)
	}
}

// The payment name: Emissio asks the name service for the wallet's code,
// pays it, and the tester sends back exactly what arrived.
func TestPaymentNameTask(t *testing.T) {
	app, srv, client := newTestServer(t)
	everyAccountMayDrawOnWallets(t, app) // Emissio's wallets pay a verified account with an approved link
	dir := t.TempDir()
	bin, _ := filepath.Abs("testdata/fake-arca.py")
	app.cfg.ArcaBin, app.cfg.ArcaDatadir = bin, dir
	det, _ := json.Marshal(map[string]any{"kind": "request", "operator": strings.Repeat("aa", 32), "owner": strings.Repeat("0c", 32), "owner_nonce": strings.Repeat("0d", 32), "until": 9999999999})
	code := "BITCOIN:TB1QTESTER?SEQUENTIA=" + url.QueryEscape("arca:"+hex.EncodeToString(det))
	names := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lnaddr/alice":
			json.NewEncoder(w).Encode(map[string]any{"code": code, "fresh": true})
		case "/lnaddr/sleepy":
			json.NewEncoder(w).Encode(map[string]any{"code": "BITCOIN:TB1QTESTER", "fresh": false})
		default:
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"status": "ERROR", "reason": "No wallet goes by that name."})
		}
	}))
	defer names.Close()
	register(t, client, srv.URL, "name@x.io")
	csrf := csrfOf(t, client, srv.URL+"/account")
	ask := func(name string) string {
		return from(t, client, "10.9.9.8", srv.URL+"/tasks/web-wallet-name/wallet", url.Values{"csrf": {csrf}, "code": {name}})
	}
	submit := func() string {
		return from(t, client, "10.9.9.8", srv.URL+"/tasks/web-wallet-name/submit", url.Values{"csrf": {csrf}})
	}
	app.db.Exec("INSERT INTO wallet_links (user_id, address, pubkey, created_at) VALUES (1, 'tb1qlinked', '02ab', 0)")
	if m := ask("alice"); !strings.Contains(m, "not taking part") {
		t.Fatalf("no name service: %q", m)
	}
	app.cfg.LnaddrURL, app.cfg.LnaddrDomain = names.URL, "sequentiatestnet.com"
	for name, want := range map[string]string{
		"bob":                         "No wallet goes by that name.",
		"sleepy":                      "not open",
		"a":                           "3 to 32 characters",
		"alice@elsewhere.org":         "ending in @sequentiatestnet.com",
		"Alice@Sequentiatestnet.com ": "Emissio has paid you at alice@sequentiatestnet.com",
	} {
		if m := ask(name); !strings.Contains(m, want) {
			t.Fatalf("%q: %q, want %q", name, m, want)
		}
	}
	if m := submit(); !strings.Contains(m, "nothing has reached Emissio's code yet") {
		t.Fatalf("early submit: %q", m)
	}
	var asset string
	var atoms int64
	app.db.QueryRow("SELECT asset, atoms FROM arca_sends WHERE purpose = 'name'").Scan(&asset, &atoms)
	if atoms == 0 {
		t.Fatal("no payment recorded")
	}
	if page := get(t, client, srv.URL+"/tasks/web-wallet-name"); strings.Contains(page, amountText(atoms)) || !strings.Contains(page, "send back what arrived") {
		t.Fatal("the page shows the amount, or no code to return it to")
	}
	back := app.codeOf(1, "name")
	write := func(leaf, value string) {
		b, _ := json.Marshal([]map[string]string{{"leaf_id": leaf, "asset": asset, "value": value}})
		os.WriteFile(filepath.Join(dir, "mailbox.json"), b, 0o600)
		b, _ = json.Marshal(synthRecord(t, nil, back.Owner, back.OwnerNonce, nil))
		os.WriteFile(filepath.Join(dir, "rec-"+leaf+".json"), b, 0o600)
		app.followArca()
	}
	write("n1", "1")
	if m := submit(); !strings.Contains(m, "not what Emissio sent you") {
		t.Fatalf("wrong amount: %q", m)
	}
	app.db.Exec("UPDATE arca_codes SET paid_at = 0 WHERE id = ?", back.ID)
	write("n2", strings.TrimLeft(strings.Replace(amountText(atoms), ".", "", 1), "0"))
	if m := submit(); !strings.Contains(m, "Checked and credited") {
		t.Fatalf("right amount: %q", m)
	}
}

func TestFollowArkHistory(t *testing.T) {
	app, srv, client := newTestServer(t)
	register(t, client, srv.URL, "history@x.io")
	dir := t.TempDir()
	app.cfg.ArcaBin, _ = filepath.Abs("testdata/fake-arca.py")
	app.cfg.ArcaDatadir = dir
	add := func(addr string, age int64) {
		t.Helper()
		_, err := app.db.Exec("INSERT INTO arca_codes (user_id, purpose, request, owner, owner_nonce, ark_address, created_at) VALUES (1, 'btc', '', '', '', ?, ?)", addr, now()-age)
		if err != nil {
			t.Fatal(err)
		}
	}
	add("stale", 31*86400)
	add("recent-replaced", 60)
	add("latest", 40*86400) // Latest displayed code must survive the age cutoff.
	history := `[
		{"status":"successful","received_on":[{"destination":{"type":"ark","value":"recent-replaced"},"amount_sat":120},{"destination":{"type":"ark","value":"latest"},"amount_sat":230},{"destination":{"type":"ark","value":"stale"},"amount_sat":999}]},
		{"status":"successful","received_on":[{"destination":{"type":"ark","value":"latest"},"amount_sat":70}]},
		{"status":"pending","received_on":[{"destination":{"type":"ark","value":"latest"},"amount_sat":900}]},
		{"status":"failed","received_on":[{"destination":{"type":"ark","value":"recent-replaced"},"amount_sat":900}]},
		{"status":"canceled","received_on":[{"destination":{"type":"ark","value":"recent-replaced"},"amount_sat":900}]}
	]`
	if err := os.WriteFile(filepath.Join(dir, "btc-history.json"), []byte(history), 0600); err != nil {
		t.Fatal(err)
	}
	app.followArk()
	for addr, want := range map[string]int64{"stale": 0, "recent-replaced": 120, "latest": 300} {
		var got int64
		if err := app.db.QueryRow("SELECT btc_sats FROM arca_codes WHERE ark_address = ?", addr).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: got %d, want %d", addr, got, want)
		}
	}
	calls, err := os.ReadFile(filepath.Join(dir, "bitcoin-calls.log"))
	if err != nil || string(calls) != "history\n" {
		t.Fatalf("calls %q: %v", calls, err)
	}
	assertNoBitcoinCalls := func() {
		t.Helper()
		path := filepath.Join(dir, "bitcoin-calls.log")
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		app.followArk()
		calls, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if len(calls) != 0 {
			t.Fatalf("unexpected Bitcoin calls: %s", calls)
		}
	}
	// Only the stale replaced unpaid code remains: no Bitcoin command.
	assertNoBitcoinCalls()
	add("approved", 0)
	if _, err := app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) SELECT 1, id, 'approved', ? FROM tasks WHERE slug = 'web-wallet-btc'", now()); err != nil {
		t.Fatal(err)
	}
	assertNoBitcoinCalls()
	// Admin-editable slugs must not affect approved-account exclusion.
	if _, err := app.db.Exec("UPDATE tasks SET slug = 'renamed-wallet-btc' WHERE check_kind = 'arca-pay-btc'"); err != nil {
		t.Fatal(err)
	}
	assertNoBitcoinCalls()
}
