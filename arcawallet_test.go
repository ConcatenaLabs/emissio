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

func TestInvoiceCopyMigration(t *testing.T) {
	app, _, _ := newTestServer(t)
	const readBody = "SELECT body FROM tasks WHERE slug='web-wallet-invoice'"
	var current string
	if err := app.db.QueryRow(readBody).Scan(&current); err != nil || current == oldInvoiceBody {
		t.Fatalf("invoice task body %q, err %v", current, err)
	}
	for before, want := range map[string]string{oldInvoiceBody: current, "custom instructions": "custom instructions"} {
		if _, err := app.db.Exec("UPDATE tasks SET body=? WHERE slug='web-wallet-invoice'", before); err != nil {
			t.Fatal(err)
		}
		seedDB(app.db)
		var got string
		if err := app.db.QueryRow(readBody).Scan(&got); err != nil || got != want {
			t.Fatalf("invoice task body %q, want %q, err %v", got, want, err)
		}
	}
}

func TestInvoiceAmount(t *testing.T) {
	for inv, want := range map[string]int64{"lntb100u1pjxyz": 10_000, "lntb1m1pjxyz": 100_000, "lntbs25000n1pqq": 2_500, "lntb2500u1qq": 250_000} {
		if got, err := invoiceAmount(inv); err != nil || got != want {
			t.Errorf("%s: %d %v", inv, got, err)
		}
	}
	for _, bad := range []string{"lntb1pjxyz", "lntb15p1qq", "hello", "lntb0u1qq", "lntb9223372036854775807u1qq"} {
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
	request, _ := decodeRequest(workerTarget())
	request.Genesis = strings.Repeat("cc", 32)
	wrongChain, _ := json.Marshal(request)
	const prefix = "bitcoin:tb1qlinked?lightning="
	large := bech32Encode("lntb1m", invoiceData(t, btcInvoice), bech32Const)
	for _, tc := range []struct{ code, why string }{
		{"tsqb1qconfidential", "whole receive code"},
		{btcInvoice, "not a bare invoice"},
		{"bitcoin:?lightning=" + btcInvoice, "whole receive code"},
		{"bitcoin:tb1qother?lightning=" + btcInvoice, "does not match"},
		{prefix + btcInvoice + "&sequentia=" + c.Request, "Emissio's own receive codes"},
		{prefix + btcInvoice + "&sequentia=arca:" + hex.EncodeToString(other), "another server"},
		{prefix + btcInvoice + "&sequentia=arca:" + hex.EncodeToString(wrongChain), "another chain"},
		{prefix + btcInvoice + "&sequentia=sqr1q", "not a receive request"},
		{prefix + large, "in BTC of up to 0.0001 BTC"},
	} {
		if m := post("web-wallet-invoice", url.Values{"code": {tc.code}}); !strings.Contains(m, tc.why) {
			t.Fatalf("invoice refusal %q, want %q", m, tc.why)
		}
	}
	os.WriteFile(filepath.Join(dir, "ark.json"), []byte("1"), 0600)
	if m := post("web-wallet-invoice", url.Values{"code": {strings.ToUpper(prefix + btcInvoice)}}); !strings.Contains(m, "Emissio paid your invoice") {
		t.Fatalf("invoice: %q", m)
	}
	ret := app.codeOf(1, "invoice")
	if ret == nil || ret.Ark == "" || ret.Ark == bc.Ark || ret.WantAsset != "" {
		t.Fatalf("invoice return code: %+v", ret)
	}
	if page := get(t, client, srv.URL+"/tasks/web-wallet-invoice"); !strings.Contains(page, "data-emissio-code") || !strings.Contains(page, ret.Ark) || strings.Contains(page, "Submit evidence") {
		t.Fatal("BTC invoice must wait for a return to the displayed code")
	}
	if got := app.arcaCheck("arca-invoice", &User{ID: 1}); got.Verdict != vWait {
		t.Fatalf("before BTC return: %+v", got)
	}
	btcReturn := func(addr string, sats int64, want verdict) {
		t.Helper()
		history := `[{"status":"successful","received_on":[{"destination":{"value":"` + addr + `"},"amount_sat":` + strconv.FormatInt(sats, 10) + `}]}]`
		if err := os.WriteFile(filepath.Join(dir, "btc-history.json"), []byte(history), 0600); err != nil {
			t.Fatal(err)
		}
		app.followArk()
		if got := app.arcaCheck("arca-invoice", &User{ID: 1}); got.Verdict != want {
			t.Fatalf("%d sats: %+v", sats, got)
		}
	}
	btcReturn(ret.Ark, 8999, vFail)
	if page := get(t, client, srv.URL+"/tasks/web-wallet-invoice"); !strings.Contains(page, `name="renew"`) {
		t.Fatal("no renewal after a short return")
	}
	os.WriteFile(filepath.Join(dir, "ark.json"), []byte("2"), 0600)
	if m := post("web-wallet-invoice", url.Values{"renew": {"1"}}); !strings.Contains(m, "Your new code") {
		t.Fatalf("renew: %q", m)
	}
	fresh := app.codeOf(1, "invoice")
	if fresh.Ark == "" || fresh.Ark == ret.Ark {
		t.Fatal("no fresh invoice Ark address")
	}
	btcReturn(fresh.Ark, 9000, vPass)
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
	if _, err := app.db.Exec("INSERT INTO arca_codes(user_id,purpose,request,owner,owner_nonce,ark_address,created_at) VALUES(1,'invoice','','','','invoice',?)", now()); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Exec("INSERT INTO submissions (user_id,task_id,status,created_at) SELECT 1,id,'approved',? FROM tasks WHERE check_kind='arca-invoice'", now()); err != nil {
		t.Fatal(err)
	}
	assertNoBitcoinCalls()
}

func TestFollowBitcoinInvoices(t *testing.T) {
	hash := strings.Repeat("ef", 32)
	for _, status := range []string{"successful", "failed", "canceled"} {
		t.Run(status, func(t *testing.T) {
			r := newBegunRig(t)
			id := r.addSend("invoice", btcInvoice, "btc", 10000, "pending", hash, now())
			poll := func(status string) {
				r.walletFile("btc-history.json", "["+btcMovementFor(strings.ToUpper(btcInvoice), status, hash, 10000)+"]")
				r.app.followInvoices()
			}
			poll("pending")
			r.checkSend(id, "pending", hash)
			if r.app.codeOf(1, "invoice") != nil {
				t.Fatal("return code issued before settlement")
			}
			poll(status)
			if status == "successful" {
				r.checkSend(id, "paid", hash)
				if c := r.app.codeOf(1, "invoice"); c == nil || c.Ark == "" {
					t.Fatal("missing Bitcoin return address")
				}
			} else {
				r.checkSend(id, "released", hash)
				if r.app.codeOf(1, "invoice") != nil {
					t.Fatal("return code issued for a failed payment")
				}
			}
			calls := r.calls("bitcoin")
			r.app.followInvoices()
			if r.calls("bitcoin") != calls {
				t.Fatal("followed a closed Bitcoin invoice")
			}
		})
	}
}

func TestFollowBitcoinInvoiceClaims(t *testing.T) {
	r := newBegunRig(t)
	hash := strings.Repeat("ab", 32)
	r.addSend("invoice", "original", "btc", 42, "paid", hash, now())
	claimed := r.addSend("invoice", "another", "btc", 42, "paying", "", now())
	legacy := r.addSend("invoice", "legacy", "btc", 42, "unknown", "", now())
	other := strings.Repeat("cd", 32)
	r.walletFile("btc-history.json", "["+btcMovement("another", "successful", strings.ToUpper(hash))+","+btcMovement("legacy", "successful", other)+"]")
	r.app.followInvoices()
	r.checkSend(claimed, "paying", "")
	r.checkSend(legacy, "paid", other)
}

func TestFollowArkSplitInvoiceReturn(t *testing.T) {
	r := newBegunRig(t)
	r.addSend("invoice", "inv", "btc", 1000, "paid", "", now())
	if _, err := r.app.db.Exec(`INSERT INTO arca_codes(user_id,purpose,request,owner,owner_nonce,ark_address,created_at)
		VALUES (1,'invoice','','','','return',?), (1,'btc','','','','regular',?)`, now(), now()); err != nil {
		t.Fatal(err)
	}
	const dust = `{"status":"successful","received_on":[{"destination":{"value":"return"},"amount_sat":1},{"destination":{"value":"regular"},"amount_sat":1}]}`
	const rest = `{"status":"successful","received_on":[{"destination":{"value":"return"},"amount_sat":999},{"destination":{"value":"regular"},"amount_sat":999}]}`
	poll := func(history string, want int64, wantVerdict verdict) {
		t.Helper()
		r.walletFile("btc-history.json", "["+history+"]")
		r.app.followArk()
		if got := r.app.codeOf(1, "invoice").BtcSats; got != want {
			t.Fatalf("invoice total %d, want %d", got, want)
		}
		if got := r.app.codeOf(1, "btc").BtcSats; got != 1 {
			t.Fatalf("regular Bitcoin code total %d, want 1", got)
		}
		if got := r.app.arcaCheck("arca-invoice", &User{ID: 1}); got.Verdict != wantVerdict {
			t.Fatalf("invoice check: %+v, want %v", got, wantVerdict)
		}
	}
	poll(dust, 1, vFail)
	poll(dust+","+rest, 1000, vPass)
	poll(dust, 1000, vPass)
}

func TestInvoiceRenewalAfterPayment(t *testing.T) {
	r := newBegunRig(t)
	at := now()
	r.addSend("invoice", "inv", "btc", 42, "paid", "", at)
	check := func(renew bool, from int64) {
		t.Helper()
		v := r.app.arcaViewFor(&User{ID: 1}, &Task{CheckKind: "arca-invoice"})
		if v.Code != "" || v.Renew != renew || v.RenewAt != from {
			t.Fatalf("want hidden code, renew %v from %d, got %+v", renew, from, v)
		}
	}
	check(true, 0)
	for i := 1; i <= codesPerDay; i++ {
		if _, err := r.app.db.Exec(`INSERT INTO arca_codes(user_id,purpose,request,owner,owner_nonce,created_at)
			VALUES (1,'invoice','arca:00','','',?)`, at-60); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			check(false, at-60+codeRenewAfter)
		}
	}
	check(false, at-60+86400)
}

func TestInvoicePayeesAndReplay(t *testing.T) {
	for name, inv := range map[string]string{"named": namedInvoice, "recovered": btcInvoice} {
		t.Run(name, func(t *testing.T) {
			app, srv, client := newTestServer(t)
			everyAccountMayDrawOnWallets(t, app)
			app.cfg.ArcaBin, _ = filepath.Abs("testdata/fake-arca.py")
			app.cfg.ArcaDatadir = t.TempDir()
			register(t, client, srv.URL, "invoice@example.com")
			if _, err := app.db.Exec("INSERT INTO wallet_links VALUES(1,'tb1qlinked','02ab',0)"); err != nil {
				t.Fatal(err)
			}
			other, err := createUser(app.db, "other@example.com", "", "other", "")
			if err != nil {
				t.Fatal(err)
			}
			csrf := csrfOf(t, client, srv.URL+"/account")
			ask := func(want string) {
				t.Helper()
				v := url.Values{"csrf": {csrf}, "code": {"bitcoin:tb1qlinked?lightning=" + inv}}
				if m := from(t, client, "10.9.9.7", srv.URL+"/tasks/web-wallet-invoice/wallet", v); !strings.Contains(m, want) || strings.Contains(m, "other@example.com") {
					t.Fatalf("got %q, want %q", m, want)
				}
			}
			app.cfg.InvoiceNodes = []string{linkPub}
			ask("payment node")
			app.cfg.InvoiceNodes = []string{linkPub, invoiceNode}

			// A legacy invoice without a reference still blocks its exact target.
			if _, err := app.db.Exec("INSERT INTO arca_sends(user_id,purpose,target,asset,atoms,state,created_at) VALUES(?,'invoice',?,'btc',1,'begun',0)", other, inv); err != nil {
				t.Fatal(err)
			}
			ask(invoiceUsed)
			// Release frees a slot, but the hash still blocks a different invoice.
			if _, err := app.db.Exec("UPDATE arca_sends SET target='different',state='released',ref=? WHERE user_id=?", strings.Repeat("EF", 32), other); err != nil {
				t.Fatal(err)
			}
			ask(invoiceUsed)
			// A different target with the same hash blocks payment across purposes.
			if _, err := app.db.Exec("UPDATE arca_sends SET purpose='name',state='sent' WHERE user_id=?", other); err != nil {
				t.Fatal(err)
			}
			ask(invoiceUsed)
			if _, err := app.db.Exec("UPDATE arca_sends SET target=?,purpose='invoice',state='reserved' WHERE user_id=?", inv, other); err != nil {
				t.Fatal(err)
			}
			ask("Emissio paid your invoice")
			var hash, target string
			if err := app.db.QueryRow("SELECT target,ref FROM arca_sends WHERE user_id=1 AND state='paid'").Scan(&target, &hash); err != nil || target != inv || hash != strings.Repeat("ef", 32) {
				t.Fatalf("recorded invoice %q hash %q: %v", target, hash, err)
			}
			calls, err := os.ReadFile(filepath.Join(app.cfg.ArcaDatadir, "calls.log"))
			if err != nil || strings.Count(string(calls), "lightning\n") != 1 {
				t.Fatalf("wallet calls %q, %v", calls, err)
			}
		})
	}
}

func TestBitcoinInvoiceReturnLimits(t *testing.T) {
	app, _, _ := newTestServer(t)
	app.cfg.ArcaBin, app.cfg.ArcaDatadir = "unused", t.TempDir()
	uid, err := createUser(app.db, "btc@example.com", "", "btc", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Exec(`INSERT INTO arca_sends(user_id,purpose,target,asset,atoms,state,created_at)
		VALUES (?,'invoice','a','btc',1000,'paid',10),(?,'invoice','b','btc',2000,'paid',20),
			(?,'invoice','c','btc',1,'begun',21),(?,'invoice','','',0,'reserved',22)`, uid, uid, uid, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Exec(`INSERT INTO arca_codes(user_id,purpose,request,owner,owner_nonce,btc_sats,created_at)
		VALUES (?,'invoice','','','',2000,19),(?,'invoice','','','',0,20)`, uid, uid); err != nil {
		t.Fatal(err)
	}
	for sats, want := range map[int64]verdict{0: vWait, 1599: vFail, 1600: vPass, 2000: vPass, 2001: vFail} {
		if _, err := app.db.Exec("UPDATE arca_codes SET btc_sats=? WHERE created_at=20", sats); err != nil {
			t.Fatal(err)
		}
		if r := app.arcaCheck("arca-invoice", &User{ID: uid}); r.Verdict != want {
			t.Errorf("%d sats: %+v, want %v", sats, r, want)
		}
	}
}
