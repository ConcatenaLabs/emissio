package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const policy = "c8eccacf0953e1931cd31e434d8319101cc36e6c38b0e2104d8687552fae3e40"

func TestProofTag(t *testing.T) {
	if got := proofTag("0000000000"); got != "00000000" {
		t.Errorf("zero code: %q", got)
	}
	tag := proofTag("0123456789")
	if len(tag) != 8 || tag != "00000000" && tag == proofTag("0123456788") {
		t.Errorf("tag %q", tag)
	}
	// 0x0123456789 = 4886718345 -> % 1e8 = 86718345
	if tag != "86718345" {
		t.Errorf("proofTag(0123456789) = %q, want 86718345", tag)
	}
}

// A fake explorer serving canned transactions, assets and blocks.
func fakeExplorer(t *testing.T, txs map[string]string, assets map[string]string, blocks map[string]string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body string
		var ok bool
		switch {
		case strings.HasPrefix(r.URL.Path, "/tx/"):
			body, ok = txs[strings.TrimPrefix(r.URL.Path, "/tx/")]
		case strings.HasPrefix(r.URL.Path, "/asset/"):
			body, ok = assets[strings.TrimPrefix(r.URL.Path, "/asset/")]
		case strings.HasPrefix(r.URL.Path, "/block/"):
			body, ok = blocks[strings.TrimPrefix(r.URL.Path, "/block/")]
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body))
	}))
}

func vout(value int64, asset, typ string) map[string]any {
	return map[string]any{"value": value, "asset": asset, "scriptpubkey_type": typ}
}

// voutS is an output with a script and an address.
func voutS(value int64, asset, typ, script, addr string) map[string]any {
	return map[string]any{"value": value, "asset": asset, "scriptpubkey_type": typ, "scriptpubkey": script, "scriptpubkey_address": addr}
}

func txJSON(t *testing.T, vin []map[string]any, vout []map[string]any, confirmed bool) string {
	m := map[string]any{"txid": "aa", "vin": vin, "vout": vout,
		"status": map[string]any{"confirmed": confirmed, "block_height": 42, "block_hash": "bh"}}
	b, _ := json.Marshal(m)
	return string(b)
}

func TestPeerCodes(t *testing.T) {
	ps := []peer{
		{Addr: "1.2.3.4:1", Subver: "/Sequentia Core:24.7.10(emissio-0123456789)/"},
		{Addr: "1.2.3.5:1", Subver: "/Emissio-ABCDEFabcd:24.7.10/"},
		{Addr: "1.2.3.6:1", Subver: "/Sequentia Core:24.7.10/"},
	}
	if !announces(ps[0].Subver, "0123456789") || !announces(ps[1].Subver, "abcdefabcd") || len(agentCodes(ps[2].Subver)) != 0 {
		t.Error("incorrect user-agent codes")
	}
	if !builtClientName(ps[1].Subver, "abcdefABCD") || builtClientName(ps[0].Subver, "0123456789") {
		t.Errorf("builtClientName wrong")
	}
}

func TestUptimeVerdict(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec("CREATE TABLE peer_sightings (code TEXT NOT NULL, seen_at INTEGER NOT NULL, host TEXT NOT NULL)")
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	if got := uptimeVerdict(db, "abc", now); !strings.HasPrefix(got, "node never seen") {
		t.Errorf("empty: %q", got)
	}
	// A full week at the slot cadence, with one slot in ten missing.
	start := now.Add(-7 * 24 * time.Hour)
	for i := 0; i < 7*24*6; i++ {
		if i%10 == 3 {
			continue
		}
		db.Exec("INSERT INTO peer_sightings VALUES ('abc', ?, '192.0.2.1')", start.Add(time.Duration(i)*uptimeSlot).Unix())
	}
	got := uptimeVerdict(db, "abc", now)
	if !strings.HasSuffix(got, "(OK)") || !strings.Contains(got, "90%") {
		t.Errorf("full week: %q", got)
	}
	// Two days only.
	db.Exec("DELETE FROM peer_sightings")
	for i := 0; i < 2*24*6; i++ {
		db.Exec("INSERT INTO peer_sightings VALUES ('abc', ?, '192.0.2.1')", start.Add(time.Duration(i)*uptimeSlot).Unix())
	}
	if got := uptimeVerdict(db, "abc", now); !strings.HasSuffix(got, "(does NOT yet qualify)") {
		t.Errorf("two days: %q", got)
	}
}

func TestNormalizeURL(t *testing.T) {
	a := normalizeURL("HTTPS://Example.COM/Work/Piece.png/#top")
	b := normalizeURL("https://example.com/Work/Piece.png")
	if a != b {
		t.Errorf("%q != %q", a, b)
	}
	if normalizeURL("https://example.com/a") == normalizeURL("https://example.com/A") {
		t.Errorf("path case must matter")
	}
}

func TestEntryReportChecks(t *testing.T) {
	code := "0123456789"
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page-with-code":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html><body>My entry, code 0123456789</body></html>"))
		case "/page-without":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html><body>nothing</body></html>"))
		case "/image.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte{0x89, 'P', 'N', 'G'})
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()
	app, _, _ := newTestServer(t)

	entries := map[string]string{
		site.URL + "/page-with-code":         "account code found on the linked page (OK)",
		site.URL + "/page-without":           "account code NOT found on the linked page; the judges check that the work itself carries the account code 0123456789",
		site.URL + "/image.png":              "link is a file (image/png); the judges check that the work itself carries the account code 0123456789",
		site.URL + "/gallery/0123456789.png": "account code is in the link (OK)",
		site.URL + "/missing":                "link returned HTTP 404; the judges check that the work carries the account code 0123456789",
	}
	for u, want := range entries {
		if got := app.entryCheck(u, code); got != want {
			t.Errorf("entryCheck(%s)\n got %q\nwant %q", u, got, want)
		}
	}

	uid, _ := createUser(app.db, "r1@example.com", "x", code, "")
	other, _ := createUser(app.db, "r2@example.com", "x", "ffffffffff", "")
	if got := app.reportCheck(uid, "0123456789\nThe node crashes when...", code); got != "first line carries the account code (OK)" {
		t.Errorf("plain: %q", got)
	}
	if got := app.reportCheck(uid, "The node crashes when...", code); got != "account code NOT on the first line" {
		t.Errorf("no code: %q", got)
	}
	if got := app.reportCheck(uid, "-----BEGIN PGP MESSAGE-----\nabc\n-----END PGP MESSAGE-----", code); !strings.HasPrefix(got, "encrypted: after decrypting") {
		t.Errorf("encrypted: %q", got)
	}
	// The same body from another account is flagged.
	if _, err := createReport(app.db, other, "t", "low", "ffffffffff\nsame text", "x"); err != nil {
		t.Fatal(err)
	}
	if got := app.reportCheck(uid, "ffffffffff\nsame text", code); !strings.Contains(got, "IDENTICAL to report #") {
		t.Errorf("duplicate: %q", got)
	}

}

func TestSeqPeerQuality(t *testing.T) {
	const tip = 276958
	p := follower("0123456789", time.Now())
	p.ServicesNames = []string{"NETWORK", "WITNESS"}
	for _, msg := range []string{"sendheaders", "sendcmpct", "feefilter", "getdata"} {
		p.BytesRecvPerMsg = map[string]int64{"getheaders": 30, msg: 1}
		if reason, ok := seqPeerQuality(p, tip); !ok {
			t.Errorf("%s: %s", msg, reason)
		}
	}
	for _, c := range []struct {
		tip, start, headers, blocks int64
		want                        bool
	}{
		{tip, tip, -1, -1, false},
		{tip, tip - 2000, tip, tip, true},
		{tip, tip, tip - 32, tip - 32, true},
		{tip, tip, tip - 33, tip, false},
		{tip, tip, tip, tip - 33, false},
		{5, 5, -1, 5, false},
		{5, 5, 5, -1, false},
		{5, 5, 0, 0, true},
	} {
		p.StartingHeight, p.SyncedHeaders, p.SyncedBlocks = c.start, c.headers, c.blocks
		if reason, ok := seqPeerQuality(p, c.tip); ok != c.want {
			t.Errorf("%+v: got %t (%s)", c, ok, reason)
		}
	}
}

func TestRecordSightingsRequiresInboundGrowth(t *testing.T) {
	app, user, _ := nodeTestApp(t)
	at := time.Unix(1_800_000_000, 0)
	oldClock := clock
	clock = func() time.Time { return at }
	t.Cleanup(func() { clock = oldClock })
	p := follower(user.ClaimCode, at)
	poll := func(want int) {
		t.Helper()
		app.cfg.NodeCLI = fakeCLI(t, peerJSON(t, p))
		app.recordSightings()
		var count int
		if err := app.db.QueryRow("SELECT count(*) FROM peer_sightings").Scan(&count); err != nil || count != want {
			t.Fatalf("got %d sightings, want %d: %v", count, want, err)
		}
		at = at.Add(uptimeSlot)
	}
	poll(0)
	p.BytesSent++
	poll(0)
	if got := app.seqPeerSustained(user.ClaimCode, p, at); got.Verdict != vWait {
		t.Fatalf("outbound traffic only: %+v", got)
	}
	// A new connection starts with its own byte counters.
	p.Conntime = at.Unix()
	p.BytesRecv++
	poll(0)
	p.BytesRecv++
	second := at.Unix()
	poll(1)
	var host string
	if err := app.db.QueryRow("SELECT host FROM peer_sightings WHERE code = ? AND seen_at = ?", user.ClaimCode, second).Scan(&host); err != nil || host != "198.51.100.7" {
		t.Fatalf("second poll host %q: %v", host, err)
	}
}

func TestSustainedPeerTriesLaterHosts(t *testing.T) {
	app, user, _ := nodeTestApp(t)
	at := clock()
	other, err := createUser(app.db, "shared@example.com", "x", "9876543210", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.claimSeqHost("192.0.2.1", other, at.Unix()); err != nil {
		t.Fatal(err)
	}
	connected := func(id int64, addr string) peer {
		t.Helper()
		p := follower(user.ClaimCode, at)
		p.ID, p.Addr = id, addr
		if err := app.observePeer(user.ClaimCode, p, at.Unix()-1); err != nil {
			t.Fatal(err)
		}
		p.BytesRecv++
		return p
	}
	empty := connected(1, "")
	shared := connected(2, "192.0.2.1:40000")
	valid := connected(3, "192.0.2.2:40000")
	for _, c := range []struct {
		ps   []peer
		want verdict
		note string
	}{
		{[]peer{empty}, vWait, "known address"},
		{[]peer{shared, empty}, vReview, "192.0.2.1"},
		{[]peer{empty, valid}, vPass, valid.Addr},
		{[]peer{shared, valid}, vPass, valid.Addr},
	} {
		if got := app.checkSustainedPeer(user, c.ps, 276958); got.Verdict != c.want || !strings.Contains(got.Note, c.note) {
			t.Errorf("want %d containing %q, got %+v", c.want, c.note, got)
		}
	}
}

func TestUptimeHost(t *testing.T) {
	app, user, _ := nodeTestApp(t)
	app.cfg.NodeCLI = fakeCLI(t, "[]")
	at := time.Unix(1_800_000_000, 0)
	// Old sightings have the migration's empty host and no evidence of sync.
	if _, err := app.db.Exec(`WITH RECURSIVE slots(t) AS (
		VALUES(?) UNION ALL SELECT t+600 FROM slots WHERE t < ?
	) INSERT INTO peer_sightings (code, seen_at) SELECT ?, t FROM slots`,
		at.Add(-7*24*time.Hour).Unix(), at.Unix(), user.ClaimCode); err != nil {
		t.Fatal(err)
	}
	if got := app.uptimeCheck(user, at); got.Verdict != vWait {
		t.Fatalf("old sightings: %+v", got)
	}
	if _, err := app.db.Exec("UPDATE peer_sightings SET host = '192.0.2.1' WHERE seen_at < ?", at.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Exec("UPDATE peer_sightings SET host = '192.0.2.2' WHERE seen_at = ?", at.Unix()-600); err != nil {
		t.Fatal(err)
	}
	if got := app.uptimeCheck(user, at); got.Verdict != vPass {
		t.Fatal(got)
	}
	var host string
	if err := app.db.QueryRow("SELECT host FROM seq_node_hosts WHERE user_id = ?", user.ID).Scan(&host); err != nil || host != "192.0.2.2" {
		t.Fatalf("latest known host %q: %v", host, err)
	}
	other := &User{ClaimCode: "9876543210"}
	id, err := createUser(app.db, "second@example.com", "x", other.ClaimCode, "")
	if err != nil {
		t.Fatal(err)
	}
	other.ID = id
	if _, err := app.db.Exec("UPDATE peer_sightings SET code = ?", other.ClaimCode); err != nil {
		t.Fatal(err)
	}
	if got := app.uptimeCheck(other, at); got.Verdict != vReview || !strings.Contains(got.Note, "192.0.2.2") {
		t.Errorf("shared uptime host: %+v", got)
	}
}
