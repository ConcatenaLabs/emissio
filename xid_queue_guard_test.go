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

	t.Run("pending_verifications", func(t *testing.T) {
		e := newGateEnv(t)
		desk := e.admin()
		// 201 older pending verifications from unverified accounts.
		for i := 0; i < 201; i++ {
			uid, err := createUser(e.app.db, fmt.Sprintf("unver_ver_%d@example.com", i), "h", fmt.Sprintf("v%09d", i), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.app.db.Exec(`INSERT INTO verifications (user_id, platform, handle, status, created_at)
				VALUES (?, 'reddit', ?, 'pending', ?)`, uid, fmt.Sprintf("unver_v_%d", i), int64(i+1)); err != nil {
				t.Fatal(err)
			}
		}
		// 1 newer pending verification from an account that already has a verified row.
		v := e.account("alreadyverified")
		if _, err := e.app.db.Exec(`INSERT INTO verifications (user_id, platform, handle, status, created_at)
			VALUES (?, 'reddit', 'alreadyver_r', 'verified', 1)`, v.id); err != nil {
			t.Fatal(err)
		}
		if _, err := e.app.db.Exec(`INSERT INTO verifications (user_id, platform, handle, status, created_at)
			VALUES (?, 'telegram', 'VERIFIED_PENDING_VERIF_MARKER', 'pending', 999)`, v.id); err != nil {
			t.Fatal(err)
		}
		// Held accounts' pending verifications (both verified and unverified) must be excluded.
		hv := e.account("heldverpending")
		if _, err := e.app.db.Exec(`UPDATE users SET held = 1 WHERE id = ?`, hv.id); err != nil {
			t.Fatal(err)
		}
		if _, err := e.app.db.Exec(`INSERT INTO verifications (user_id, platform, handle, status, created_at)
			VALUES (?, 'reddit', 'heldver_r', 'verified', 1)`, hv.id); err != nil {
			t.Fatal(err)
		}
		if _, err := e.app.db.Exec(`INSERT INTO verifications (user_id, platform, handle, status, created_at)
			VALUES (?, 'telegram', 'HELD_VER_PENDING_MARKER', 'pending', 2)`, hv.id); err != nil {
			t.Fatal(err)
		}
		hu := e.account("heldunverpending")
		if _, err := e.app.db.Exec(`UPDATE users SET held = 1 WHERE id = ?`, hu.id); err != nil {
			t.Fatal(err)
		}
		if _, err := e.app.db.Exec(`INSERT INTO verifications (user_id, platform, handle, status, created_at)
			VALUES (?, 'reddit', 'HELD_UNVER_PENDING_MARKER', 'pending', 2)`, hu.id); err != nil {
			t.Fatal(err)
		}

		pend, err := pendingVerifications(e.app.db)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[int64]bool{}
		verIdx := -1
		firstUnverIdx := -1
		for i, pv := range pend {
			if seen[pv.ID] {
				t.Fatalf("duplicate verification id %d returned by pendingVerifications", pv.ID)
			}
			seen[pv.ID] = true
			switch {
			case pv.Handle == "VERIFIED_PENDING_VERIF_MARKER":
				verIdx = i
			case pv.Handle == "HELD_VER_PENDING_MARKER" || pv.Handle == "HELD_UNVER_PENDING_MARKER":
				t.Fatalf("held account's pending verification %s included by pendingVerifications", pv.Handle)
			case strings.HasPrefix(pv.Handle, "unver_v_") && firstUnverIdx < 0:
				firstUnverIdx = i
			}
		}
		if verIdx < 0 {
			t.Fatal("verified account's pending verification was starved behind 201 unverified pending verifications")
		}
		if firstUnverIdx < 0 || verIdx >= firstUnverIdx {
			t.Fatalf("verified account's pending verification at index %d did not appear before unverified ones (first at %d)", verIdx, firstUnverIdx)
		}

		q := get(t, desk.c, e.srv.URL+"/admin/queue")
		if !strings.Contains(q, "VERIFIED_PENDING_VERIF_MARKER") {
			t.Fatal("verified account's pending verification missing from /admin/queue")
		}
		if strings.Contains(q, "HELD_VER_PENDING_MARKER") || strings.Contains(q, "HELD_UNVER_PENDING_MARKER") {
			t.Fatal("held account's pending verification shown in /admin/queue")
		}
		vp := get(t, desk.c, e.srv.URL+"/admin/verifications")
		if !strings.Contains(vp, "VERIFIED_PENDING_VERIF_MARKER") {
			t.Fatal("verified account's pending verification missing from /admin/verifications")
		}
		if strings.Contains(vp, "HELD_VER_PENDING_MARKER") || strings.Contains(vp, "HELD_UNVER_PENDING_MARKER") {
			t.Fatal("held account's pending verification shown in /admin/verifications")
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

// A held, unverified account sees no verification/payment promises and no
// retry hints on /, /tasks, or a web-wallet task page; and the desk banner
// for id-less verified X rows says new X approvals are blocked.
func TestHeldUnverifiedAccountAndDeskXBanner(t *testing.T) {
	t.Run("held_unverified_home_and_tasks", func(t *testing.T) {
		e := newGateEnv(t)
		desk := e.admin()
		h := e.account("heldunver")
		// Put an awaiting-verification submission on link-web-wallet (a web wallet
		// tile on /) and a rejected submission on another task so Next is rejected.
		var linkID, otherID int64
		e.app.db.QueryRow("SELECT id FROM tasks WHERE slug = 'link-web-wallet'").Scan(&linkID)
		e.app.db.QueryRow("SELECT id FROM tasks WHERE active = 1 AND id != ? ORDER BY sort, id LIMIT 1", linkID).Scan(&otherID)
		e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) VALUES (?, ?, 'awaiting-verification', 1)", h.id, linkID)
		e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, review_note, created_at) VALUES (?, ?, 'rejected', 'bad', 2)", h.id, otherID)
		e.post(desk, fmt.Sprintf("/admin/users/%d/hold", h.id), url.Values{"hold": {"1"}, "note": {"duplicate operator"}})

		for _, tc := range []struct {
			path string
			body string
		}{
			{"/", get(t, h.c, e.srv.URL+"/")},
			{"/tasks", get(t, h.c, e.srv.URL+"/tasks")},
		} {
			for _, bad := range []string{
				"Passed, waiting for your verification",
				"submit it again",
				"submit again",
				"Try again",
				"Link one social account",
			} {
				if strings.Contains(tc.body, bad) {
					t.Errorf("%s shows %q to a held unverified account", tc.path, bad)
				}
			}
		}

		// Mark every active task as awaiting-verification so Next is nil ("Every task is done or waiting.").
		e.app.db.Exec("UPDATE submissions SET status = 'awaiting-verification' WHERE user_id = ?", h.id)
		rows, err := e.app.db.Query("SELECT id FROM tasks WHERE active = 1")
		if err != nil {
			t.Fatal(err)
		}
		var taskIDs []int64
		for rows.Next() {
			var tid int64
			rows.Scan(&tid)
			taskIDs = append(taskIDs, tid)
		}
		rows.Close()
		for _, tid := range taskIDs {
			if tid == linkID || tid == otherID {
				continue
			}
			e.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) VALUES (?, ?, 'awaiting-verification', 3)", h.id, tid)
		}

		for _, path := range []string{"/", "/tasks"} {
			page := get(t, h.c, e.srv.URL+path)
			if strings.Contains(page, "Bug reports and competitions still pay") {
				t.Errorf("%s promises 'Bug reports and competitions still pay' to a held account", path)
			}
			if strings.Contains(page, "Passed, waiting for your verification") {
				t.Errorf("%s shows 'Passed, waiting for your verification' to a held account", path)
			}
		}
	})

	t.Run("held_wallet_task_page", func(t *testing.T) {
		r := newArcaRig(t)
		r.app.db.Exec("UPDATE users SET held = 1 WHERE id = 1")

		walletSection := func(page string) string {
			t.Helper()
			start := strings.Index(page, "<h2>With Emissio</h2>")
			end := strings.Index(page, "<h2>Your submission</h2>")
			if start < 0 || end <= start {
				t.Fatalf("could not locate With Emissio section in task page")
			}
			return page[start:end]
		}
		checkHeldWallet := func(label, page string) {
			t.Helper()
			sec := walletSection(page)
			if !strings.Contains(sec, `<span class="pill rejected">held</span>`) {
				t.Errorf("%s: With Emissio section missing held pill:\n%s", label, sec)
			}
			for _, bad := range []string{
				"Tasks are credited, and Emissio's wallets pay",
				"link one on your account page",
				"Emissio's wallet pays once",
				"A reviewer approves it; this page then offers the payment",
				"Ask Emissio to pay me",
				"Ask for a new payment",
				"submit again",
			} {
				if strings.Contains(sec, bad) {
					t.Errorf("%s: held wallet section shows %q", label, bad)
				}
			}
		}

		// Held + unverified on arca-roundtrip: must show held pill and no unverifiedline.
		checkHeldWallet("held_unverified", get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip"))

		// Held + verified + pending link-web-wallet.
		r.app.db.Exec("INSERT INTO verifications (user_id, platform, handle, status, created_at) VALUES (1, 'reddit', 'heldarca_r', 'verified', 0)")
		var linkTaskID int64
		r.app.db.QueryRow("SELECT id FROM tasks WHERE check_kind = 'wallet-link'").Scan(&linkTaskID)
		r.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) VALUES (1, ?, 'pending', 1)", linkTaskID)
		checkHeldWallet("held_verified_pending_link", get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip"))

		// Held + verified + full link-web-wallet cap.
		capFiller, _ := createUser(r.app.db, "heldcapfiller@example.com", "h", "0000000098", "")
		r.app.db.Exec("UPDATE tasks SET cap = 1 WHERE id = ?", linkTaskID)
		r.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) VALUES (?, ?, 'approved', 1)", capFiller, linkTaskID)
		checkHeldWallet("held_verified_full_link", get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip"))
		r.app.db.Exec("UPDATE tasks SET cap = 5000 WHERE id = ?", linkTaskID)

		// (a) Held + verified + rejected link-web-wallet.
		r.app.db.Exec("UPDATE submissions SET status = 'rejected' WHERE user_id = 1 AND task_id = ?", linkTaskID)
		checkHeldWallet("held_verified_rejected_link", get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip"))

		// (b) Held + verified + unsubmitted link-web-wallet.
		r.app.db.Exec("DELETE FROM submissions WHERE user_id = 1 AND task_id = ?", linkTaskID)
		checkHeldWallet("held_verified_unsubmitted_link", get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip"))

		// (c) Held + verified + approved link-web-wallet.
		r.app.db.Exec("INSERT INTO submissions (user_id, task_id, status, created_at) VALUES (1, ?, 'approved', 2)", linkTaskID)
		checkHeldWallet("held_verified_approved_link", get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip"))

		// Already-Sent before hold keeps the honest status display, but hides the retry arcaask form.
		if _, err := r.app.db.Exec("INSERT INTO arca_sends (user_id, purpose, target, asset, atoms, state, created_at) VALUES (1, 'roundtrip', 'addr', 'asset', 1000, 'sent', 100)"); err != nil {
			t.Fatal(err)
		}
		pSent := get(t, r.client, r.srv.URL+"/tasks/web-wallet-roundtrip")
		secSent := walletSection(pSent)
		if !strings.Contains(secSent, "Now send it back.") {
			t.Errorf("held_verified_sent: already-sent display lost:\n%s", secSent)
		}
		checkHeldWallet("held_verified_sent", pSent)
	})

	t.Run("desk_x_rows_without_id_banner", func(t *testing.T) {
		e := newGateEnv(t)
		desk := e.admin()
		old := e.account("oldxbanner")
		e.app.db.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at)
			VALUES (?, 'x', 'oldxbanner', 'https://x.com/oldxbanner/status/930001', 'verified', 0)`, old.id)
		q := get(t, desk.c, e.srv.URL+"/admin/queue")
		if strings.Contains(q, "every new X verification waits for a reviewer") {
			t.Fatal("desk banner still says 'every new X verification waits for a reviewer'")
		}
		if strings.Contains(q, "is withdrawn from its account&#39;s page") || strings.Contains(q, "is withdrawn from its account's page") {
			t.Fatal("desk banner still implies automatic withdrawal")
		}
		if !strings.Contains(q, "new X approvals are blocked") {
			t.Fatal("desk banner does not state that new X approvals are blocked")
		}
		if !strings.Contains(q, "backfill-x-ids only lists rows it cannot fill (its post gone, or its X account already vouching for another row); a reviewer must withdraw them from their account&#39;s page.") &&
			!strings.Contains(q, "backfill-x-ids only lists rows it cannot fill (its post gone, or its X account already vouching for another row); a reviewer must withdraw them from their account's page.") {
			t.Fatal("desk banner missing updated backfill-x-ids withdrawal sentence")
		}
	})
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

		// Trailing spaces/tabs and CR around quoted (and unquoted) EMISSIO_X.
		for _, tc := range []struct {
			name string
			line string
		}{
			{"double_trailing_spaces_cr", fmt.Sprintf("EMISSIO_X=%q  \r\n", srv.URL)},
			{"leading_and_single_trailing_tab_cr", fmt.Sprintf("  \tEMISSIO_X='%s' \t\r\n", srv.URL)},
			{"space_after_eq_double_cr", fmt.Sprintf("EMISSIO_X= %q\r\n", srv.URL)},
			{"unquoted_trailing_space_cr", fmt.Sprintf("EMISSIO_X=%s \r\n", srv.URL)},
		} {
			db.Exec("UPDATE verifications SET x_id = '' WHERE user_id = ?", u2)
			db.Close()
			envFile := filepath.Join(dir, tc.name+".env")
			os.WriteFile(envFile, []byte(tc.line), 0600)
			out, err = exec.Command("bash", "deploy/backfill-x-ids-before-install.sh", bin, dbPath, me.Username, dir, envFile).CombinedOutput()
			if err != nil {
				t.Fatalf("%s backfill failed: %v\n%s", tc.name, err, out)
			}
			db, err = openDB(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			x2 = ""
			db.QueryRow("SELECT x_id FROM verifications WHERE user_id = ?", u2).Scan(&x2)
			if x2 != id2 {
				db.Close()
				t.Fatalf("%s did not backfill id: x2=%q (want %q)\nout:\n%s", tc.name, x2, id2, out)
			}
		}
	})

	t.Run("update_error_exits_nonzero_while_duplicate_and_missing_stay_listed", func(t *testing.T) {
		idDup := oldXID(94)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("id") {
			case "940001":
				fmt.Fprintf(w, `{"__typename":"Tweet","text":"ok","user":{"screen_name":"d1","id_str":%q}}`, idDup)
			case "940002":
				fmt.Fprintf(w, `{"__typename":"Tweet","text":"ok","user":{"screen_name":"d2","id_str":%q}}`, idDup)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		// Genuine duplicate and missing post stay listed with err == nil.
		dupDBPath := filepath.Join(dir, "dup.db")
		db, err := openDB(dupDBPath)
		if err != nil {
			t.Fatal(err)
		}
		u1, _ := createUser(db, "d1@example.com", "h", "0000000111", "")
		u2, _ := createUser(db, "d2@example.com", "h", "0000000112", "")
		u3, _ := createUser(db, "d3@example.com", "h", "0000000113", "")
		db.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at) VALUES (?, 'x', 'd1', 'https://x.com/d1/status/940001', 'verified', 0)`, u1)
		db.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at) VALUES (?, 'x', 'd2', 'https://x.com/d2/status/940002', 'verified', 0)`, u2)
		db.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at) VALUES (?, 'x', 'd3', 'https://x.com/d3/status/940099', 'verified', 0)`, u3)
		var buf strings.Builder
		stored, listed, err := backfillXIDs(db, srv.URL, &buf)
		if err != nil || stored != 1 || listed != 2 {
			db.Close()
			t.Fatalf("duplicate + missing backfill: stored=%d listed=%d err=%v\n%s", stored, listed, err, buf.String())
		}
		db.Close()

		// Real DB UPDATE failure via BEFORE UPDATE trigger returns non-nil error and non-zero CLI exit.
		failDBPath := filepath.Join(dir, "update_fail.db")
		fdb, err := openDB(failDBPath)
		if err != nil {
			t.Fatal(err)
		}
		fu, _ := createUser(fdb, "uf@example.com", "h", "0000000114", "")
		fdb.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at) VALUES (?, 'x', 'd1', 'https://x.com/d1/status/940001', 'verified', 0)`, fu)
		if _, err := fdb.Exec(`CREATE TRIGGER block_verif_update BEFORE UPDATE ON verifications BEGIN SELECT RAISE(ABORT, 'disk full'); END;`); err != nil {
			fdb.Close()
			t.Fatal(err)
		}
		var failBuf strings.Builder
		if _, _, err := backfillXIDs(fdb, srv.URL, &failBuf); err == nil {
			fdb.Close()
			t.Fatalf("backfillXIDs swallowed DB UPDATE error and returned nil:\n%s", failBuf.String())
		}
		fdb.Close()

		envFail := filepath.Join(dir, "fail.env")
		os.WriteFile(envFail, []byte(fmt.Sprintf("EMISSIO_X=%s\n", srv.URL)), 0600)
		if out, err := exec.Command("bash", "deploy/backfill-x-ids-before-install.sh", bin, failDBPath, me.Username, dir, envFail).CombinedOutput(); err == nil {
			t.Fatalf("backfill-x-ids CLI exited 0 despite DB UPDATE error:\n%s", out)
		}

		// Verify SQLite's actual error string for the real verifications_x_id unique index.
		realUniqDB, err := openDB(filepath.Join(dir, "real_unique.db"))
		if err != nil {
			t.Fatal(err)
		}
		ru1, _ := createUser(realUniqDB, "ru1@example.com", "h", "0000000116", "")
		ru2, _ := createUser(realUniqDB, "ru2@example.com", "h", "0000000117", "")
		realUniqDB.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at, x_id) VALUES (?, 'x', 'ru1', 'https://x.com/ru1/status/940001', 'verified', 0, ?)`, ru1, idDup)
		res, err := realUniqDB.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at, x_id) VALUES (?, 'x', 'ru2', 'https://x.com/ru2/status/940002', 'verified', 0, '')`, ru2)
		if err != nil {
			realUniqDB.Close()
			t.Fatal(err)
		}
		ru2Vid, _ := res.LastInsertId()
		_, realErr := realUniqDB.Exec("UPDATE verifications SET x_id = ? WHERE id = ? AND x_id = ''", idDup, ru2Vid)
		realUniqDB.Close()
		if realErr == nil || !strings.Contains(realErr.Error(), "UNIQUE constraint failed: verifications.x_id") {
			t.Fatalf("real verifications_x_id error = %v, want substring %q", realErr, "UNIQUE constraint failed: verifications.x_id")
		}

		// UNIQUE constraint violation on verifications.x_id during UPDATE stays listed with err == nil.
		uniqDBPath := filepath.Join(dir, "update_unique.db")
		udb, err := openDB(uniqDBPath)
		if err != nil {
			t.Fatal(err)
		}
		uu, _ := createUser(udb, "uu@example.com", "h", "0000000115", "")
		udb.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at) VALUES (?, 'x', 'd1', 'https://x.com/d1/status/940001', 'verified', 0)`, uu)
		if _, err := udb.Exec(`CREATE TRIGGER sim_unique_race BEFORE UPDATE ON verifications BEGIN SELECT RAISE(ABORT, 'UNIQUE constraint failed: verifications.x_id'); END;`); err != nil {
			udb.Close()
			t.Fatal(err)
		}
		var uniqBuf strings.Builder
		if stored, listed, err := backfillXIDs(udb, srv.URL, &uniqBuf); err != nil || stored != 0 || listed != 1 {
			udb.Close()
			t.Fatalf("UNIQUE constraint on verifications.x_id during UPDATE: stored=%d listed=%d err=%v\n%s", stored, listed, err, uniqBuf.String())
		}
		udb.Close()

		// An unrelated error that merely contains "UNIQUE" must still return an error.
		otherUniqDB, err := openDB(filepath.Join(dir, "update_other_unique.db"))
		if err != nil {
			t.Fatal(err)
		}
		ou, _ := createUser(otherUniqDB, "ou@example.com", "h", "0000000118", "")
		otherUniqDB.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, status, created_at) VALUES (?, 'x', 'd1', 'https://x.com/d1/status/940001', 'verified', 0)`, ou)
		if _, err := otherUniqDB.Exec(`CREATE TRIGGER sim_other_unique BEFORE UPDATE ON verifications BEGIN SELECT RAISE(ABORT, 'UNIQUE constraint failed: verifications.handle'); END;`); err != nil {
			otherUniqDB.Close()
			t.Fatal(err)
		}
		var otherUniqBuf strings.Builder
		if _, _, err := backfillXIDs(otherUniqDB, srv.URL, &otherUniqBuf); err == nil {
			otherUniqDB.Close()
			t.Fatalf("backfillXIDs swallowed unrelated UNIQUE error and returned nil:\n%s", otherUniqBuf.String())
		}
		otherUniqDB.Close()

		// xIDVouches, xRowsWithoutID, and reviewVerification propagate DB errors (and sql.ErrNoRows returns 0, nil).
		edb, err := openDB(filepath.Join(dir, "errprop.db"))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := xIDVouches(edb, idDup, 0); err != nil || got != 0 {
			edb.Close()
			t.Fatalf("xIDVouches on empty table: got=%d err=%v, want 0, nil", got, err)
		}
		if got, err := xRowsWithoutID(edb); err != nil || got != 0 {
			edb.Close()
			t.Fatalf("xRowsWithoutID on empty table: got=%d err=%v, want 0, nil", got, err)
		}
		edb.Exec("DROP TABLE verifications")
		if _, err := xIDVouches(edb, idDup, 0); err == nil {
			edb.Close()
			t.Fatal("xIDVouches swallowed DB error after DROP TABLE verifications")
		}
		if _, err := xRowsWithoutID(edb); err == nil {
			edb.Close()
			t.Fatal("xRowsWithoutID swallowed DB error after DROP TABLE verifications")
		}
		if err := reviewVerification(edb, 1, true, "note"); err == nil {
			edb.Close()
			t.Fatal("reviewVerification swallowed DB error after DROP TABLE verifications")
		}
		edb.Close()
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
		trapExit := strings.Index(s, "trap restore_emissio EXIT")
		stop := strings.Index(s, "systemctl stop emissio")
		fill := strings.Index(s, "backfill-x-ids-before-install.sh")
		install := strings.Index(s, "/opt/emissio/emissio.new")
		restart := strings.Index(s, "systemctl restart emissio")
		restarted := strings.Index(s, "restarted=1")
		if check < 0 || trapExit < check || stop < trapExit || fill < stop || install < fill || restart < install || restarted < restart {
			t.Fatalf("install-on-box.sh ordering wrong: check=%d trap=%d stop=%d fill=%d install=%d restart=%d restarted=%d", check, trapExit, stop, fill, install, restart, restarted)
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

		// When emissio was NOT running (is-active exits non-zero) and backfill fails,
		// systemctl start emissio must NOT be called.
		t.Run("not_running_backfill_fails_no_start", func(t *testing.T) {
			d := t.TempDir()
			logF := filepath.Join(d, "systemctl.log")
			os.MkdirAll(filepath.Join(d, "deploy"), 0755)
			os.WriteFile(filepath.Join(d, "systemctl"), []byte(fmt.Sprintf("#!/bin/bash\necho \"$*\" >> %q\nif [ \"$1\" = \"is-active\" ]; then exit 3; fi\nexit 0\n", logF)), 0755)
			os.WriteFile(filepath.Join(d, "deploy", "backfill-x-ids-before-install.sh"), []byte("#!/bin/bash\nexit 1\n"), 0755)
			c := exec.Command("bash", "-euo", "pipefail", "-c", block)
			c.Dir = d
			c.Env = append(os.Environ(), "PATH="+d+":"+os.Getenv("PATH"))
			if out, err := c.CombinedOutput(); err == nil {
				t.Fatalf("not_running_backfill_fails_no_start exited 0 unexpectedly:\n%s", out)
			}
			got, err := os.ReadFile(logF)
			if err != nil {
				t.Fatal(err)
			}
			if gotLines := strings.TrimSpace(string(got)); gotLines != "is-active --quiet emissio" {
				t.Fatalf("systemctl log when not running:\ngot:\n%s\nwant:\n%s", gotLines, "is-active --quiet emissio")
			}
		})

		// Simulate a failure AFTER a successful backfill (e.g. failing install
		// or cp): the EXIT trap must restart emissio and exit non-zero.
		endSystemd := strings.Index(s, "sleep 2")
		if endSystemd < endBlock {
			t.Fatal("could not locate sleep 2 after systemctl restart emissio")
		}
		fullBlock := s[startBlock:endSystemd]
		for _, tc := range []struct {
			name         string
			failCmd      string
			wantErr      bool
			wantTail     string
			forbidCmdLog []string
		}{
			{"install_fails_after_backfill", "install-bin", true, "is-active --quiet emissio\nstop emissio\nstart emissio", []string{"mv ", "chown "}},
			{"cp_fails_after_backfill", "cp", true, "is-active --quiet emissio\nstop emissio\nstart emissio", nil},
			{"restart_succeeds_no_extra_start", "", false, "is-active --quiet emissio\nstop emissio\ndaemon-reload\nenable emissio\nrestart emissio", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				d := t.TempDir()
				logF := filepath.Join(d, "systemctl.log")
				cmdLogF := filepath.Join(d, "cmds.log")
				os.MkdirAll(filepath.Join(d, "deploy"), 0755)
				os.WriteFile(filepath.Join(d, "systemctl"), []byte(fmt.Sprintf("#!/bin/bash\necho \"$*\" >> %q\nexit 0\n", logF)), 0755)
				os.WriteFile(filepath.Join(d, "deploy", "backfill-x-ids-before-install.sh"), []byte("#!/bin/bash\nexit 0\n"), 0755)
				for _, cmdName := range []string{"install", "mv", "chown", "find", "chmod", "cp"} {
					var script string
					switch {
					case cmdName == "install" && tc.failCmd == "install-bin":
						// Only fail on installing the binary (/opt/emissio/emissio.new);
						// later install -d /etc/emissio and all other commands succeed,
						// proving install failing aborts immediately under set -e.
						script = fmt.Sprintf("#!/bin/bash\necho \"%s $*\" >> %q\ncase \"$*\" in *emissio.new*) exit 1 ;; esac\nexit 0\n", cmdName, cmdLogF)
					case cmdName == tc.failCmd:
						script = fmt.Sprintf("#!/bin/bash\necho \"%s $*\" >> %q\nexit 1\n", cmdName, cmdLogF)
					default:
						script = fmt.Sprintf("#!/bin/bash\necho \"%s $*\" >> %q\nexit 0\n", cmdName, cmdLogF)
					}
					os.WriteFile(filepath.Join(d, cmdName), []byte(script), 0755)
				}
				c := exec.Command("bash", "-euo", "pipefail", "-c", fullBlock)
				c.Dir = d
				c.Env = append(os.Environ(), "PATH="+d+":"+os.Getenv("PATH"))
				out, err := c.CombinedOutput()
				if tc.wantErr && err == nil {
					t.Fatalf("%s exited 0 unexpectedly:\n%s", tc.name, out)
				}
				if !tc.wantErr && err != nil {
					t.Fatalf("%s exited non-zero unexpectedly: %v\n%s", tc.name, err, out)
				}
				got, err := os.ReadFile(logF)
				if err != nil {
					t.Fatal(err)
				}
				if gotLines := strings.TrimSpace(string(got)); gotLines != tc.wantTail {
					t.Fatalf("%s systemctl log:\ngot:\n%s\nwant:\n%s", tc.name, gotLines, tc.wantTail)
				}
				if len(tc.forbidCmdLog) > 0 {
					cmdLog, _ := os.ReadFile(cmdLogF)
					for _, bad := range tc.forbidCmdLog {
						if strings.Contains(string(cmdLog), bad) {
							t.Fatalf("%s ran %q after failure:\n%s", tc.name, bad, string(cmdLog))
						}
					}
				}
			})
		}
	})
}
