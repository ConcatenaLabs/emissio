package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// 1. A reviewer cannot approve any X verification while another verified X
// row still lacks an x_id, and the verifications page hides Approve and
// explains why. Other platforms remain approvable.
func TestReviewerCannotApproveXWhileIDlessVerifiedRowExists(t *testing.T) {
	e := newGateEnv(t)
	desk := e.admin()
	old := e.account("oldxrow")
	e.app.db.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, review_note, created_at, reviewed_at)
		VALUES (?, 'x', 'oldxhandle', 'https://x.com/oldxhandle/status/910001', 'verified', 'Checked automatically.', 0, 0)`, old.id)
	e.app.db.Exec("INSERT INTO ledger (user_id, amount, kind, ref_id, note, created_at) SELECT ?, 15, 'verification', id, 'Verified X account', 0 FROM verifications WHERE user_id = ?", old.id, old.id)

	// A renamed second account posts its code: it lands pending with its x_id.
	second := e.account("secondxrow")
	author := oldXID(91)
	e.postAs("910002", "renamedx", author, "code "+second.code, "")
	if m := e.verifyPost(second, "renamedx", "910002"); !strings.Contains(m, "A reviewer confirms it") {
		t.Fatalf("second X verify: %q", m)
	}
	var secondVid int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ? AND platform = 'x'", second.id).Scan(&secondVid)

	// A pending non-X verification must still be approvable.
	red := e.account("redditpending")
	e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'red_ok', 'pending', 0)", red.id)
	var redVid int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ? AND platform = 'reddit'", red.id).Scan(&redVid)

	// The admin verifications page must hide Approve on the pending X row and explain why.
	page := get(t, desk.c, e.srv.URL+"/admin/verifications")
	if !strings.Contains(page, "verified X accounts record no X account id") {
		t.Fatal("admin_verifications does not explain that id-less verified X rows block X approval")
	}
	xForm := fmt.Sprintf(`/admin/verifications/%d/review`, secondVid)
	xIdx := strings.Index(page, xForm)
	if xIdx < 0 {
		t.Fatal("pending X verification missing from admin_verifications")
	}
	xBlock := page[xIdx:]
	if end := strings.Index(xBlock, "</form>"); end > 0 {
		xBlock = xBlock[:end]
	}
	if strings.Contains(xBlock, `value="approve"`) {
		t.Fatal("admin_verifications still offers Approve on pending X row while an id-less verified X row exists")
	}

	// Direct POST to approve the pending X row must be refused.
	if m := e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", secondVid), url.Values{"action": {"approve"}}); !strings.Contains(m, "verified X accounts record no X account id") {
		t.Fatalf("approving X row while id-less verified X row exists was not refused: %q", m)
	}
	var st string
	e.app.db.QueryRow("SELECT status FROM verifications WHERE id = ?", secondVid).Scan(&st)
	if st != "pending" || e.ledgerSum(second.id, "") != 0 {
		t.Fatalf("pending X row changed despite id-less verified X row: status=%s ledger=%d", st, e.ledgerSum(second.id, ""))
	}

	// Non-X approval still works.
	if m := e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", redVid), url.Values{"action": {"approve"}}); !strings.Contains(m, "approved") {
		t.Fatalf("approving Reddit row while id-less X row exists failed: %q", m)
	}

	// Once the id-less X row is withdrawn, the pending X row can be approved.
	var oldVid int64
	e.app.db.QueryRow("SELECT id FROM verifications WHERE user_id = ? AND platform = 'x'", old.id).Scan(&oldVid)
	e.post(desk, fmt.Sprintf("/admin/verifications/%d/withdraw", oldVid), url.Values{"note": {"post gone before migration"}})
	if m := e.post(desk, fmt.Sprintf("/admin/verifications/%d/review", secondVid), url.Values{"action": {"approve"}}); !strings.Contains(m, "approved") {
		t.Fatalf("approving X row after id-less row withdrawn: %q", m)
	}
}

// 2. 205 pending manual submissions or security reports from unverified
// accounts must never bury a verified account's item behind LIMIT 200.
func TestVerifiedItemsNotBuriedByUnverifiedLimit200(t *testing.T) {
	t.Run("manual_submissions", func(t *testing.T) {
		e := newGateEnv(t)
		desk := e.admin()
		var taskID int64
		e.app.db.QueryRow("SELECT id FROM tasks WHERE slug = 'first-transaction'").Scan(&taskID)
		// 205 oldest pending submissions from unverified accounts.
		for i := 0; i < 205; i++ {
			uid, err := createUser(e.app.db, fmt.Sprintf("unver_sub_%d@example.com", i), "h", fmt.Sprintf("u%09d", i), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.app.db.Exec(`INSERT INTO submissions (user_id, task_id, notes, status, chain_note, created_at)
				VALUES (?, ?, ?, 'pending', 'manual review', ?)`, uid, taskID, fmt.Sprintf("unver-note-%d", i), int64(i+1)); err != nil {
				t.Fatal(err)
			}
		}
		// 1 newer pending submission from a verified account.
		v := e.account("verifiedsub")
		e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'verifiedsub_r', 'verified', 0)", v.id)
		if _, err := e.app.db.Exec(`INSERT INTO submissions (user_id, task_id, notes, status, chain_note, created_at)
			VALUES (?, ?, 'VERIFIED_SUB_MARKER', 'pending', 'manual review', 999)`, v.id, taskID); err != nil {
			t.Fatal(err)
		}
		q := get(t, desk.c, e.srv.URL+"/admin/queue")
		apartIdx := strings.Index(q, "data-apart")
		if apartIdx < 0 {
			t.Fatal("expected data-apart section for unverified items")
		}
		mainQueue := q[:apartIdx]
		if !strings.Contains(mainQueue, "VERIFIED_SUB_MARKER") {
			t.Fatal("verified account's pending submission was buried by 205 unverified submissions")
		}
	})

	t.Run("security_reports", func(t *testing.T) {
		e := newGateEnv(t)
		desk := e.admin()
		// 1 older security report from a verified account (lowest id; queryReports sorts DESC).
		v := e.account("verifiedrep")
		e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'verifiedrep_r', 'verified', 0)", v.id)
		if _, err := e.app.db.Exec(`INSERT INTO reports (user_id, title, severity, body, status, created_at)
			VALUES (?, 'VERIFIED_SEC_REPORT_MARKER', 'high', 'details', 'new', 1)`, v.id); err != nil {
			t.Fatal(err)
		}
		// 205 newer security reports from unverified accounts.
		for i := 0; i < 205; i++ {
			uid, err := createUser(e.app.db, fmt.Sprintf("unver_rep_%d@example.com", i), "h", fmt.Sprintf("r%09d", i), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.app.db.Exec(`INSERT INTO reports (user_id, title, severity, body, status, created_at)
				VALUES (?, ?, 'low', 'noise', 'new', ?)`, uid, fmt.Sprintf("unver-sec-%d", i), int64(i+2)); err != nil {
				t.Fatal(err)
			}
		}
		q := get(t, desk.c, e.srv.URL+"/admin/queue")
		if !strings.Contains(q, "VERIFIED_SEC_REPORT_MARKER") {
			t.Fatal("verified account's security report was pushed out of the main queue by 205 unverified security reports")
		}
	})
}

// 3. A held verified account sees no launch-payout promise, no "link one
// social account" waiting hint, and no "submit again" / retry hint on
// /account, /tasks, or /.
func TestHeldAccountSentencesOnAccountTasksAndHome(t *testing.T) {
	e := newGateEnv(t)
	desk := e.admin()
	h := e.account("heldverified")
	e.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (?, 'reddit', 'heldver_r', 'verified', 0)", h.id)
	// First task in path (link-web-wallet or first-transaction): give a rejected submission so it is Next,
	// plus an awaiting-verification submission on another task.
	var firstTaskID, secondTaskID int64
	e.app.db.QueryRow("SELECT id FROM tasks WHERE active = 1 ORDER BY sort, id LIMIT 1").Scan(&firstTaskID)
	e.app.db.QueryRow("SELECT id FROM tasks WHERE active = 1 AND id != ? ORDER BY sort, id LIMIT 1", firstTaskID).Scan(&secondTaskID)
	e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, review_note, created_at) VALUES (?, ?, 'rejected', 'bad proof', 1)", h.id, firstTaskID)
	e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) VALUES (?, ?, 'awaiting-verification', 2)", h.id, secondTaskID)
	e.post(desk, fmt.Sprintf("/admin/users/%d/hold", h.id), url.Values{"hold": {"1"}, "note": {"duplicate operator"}})

	acct := get(t, h.c, e.srv.URL+"/account")
	if strings.Contains(acct, "Your account qualifies for the launch payout.") {
		t.Fatal("/account promises launch payout to a held verified account")
	}
	if strings.Contains(acct, "when you link one social account") {
		t.Fatal("/account tells a held account its waiting items are credited when it links a social account")
	}
	if strings.Contains(acct, "submit again") || strings.Contains(acct, "You can submit again") {
		t.Fatal("/account tells a held account to submit again")
	}

	tasksPage := get(t, h.c, e.srv.URL+"/tasks")
	if strings.Contains(tasksPage, "submit it again") || strings.Contains(tasksPage, "Try again") {
		t.Fatal("/tasks shows a retry hint to a held account")
	}

	homePage := get(t, h.c, e.srv.URL+"/")
	if strings.Contains(homePage, "submit it again") {
		t.Fatal("/ shows a retry hint to a held account")
	}

	// Releasing the hold restores the normal sentences.
	e.post(desk, fmt.Sprintf("/admin/users/%d/hold", h.id), url.Values{"hold": {"0"}, "note": {"cleared after check"}})
	acctAfter := get(t, h.c, e.srv.URL+"/account")
	if !strings.Contains(acctAfter, "Your account qualifies for the launch payout.") {
		t.Fatal("/account does not show launch-payout qualification after hold release")
	}
}

// 4. On a web-wallet pay task page, do not promise "A reviewer approves it"
// when link-web-wallet was rejected or its reward cap is full.
func TestWebWalletPayFormWaitSentenceStates(t *testing.T) {
	r := newArcaRig(t)
	r.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (1, 'reddit', 'arca_ver', 'verified', 0)")
	var linkTaskID int64
	r.app.db.QueryRow("SELECT id FROM tasks WHERE check_kind = 'wallet-link'").Scan(&linkTaskID)

	// Case A: link-web-wallet submission was rejected.
	r.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, review_note, created_at) VALUES (1, ?, 'rejected', 'bad sig', 1)", linkTaskID)
	pRej := get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip")
	if strings.Contains(pRej, "A reviewer approves it") {
		t.Fatal("web-wallet task page promises reviewer approval when link-web-wallet was rejected")
	}
	if !strings.Contains(pRej, "rejected") || strings.Contains(pRej, "Ask Emissio to pay") {
		t.Fatalf("unexpected rejected link-web-wallet copy")
	}

	// Case B: link-web-wallet submission is pending, but the task's cap is full.
	r.app.db.Exec("UPDATE submissions SET status = 'pending' WHERE user_id = 1 AND task_id = ?", linkTaskID)
	other, _ := createUser(r.app.db, "capfiller@example.com", "h", "0000000099", "")
	r.app.db.Exec("UPDATE tasks SET cap = 1 WHERE id = ?", linkTaskID)
	r.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) VALUES (?, ?, 'approved', 1)", other, linkTaskID)
	pFull := get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip")
	if strings.Contains(pFull, "A reviewer approves it") {
		t.Fatal("web-wallet task page promises reviewer approval when link-web-wallet cap is full")
	}
	if !strings.Contains(pFull, "claimed") || strings.Contains(pFull, "Ask Emissio to pay") {
		t.Fatalf("unexpected full link-web-wallet copy")
	}

	// Case C: pending and under cap -> reviewer approval sentence applies.
	r.app.db.Exec("UPDATE tasks SET cap = 5000 WHERE id = ?", linkTaskID)
	pPend := get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip")
	if !strings.Contains(pPend, "A reviewer approves it") {
		t.Fatal("web-wallet task page missing reviewer approval sentence when link-web-wallet is pending and under cap")
	}
}

// 5. A stranger sending 10 wallet problem reports with a victim's public
// code must not exhaust the victim's own /bugs form daily allowance.
func TestStrangerWalletReportsDoNotExhaustVictimBugForm(t *testing.T) {
	e := newGateEnv(t)
	victim := e.account("bugvictim")
	for i := 0; i < 10; i++ {
		ip := fmt.Sprintf("10.0.%d.1", i/4+50)
		if s, out, _ := intake(t, e.srv.URL, ip, "application/json", report(fmt.Sprintf("stranger wallet %d", i), victim.code)); s != 201 {
			t.Fatalf("stranger wallet report %d: %d %v", i, s, out)
		}
	}
	m := e.post(victim, "/bugs", url.Values{
		"surface": {"explorer"},
		"title":   {"Victim own bug report"},
		"steps":   {"open explorer"},
		"actual":  {"blank screen"},
	})
	if !strings.Contains(m, "Report received") {
		t.Fatalf("victim's own bug form submission blocked by stranger wallet reports: %q", m)
	}
}

// 6. backfill-x-ids strips quotes on EMISSIO_X in the env file, exits
// non-zero on query/scan failure (while listed rows still exit 0), and
// install-on-box.sh stops emissio before backfill and restarts it on failure.
func TestBackfillQuotedEnvSelectErrorAndInstallStop(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go on the path to build the binary")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "emissio")
	if out, err := exec.Command(gobin, "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("quoted_env_and_listed_exit_zero", func(t *testing.T) {
		id1, id2 := oldXID(92), oldXID(93)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("id") {
			case "920001":
				fmt.Fprintf(w, `{"__typename":"Tweet","text":"ok","user":{"screen_name":"q1","id_str":%q}}`, id1)
			case "920002":
				fmt.Fprintf(w, `{"__typename":"Tweet","text":"ok","user":{"screen_name":"q2","id_str":%q}}`, id2)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		dbPath := filepath.Join(dir, "quoted.db")
		db, err := openDB(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		u1, _ := createUser(db, "q1@example.com", "h", "0000000101", "")
		u2, _ := createUser(db, "q2@example.com", "h", "0000000102", "")
		u3, _ := createUser(db, "q3@example.com", "h", "0000000103", "")
		db.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at) VALUES (?, 'x', 'q1', 'https://x.com/q1/status/920001', 'verified', 0)`, u1)
		db.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at) VALUES (?, 'x', 'q2', 'https://x.com/q2/status/920002', 'verified', 0)`, u2)
		db.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at) VALUES (?, 'x', 'q3', 'https://x.com/q3/status/920099', 'verified', 0)`, u3)
		db.Close()

		// Double-quoted EMISSIO_X="..."
		envDouble := filepath.Join(dir, "double.env")
		os.WriteFile(envDouble, []byte(fmt.Sprintf("EMISSIO_X=%q\n", srv.URL)), 0600)
		out, err := exec.Command("bash", "deploy/backfill-x-ids-before-install.sh", bin, dbPath, me.Username, dir, envDouble).CombinedOutput()
		if err != nil {
			t.Fatalf("double-quoted env backfill failed (listed rows must still exit 0): %v\n%s", err, out)
		}
		db, err = openDB(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var x1, x2 string
		db.QueryRow("SELECT x_id FROM verifications WHERE user_id = ?", u1).Scan(&x1)
		db.QueryRow("SELECT x_id FROM verifications WHERE user_id = ?", u2).Scan(&x2)
		if x1 != id1 || x2 != id2 {
			db.Close()
			t.Fatalf("double-quoted EMISSIO_X did not backfill ids: x1=%q (want %q) x2=%q (want %q)\nout:\n%s", x1, id1, x2, id2, out)
		}
		// Reset u2 and test single-quoted EMISSIO_X='...'
		db.Exec("UPDATE verifications SET x_id = '' WHERE user_id = ?", u2)
		db.Close()

		envSingle := filepath.Join(dir, "single.env")
		os.WriteFile(envSingle, []byte(fmt.Sprintf("EMISSIO_X='%s'\n", srv.URL)), 0600)
		out, err = exec.Command("bash", "deploy/backfill-x-ids-before-install.sh", bin, dbPath, me.Username, dir, envSingle).CombinedOutput()
		if err != nil {
			t.Fatalf("single-quoted env backfill failed: %v\n%s", err, out)
		}
		db, err = openDB(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.QueryRow("SELECT x_id FROM verifications WHERE user_id = ?", u2).Scan(&x2)
		if x2 != id2 {
			t.Fatalf("single-quoted EMISSIO_X did not backfill id: x2=%q (want %q)\nout:\n%s", x2, id2, out)
		}
	})

	t.Run("select_error_exits_nonzero", func(t *testing.T) {
		// Create a DB where evidence is nullable and NULL so scanning the SELECT fails.
		badPath := filepath.Join(dir, "badscan.db")
		db, err := openDB(badPath)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := createUser(db, "bad@example.com", "h", "0000000104", "")
		db.Exec(`DROP TABLE verifications`)
		db.Exec(`CREATE TABLE verifications (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL,
			platform TEXT NOT NULL,
			handle TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			check_note TEXT NOT NULL DEFAULT '',
			review_note TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			reviewed_at INTEGER NOT NULL DEFAULT 0,
			evidence TEXT,
			x_id TEXT NOT NULL DEFAULT ''
		)`)
		db.Exec(`INSERT INTO verifications (user_id, platform, handle, status, created_at, evidence, x_id) VALUES (?, 'x', 'null_ev', 'verified', 0, NULL, '')`, u)
		db.Close()

		out, err := exec.Command("bash", "deploy/backfill-x-ids-before-install.sh", bin, badPath, me.Username, dir).CombinedOutput()
		if err == nil {
			t.Fatalf("backfill-x-ids exited 0 despite SELECT/scan error:\n%s", out)
		}
		// Direct SELECT error (missing table) also returns an error from backfillXIDs.
		qdb, err := openDB(filepath.Join(dir, "dropverif.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer qdb.Close()
		qdb.Exec("DROP TABLE verifications")
		var buf strings.Builder
		if _, _, err := backfillXIDs(qdb, "http://127.0.0.1:9", &buf); err == nil {
			t.Fatalf("backfillXIDs returned nil error after DROP TABLE verifications: %s", buf.String())
		}
	})

	t.Run("install_stops_before_backfill_and_restarts_on_failure", func(t *testing.T) {
		raw, err := os.ReadFile("deploy/install-on-box.sh")
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		check := strings.Index(s, "guard-check-before-install.sh")
		stop := strings.Index(s, "systemctl stop emissio")
		fill := strings.Index(s, "backfill-x-ids-before-install.sh")
		startOnFail := strings.Index(s, "systemctl start emissio")
		install := strings.Index(s, "/opt/emissio/emissio.new")
		if check < 0 || stop < check || fill < stop || startOnFail < fill || install < startOnFail {
			t.Fatalf("install-on-box.sh ordering wrong: check=%d stop=%d fill=%d startOnFail=%d install=%d", check, stop, fill, startOnFail, install)
		}
		if strings.Contains(s, "rows listed for a\n# reviewer are withdrawn") || strings.Contains(s, "rows listed for a reviewer are withdrawn") {
			t.Fatal("install-on-box.sh comment still falsely implies listed rows are automatically withdrawn")
		}
		// Syntax check both deploy scripts.
		for _, p := range []string{"deploy/install-on-box.sh", "deploy/backfill-x-ids-before-install.sh"} {
			if out, err := exec.Command("bash", "-n", p).CombinedOutput(); err != nil {
				t.Fatalf("bash -n %s: %v\n%s", p, err, out)
			}
		}
		// Exercise the stop -> backfill -> restart-on-failure block from install-on-box.sh
		// with a stub systemctl and failing backfill script.
		startBlock := strings.Index(s, "was_running=0")
		endBlock := strings.Index(s, `echo "== install =="`)
		if startBlock < 0 || endBlock < startBlock {
			t.Fatal("could not locate stop/backfill block in install-on-box.sh")
		}
		block := s[startBlock:endBlock]
		stubDir := t.TempDir()
		logFile := filepath.Join(stubDir, "systemctl.log")
		os.MkdirAll(filepath.Join(stubDir, "deploy"), 0755)
		os.WriteFile(filepath.Join(stubDir, "systemctl"), []byte(fmt.Sprintf("#!/bin/bash\necho \"$*\" >> %q\nif [ \"$1\" = \"is-active\" ]; then exit 0; fi\nexit 0\n", logFile)), 0755)
		os.WriteFile(filepath.Join(stubDir, "deploy", "backfill-x-ids-before-install.sh"), []byte("#!/bin/bash\nexit 1\n"), 0755)
		cmd := exec.Command("bash", "-euo", "pipefail", "-c", block)
		cmd.Dir = stubDir
		cmd.Env = append(os.Environ(), "PATH="+stubDir+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("install stop/backfill block exited 0 when backfill failed:\n%s", out)
		}
		gotLog, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.TrimSpace(string(gotLog))
		want := "is-active --quiet emissio\nstop emissio\nstart emissio"
		if lines != want {
			t.Fatalf("systemctl sequence on backfill failure:\ngot:\n%s\nwant:\n%s", lines, want)
		}
	})
}
