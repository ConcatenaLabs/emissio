package main

import (
	"context"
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
	returned := record(hash, "returned")
	other := func(state string) string { return record(strings.Repeat("b", 64), state) }
	for _, tc := range []struct{ name, records, want string }{
		{"failed", record(hash, "failed"), "begun"},
		{"returned", returned, "released"},
		{"all terminal", returned + "," + other("returned"), "released"},
		{"also failed", returned + "," + other("failed"), "begun"},
		{"still paying", returned + "," + other("paying"), "begun"},
		{"requested", returned + "," + other("requested"), "begun"},
		{"also paid", returned + "," + other("paid"), "begun"},
		{"unknown", returned + "," + other("unknown"), "begun"},
		{"unexpected state", returned + "," + other("new"), "begun"},
		{"missing state", returned + "," + other(""), "begun"},
		{"wrong amount", strings.Replace(returned, "42", "43", 1), "begun"},
		{"wrong asset", strings.Replace(returned, `:"asset"`, `:"other"`, 1), "begun"},
		{"invalid hash", record("bad", "returned"), "begun"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newBegunRig(t)
			id := r.addSend("invoice", "INV", "asset", 42, "begun", "", now())
			r.walletFile("payments.json", "{"+tc.records+"}")
			r.app.reconcileBegun(id)
			r.checkSend(id, tc.want, "")
		})
	}
}

func btcMovement(invoice, status, hash string) string {
	return btcMovementFor(invoice, status, hash, 42)
}

func btcMovementFor(invoice, status, hash string, sats int64) string {
	return fmt.Sprintf(`{"subsystem":{"name":"bark.lightning_send"},"status":%q,
		"intended_balance_sat":-%d,"metadata":{"payment_hash":%q},
		"sent_to":[{"destination":{"type":"invoice","value":%q}}]}`, status, sats, hash, invoice)
}

func TestBegunBitcoinOutcomes(t *testing.T) {
	hash := strings.Repeat("b", 64)
	paid := btcMovement("INV", "successful", hash)
	failed := btcMovement("inv", "failed", "")
	pending := btcMovement("inv", "pending", hash)
	for _, tc := range []struct{ name, moves, state, ref string }{
		{"case insensitive", paid, "paid", hash},
		{"failed", failed, "released", ""},
		{"canceled", btcMovement("inv", "canceled", ""), "released", ""},
		{"cancelled", btcMovement("inv", "cancelled", ""), "released", ""},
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
			r.walletFile("payments.json", `{"`+hash+`":{"invoice":"inv","asset":"asset","amount":"42","state":"paid"},
				"`+strings.ToUpper(hash)+`":{"invoice":"another","asset":"asset","amount":"42","state":"paid"}}`)
			r.walletFile("btc-history.json", "["+btcMovement("inv", "successful", hash)+","+btcMovement("another", "successful", strings.ToUpper(hash))+"]")
			created := now() - 700
			first := r.addSend("invoice", "inv", asset, 42, "begun", "", created)
			second := r.addSend("invoice", "another", asset, 42, "begun", "", now())
			r.app.reconcileBegunRows(600)
			r.checkSend(first, "paid", hash)
			r.checkSend(second, "begun", "")
			r.app.reconcileBegun(second)
			r.checkSend(second, "released", "")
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
			original := r.addSend("invoice", "another", asset, 42, "paying", hash, now())
			r.app.reconcileBegun(id)
			r.checkSend(id, "released", "")
			r.checkSend(original, "paying", hash)
		})
	}
}

func TestBegunTwoRowsOldestWins(t *testing.T) {
	for _, asset := range []string{"asset", "btc"} {
		t.Run(asset, func(t *testing.T) {
			r := newBegunRig(t)
			hash := strings.Repeat("d", 64)
			r.walletFile("payments.json", `{"`+hash+`":{"invoice":"inv","asset":"asset","amount":"42","state":"paid"}}`)
			r.walletFile("btc-history.json", "["+btcMovement("inv", "successful", hash)+"]")
			older := r.addSend("invoice", "inv", asset, 42, "begun", "", now()-600)
			newer := r.addSend("invoice", "INV", asset, 42, "begun", "", now()-600)
			r.app.reconcileBegunRows(0)
			r.checkSend(older, "paid", hash)
			r.checkSend(newer, "released", "")
		})
	}
}

const linkedInvoicePrefix = "bitcoin:tb1qlinked?lightning="

func TestBegunCrossAccountReplay(t *testing.T) {
	r := newArcaRig(t)
	everyAccountMayDrawOnWallets(t, r.app)
	uid, err := createUser(r.app.db, "original@example.com", "", "abc", "")
	if err != nil {
		t.Fatal(err)
	}
	const invoice = btcInvoice
	original := r.addSend("invoice", strings.ToUpper(invoice), "btc", 10000, "paid", "", now())
	if _, err := r.app.db.Exec("UPDATE arca_sends SET user_id=? WHERE id=?", uid, original); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"  LnTb" + invoice[4:] + " ", strings.ToUpper(invoice)} {
		msg := r.post("web-wallet-invoice", "wallet", url.Values{"code": {linkedInvoicePrefix + code}})
		if !strings.Contains(msg, "new receive code in your linked web wallet") || r.calls("lightning") != 0 {
			t.Fatal(msg)
		}
		r.checkSend(original+1, "", "")
	}
	// A replay left begun by an earlier version must not claim the payment.
	id := r.addSend("invoice", invoice, "btc", 10000, "begun", "", now())
	r.walletFile("btc-history.json", "["+btcMovementFor(invoice, "successful", strings.Repeat("ef", 32), 10000)+"]")
	r.app.reconcileBegunInvoice(id)
	r.checkSend(id, "begun", "")
	r.app.reconcileBegun(id)
	r.checkSend(id, "released", "")
	r.checkSend(original, "paid", "")
}

func TestBegunInactiveClaims(t *testing.T) {
	r := newBegunRig(t)
	for i, state := range []string{"failed", "returned", "canceled", "cancelled", "released", "reserved"} {
		hash := fmt.Sprintf("%064x", i+1)
		target := "inv-" + state
		other := r.addSend("invoice", strings.ToUpper(target), "btc", 42, state, hash, now())
		id := r.addSend("invoice", "", "", 0, "reserved", "", now())
		err := r.app.beginInvoicePayment(&paySlot{id: id}, target, hash, "btc", 42)
		var wantRef string
		if state == "reserved" {
			wantRef = hash
			if err != nil {
				t.Fatal(err)
			}
		} else {
			if err != errInvoiceUsed {
				t.Fatalf("prior state %s: %v", state, err)
			}
			r.checkSend(id, "reserved", "")
			id = r.addSend("invoice", target, "btc", 42, "begun", "", now())
		}
		p := begunInvoice{id: id, target: target, asset: "btc", atoms: 42}
		r.app.settleBegun(p, invoiceOutcome{ref: hash}, true)
		r.checkSend(id, "begun", wantRef)
		if state == "released" {
			r.app.settleBegun(p, invoiceOutcome{failed: true}, true)
			r.checkSend(id, "begun", "")
		}
		r.checkSend(other, state, hash)
	}
}

func TestBegunDuplicateRefusal(t *testing.T) {
	for _, tc := range []struct {
		state, purpose, asset string
		atoms                 int64
		want                  string
	}{
		{"paid", "invoice", "btc", 10000, "released"},
		{"begun", "invoice", "btc", 10000, "released"},
		{"paid", "invoice", "btc", 10001, "begun"},
		{"paid", "invoice", "asset", 10000, "begun"},
		{"sent", "roundtrip", "btc", 10000, "begun"},
		{"failed", "invoice", "btc", 10000, "begun"},
		{"returned", "invoice", "btc", 10000, "begun"},
		{"canceled", "invoice", "btc", 10000, "begun"},
		{"cancelled", "invoice", "btc", 10000, "begun"},
		{"released", "invoice", "btc", 10000, "begun"},
		{"reserved", "invoice", "btc", 10000, "begun"},
	} {
		t.Run(fmt.Sprintf("%s/%s/%d", tc.state, tc.asset, tc.atoms), func(t *testing.T) {
			r := newArcaRig(t)
			everyAccountMayDrawOnWallets(t, r.app)
			const invoice = btcInvoice
			r.walletFile("paid-invoices.json", `["`+invoice+`"]`)
			uid, err := createUser(r.app.db, "other@example.com", "", "other", "")
			if err != nil {
				t.Fatal(err)
			}
			// Make the other account's target visible only after the atomic begin.
			other := r.addSend(tc.purpose, "", tc.asset, tc.atoms, tc.state, "", now())
			if _, err := r.app.db.Exec("UPDATE arca_sends SET user_id=? WHERE id=?", uid, other); err != nil {
				t.Fatal(err)
			}
			if _, err := r.app.db.Exec(`CREATE TRIGGER reveal_target AFTER UPDATE OF state ON arca_sends
				WHEN NEW.state='begun' BEGIN
					UPDATE arca_sends SET target=upper(NEW.target) WHERE user_id!=NEW.user_id;
				END`); err != nil {
				t.Fatal(err)
			}
			msg := r.post("web-wallet-invoice", "wallet", url.Values{"code": {linkedInvoicePrefix + invoice}})
			if !strings.Contains(msg, "already paying that invoice") || r.calls("lightning") != 1 {
				t.Fatal(msg)
			}
			r.checkSend(other, tc.state, "")
			r.checkSend(other+1, tc.want, strings.Repeat("ef", 32))
		})
	}
}

func TestBegunReleasedPayments(t *testing.T) {
	r := newArcaRig(t)
	everyAccountMayDrawOnWallets(t, r.app)
	const invoice = btcInvoice
	ref := strings.Repeat("a", 64)
	id := r.addSend("invoice", invoice, "btc", 10000, "begun", "", now())
	r.walletFile("btc-history.json", "["+btcMovementFor(invoice, "failed", "", 10000)+"]")
	r.app.reconcileBegun(id)
	r.checkSend(id, "released", "")
	for i := 1; i < max(paymentsPerTask, arcaSendsDay); i++ {
		r.addSend("invoice", fmt.Sprintf("other%d", i), "asset", 42, "released", ref, now())
	}
	r.addSend("roundtrip", "owner", "asset", 42, "released", "", now())
	if _, err := r.app.db.Exec("UPDATE arca_sends SET ip='10.7.7.7'"); err != nil {
		t.Fatal(err)
	}
	user := &User{ID: 1}
	for _, kind := range []string{"arca-invoice", "arca-roundtrip"} {
		if got := r.app.arcaCheck(kind, user); got.Verdict != vFail {
			t.Fatalf("%s check: %+v", kind, got)
		}
		if v := r.app.arcaViewFor(user, &Task{CheckKind: kind}); v.Sent || v.SentAt != 0 || v.Ready {
			t.Fatalf("%s view: %+v", kind, v)
		}
	}
	if msg := r.post("web-wallet-roundtrip", "wallet", url.Values{"renew": {"1"}}); !strings.Contains(msg, "has not paid you yet") {
		t.Fatal(msg)
	}
	r.app.followInvoices()
	if r.calls("lightning") != 0 {
		t.Fatal("followed a released invoice")
	}
	msg := r.post("web-wallet-invoice", "wallet", url.Values{"code": {linkedInvoicePrefix + strings.ToUpper(invoice)}})
	if !strings.Contains(msg, "new receive code in your linked web wallet") || r.calls("lightning") != 0 {
		t.Fatal(msg)
	}
	msg = r.post("web-wallet-invoice", "wallet", url.Values{"code": {linkedInvoicePrefix + " LnTb" + namedInvoice[4:] + " "}})
	if !strings.Contains(msg, "paid your invoice") || r.calls("lightning") != 1 {
		t.Fatal(msg)
	}
	var target string
	if err := r.app.db.QueryRow("SELECT target FROM arca_sends WHERE state='paid'").Scan(&target); err != nil || target != namedInvoice {
		t.Fatalf("stored invoice %q, err %v", target, err)
	}
	r.checkSend(id, "released", "")
}

func TestBegunReleasedWorkerRestart(t *testing.T) {
	r := newArcaRig(t)
	everyAccountMayDrawOnWallets(t, r.app)
	const invoice = btcInvoice
	id := r.addSend("invoice", invoice, "btc", 10000, "released", "", now())
	if _, err := r.app.db.Exec(`INSERT INTO arca_jobs(user_id,purpose,kind,target,send_id,idempotency_key,state,created_at,updated_at)
		VALUES(1,'invoice','pay_invoice',?,?,'invoice','running',0,0)`, invoice, id); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done, err := r.app.startArcaWorker(ctx)
	if err != nil {
		t.Fatal(err)
	}
	<-done
	msg := r.post("web-wallet-invoice", "wallet", url.Values{"code": {linkedInvoicePrefix + invoice}})
	if !strings.Contains(msg, "new receive code in your linked web wallet") {
		t.Fatal(msg)
	}
	var state, why string
	if err := r.app.db.QueryRow("SELECT state,error FROM arca_jobs WHERE send_id=?", id).Scan(&state, &why); err != nil || state != "failed" || strings.Contains(why, "reconciliation") {
		t.Fatalf("job %q, %q, err %v", state, why, err)
	}
	r.checkSend(id, "released", "")

	paid := r.addSend("invoice", namedInvoice, "btc", 5000, "paid", "", now())
	if _, err := r.app.db.Exec(`INSERT INTO arca_jobs(user_id,purpose,kind,target,send_id,idempotency_key,state,result,created_at,updated_at)
		VALUES(1,'invoice','pay_invoice',?,?,'paid','done','Emissio paid your invoice.',0,0)`, strings.ToUpper(namedInvoice), paid); err != nil {
		t.Fatal(err)
	}
	msg = r.post("web-wallet-invoice", "wallet", url.Values{"code": {linkedInvoicePrefix + "LnTb" + namedInvoice[4:]}})
	if !strings.Contains(msg, "new receive code in your linked web wallet") {
		t.Fatal(msg)
	}
	r.checkSend(paid, "paid", "")
}

func TestBegunUnconfirmedRefusal(t *testing.T) {
	r := newArcaRig(t)
	everyAccountMayDrawOnWallets(t, r.app)
	const invoice = btcInvoice
	r.walletFile("paid-invoices.json", `["`+invoice+`"]`)
	r.addSend("invoice", "another", "btc", 10000, "paid", "", now())
	reserved := r.addSend("invoice", invoice, "btc", 10000, "reserved", "", now())
	r.post("web-wallet-invoice", "wallet", url.Values{"code": {linkedInvoicePrefix + invoice}})
	r.checkSend(reserved+1, "begun", strings.Repeat("ef", 32))
	r.walletFile("fail-bitcoin", "")
	r.walletFile("btc-history.json", "["+btcMovementFor(invoice, "failed", "", 10000)+"]")
	r.app.reconcileBegun(reserved + 1)
	r.checkSend(reserved+1, "begun", strings.Repeat("ef", 32))
}

func TestBegunWorkerInvoiceError(t *testing.T) {
	r := newArcaRig(t)
	everyAccountMayDrawOnWallets(t, r.app)
	const invoice = btcInvoice
	hash := strings.Repeat("ef", 32)
	r.walletFile("fail-lightning", "")
	r.walletFile("btc-history.json", "["+btcMovementFor(invoice, "successful", hash, 10000)+"]")
	id := r.addSend("invoice", "", "", 0, "reserved", "", now())
	_, err := r.app.db.Exec(`INSERT INTO arca_jobs(user_id,purpose,kind,target,send_id,idempotency_key,state,created_at,updated_at)
		VALUES(1,'invoice','pay_invoice',?,?,'invoice','queued',0,0)`, linkedInvoicePrefix+invoice, id)
	if err != nil {
		t.Fatal(err)
	}
	startTestArcaWorker(t, r.app)
	waitArca(t, func() bool {
		var state string
		return r.app.db.QueryRow("SELECT state FROM arca_jobs WHERE send_id=?", id).Scan(&state) == nil && state == "failed"
	})
	r.checkSend(id, "paid", hash)
	if c := r.app.codeOf(1, "invoice"); c == nil || c.Ark == "" {
		t.Fatal("missing Bitcoin return address after reconciliation")
	}
	if v := r.app.arcaViewFor(&User{ID: 1}, &Task{CheckKind: "arca-invoice"}); v.JobStatus != "" || v.Code == "" || v.Ready {
		t.Fatalf("reconciled invoice before return: %+v", v)
	}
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
		r.addSend("invoice", "other", "", 42, "begun", "", 0),
		r.addSend("invoice", "other", "asset", 0, "begun", "", 0),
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
				r.checkSend(1, "released", "")
			} else {
				r.checkSend(1, "begun", "")
			}
			var owner, gotAsset string
			var atoms int64
			err = r.app.db.QueryRow("SELECT target,asset,atoms FROM arca_sends WHERE id=1").Scan(&owner, &gotAsset, &atoms)
			if err != nil || owner != strings.Repeat("0c", 32) || gotAsset != asset || atoms <= 0 {
				t.Fatalf("identity (%q, %q, %d), err %v", owner, gotAsset, atoms, err)
			}
		})
	}
}
