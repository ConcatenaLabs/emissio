package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Signed test invoices share a payment hash and signer. Only namedInvoice
// has an explicit payee tag. goldInvoice also carries the asset tag.
const (
	invoiceNode  = "03d20cee159f1cf67a4bd72d749ef776377e635cc4cd431e3ba849b92adf961254"
	btcInvoice   = "lntb100u1pzry9x8pp5alh7lml0alh7lml0alh7lml0alh7lml0alh7lml0alh7lml0alhsdqv2pshjmt9de6qqfpv29d7tmyg464zvhkmtu6ep8gqvs6zxw9dzmv0v2kmht7kkp8k8v9rcu4mm993p567tnhexamcvk0u8vld6zm03wvfksrj8jjecrgpwcj2j6"
	namedInvoice = "lntb50u1pzry9x8pp5alh7lml0alh7lml0alh7lml0alh7lml0alh7lml0alh7lml0alhsdqv2pshjmt9de6qnp4q0fqems4nuw0v7jt6ukhf8hhwcmhuc6ucnx5x83m4pymj2kljcf9ggszkydnz7hk2fgj96nzzjnt067w6e0k7d8jd8wcu7yk0hxjxygasvg5rlmhzj54ylnwxjrvlu32hq6wfarzzyy5gl0kjdlurtcsjzlgq47ev9u"
	goldInvoice  = "lntsqt2m1pzry9x8pp5alh7lml0alh7lml0alh7lml0alh7lml0alh7lml0alh7lml0alhsdqv2pshjmt9de6qap54w46h2at4w46h2at4w46h2at4w46h2at4w46h2at4w46h2at4w4s90alerg877mnkrejtuwrxecpxefar55ntantcjfkyv6ahmdlc349q6t5dwynes6frql98cvmjlr39egpjwul93g7eykrteylm7uzumcqqrfmvn"
)

func TestInvoiceFields(t *testing.T) {
	for name, inv := range map[string]string{"btc": btcInvoice, "named": namedInvoice, "asset": goldInvoice} {
		t.Run(name, func(t *testing.T) {
			if hash, err := invoicePaymentHash(inv); err != nil || hash != strings.Repeat("ef", 32) {
				t.Fatalf("payment hash %q, %v", hash, err)
			}
			if pub, err := invoicePayeePubkey(strings.ToUpper(inv)); err != nil || pub != invoiceNode {
				t.Fatalf("payee %q, %v", pub, err)
			}
		})
	}
}

// Recompute the checksum when testing changes to a signed invoice.
func invoiceData(t *testing.T, inv string) []int {
	t.Helper()
	_, data, _, err := bech32DecodeLimit(inv, maxInvoiceLength)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestInvalidInvoiceFields(t *testing.T) {
	data := invoiceData(t, btcInvoice)
	bad := func(change func([]int)) string {
		d := append([]int(nil), data...)
		change(d)
		return bech32Encode("lntb100u", d, bech32Const)
	}
	for _, inv := range []string{
		"lntb1", btcInvoice + "q", strings.Repeat("q", maxInvoiceLength+1),
		bech32Encode("lntb100u", data[:110], bech32Const),
		bad(func(d []int) { d[8] = 31 }),
		bad(func(d []int) { clear(d[len(d)-104:]) }),
		bad(func(d []int) { d[len(d)-1] = 4 }),
		bech32Encode("lntb49u", invoiceData(t, namedInvoice), bech32Const),
	} {
		if _, err := invoicePayeePubkey(inv); err == nil {
			t.Errorf("accepted invalid payee or signature in %q", short(inv))
		}
	}
	for _, inv := range []string{
		bad(func(d []int) { d[7] = 2 }),   // missing hash
		bad(func(d []int) { d[9]-- }),     // wrong length
		bad(func(d []int) { d[61] |= 1 }), // nonzero padding
		bech32Encode("lntb100u", append(append([]int(nil), data[:62]...), data[7:]...), bech32Const),
	} {
		if _, err := invoicePaymentHash(inv); err == nil {
			t.Error("accepted missing, invalid or duplicate payment hash")
		}
	}
}

func TestInvoiceNodesConfig(t *testing.T) {
	t.Setenv("EMISSIO_INVOICE_NODES", " "+strings.ToUpper(invoiceNode)+" , "+linkPub+" ")
	if got := loadConfig().InvoiceNodes; len(got) != 2 || got[0] != invoiceNode || got[1] != linkPub {
		t.Fatalf("invoice nodes %v", got)
	}
	for _, raw := range []string{"abc", linkPub + ",bogus", "04" + linkPub[2:], "02" + strings.Repeat("ff", 32)} {
		if _, err := parseInvoiceNodes(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}

func TestInvoiceAsset(t *testing.T) {
	asset := strings.Repeat("ab", 32)
	if got, err := invoiceAsset(goldInvoice); err != nil || got != asset {
		t.Fatalf("sequentia invoice: %q %v", got, err)
	}
	if got, err := invoiceAsset(btcInvoice); err != nil || got != "btc" {
		t.Fatalf("bitcoin invoice: %q %v", got, err)
	}
	noAsset := bech32Encode("lntsqt100u", invoiceData(t, btcInvoice), bech32Const)
	if _, err := invoiceAsset(noAsset); err == nil {
		t.Fatal("a Sequentia invoice without an asset is read")
	}
}

func TestAssetCap(t *testing.T) {
	for _, c := range []struct {
		price float64
		text  string
		atoms int64
	}{
		{1, "10 USDX", 1_000_000_000},
		{1.1143, "5 USDX", 500_000_000},
		{4074.9, "0.002 USDX", 200_000},
		{51.942, "0.1 USDX", 10_000_000},
		{0.1752, "50 USDX", 5_000_000_000},
		{0.0001, "100000 USDX", 10_000_000_000_000},
	} {
		got, ok := assetCap("x", "USDX", 8, c.price)
		if !ok || got.Text != c.text || got.Atoms != c.atoms {
			t.Errorf("price %v: %+v %v", c.price, got, ok)
		}
	}
	if _, ok := assetCap("x", "Z", 0, 4074.9); ok {
		t.Error("a limit below one atom")
	}
	if b := btcCap(); b.Text != "0.0001 BTC" || b.Atoms != 10_000 {
		t.Errorf("btc: %+v", b)
	}
}

func TestInvoiceRefusal(t *testing.T) {
	app, _, _ := newTestServer(t)
	bin, _ := filepath.Abs("testdata/fake-arca.py")
	app.cfg.ArcaBin, app.cfg.ArcaDatadir = bin, t.TempDir()
	usdx := strings.Repeat("ab", 32) // the asset the stand-in arca holds
	feeds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prices":
			json.NewEncoder(w).Encode(map[string]any{"USDX": map[string]any{"price": 1.0}})
		case "/registry/" + usdx:
			json.NewEncoder(w).Encode(map[string]any{"contract": map[string]any{"ticker": "USDX", "precision": 8}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer feeds.Close()
	app.cfg.PricesURL, app.cfg.RegistryURL = feeds.URL+"/prices", feeds.URL+"/registry"
	if why := app.invoiceRefusal(usdx, 1_000_000_000); why != "" {
		t.Fatalf("10 USDX refused: %s", why)
	}
	why := app.invoiceRefusal(usdx, 1_000_000_001)
	if !strings.Contains(why, "in USDX of up to 10 USDX") || !strings.Contains(why, "0.0001 BTC (10,000 sats), 10 USDX") {
		t.Fatalf("over the limit: %s", why)
	}
	if why := app.invoiceRefusal(strings.Repeat("cd", 32), 1); !strings.Contains(why, "does not pay invoices in that asset") {
		t.Fatalf("unknown asset: %s", why)
	}
	if got := capsText(app.shownCaps()); got != "0.0001 BTC (10,000 sats), 10 USDX" {
		t.Fatalf("shown: %s", got)
	}
}

// An invoice in a Sequentia asset: Emissio pays it, the receiving wallet
// takes it later, and the follower brings the payment's state up to date,
// which opens the return step.
func TestInvoicePaidLater(t *testing.T) {
	app, srv, client := newTestServer(t)
	everyAccountMayDrawOnWallets(t, app) // Emissio's wallets pay a verified account with an approved link
	dir := t.TempDir()
	bin, _ := filepath.Abs("testdata/fake-arca.py")
	app.cfg.ArcaBin, app.cfg.ArcaDatadir = bin, dir
	gold := strings.Repeat("ab", 32) // the asset the stand-in arca holds
	feeds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prices":
			json.NewEncoder(w).Encode(map[string]any{"GOLD": map[string]any{"price": 4074.9}})
		case "/registry/" + gold:
			json.NewEncoder(w).Encode(map[string]any{"contract": map[string]any{"ticker": "GOLD", "precision": 8}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer feeds.Close()
	app.cfg.PricesURL, app.cfg.RegistryURL = feeds.URL+"/prices", feeds.URL+"/registry"
	register(t, client, srv.URL, "gold@x.io")
	app.db.Exec("INSERT INTO wallet_links (user_id, address, pubkey, created_at) VALUES (1, 'tb1qlinked', '02ab', 0)")
	csrf := csrfOf(t, client, srv.URL+"/account")
	post := func(path string, v url.Values) string {
		v.Set("csrf", csrf)
		return from(t, client, "10.9.9.8", srv.URL+path, v)
	}
	if m := post("/tasks/web-wallet-invoice/wallet", url.Values{"code": {"bitcoin:tb1qlinked?lightning=" + bech32Encode("lntsqt3m", invoiceData(t, goldInvoice), bech32Const)}}); !strings.Contains(m, "in GOLD of up to 0.002 GOLD") {
		t.Fatalf("0.003 GOLD: %q", m)
	}
	if m := post("/tasks/web-wallet-invoice/wallet", url.Values{"code": {"bitcoin:tb1qlinked?lightning=" + goldInvoice}}); !strings.Contains(m, "on its way") {
		t.Fatalf("0.002 GOLD: %q", m)
	}
	if m := post("/tasks/web-wallet-invoice/wallet", url.Values{"code": {"bitcoin:tb1qlinked?lightning=" + goldInvoice}}); !strings.Contains(m, invoiceUsed) || strings.Contains(m, "{") {
		t.Fatalf("the same invoice again: %q", m)
	}
	if m := post("/tasks/web-wallet-invoice/submit", url.Values{}); !strings.Contains(m, "is paying, not yet paid") || !strings.Contains(m, "Not there yet") {
		t.Fatalf("submit while paying: %q", m)
	}
	if page := get(t, client, srv.URL+"/tasks/web-wallet-invoice"); !strings.Contains(page, "Now keep your web wallet open") || strings.Contains(page, "data-emissio-code") {
		t.Fatal("paying invoice shows a return code or no payment instructions")
	}
	if m := post("/tasks/web-wallet-invoice/wallet", url.Values{"renew": {"1"}}); !strings.Contains(m, "has not paid") {
		t.Fatalf("early renewal: %q", m)
	}
	b, _ := json.Marshal(map[string]any{strings.Repeat("EF", 32): map[string]string{"state": "paid"}})
	os.WriteFile(filepath.Join(dir, "payments.json"), b, 0o600)
	app.followArca()
	app.followInvoices()
	codes := app.codesOf(1, "invoice", 0)
	if len(codes) != 1 || codes[0].Ark != "" {
		t.Fatalf("asset return codes %v", codes)
	}
	if _, err := os.Stat(filepath.Join(dir, "bitcoin-calls.log")); !os.IsNotExist(err) {
		t.Fatal("unexpected Bitcoin call for asset invoice")
	}
	if page := get(t, client, srv.URL+"/tasks/web-wallet-invoice"); !strings.Contains(page, "data-emissio-code") || strings.Contains(page, "Submit evidence") {
		t.Fatal("paid invoice must wait for the return")
	}
	user := &User{ID: 1}
	if got := app.arcaCheck("arca-invoice", user); got.Verdict != vWait {
		t.Fatalf("before return: %+v", got)
	}
	for _, tc := range []struct {
		asset string
		atoms int64
		want  verdict
	}{
		{"wrong", 200000, vFail}, {gold, 0, vFail}, {gold, 200001, vFail},
		{gold, 200000 - 40001, vFail}, {gold, 200000, vPass},
		{gold, 200000 - 40000, vPass},
	} {
		if _, err := app.db.Exec("UPDATE arca_codes SET paid_at=?, paid_asset=?, paid_atoms=? WHERE id=?", now(), tc.asset, tc.atoms, codes[0].ID); err != nil {
			t.Fatal(err)
		}
		if got := app.arcaCheck("arca-invoice", user); got.Verdict != tc.want {
			t.Errorf("return %+v: %+v", tc, got)
		}
	}
	if m := post("/tasks/web-wallet-invoice/submit", url.Values{}); !strings.Contains(m, "Checked and credited") {
		t.Fatalf("submit after return: %q", m)
	}
}

func TestAssetInvoiceReturnLimits(t *testing.T) {
	for _, tc := range []struct {
		sent, allowance int64
	}{
		{10000, 2000},
		{1000000, 100000},
	} {
		r := newBegunRig(t)
		r.addSend("invoice", "inv", testnetUSDXAsset, tc.sent, "paid", "", now())
		code := r.addCode("invoice", randHex(32), randHex(32))
		minReturn := tc.sent - tc.allowance
		for returned, want := range map[int64]verdict{minReturn: vPass, minReturn - 1: vFail, 1: vFail} {
			if _, err := r.app.db.Exec("UPDATE arca_codes SET paid_at=?, paid_asset=?, paid_atoms=? WHERE id=?", now(), testnetUSDXAsset, returned, code.ID); err != nil {
				t.Fatal(err)
			}
			got := r.app.arcaCheck("arca-invoice", &User{ID: 1})
			if got.Verdict != want {
				t.Errorf("returned %d of %d: %+v, want %v", returned, tc.sent, got, want)
			} else if want == vFail && !strings.Contains(got.Note, amountText(tc.allowance)) {
				t.Errorf("missing allowance of %d atoms in %q", tc.allowance, got.Note)
			}
		}
	}
}
