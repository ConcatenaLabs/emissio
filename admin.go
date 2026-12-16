package main

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type adminHome struct {
	Stats Stats
	Pool  int64
}

func (a *App) handleAdminHome(w http.ResponseWriter, r *http.Request) {
	stats, err := loadStats(a.db)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, r, "admin_home", "Admin", adminHome{Stats: stats, Pool: programPool})
}

func (a *App) handleAdminSubmissions(w http.ResponseWriter, r *http.Request) {
	subs, err := pendingSubmissions(a.db)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.withWalletNotes(subs)
	a.render(w, r, "admin_submissions", "Review submissions", subs)
}

func (a *App) handleAdminReview(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	action := r.FormValue("action")
	note := strings.TrimSpace(r.FormValue("note"))
	switch action {
	case "approve", "reject":
		if err := reviewSubmission(a.db, id, action == "approve", note); err != nil {
			a.redirect(w, r, "/admin/submissions", "", err.Error())
			return
		}
		if action == "approve" {
			var userID int64
			var txid string
			if a.db.QueryRow("SELECT user_id, txid FROM submissions WHERE id = ?", id).Scan(&userID, &txid) == nil {
				a.recordFunding(userID, txid)
				a.processReferrals(userID)
			}
		}
		back := "/admin/submissions"
		if b := r.FormValue("back"); b == "/admin/queue" || strings.HasPrefix(b, "/admin/users/") {
			back = b
		}
		a.redirect(w, r, back, fmt.Sprintf("Submission %d %sd.", id, action), "")
	case "recheck":
		var txid, notes, slug string
		var userID int64
		if err := a.db.QueryRow(`SELECT s.txid, s.notes, s.user_id, t.slug FROM submissions s JOIN tasks t ON t.id = s.task_id
			WHERE s.id = ?`, id).Scan(&txid, &notes, &userID, &slug); err != nil {
			http.NotFound(w, r)
			return
		}
		user, err := getUserByID(a.db, userID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		var kind string
		a.db.QueryRow("SELECT t.check_kind FROM submissions s JOIN tasks t ON t.id = s.task_id WHERE s.id = ?", id).Scan(&kind)
		chainNote := a.evidenceCheck(kind, txid, notes, user).Note
		if _, err := a.db.Exec("UPDATE submissions SET chain_note = ? WHERE id = ?", chainNote, id); err != nil {
			a.serverError(w, err)
			return
		}
		a.redirect(w, r, "/admin/submissions", fmt.Sprintf("Submission %d: %s", id, chainNote), "")
	default:
		a.redirect(w, r, "/admin/submissions", "", "Unknown action.")
	}
}

func (a *App) handleAdminTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := listTasks(a.db, true)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, r, "admin_tasks", "Manage tasks", tasks)
}

func (a *App) handleAdminTaskSave(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	slug := strings.TrimSpace(r.FormValue("slug"))
	title := strings.TrimSpace(r.FormValue("title"))
	category := strings.TrimSpace(r.FormValue("category"))
	surface := strings.TrimSpace(r.FormValue("surface"))
	check := strings.TrimSpace(r.FormValue("check_kind"))
	if !knownCheck(check) {
		a.redirect(w, r, "/admin/tasks", "", "Pick one of the listed checks.")
		return
	}
	body := strings.ReplaceAll(strings.TrimSpace(r.FormValue("body")), "\r\n", "\n")
	reward, _ := strconv.ParseInt(r.FormValue("reward"), 10, 64)
	cap, _ := strconv.ParseInt(r.FormValue("cap"), 10, 64)
	sort, _ := strconv.ParseInt(r.FormValue("sort"), 10, 64)
	needsTxid := r.FormValue("needs_txid") == "1"
	active := r.FormValue("active") == "1"
	if slug == "" || title == "" || reward <= 0 {
		a.redirect(w, r, "/admin/tasks", "", "A task needs a slug, a title, and a positive reward.")
		return
	}
	var err error
	if id > 0 {
		_, err = a.db.Exec(`UPDATE tasks SET slug=?, title=?, category=?, surface=?, check_kind=?, body=?, reward=?, cap=?, needs_txid=?, active=?, sort=? WHERE id=?`,
			slug, title, category, surface, check, body, reward, cap, needsTxid, active, sort, id)
	} else {
		_, err = a.db.Exec(`INSERT INTO tasks (slug, title, category, surface, check_kind, body, reward, cap, needs_txid, active, sort) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			slug, title, category, surface, check, body, reward, cap, needsTxid, active, sort)
	}
	if err != nil {
		a.redirect(w, r, "/admin/tasks", "", "Save failed: "+err.Error())
		return
	}
	a.redirect(w, r, "/admin/tasks", "Task saved.", "")
}

func (a *App) handleAdminCompetitions(w http.ResponseWriter, r *http.Request) {
	comps, err := listCompetitions(a.db)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, r, "admin_competitions", "Manage competitions", comps)
}

func (a *App) handleAdminCompSave(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	slug := strings.TrimSpace(r.FormValue("slug"))
	title := strings.TrimSpace(r.FormValue("title"))
	body := strings.ReplaceAll(strings.TrimSpace(r.FormValue("body")), "\r\n", "\n")
	prizes := strings.TrimSpace(r.FormValue("prizes"))
	days, _ := strconv.ParseInt(r.FormValue("days"), 10, 64)
	back := "/admin/competitions"
	if id > 0 {
		back += "/" + slug
	}
	if slug == "" || title == "" || len(parsePrizes(prizes)) == 0 {
		a.redirect(w, r, back, "", "A competition needs a slug, a title, and prizes like 2000,750,250.")
		return
	}
	// The closing time comes either as an absolute date (the edit form) or
	// as a number of days from now (the create form). A date closes at the
	// end of that day, UTC.
	var closes int64
	if s := strings.TrimSpace(r.FormValue("closes")); s != "" {
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			a.redirect(w, r, back, "", "Closing date must look like 2026-10-31.")
			return
		}
		closes = t.AddDate(0, 0, 1).Unix() - 1
	} else if days > 0 {
		closes = now() + days*86400
	}
	var err error
	if id > 0 {
		if closes > 0 {
			_, err = a.db.Exec(`UPDATE competitions SET slug=?, title=?, body=?, prizes=?, closes_at=? WHERE id=?`,
				slug, title, body, prizes, closes, id)
		} else {
			_, err = a.db.Exec(`UPDATE competitions SET slug=?, title=?, body=?, prizes=? WHERE id=?`,
				slug, title, body, prizes, id)
		}
	} else {
		if closes <= 0 {
			closes = now() + 28*86400
		}
		_, err = a.db.Exec(`INSERT INTO competitions (slug, title, body, prizes, closes_at, status) VALUES (?,?,?,?,?,'open')`,
			slug, title, body, prizes, closes)
	}
	if err != nil {
		a.redirect(w, r, back, "", "Save failed: "+err.Error())
		return
	}
	a.redirect(w, r, back, "Competition saved.", "")
}

type adminCompData struct {
	Comp    *Competition
	Entries []*Entry
	Prizes  []int64
	Past    bool
}

func (a *App) handleAdminCompetition(w http.ResponseWriter, r *http.Request) {
	comp, err := compBySlug(a.db, r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	entries, err := entriesOf(a.db, comp.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, r, "admin_competition", "Judge: "+comp.Title,
		adminCompData{Comp: comp, Entries: entries, Prizes: parsePrizes(comp.Prizes), Past: comp.ClosesAt <= now()})
}

func (a *App) handleAdminAward(w http.ResponseWriter, r *http.Request) {
	comp, err := compBySlug(a.db, r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := "/admin/competitions/" + comp.Slug
	entryID, _ := strconv.ParseInt(r.FormValue("entry"), 10, 64)
	place, _ := strconv.ParseInt(r.FormValue("place"), 10, 64)
	prizes := parsePrizes(comp.Prizes)
	if place < 1 || place > int64(len(prizes)) {
		a.redirect(w, r, back, "", "That place has no prize defined.")
		return
	}
	if err := awardEntry(a.db, entryID, place, prizes[place-1], comp.Title); err != nil {
		a.redirect(w, r, back, "", err.Error())
		return
	}
	var userID int64
	if a.db.QueryRow("SELECT user_id FROM entries WHERE id = ?", entryID).Scan(&userID) == nil {
		a.processReferrals(userID)
	}
	a.redirect(w, r, back, fmt.Sprintf("Awarded place %d (%s SEQ).", place, formatSEQ(prizes[place-1])), "")
}

func (a *App) handleAdminCompStatus(w http.ResponseWriter, r *http.Request) {
	comp, err := compBySlug(a.db, r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	status := r.FormValue("status")
	if status != "open" && status != "judging" && status != "awarded" {
		a.redirect(w, r, "/admin/competitions/"+comp.Slug, "", "Unknown status.")
		return
	}
	if _, err := a.db.Exec("UPDATE competitions SET status = ? WHERE id = ?", status, comp.ID); err != nil {
		a.serverError(w, err)
		return
	}
	a.redirect(w, r, "/admin/competitions/"+comp.Slug, "Status set to "+status+".", "")
}

func (a *App) handleAdminReports(w http.ResponseWriter, r *http.Request) {
	reports, err := allReports(a.db)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, r, "admin_reports", "Security reports", reports)
}

type adminReportData struct {
	Report *Report
	Max    int64
	Tiers  []struct {
		Name   string
		Reward int64
		Desc   string
	}
}

func (a *App) handleAdminReport(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	report, err := reportByID(a.db, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	a.render(w, r, "admin_report", "Report: "+report.Title, adminReportData{Report: report, Max: securityMax, Tiers: securityTiers})
}

func (a *App) handleAdminReportReview(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	status := r.FormValue("status")
	award, _ := strconv.ParseInt(r.FormValue("award"), 10, 64)
	note := strings.TrimSpace(r.FormValue("note"))
	if status != "accepted" && status != "rejected" && status != "duplicate" {
		a.redirect(w, r, fmt.Sprintf("/admin/reports/%d", id), "", "Pick an outcome.")
		return
	}
	if status != "accepted" {
		award = 0
	}
	if award < 0 || award > securityMax {
		a.redirect(w, r, fmt.Sprintf("/admin/reports/%d", id), "", "Award must be between 0 and "+formatSEQ(securityMax)+" SEQ.")
		return
	}
	if err := reviewReport(a.db, id, status, award, note); err != nil {
		a.redirect(w, r, fmt.Sprintf("/admin/reports/%d", id), "", err.Error())
		return
	}
	if status == "accepted" && award > 0 {
		var userID int64
		if a.db.QueryRow("SELECT user_id FROM reports WHERE id = ?", id).Scan(&userID) == nil {
			a.processReferrals(userID)
		}
	}
	a.redirect(w, r, "/admin/reports", fmt.Sprintf("Report %d marked %s.", id, status), "")
}

type adminVerifRow struct {
	*Verification
	ProfileURL string
}

type adminVerifsData struct {
	Rows       []adminVerifRow
	XWithoutID int64
}

func (a *App) handleAdminVerifications(w http.ResponseWriter, r *http.Request) {
	verifs, err := pendingVerifications(a.db)
	if err != nil {
		a.serverError(w, err)
		return
	}
	rows := make([]adminVerifRow, 0, len(verifs))
	for _, v := range verifs {
		rows = append(rows, adminVerifRow{v, platformProfileURL(v.Platform, v.Handle)})
	}
	xWithoutID, err := xRowsWithoutID(a.db)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, r, "admin_verifications", "Review verifications", adminVerifsData{Rows: rows, XWithoutID: xWithoutID})
}

func (a *App) handleAdminVerifyReview(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	action := r.FormValue("action")
	note := strings.TrimSpace(r.FormValue("note"))
	switch action {
	case "approve", "reject":
		if err := reviewVerification(a.db, id, action == "approve", note); err != nil {
			a.redirect(w, r, "/admin/verifications", "", err.Error())
			return
		}
		if action == "approve" {
			var userID int64
			if a.db.QueryRow("SELECT user_id FROM verifications WHERE id = ?", id).Scan(&userID) == nil {
				// The account's submissions that waited for it, then its
				// referrals.
				a.creditAwaiting(userID)
			}
		}
		a.redirect(w, r, "/admin/verifications", fmt.Sprintf("Verification %d %sd.", id, action), "")
	case "recheck":
		var platform, handle, evidence, code string
		if err := a.db.QueryRow(`SELECT v.platform, v.handle, v.evidence, u.claim_code
			FROM verifications v JOIN users u ON u.id = v.user_id WHERE v.id = ?`, id).
			Scan(&platform, &handle, &evidence, &code); err != nil {
			http.NotFound(w, r)
			return
		}
		if evidence == "reddit-app-token" {
			a.redirect(w, r, "/admin/verifications", "", "A Reddit app token was verified at submission; there is nothing to re-check.")
			return
		}
		res := a.verifCheck(platform, handle, evidence, code)
		note := res.Note
		// The check names the X account behind the post: kept for a row that
		// has none, so the approval can match it.
		if res.XID != "" {
			a.db.Exec("UPDATE verifications SET x_id = ? WHERE id = ? AND x_id = ''", res.XID, id)
		}
		if _, err := a.db.Exec("UPDATE verifications SET check_note = ? WHERE id = ?", note, id); err != nil {
			a.serverError(w, err)
			return
		}
		a.redirect(w, r, "/admin/verifications", fmt.Sprintf("Verification %d: %s", id, note), "")
	default:
		a.redirect(w, r, "/admin/verifications", "", "Unknown action.")
	}
}

func (a *App) handleAdminAdjust(w http.ResponseWriter, r *http.Request) {
	userID, _ := strconv.ParseInt(r.FormValue("user"), 10, 64)
	amount, _ := strconv.ParseInt(r.FormValue("amount"), 10, 64)
	note := strings.TrimSpace(r.FormValue("note"))
	if userID <= 0 || amount == 0 || len(note) < minAdjustmentNote {
		a.redirect(w, r, "/admin/users", "", "An adjustment needs a user id, a non-zero amount, and the reason, which the account sees in its ledger.")
		return
	}
	if _, err := getUserByID(a.db, userID); err != nil {
		a.redirect(w, r, "/admin/users", "", "No such user.")
		return
	}
	_, err := a.db.Exec("INSERT INTO ledger (user_id, amount, kind, note, created_at) VALUES (?,?,?,?,?)",
		userID, amount, "adjustment", note, now())
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.logAdmin(r, "adjust", userID, amount, note)
	if amount > 0 {
		a.processReferrals(userID)
	}
	a.redirect(w, r, fmt.Sprintf("/admin/users/%d", userID), fmt.Sprintf("Adjusted user %d by %s SEQ.", userID, formatSEQ(amount)), "")
}

func (a *App) handleAdminExport(w http.ResponseWriter, r *http.Request) {
	rows, err := allocationRows(a.db)
	if err != nil {
		a.serverError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="emissio-allocations.csv"`)
	cw := csv.NewWriter(w)
	cw.Write([]string{"user_id", "email", "mainnet_address", "balance_seq", "verified_platforms"})
	for _, u := range rows {
		cw.Write([]string{
			strconv.FormatInt(u.ID, 10), u.Email, u.MainnetAddress,
			strconv.FormatInt(u.Balance, 10), strconv.FormatInt(u.VerifCount, 10),
		})
	}
	cw.Flush()
}
