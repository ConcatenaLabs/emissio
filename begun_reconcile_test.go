package main

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Only the wallet fixtures and one account are needed for history checks.
func newBegunRig(t *testing.T) *arcaRig {
	t.Helper()
	app, _, _ := newTestServer(t)
	if _, err := createUser(app.db, "begun@example.com", "", "abc", ""); err != nil {
		t.Fatal(err)
	}
	app.cfg.ArcaBin, _ = filepath.Abs("testdata/fake-arca.py")
	app.cfg.ArcaDatadir = t.TempDir()
	return &arcaRig{app: app, dir: app.cfg.ArcaDatadir, t: t}
}

func (r *arcaRig) walletFile(name, data string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(data), 0600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *arcaRig) addSend(purpose, target, asset string, atoms int64, state, ref string, created int64) int64 {
	r.t.Helper()
	res, err := r.app.db.Exec(`INSERT INTO arca_sends(user_id,purpose,target,asset,atoms,state,ref,created_at)
		VALUES(1,?,?,?,?,?,?,?)`, purpose, target, asset, atoms, state, ref, created)
	if err != nil {
		r.t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *arcaRig) checkSend(id int64, wantState, wantRef string) {
	r.t.Helper()
	var state, ref string
	err := r.app.db.QueryRow("SELECT state,ref FROM arca_sends WHERE id=?", id).Scan(&state, &ref)
	if err == sql.ErrNoRows && wantState == "" {
		return
	}
	if err != nil || state != wantState || ref != wantRef {
		r.t.Fatalf("payment %d: got (%q, %q, %v), want (%q, %q)", id, state, ref, err, wantState, wantRef)
	}
}

func TestBegunAssetOutcomes(t *testing.T) {
	hash := strings.Repeat("a", 64)
	record := func(key, state string) string {
		return fmt.Sprintf(`%q:{"invoice":"inv","asset":"asset","amount":"42","state":%q}`, key, state)
	}
	failed := record(hash, "failed")
	other := func(state string) string { return record(strings.Repeat("b", 64), state) }
	for _, tc := range []struct{ name, records, want string }{
		{"failed", failed, ""},
		{"returned", record(hash, "returned"), ""},
		{"all terminal", failed + "," + other("returned"), ""},
		{"still paying", failed + "," + other("paying"), "begun"},
		{"requested", failed + "," + other("requested"), "begun"},
		{"also paid", failed + "," + other("paid"), "begun"},
		{"unknown", failed + "," + other("unknown"), "begun"},
		{"unexpected state", failed + "," + other("new"), "begun"},
		{"missing state", failed + "," + other(""), "begun"},
		{"wrong amount", strings.Replace(failed, "42", "43", 1), "begun"},
		{"wrong asset", strings.Replace(failed, `:"asset"`, `:"other"`, 1), "begun"},
		{"invalid hash", record("bad", "failed"), "begun"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newBegunRig(t)
			id := r.addSend("invoice", "inv", "asset", 42, "begun", "", now())
			r.walletFile("payments.json", "{"+tc.records+"}")
			r.app.reconcileBegun(id)
			r.checkSend(id, tc.want, "")
		})
	}
}

func btcMovement(invoice, status, hash string) string {
	return fmt.Sprintf(`{"subsystem":{"name":"bark.lightning_send"},"status":%q,
		"intended_balance_sat":-42,"metadata":{"payment_hash":%q},
		"sent_to":[{"destination":{"type":"invoice","value":%q}}]}`, status, hash, invoice)
}

func TestBegunBitcoinOutcomes(t *testing.T) {
	hash := strings.Repeat("b", 64)
	paid := btcMovement("INV", "successful", hash)
	failed := btcMovement("inv", "failed", "")
	pending := btcMovement("inv", "pending", hash)
	for _, tc := range []struct{ name, moves, state, ref string }{
		{"case insensitive", paid, "paid", hash},
		{"failed", failed, "", ""},
		{"cancelled", btcMovement("inv", "cancelled", ""), "", ""},
		{"absent", "", "begun", ""},
		{"pending", pending, "begun", ""},
		{"failed and pending", failed + "," + pending, "begun", ""},
		{"failed and successful", failed + "," + paid, "begun", ""},
		{"ambiguous", paid + "," + paid, "begun", ""},
		{"bad hash", btcMovement("inv", "successful", "bad"), "begun", ""},
		{"missing hash", btcMovement("inv", "successful", ""), "begun", ""},
		{"malformed failure", btcMovement("inv", "failed", "bad"), "begun", ""},
		{"wrong destination", btcMovement("another", "successful", hash), "begun", ""},
		{"wrong type", strings.Replace(paid, "invoice", "address", 1), "begun", ""},
		{"wrong subsystem", strings.Replace(paid, "lightning_send", "lightning_receive", 1), "begun", ""},
		{"wrong sign", strings.Replace(paid, "-42", "42", 1), "begun", ""},
		{"wrong amount", strings.Replace(failed, "-42", "-43", 1), "begun", ""},
		{"malformed", strings.Replace(paid, "-42", `"bad"`, 1), "begun", ""},
		{"unrecognized", failed + "," + btcMovement("inv", "new", hash), "begun", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newBegunRig(t)
			id := r.addSend("invoice", "inv", "btc", 42, "begun", "", now())
			r.walletFile("btc-history.json", "["+tc.moves+"]")
			r.app.reconcileBegun(id)
			r.checkSend(id, tc.state, tc.ref)
		})
	}
}

func TestBegunClaimOnce(t *testing.T) {
	for _, asset := range []string{"asset", "btc"} {
		t.Run(asset, func(t *testing.T) {
			r := newBegunRig(t)
			hash := strings.Repeat("c", 64)
			r.walletFile("payments.json", `{"`+hash+`":{"invoice":"inv","asset":"asset","amount":"42","state":"paid"}}`)
			r.walletFile("btc-history.json", "["+btcMovement("inv", "successful", hash)+"]")
			created := now() - 700
			first := r.addSend("invoice", "inv", asset, 42, "begun", "", created)
			second := r.addSend("invoice", "inv", asset, 42, "begun", "", now())
			r.app.reconcileBegunRows(600)
			r.checkSend(first, "paid", hash)
			r.checkSend(second, "begun", "")
			r.app.reconcileBegun(second)
			r.checkSend(second, "", "")
			r.checkSend(first, "paid", hash)
			var at int64
			if err := r.app.db.QueryRow("SELECT created_at FROM arca_sends WHERE id=?", first).Scan(&at); err != nil || at != created {
				t.Fatalf("payment time %d, want %d, err %v", at, created, err)
			}
		})
	}
}

func TestBegunPendingDuplicateNeedsClaimedHash(t *testing.T) {
	for _, asset := range []string{"asset", "btc"} {
		t.Run(asset, func(t *testing.T) {
			r := newBegunRig(t)
			hash := strings.Repeat("c", 64)
			r.walletFile("payments.json", `{"`+hash+`":{"invoice":"inv","asset":"asset","amount":"42","state":"paying"}}`)
			r.walletFile("btc-history.json", "["+btcMovement("inv", "pending", hash)+"]")
			id := r.addSend("invoice", "inv", asset, 42, "begun", "", now())
			r.app.reconcileBegun(id)
			r.checkSend(id, "begun", "")
			original := r.addSend("invoice", "inv", asset, 42, "paying", hash, now())
			r.app.reconcileBegun(id)
			r.checkSend(id, "", "")
			r.checkSend(original, "paying", hash)
		})
	}
}

func TestBegunDuplicateRefusal(t *testing.T) {
	r := newArcaRig(t)
	everyAccountMayDrawOnWallets(t, r.app)
	const invoice = "lntb100u1pjxyzacd"
	r.walletFile("paid-invoices.json", `["`+invoice+`"]`)
	original := r.addSend("invoice", invoice, "btc", 10000, "paid", "", now())
	msg := r.post("web-wallet-invoice", "wallet", url.Values{"code": {invoice}})
	if !strings.Contains(msg, "already paying that invoice") {
		t.Fatal(msg)
	}
	r.checkSend(original, "paid", "")
	r.checkSend(original+1, "", "")
}

func TestBegunUnconfirmedRefusal(t *testing.T) {
	r := newArcaRig(t)
	everyAccountMayDrawOnWallets(t, r.app)
	const invoice = "lntb100u1pjxyzacd"
	r.walletFile("paid-invoices.json", `["`+invoice+`"]`)
	r.addSend("invoice", "another", "btc", 10000, "paid", "", now())
	reserved := r.addSend("invoice", invoice, "btc", 10000, "reserved", "", now())
	r.post("web-wallet-invoice", "wallet", url.Values{"code": {invoice}})
	r.checkSend(reserved+1, "begun", "")
	r.walletFile("fail-bitcoin", "")
	r.walletFile("btc-history.json", "["+strings.Replace(btcMovement(invoice, "failed", ""), "-42", "-10000", 1)+"]")
	r.app.reconcileBegun(reserved + 1)
	r.checkSend(reserved+1, "begun", "")
}

func TestBegunWorkerInvoiceError(t *testing.T) {
	r := newArcaRig(t)
	everyAccountMayDrawOnWallets(t, r.app)
	const invoice = "lntb100u1pjxyzacd"
	hash := strings.Repeat("d", 64)
	r.walletFile("fail-lightning", "")
	r.walletFile("btc-history.json", "["+strings.Replace(btcMovement(invoice, "successful", hash), "-42", "-10000", 1)+"]")
	id := r.addSend("invoice", "", "", 0, "reserved", "", now())
	_, err := r.app.db.Exec(`INSERT INTO arca_jobs(user_id,purpose,kind,target,send_id,idempotency_key,state,created_at,updated_at)
		VALUES(1,'invoice','pay_invoice',?,?,'invoice','queued',0,0)`, invoice, id)
	if err != nil {
		t.Fatal(err)
	}
	startTestArcaWorker(t, r.app)
	waitArca(t, func() bool {
		var state string
		return r.app.db.QueryRow("SELECT state FROM arca_jobs WHERE send_id=?", id).Scan(&state) == nil && state == "failed"
	})
	r.checkSend(id, "paid", hash)
	if r.calls("lightning") != 1 {
		t.Fatal("expected one payment attempt")
	}
}

func TestBegunWorkerStartup(t *testing.T) {
	r := newArcaRig(t)
	hash := strings.Repeat("a", 64)
	r.walletFile("payments.json", `{"`+hash+`":{"invoice":"inv","asset":"asset","amount":"42","state":"paid"}}`)
	id := r.addSend("invoice", "inv", "asset", 42, "begun", "", now())
	untouched := []int64{
		r.addSend("invoice", "", "asset", 42, "begun", "", 0),
		r.addSend("invoice", "inv", "", 42, "begun", "", 0),
		r.addSend("invoice", "inv", "asset", 0, "begun", "", 0),
		r.addSend("roundtrip", "inv", "asset", 42, "begun", "", 0),
		r.addSend("name", "inv", "asset", 42, "begun", "", 0),
	}
	_, err := r.app.db.Exec(`INSERT INTO arca_jobs(user_id,purpose,kind,idempotency_key,state,created_at,updated_at)
		VALUES(1,'code','new_code','code:1:code:0','queued',0,0)`)
	if err != nil {
		t.Fatal(err)
	}
	startTestArcaWorker(t, r.app)
	waitArca(t, func() bool { return r.app.codeOf(1, "code") != nil })
	calls, err := os.ReadFile(filepath.Join(r.dir, "calls.log"))
	if err != nil || !strings.HasPrefix(string(calls), "lightning\nreceive\n") {
		t.Fatalf("startup calls %q, err %v", calls, err)
	}
	r.checkSend(id, "paid", hash)
	for _, id := range untouched {
		r.checkSend(id, "begun", "")
	}
}

func TestBegunSendSnapshots(t *testing.T) {
	asset := strings.Repeat("ab", 32)
	live := `{"leaf_id":"one","asset":"` + asset + `","state":"live","spent_by":null}`
	second := strings.Replace(live, "one", "two", 1)
	other := strings.Replace(second, asset, "other", 1)
	for _, tc := range []struct {
		name, before, after string
		release             bool
	}{
		{"unchanged", live, live, true},
		{"reordered", live + "," + second, second + "," + live, true},
		{"other asset", live, live + "," + other, true},
		{"sending", live, strings.Replace(live, "live", "sending", 1), false},
		{"spent", live, strings.Replace(live, "live", "spent", 1), false},
		{"different spender", live, strings.Replace(live, "null", `"transfer"`, 1), false},
		{"new spent coin", live, live + "," + strings.Replace(second, "live", "spent", 1), false},
		{"replaced leaf", live, second, false},
		{"missing leaf", live, "", false},
		{"empty", "", "", false},
		{"none for asset", other, other, false},
		{"duplicate leaf", live + "," + live, live, false},
		{"missing state", strings.Replace(live, "live", "", 1), strings.Replace(live, "live", "", 1), false},
		{"before error", "error", live, false},
		{"after error", live, "error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newArcaRig(t)
			everyAccountMayDrawOnWallets(t, r.app)
			r.walletFile("fail-send", "")
			if tc.before == "error" {
				r.walletFile("fail-coins", "")
			} else {
				r.walletFile("coins.json", "["+tc.before+"]")
			}
			if tc.after == "error" {
				r.walletFile("after-send-fail-coins", "")
			} else {
				r.walletFile("after-send-coins.json", "["+tc.after+"]")
			}
			msg := r.post("web-wallet-roundtrip", "wallet", url.Values{"code": {theirCode()}})
			calls, err := os.ReadFile(filepath.Join(r.dir, "calls.log"))
			if err != nil || !strings.Contains(msg, "could not pay that code") || !strings.Contains(string(calls), "coins\nsend\ncoins\n") {
				t.Fatalf("response %q, calls %q, err %v", msg, calls, err)
			}
			if tc.release {
				r.checkSend(1, "", "")
				return
			}
			r.checkSend(1, "begun", "")
			var owner, gotAsset string
			var atoms int64
			err = r.app.db.QueryRow("SELECT target,asset,atoms FROM arca_sends WHERE id=1").Scan(&owner, &gotAsset, &atoms)
			if err != nil || owner != strings.Repeat("0c", 32) || gotAsset != asset || atoms <= 0 {
				t.Fatalf("identity (%q, %q, %d), err %v", owner, gotAsset, atoms, err)
			}
		})
	}
}
