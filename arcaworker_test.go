package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func waitArca(t *testing.T, f func() bool) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("wallet condition timed out")
}
func startTestArcaWorker(t *testing.T, a *App) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done, err := a.startArcaWorker(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("worker did not stop")
		}
	}
	t.Cleanup(stop)
	return stop
}
func workerTarget() string {
	b, _ := json.Marshal(requestDetails{Kind: "request", Operator: strings.Repeat("aa", 32), Genesis: strings.Repeat("bb", 32), Owner: strings.Repeat("cc", 32), OwnerNonce: strings.Repeat("dd", 32), Until: 9999999999})
	return "arca:" + hex.EncodeToString(b)
}

func TestArcaWorkerSlowSyncHTTP(t *testing.T) {
	a, srv, client := newTestServer(t)
	everyAccountMayDrawOnWallets(t, a)
	a.cfg.ArcaBin, _ = filepath.Abs("testdata/fake-arca.py")
	a.cfg.ArcaDatadir = t.TempDir()
	register(t, client, srv.URL, "worker@x.io")
	a.db.Exec("INSERT INTO wallet_links(user_id,address,pubkey,created_at) VALUES(1,'tb1qlinked','02ab',0)")
	csrf := csrfOf(t, client, srv.URL+"/account")
	os.WriteFile(filepath.Join(a.cfg.ArcaDatadir, "slow-sync"), []byte("30"), 0600)
	stop := startTestArcaWorker(t, a)
	waitArca(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(a.cfg.ArcaDatadir, "calls.log"))
		return strings.Contains(string(b), "sync\n")
	})
	for _, slug := range []string{"web-wallet-pay", "web-wallet-roundtrip", "web-wallet-invoice"} {
		before := time.Now()
		get(t, client, srv.URL+"/tasks/"+slug)
		code := workerTarget()
		if slug == "web-wallet-invoice" {
			code = "bitcoin:tb1qlinked?sequentia=" + workerTarget() + "&lightning=" + btcInvoice
		}
		m := from(t, client, "10.1.2.3", srv.URL+"/tasks/"+slug+"/wallet", url.Values{"csrf": {csrf}, "code": {code}})
		if !strings.Contains(m, "queued") {
			t.Fatalf("not queued: %s", m)
		}
		from(t, client, "10.1.2.3", srv.URL+"/tasks/"+slug+"/submit", url.Values{"csrf": {csrf}})
		if time.Since(before) >= time.Second {
			t.Fatal("HTTP waited on sync")
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := a.enqueueCode(1, "code", "", 0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM arca_jobs").Scan(&n)
	if n != 3 {
		t.Fatalf("duplicate jobs: %d", n)
	}
	stop()
	// Restart with queued reservations intact and verify live refusal releases one.
	os.Remove(filepath.Join(a.cfg.ArcaDatadir, "slow-sync"))
	os.WriteFile(filepath.Join(a.cfg.ArcaDatadir, "balance.json"), []byte(`{"arca":{}}`), 0600)
	b := NewApp(a.cfg, a.db)
	startTestArcaWorker(t, b)
	waitArca(t, func() bool {
		b.db.QueryRow("SELECT COUNT(*) FROM arca_jobs WHERE state IN ('queued','running')").Scan(&n)
		return n == 0
	})
	var state string
	b.db.QueryRow("SELECT state FROM arca_jobs WHERE kind='send'").Scan(&state)
	if state != "failed" {
		t.Fatalf("live refusal: %s", state)
	}
	b.db.QueryRow("SELECT COUNT(*) FROM arca_sends WHERE purpose='roundtrip'").Scan(&n)
	if n != 0 {
		t.Fatal("refused reservation retained")
	}
	if c := b.codeOf(1, "invoice"); c == nil || c.Ark == "" {
		t.Fatal("queued invoice lost its receive code or Bitcoin return address")
	}
	if view := b.arcaViewFor(&User{ID: 1}, &Task{CheckKind: "arca-invoice"}); view.JobStatus != "" || view.Code == "" || view.Ready || view.InvoicePending {
		t.Fatalf("paid invoice before return: %+v", view)
	}
	if b.codeOf(1, "code") == nil {
		t.Fatal("queued receive not recovered")
	}
}

func TestArcaWorkerRecoveryAndBound(t *testing.T) {
	a, _, _ := newTestServer(t)
	a.db.Exec("INSERT INTO users(id,email,pass_hash,claim_code,created_at) VALUES(1,'recover@x.io','','recover',0)")
	// Use a canceled context to inspect recovery without executing work.
	a.db.Exec("INSERT INTO arca_sends(id,user_id,purpose,target,asset,atoms,state,created_at) VALUES(1,1,'roundtrip','','',0,'reserved',0),(2,1,'name','','',0,'reserved',0),(3,1,'invoice','','',0,'begun',0)")
	for _, v := range []struct {
		id      int
		purpose string
	}{{1, "roundtrip"}, {3, "invoice"}} {
		_, err := a.db.Exec("INSERT INTO arca_jobs(user_id,purpose,kind,send_id,idempotency_key,state,created_at,updated_at) VALUES(1,?,'send',?,?,'running',0,0)", v.purpose, v.id, v.purpose)
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done, err := a.startArcaWorker(ctx)
	if err != nil {
		t.Fatal(err)
	}
	<-done
	clearReservations(a.db)
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM arca_sends").Scan(&n)
	if n != 2 {
		t.Fatalf("reservation recovery: %d", n)
	}
	var state string
	a.db.QueryRow("SELECT state FROM arca_jobs WHERE send_id=3").Scan(&state)
	if state != "failed" {
		t.Fatal("ambiguous job retried")
	}
	a.db.QueryRow("SELECT state FROM arca_sends WHERE id=3").Scan(&state)
	if state != "begun" {
		t.Fatal("begun changed")
	}
	for i := 1; i < arcaQueueLimit; i++ {
		if err := a.enqueueArca(1, "p"+strings.Repeat("x", i), "new_code", "", "", 0, 0, "k"+strings.Repeat("x", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.enqueueCode(1, "overflow", "", 0); err == nil {
		t.Fatal("unbounded queue")
	}
}

func TestArcaWorkerSnapshots(t *testing.T) {
	a, _, _ := newTestServer(t)
	a.arcaWorker = &arcaWorker{wake: make(chan struct{}, 1)}
	a.caps = invoiceCaps{at: time.Now().Add(-2 * capsFresh), list: []invoiceCap{{Asset: "asset", Atoms: 100}}}
	before := time.Now()
	if why := a.invoiceRefusal("asset", 1); !strings.Contains(why, "updating") {
		t.Fatalf("stale caps: %s", why)
	}
	if len(a.shownCaps()) != 1 || a.shownCaps()[0].Asset != "btc" {
		t.Fatal("stale caps displayed")
	}
	if a.arcaAddress() != "" {
		t.Fatal("unknown address")
	}
	if op, _ := a.arcaChain(); op != "" {
		t.Fatal("unknown chain")
	}
	if _, at := a.balanceSnapshot(); !at.IsZero() {
		t.Fatal("unknown balance timestamp")
	}
	if time.Since(before) >= time.Second {
		t.Fatal("snapshot read blocked")
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/", nil)
	a.payCode(w, r, &User{ID: 1}, "/", "roundtrip", workerTarget(), "", &paySlot{})
	if !strings.Contains(w.Header().Get("Location"), "updating") {
		t.Fatal("unknown metadata accepted")
	}
}

func TestArcaWorkerInterruptedSendNeverRetries(t *testing.T) {
	a, _, _ := newTestServer(t)
	a.cfg.ArcaBin, _ = filepath.Abs("testdata/fake-arca.py")
	a.cfg.ArcaDatadir = t.TempDir()
	if _, err := createUser(a.db, "interrupted@x.io", "", "interrupted", ""); err != nil {
		t.Fatal(err)
	}
	everyAccountMayDrawOnWallets(t, a)
	a.db.Exec("INSERT INTO wallet_links(user_id,address,pubkey,created_at) VALUES(1,'tb1qlinked','02ab',0)")
	target := workerTarget()
	if _, err := a.db.Exec("INSERT INTO arca_sends(id,user_id,purpose,target,asset,atoms,state,created_at) VALUES(1,1,'roundtrip','','',0,'reserved',0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec("INSERT INTO arca_jobs(user_id,purpose,kind,target,send_id,idempotency_key,state,created_at,updated_at) VALUES(1,'roundtrip','send',?,1,'interrupted','queued',0,0)", target); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(a.cfg.ArcaDatadir, "slow-send"), []byte("30"), 0600)
	stop := startTestArcaWorker(t, a)
	waitArca(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(a.cfg.ArcaDatadir, "calls.log"))
		return strings.Contains(string(b), "send\n")
	})
	stop()
	var state string
	a.db.QueryRow("SELECT state FROM arca_sends WHERE id=1").Scan(&state)
	if state != "begun" {
		t.Fatalf("interrupted payment: %s", state)
	}
	// Exercise restart recovery of a crash before the terminal job write too.
	a.db.Exec("UPDATE arca_jobs SET state='running' WHERE id=1")
	os.Remove(filepath.Join(a.cfg.ArcaDatadir, "slow-send"))
	b := NewApp(a.cfg, a.db)
	stopB := startTestArcaWorker(t, b)
	waitArca(t, func() bool {
		data, _ := os.ReadFile(filepath.Join(a.cfg.ArcaDatadir, "calls.log"))
		return strings.Contains(string(data), "sync\n")
	})
	stopB()
	data, _ := os.ReadFile(filepath.Join(a.cfg.ArcaDatadir, "calls.log"))
	if strings.Count(string(data), "send\n") != 1 {
		t.Fatalf("send retried: %s", data)
	}
	b.db.QueryRow("SELECT state FROM arca_sends WHERE id=1").Scan(&state)
	if state != "begun" {
		t.Fatal("recovery changed ambiguous send")
	}
}

func TestArcaWorkerCompletedPaymentIdempotency(t *testing.T) {
	a, _, _ := newTestServer(t)
	a.cfg.ArcaBin, _ = filepath.Abs("testdata/fake-arca.py")
	a.cfg.ArcaDatadir = t.TempDir()
	if _, err := createUser(a.db, "once@x.io", "", "once", ""); err != nil {
		t.Fatal(err)
	}
	everyAccountMayDrawOnWallets(t, a)
	a.db.Exec("INSERT INTO wallet_links(user_id,address,pubkey,created_at) VALUES(1,'tb1qlinked','02ab',0)")
	// Install the queue without starting execution, as during startup recovery.
	a.arcaWorker = &arcaWorker{wake: make(chan struct{}, 1)}
	a.db.Exec("INSERT INTO arca_sends(id,user_id,purpose,target,asset,atoms,state,created_at) VALUES(1,1,'roundtrip','','',0,'reserved',0)")
	target := workerTarget()
	key := "pay:1:roundtrip:" + target
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := a.enqueueArca(1, "roundtrip", "send", target, "", 0, 1, key); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	a.arcaWorker = nil
	startTestArcaWorker(t, a)
	waitArca(t, func() bool {
		var state string
		a.db.QueryRow("SELECT state FROM arca_jobs").Scan(&state)
		return state == "done"
	})
	for i := 0; i < 3; i++ {
		if err := a.enqueueArca(1, "roundtrip", "send", target, "", 0, 1, key); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM arca_jobs").Scan(&n)
	if n != 1 {
		t.Fatal("duplicate durable job")
	}
	data, err := os.ReadFile(filepath.Join(a.cfg.ArcaDatadir, "sends.json"))
	if err != nil {
		t.Fatal(err)
	}
	var sends []any
	if json.Unmarshal(data, &sends) != nil || len(sends) != 1 {
		t.Fatalf("double send: %s", data)
	}
	if a.codeOf(1, "roundtrip") == nil {
		t.Fatal("missing return code")
	}
}

func TestArcaWorkerYieldsBetweenSyncSteps(t *testing.T) {
	a, _, _ := newTestServer(t)
	a.cfg.ArcaBin, _ = filepath.Abs("testdata/fake-arca.py")
	a.cfg.ArcaDatadir = t.TempDir()
	if _, err := createUser(a.db, "fair@x.io", "", "fair", ""); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(a.cfg.ArcaDatadir, "slow-sync"), []byte("0.3"), 0600)
	startTestArcaWorker(t, a)
	waitArca(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(a.cfg.ArcaDatadir, "calls.log"))
		return strings.Contains(string(b), "sync\n")
	})
	if err := a.enqueueCode(1, "code", "", 0); err != nil {
		t.Fatal(err)
	}
	waitArca(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(a.cfg.ArcaDatadir, "calls.log"))
		return strings.Contains(string(b), "coins\n")
	})
	b, _ := os.ReadFile(filepath.Join(a.cfg.ArcaDatadir, "calls.log"))
	if !strings.Contains(string(b), "sync\nreceive\ncoins\n") {
		t.Fatalf("job did not run between sync steps: %s", b)
	}
}

func TestArcaWorkerRepeatName(t *testing.T) {
	a, _, _ := newTestServer(t)
	createUser(a.db, "repeat@x.io", "", "repeat", "")
	a.arcaWorker = &arcaWorker{wake: make(chan struct{}, 1)}
	for i := int64(1); i <= paymentsPerTask; i++ {
		a.db.Exec("INSERT INTO arca_sends(id,user_id,purpose,target,asset,atoms,state,created_at) VALUES(?,1,'name','','',0,'reserved',0)", i)
		var wg sync.WaitGroup
		for j := 0; j < 12; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := a.enqueueArca(1, "name", "pay_lnaddr", "same@example.com", "", 0, i, "same"); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		var n int
		a.db.QueryRow("SELECT COUNT(*) FROM arca_jobs").Scan(&n)
		if n != int(i) {
			t.Fatalf("jobs=%d, want %d", n, i)
		}
		a.db.Exec("UPDATE arca_sends SET state='sent' WHERE id=?", i)
		a.db.Exec("UPDATE arca_jobs SET state='done' WHERE send_id=?", i)
		if a.pendingArca(1, "name", "same@example.com", httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), "/") {
			t.Fatal("completed name request blocked a new payment")
		}

	}
}

func TestArcaWorkerRevokedEligibility(t *testing.T) {
	a, _, _ := newTestServer(t)
	createUser(a.db, "held@x.io", "", "held", "")
	everyAccountMayDrawOnWallets(t, a)
	a.db.Exec("INSERT INTO wallet_links(user_id,address,pubkey,created_at) VALUES(1,'tb1qlinked','02ab',0)")
	a.arcaWorker = &arcaWorker{wake: make(chan struct{}, 1)}
	a.db.Exec("INSERT INTO arca_sends(id,user_id,purpose,target,asset,atoms,state,created_at) VALUES(1,1,'name','','',0,'reserved',0)")
	if err := a.enqueueArca(1, "name", "pay_lnaddr", "same@example.com", "", 0, 1, "name"); err != nil {
		t.Fatal(err)
	}
	a.db.Exec("UPDATE users SET held=1 WHERE id=1")
	a.runArcaJob()
	var state string
	a.db.QueryRow("SELECT state FROM arca_jobs").Scan(&state)
	if state != "failed" {
		t.Fatalf("state=%s", state)
	}
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM arca_sends").Scan(&n)
	if n != 0 {
		t.Fatal("reservation retained")
	}
}

func TestArcaWorkerCapsGrace(t *testing.T) {
	a, _, _ := newTestServer(t)
	a.arcaWorker = &arcaWorker{}
	a.caps = invoiceCaps{at: time.Now().Add(-15 * time.Minute), list: []invoiceCap{{Asset: "asset", Atoms: 100}}}
	if why := a.invoiceRefusal("asset", 1); why != "" {
		t.Fatal(why)
	}
	a.caps.at = time.Now().Add(-31 * time.Minute)
	if why := a.invoiceRefusal("asset", 1); !strings.Contains(why, "updating") {
		t.Fatal(why)
	}
}

func TestQueuedInvoiceRechecksLinkAndReplay(t *testing.T) {
	a, srv, client := newTestServer(t)
	everyAccountMayDrawOnWallets(t, a)
	a.cfg.ArcaBin, _ = filepath.Abs("testdata/fake-arca.py")
	a.cfg.ArcaDatadir = t.TempDir()
	register(t, client, srv.URL, "queue@example.com")
	other, err := createUser(a.db, "prior@example.com", "", "prior", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec("INSERT INTO wallet_links VALUES(1,'tb1qlinked','02ab',0)"); err != nil {
		t.Fatal(err)
	}
	a.arcaWorker = &arcaWorker{wake: make(chan struct{}, 1)}
	runner := &App{db: a.db, cfg: a.cfg, arcaContext: context.Background()}
	csrf := csrfOf(t, client, srv.URL+"/account")
	ask := func(want string) {
		t.Helper()
		m := from(t, client, "10.9.9.8", srv.URL+"/tasks/web-wallet-invoice/wallet", url.Values{"csrf": {csrf}, "code": {"bitcoin:tb1qlinked?lightning=" + btcInvoice}})
		if !strings.Contains(m, want) {
			t.Fatalf("got %q, want %q", m, want)
		}
	}
	run := func(want string) {
		t.Helper()
		if !runner.runArcaJob() {
			t.Fatal("no job")
		}
		var why string
		if err := a.db.QueryRow("SELECT error FROM arca_jobs WHERE state='failed'").Scan(&why); err != nil || !strings.Contains(why, want) {
			t.Fatalf("job refusal %q: %v", why, err)
		}
	}
	ask("queued")
	a.db.Exec("UPDATE wallet_links SET address='tb1qchanged'")
	run("does not match")
	a.db.Exec("UPDATE wallet_links SET address='tb1qlinked'")
	ask("queued")
	if _, err := a.db.Exec("INSERT INTO arca_sends(user_id,purpose,target,asset,atoms,state,ref,created_at) VALUES(?,'invoice',?,'btc',5000,'begun',?,?)", other, namedInvoice, strings.Repeat("EF", 32), now()); err != nil {
		t.Fatal(err)
	}
	run(invoiceUsed)
	ask(invoiceUsed)
	var n int
	if err := a.db.QueryRow("SELECT COUNT(*) FROM arca_sends WHERE user_id=1").Scan(&n); err != nil || n != 0 {
		t.Fatalf("refused jobs left %d reservations: %v", n, err)
	}
}
