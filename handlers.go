package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Page is the data envelope every template receives.
type Page struct {
	Title              string
	User               *User
	CSRF               string
	Flash              string
	Error              string
	CoreWarning        *CoreCompatWarning
	LocalCompatEnabled bool
	CompatConfigJSON   string
	Data               any
}

func (a *App) render(w http.ResponseWriter, r *http.Request, name string, title string, data any) {
	user, token, err := a.currentUser(r)
	if err != nil {
		a.serverError(w, err)
		return
	}
	var serverWarning *CoreCompatWarning
	if user != nil && user.IsAdmin {
		serverWarning = a.currentCoreWarning()
	}
	localCompat := a.hasLocalConnector()
	compatJSON := ""
	if localCompat {
		compatJSON = a.compatConfigJSON()
	}
	p := Page{
		Title:              title,
		User:               user,
		CSRF:               csrfToken(token),
		Flash:              r.URL.Query().Get("m"),
		Error:              r.URL.Query().Get("e"),
		CoreWarning:        serverWarning,
		LocalCompatEnabled: localCompat,
		CompatConfigJSON:   compatJSON,
		Data:               data,
	}
	t, ok := a.tpls[name]
	if !ok {
		a.serverError(w, nil)
		log.Printf("missing template %q", name)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "layout.html", p); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

func (a *App) serverError(w http.ResponseWriter, err error) {
	if err != nil {
		log.Printf("error: %v", err)
	}
	http.Error(w, "Something went wrong on our side. Try again in a moment.", http.StatusInternalServerError)
}

func (a *App) redirect(w http.ResponseWriter, r *http.Request, path, msg, errMsg string) {
	u := a.cfg.BasePath + path
	q := url.Values{}
	if msg != "" {
		q.Set("m", msg)
	}
	if errMsg != "" {
		q.Set("e", errMsg)
	}
	if len(q) > 0 {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		u += sep + q.Encode()
	}
	http.Redirect(w, r, u, http.StatusSeeOther)
}

// requireUser resolves the signed-in user for a POST/protected handler,
// redirecting to login when anonymous. Returns nil after handling the
// response itself in that case.
func (a *App) requireUser(w http.ResponseWriter, r *http.Request) (*User, string) {
	user, token, err := a.currentUser(r)
	if err != nil {
		a.serverError(w, err)
		return nil, ""
	}
	if user == nil {
		a.redirect(w, r, "/login", "", "Sign in first.")
		return nil, ""
	}
	return user, token
}

func (a *App) postGuard(w http.ResponseWriter, r *http.Request) (*User, bool) {
	user, token := a.requireUser(w, r)
	if user == nil {
		return nil, false
	}
	if err := r.ParseForm(); err != nil || !checkCSRF(r, token) {
		a.redirect(w, r, "/", "", "That form expired. Try again.")
		return nil, false
	}
	return user, true
}

func (a *App) admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, token, err := a.currentUser(r)
		if err != nil {
			a.serverError(w, err)
			return
		}
		if user == nil || !user.IsAdmin {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil || !checkCSRF(r, token) {
				a.redirect(w, r, "/admin", "", "That form expired. Try again.")
				return
			}
		}
		next(w, r)
	}
}

// ---------- public pages ----------

type homeData struct {
	WalletURL string
	WebTasks  []*Task     // the web wallet's tasks, where testers start
	Groups    []taskGroup // every other task, by the place it is done
	More      int         // how many tasks the groups hold
	Comps     []*Competition
	TierMin   int64
	TierMax   int64
	BugMin    int64
	BugMax    int64
	RefBonus  int64
	RefMin    int64
	Verif     int64
	Me        *homeProgress // nil when signed out
	Share     *shareView    // nil when signed out
}

// taskGroup is the tasks of one surface, as the front page sums them up.
type taskGroup struct {
	Key, Name   string
	Count, Done int
	Reward      int64
}

// taskGroups sums up tasks by stage, in the path's order. done says whether
// the signed-in tester has completed a task (nil: signed out).
func taskGroups(tasks []*Task, done func(*Task) bool) []taskGroup {
	var out []taskGroup
	for _, g := range taskGroupsFull(tasks) {
		sum := taskGroup{Key: g.Key, Name: g.Name, Count: len(g.Tasks)}
		for _, t := range g.Tasks {
			sum.Reward += t.Reward
			if done != nil && done(t) {
				sum.Done++
			}
		}
		out = append(out, sum)
	}
	return out
}

// homeProgress is a signed-in tester's place on the front page: what they
// have earned and done, and the task to do next.
type homeProgress struct {
	Balance     int64
	Done, Total int
	Next        *openTask
	Verified    bool
	Held        bool
	HasAddress  bool
	Status      map[int64]string // task id: "approved", "pending" or "rejected"
}

func (a *App) handleHome(w http.ResponseWriter, r *http.Request) {
	tasks, err := listTasks(a.db, false)
	if err != nil {
		a.serverError(w, err)
		return
	}
	comps, err := listCompetitions(a.db)
	if err != nil {
		a.serverError(w, err)
		return
	}
	if len(comps) > 3 {
		comps = comps[:3]
	}
	d := homeData{WalletURL: a.cfg.WalletURL, Comps: comps, TierMin: securityTiers[0].Reward, TierMax: securityMax,
		BugMin: bugTiers[0].Reward, BugMax: bugTiers[len(bugTiers)-1].Reward,
		RefBonus: referralBonus, RefMin: referralThreshold, Verif: verificationBonus}
	var others []*Task
	for _, t := range tasks {
		if stageOf(t.Category) == "webwallet" {
			d.WebTasks = append(d.WebTasks, t)
		} else {
			others = append(others, t)
		}
	}
	d.More = len(others)
	u, _, err := a.currentUser(r)
	if err != nil {
		a.serverError(w, err)
		return
	}
	d.Share = a.shareFor(r, u)
	if u != nil {
		dash, err := loadDashboard(a.db, u.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		bal, err := balanceOf(a.db, u.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		me := &homeProgress{Balance: bal, Done: dash.Done, Total: dash.Total, Held: u.Held, HasAddress: u.MainnetAddress != "", Status: dash.Status}
		// The next task is the first open one not already waiting.
		for i := range dash.Open {
			if !waitingStatus(dash.Open[i].Status) {
				me.Next = &dash.Open[i]
				break
			}
		}
		var n int
		a.db.QueryRow("SELECT COUNT(*) FROM verifications WHERE user_id = ? AND status = 'verified'", u.ID).Scan(&n)
		me.Verified = n > 0
		d.Me = me
	}
	var done func(*Task) bool
	if d.Me != nil {
		done = func(t *Task) bool { return d.Me.Status[t.ID] == "approved" }
	}
	d.Groups = taskGroups(others, done)
	a.render(w, r, "home", "Sequentia Emissio", d)
}

func (a *App) handleTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := listTasks(a.db, false)
	if err != nil {
		a.serverError(w, err)
		return
	}
	d := tasksData{Groups: taskGroupsFull(tasks)}
	u, _, err := a.currentUser(r)
	if err != nil {
		a.serverError(w, err)
		return
	}
	if u != nil {
		d.Share = a.shareFor(r, u)
		dash, err := loadDashboard(a.db, u.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		d.Done, d.Total, d.Status = dash.Done, dash.Total, dash.Status
		for i := range dash.Open {
			if !waitingStatus(dash.Open[i].Status) {
				d.Next = &dash.Open[i]
				break
			}
		}
		d.Earned = map[int64]int64{}
		rows, err := a.db.Query(`SELECT s.task_id, SUM(l.amount) FROM ledger l JOIN submissions s ON s.id = l.ref_id
			WHERE l.kind = 'submission' AND l.user_id = ? GROUP BY s.task_id`, u.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		for rows.Next() {
			var id, amt int64
			rows.Scan(&id, &amt)
			d.Earned[id] = amt
			d.TasksEarned += amt
		}
		rows.Close()
		d.Signed = true
		d.Held = u.Held
	}
	a.render(w, r, "tasks", "Tasks", d)
}

// tasksData is the task list, with the signed-in account's progress: each
// task's status, what each credited, and the next task to do.
type tasksData struct {
	Groups      []fullGroup
	Signed      bool
	Held        bool
	Done, Total int
	TasksEarned int64
	Next        *openTask
	Status      map[int64]string
	Earned      map[int64]int64
	Share       *shareView
}

// fullGroup is one stage's tasks, for the task page.
type fullGroup struct {
	Key, Name string
	Tasks     []*Task
}

// taskGroupsFull lists the tasks by stage, in the path's order, each stage
// in its tasks' own order; tasks under no stage come last, as Other tasks.
func taskGroupsFull(tasks []*Task) []fullGroup {
	keys := make([]string, 0, len(stages)+1)
	for _, st := range stages {
		keys = append(keys, st.Key)
	}
	keys = append(keys, "other")
	var out []fullGroup
	for _, k := range keys {
		g := fullGroup{Key: k, Name: stageName(k)}
		for _, t := range tasks {
			if stageOf(t.Category) == k {
				g.Tasks = append(g.Tasks, t)
			}
		}
		if len(g.Tasks) > 0 {
			out = append(out, g)
		}
	}
	return out
}

type taskData struct {
	Task     *Task
	Mine     *Submission
	Full     bool
	ProofTag string // empty when not signed in
	Auto     bool   // the task's check approves passing evidence at once
	Pay      *paymentView
	Wallet   *arcaView
	Txid     string // a refused txid, put back into the form
	Closed   bool   // an inactive task: its page says so, with no instructions and no form
	// The signed-in account: held (its page says so), or with no verified
	// social account (its page says what that holds back, with the link).
	Held, Unverified bool
	Contact          string
}

func (a *App) handleTask(w http.ResponseWriter, r *http.Request) {
	task, err := taskBySlug(a.db, r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// An inactive task (switched off, or retired) answers as closed, as its
	// submit, payment and wallet routes do: no instructions and no form.
	if !task.Active {
		a.render(w, r, "task", task.Title, taskData{Task: task, Closed: true})
		return
	}
	d := taskData{Task: task, Full: task.Cap > 0 && task.Awarded >= task.Cap, Auto: task.CheckKind != "" && task.CheckKind != "none"}
	// Task bodies name the user's own proof decimals and account code where
	// they apply, so the instructions can be followed literally.
	tag, code := "<your proof decimals>", "<your account code>"
	priceA, rateA, priceB, rateB := "<your price>", "<your rate>", "<your price>", "<your rate>"
	if user, _, _ := a.currentUser(r); user != nil {
		d.Mine, err = latestSubmission(a.db, user.ID, task.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		d.ProofTag = proofTag(user.ClaimCode)
		d.Held, d.Unverified = user.Held, !hasVerified(a.db, user.ID)
		if d.Held {
			d.Contact = a.heldWords()
		}
		tag, code = d.ProofTag, user.ClaimCode
		priceA, rateA = priceText(feeTaskCents("whitelist-fee", tag)), strconv.FormatInt(feeTaskRateFor("whitelist-fee", tag), 10)
		priceB, rateB = priceText(feeTaskCents("price-server-fee", tag)), strconv.FormatInt(feeTaskRateFor("price-server-fee", tag), 10)
	}
	user, _, _ := a.currentUser(r)
	d.Pay = a.paymentViewFor(user, task)
	d.Wallet = a.arcaViewFor(user, task)
	if t := r.URL.Query().Get("txid"); txidRe.MatchString(t) {
		d.Txid = t
	}
	body := *task
	body.Body = strings.NewReplacer("{PROOF}", tag, "{CODE}", code,
		"{PRICE_A}", priceA, "{RATE_A}", rateA, "{PRICE_B}", priceB, "{RATE_B}", rateB).Replace(task.Body)
	d.Task = &body
	a.render(w, r, "task", task.Title, d)
}

func (a *App) handleTaskSubmit(w http.ResponseWriter, r *http.Request) {
	user, ok := a.postGuard(w, r)
	if !ok {
		return
	}
	task, err := taskBySlug(a.db, r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := "/tasks/" + task.Slug
	if !a.gate(w, r, user, back) {
		return
	}
	if a.refuseHeld(w, r, user, back) {
		return
	}
	if !task.Active {
		a.redirect(w, r, back, "", "This task is closed.")
		return
	}
	if task.Cap > 0 && task.Awarded >= task.Cap {
		a.redirect(w, r, back, "", "All rewards for this task have been claimed.")
		return
	}
	if prev, err := latestSubmission(a.db, user.ID, task.ID); err != nil {
		a.serverError(w, err)
		return
	} else if prev != nil && prev.Status != "rejected" && prev.Status != "waiting" {
		a.redirect(w, r, back, "", "You already have a submission for this task.")
		return
	}
	txid := strings.TrimSpace(r.FormValue("txid"))
	notes := strings.TrimSpace(r.FormValue("notes"))
	if len(notes) > 4000 {
		notes = notes[:4000]
	}
	if task.NeedsTxid && !txidRe.MatchString(txid) {
		a.redirect(w, r, back, "", "Enter the transaction id: 64 hex characters.")
		return
	}
	// From the claim queries to the insert, nothing else may claim this
	// account's task or this transaction: the evidence check between them
	// waits on the explorer, long enough for a second submission to pass the
	// same queries (claimlock.go). The account's task is locked first and
	// the txid second, always in that order.
	defer a.claims.lock(fmt.Sprintf("task:%d:%d", user.ID, task.ID))()
	if txid != "" {
		defer a.claims.lock("txid:" + strings.ToLower(txid))()
	}
	// The queries again, now that no other submission of this claim can
	// run between them and the insert. A waiting submission gives way to a
	// new one, which may carry other evidence.
	var waiting int64
	if prev, err := latestSubmission(a.db, user.ID, task.ID); err != nil {
		a.serverError(w, err)
		return
	} else if prev != nil && prev.Status == "waiting" {
		waiting = prev.ID
	} else if prev != nil && prev.Status != "rejected" {
		a.redirect(w, r, back, "", "You already have a submission for this task.")
		return
	}
	if txid != "" {
		// A transaction proves work for one account only; recycling someone
		// else's txid is the main farming vector. The same account may use
		// its own transaction for another task, where that task allows it.
		claimed, err := txidClaimed(a.db, txid, user.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		if claimed {
			a.redirect(w, r, back, "", "This transaction has already been submitted by another account. Submit a transaction made by your own wallet.")
			return
		}
	}
	a.seen(user.ID, clientIP(r), a.device(w, r))
	res := a.evidenceCheck(task.CheckKind, txid, notes, user)
	if res.Verdict == vFail {
		// The txid goes back into the form, so a correction is not a
		// fresh paste; it is public data and safe in a URL.
		again := back
		if txidRe.MatchString(txid) {
			again += "?txid=" + strings.ToLower(txid)
		}
		advice := " Fix it and submit again."
		if !res.Firm {
			advice += " If the check misreads evidence you are sure is right, report it on the bug page."
		}
		a.redirect(w, r, again, "", "Not accepted: "+res.Note+"."+advice)
		return
	}
	if waiting != 0 {
		a.db.Exec(`UPDATE submissions SET status = 'rejected', review_note = 'Replaced by a newer submission.', reviewed_at = ?
			WHERE id = ? AND status = 'waiting'`, now(), waiting)
	}
	// A pass is credited only with the funding of the very transaction the
	// check judged; without it the submission waits for the poller.
	var funding []string
	if res.Verdict == vPass {
		var ok bool
		if funding, ok = a.fundingOf(task.CheckKind, txid, res); !ok {
			res = wait("%s; the transaction's funding is not read yet", res.Note)
		}
	}
	status := "pending"
	if res.Verdict == vWait {
		status = "waiting"
	}
	ins, err := a.db.Exec(`INSERT INTO submissions (user_id, task_id, txid, notes, status, chain_note, created_at)
		VALUES (?,?,?,?,?,?,?)`, user.ID, task.ID, strings.ToLower(txid), notes, status, res.Note, now())
	if err != nil {
		a.serverError(w, err)
		return
	}
	subID, _ := ins.LastInsertId()
	switch {
	case res.Verdict == vPass:
		// A pass is credited at once, unless the account has no verified
		// social account (then it waits for one), is held, shares a signal no
		// reviewer has cleared (autocredit.go), or the task has filled.
		why, credited, err := a.autoApproveSubmission(subID, user.ID, funding)
		switch {
		case err != nil:
			a.serverError(w, err)
		case credited:
			a.redirect(w, r, back, fmt.Sprintf("Checked and credited: %s SEQ is in your ledger.", formatSEQ(task.Reward)), "")
		case why == whyUnverified:
			a.redirect(w, r, back, awaitingText, "")
		case why == capFullText:
			a.redirect(w, r, back, "", why)
		default:
			a.redirect(w, r, back, "Checked: the evidence passes. A reviewer confirms it before the reward is credited.", "")
		}
	case res.Verdict == vWait:
		credits := "credits it the moment it passes"
		if !hasVerified(a.db, user.ID) {
			credits = "keeps it for your account the moment it passes, to be credited once you link one social account"
		}
		a.redirect(w, r, back, fmt.Sprintf("Not there yet: %s. Emissio checks again every few minutes and %s, for up to %s; you need not submit again.",
			res.Note, credits, waitText(waitLimit(task.CheckKind))), "")
	default:
		a.redirect(w, r, back, "Submitted. A reviewer checks this evidence, and the reward is credited once it is approved.", "")
	}
}

// txidClaimed says whether another account claims this transaction: a
// submission of it that is pending or approved. A waiting one is no claim
// yet, so it cannot keep the transaction's owner out; the poller asks this
// again, under the txid's lock, before it credits one.
func txidClaimed(db querier, txid string, userID int64) (bool, error) {
	var n int64
	err := db.QueryRow(`SELECT COUNT(*) FROM submissions
		WHERE txid = ? AND user_id != ? AND status NOT IN ('rejected', 'waiting')`,
		strings.ToLower(txid), userID).Scan(&n)
	return n > 0, err
}

func (a *App) handleCompetitions(w http.ResponseWriter, r *http.Request) {
	comps, err := listCompetitions(a.db)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, r, "competitions", "Competitions", comps)
}

type compData struct {
	Comp    *Competition
	Mine    *Entry
	Winners []*Entry
	Open    bool
}

func (a *App) handleCompetition(w http.ResponseWriter, r *http.Request) {
	comp, err := compBySlug(a.db, r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	d := compData{Comp: comp, Open: comp.Status == "open" && comp.ClosesAt > now()}
	if user, _, _ := a.currentUser(r); user != nil {
		d.Mine, err = entryOf(a.db, comp.ID, user.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
	}
	if comp.Status == "awarded" {
		entries, err := entriesOf(a.db, comp.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		for _, e := range entries {
			if e.Place > 0 {
				d.Winners = append(d.Winners, e)
			}
		}
	}
	a.render(w, r, "competition", comp.Title, d)
}

func (a *App) handleCompetitionEnter(w http.ResponseWriter, r *http.Request) {
	user, ok := a.postGuard(w, r)
	if !ok {
		return
	}
	comp, err := compBySlug(a.db, r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := "/competitions/" + comp.Slug
	if !a.gate(w, r, user, back) {
		return
	}
	if a.refuseHeld(w, r, user, back) {
		return
	}
	if comp.Status != "open" || comp.ClosesAt <= now() {
		a.redirect(w, r, back, "", "This competition is closed to new entries.")
		return
	}
	entryURL := strings.TrimSpace(r.FormValue("url"))
	notes := strings.TrimSpace(r.FormValue("notes"))
	if len(notes) > 4000 {
		notes = notes[:4000]
	}
	if u, err := url.Parse(entryURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		a.redirect(w, r, back, "", "Enter a public http(s) link to your work.")
		return
	}
	// One work, one entrant: a link another account already entered in this
	// competition is refused outright.
	var taken int64
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM entries WHERE comp_id = ? AND user_id != ? AND url_key = ?`,
		comp.ID, user.ID, normalizeURL(entryURL)).Scan(&taken); err != nil {
		a.serverError(w, err)
		return
	}
	if taken > 0 {
		a.redirect(w, r, back, "", "Another account has already entered that link. Enter your own work.")
		return
	}
	if err := upsertEntry(a.db, comp.ID, user.ID, entryURL, notes, a.entryCheck(entryURL, user.ClaimCode)); err != nil {
		a.serverError(w, err)
		return
	}
	a.redirect(w, r, back, "Entry saved. You can update it until the competition closes.", "")
}

type securityData struct {
	Tiers []struct {
		Name   string
		Reward int64
		Desc   string
	}
	Max     int64
	Reserve int64
	Mine    []*Report
}

func (a *App) handleSecurity(w http.ResponseWriter, r *http.Request) {
	d := securityData{Tiers: securityTiers, Max: securityMax, Reserve: securityReserve}
	if user, _, _ := a.currentUser(r); user != nil {
		var err error
		d.Mine, err = reportsOf(a.db, user.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
	}
	a.render(w, r, "security", "Security rewards", d)
}

var severityRe = regexp.MustCompile(`^(low|medium|high|critical)$`)

func (a *App) handleSecurityReport(w http.ResponseWriter, r *http.Request) {
	user, ok := a.postGuard(w, r)
	if !ok {
		return
	}
	if !a.gate(w, r, user, "/security") {
		return
	}
	if a.refuseHeld(w, r, user, "/security") {
		return
	}
	// The bug form's limit: an account files so many a day.
	var today int64
	a.db.QueryRow("SELECT COUNT(*) FROM reports WHERE user_id = ? AND created_at > ?", user.ID, now()-86400).Scan(&today)
	if today >= bugsPerDay {
		a.redirect(w, r, "/security", "", fmt.Sprintf("You have filed %d reports today, the daily limit. File the rest tomorrow.", bugsPerDay))
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	severity := r.FormValue("severity")
	bodyText := strings.TrimSpace(r.FormValue("body"))
	if title == "" || len(title) > 200 || !severityRe.MatchString(severity) || bodyText == "" {
		a.redirect(w, r, "/security", "", "Give the report a title, a severity, and a description.")
		return
	}
	if len(bodyText) > 20000 {
		bodyText = bodyText[:20000]
	}
	if _, err := createReport(a.db, user.ID, title, severity, bodyText, a.reportCheck(user.ID, bodyText, user.ClaimCode)); err != nil {
		a.serverError(w, err)
		return
	}
	a.redirect(w, r, "/security", "Report received. We review reports privately and reply through this page.", "")
}

func (a *App) handleGuide(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, "guide", "Generate a mainnet address", nil)
}

func (a *App) handleRules(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, "rules", "Program rules", nil)
}

type verifRow struct {
	Platform string
	Name     string
	Hint     string
	Mine     *Verification
}

type accountData struct {
	Payout       accountPayout
	Balance      int64
	Ledger       []LedgerEntry
	Submissions  []*Submission
	RefLink      string
	RefCount     int64
	RefBonus     int64
	RefThreshold int64
	RefCap       int
	Verifs       []verifRow
	RedditToken  bool
	VerifBonus   int64
	Verified     bool   // at least one platform verified: payout-eligible
	Held         string // the account is held: what it is told (with the contact); empty otherwise
	MailOn       bool   // this instance confirms email addresses
	Dash         *dashboard
	Share        *shareView
}

func (a *App) handleAccount(w http.ResponseWriter, r *http.Request) {
	user, _ := a.requireUser(w, r)
	if user == nil {
		return
	}
	bal, err := balanceOf(a.db, user.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	led, err := ledgerOf(a.db, user.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	subs, err := submissionsOf(a.db, user.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	refCount, err := qualifiedReferralCount(a.db, user.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	verifs, err := verificationsOf(a.db, user.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	var vrows []verifRow
	verified := false
	for _, p := range verifPlatforms {
		row := verifRow{Platform: p.Key, Name: p.Name, Hint: p.Hint}
		switch p.Key {
		case "telegram":
			row.Hint = a.telegramHint()
		case "reddit":
			row.Hint = a.redditHint()
		}
		for _, v := range verifs {
			if v.Platform == p.Key && (row.Mine == nil || v.Status != "rejected") {
				row.Mine = v
			}
		}
		if row.Mine != nil && row.Mine.Status == "verified" {
			verified = true
		}
		vrows = append(vrows, row)
	}
	dash, err := loadDashboard(a.db, user.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	share := a.shareFor(r, user)
	a.render(w, r, "account", "Your account", accountData{Dash: dash, Share: share,
		Balance: bal, Ledger: led, Submissions: subs,
		RefLink:  share.Link,
		RefCount: refCount, RefBonus: referralBonus, RefThreshold: referralThreshold, RefCap: referralCap,
		Verifs: vrows, RedditToken: a.cfg.RedditToken != "", VerifBonus: verificationBonus, Verified: verified, Held: heldIf(a, user),
		Payout: a.accountPayoutOf(user), MailOn: a.mailOn(),
	})
}

// handleVerify receives a social-account verification request.
func (a *App) handleVerify(w http.ResponseWriter, r *http.Request) {
	user, ok := a.postGuard(w, r)
	if !ok {
		return
	}
	if !a.gate(w, r, user, "/account") {
		return
	}
	if a.refuseHeld(w, r, user, "/account") {
		return
	}
	platform := r.FormValue("platform")
	known := false
	for _, p := range verifPlatforms {
		if p.Key == platform {
			known = true
		}
	}
	if !known {
		a.redirect(w, r, "/account", "", "Unknown platform.")
		return
	}
	var handle, evidence string
	var res checkResult
	if platform == "reddit" && a.cfg.RedditToken != "" {
		t, err := parseRedditToken(a.cfg.RedditToken, r.FormValue("token"), time.Now())
		if err != nil {
			a.redirect(w, r, "/account", "", "Reddit token: "+err.Error()+".")
			return
		}
		var ok bool
		handle, res, ok = redditTokenCheck(t, user.ClaimCode)
		if !ok {
			a.redirect(w, r, "/account", "", "That token was issued for a different Emissio account code. Get one from the Reddit app with your own code.")
			return
		}
		evidence = "reddit-app-token"
	} else if platform == "x" {
		// The handle comes from the post link, so the account locked by the
		// unique index is the one that published the code.
		var ok bool
		handle, evidence, ok = parseXPost(r.FormValue("post"))
		if !ok {
			a.redirect(w, r, "/account", "", "Paste the link to your post, like https://x.com/handle/status/1234567890.")
			return
		}
	} else {
		handle = strings.TrimPrefix(strings.TrimSpace(r.FormValue("handle")), "@")
		if !handleRe.MatchString(handle) {
			a.redirect(w, r, "/account", "", "Enter the handle only: letters, digits, dots, dashes and underscores.")
			return
		}
		handle = strings.ToLower(handle)
		if platform == "telegram" && a.cfg.TgBotToken != "" {
			// The bot's message is the evidence, checked as the bot checks it (tgbot.go).
			a.verifyTelegramForm(w, r, user, handle)
			return
		}
	}
	// One live request per platform per account: the query, the check, the
	// insert and the approval run as one step for this account and
	// platform, and the verifications_one_live index refuses a second live
	// row whatever path writes it.
	defer a.claims.lock(fmt.Sprintf("verify:%d:%s", user.ID, platform))()
	var mine int64
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM verifications
		WHERE user_id = ? AND platform = ? AND status != 'rejected'`, user.ID, platform).Scan(&mine); err != nil {
		a.serverError(w, err)
		return
	}
	if mine > 0 {
		a.redirect(w, r, "/account", "", "You already have a "+platformName(platform)+" verification on file.")
		return
	}
	// A social account vouches for one Emissio account only: one request
	// of a handle at a time, whichever account it names, so a second one
	// waits and is refused rather than left pending.
	defer a.claims.lock("handle:" + platform + ":" + handle)()
	var taken int64
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM verifications
		WHERE platform = ? AND handle = ? AND status = 'verified'`, platform, handle).Scan(&taken); err != nil {
		a.serverError(w, err)
		return
	}
	if taken > 0 {
		a.redirect(w, r, "/account", "", "That "+platformName(platform)+" account already vouches for another Emissio account.")
		return
	}
	if evidence != "reddit-app-token" {
		res = a.verifCheck(platform, handle, evidence, user.ClaimCode)
	}
	if res.Verdict == vFail {
		// What the check reads shows the account cannot vouch: refused with
		// the reason, and nothing waits for a reviewer.
		a.redirect(w, r, "/account", "", "Not verified: "+res.Note+". Fix it and submit again.")
		return
	}
	note := res.Note
	var xid string
	if platform == "x" && res.XID != "" {
		// The X account, not its name, vouches once: one request of an X
		// account at a time, whichever account it names, from this read
		// to the approval.
		xid = res.XID
		defer a.claims.lock("x-id:" + xid)()
		other, err := xIDVouches(a.db, xid, 0)
		if err != nil {
			a.serverError(w, err)
			return
		}
		if other != 0 {
			a.redirect(w, r, "/account", "", xTakenText)
			return
		}
		xVerifyHook()
		var live int64
		if err := a.db.QueryRow(`SELECT COUNT(*) FROM verifications WHERE platform = 'x' AND x_id = ? AND status = 'pending'`, xid).Scan(&live); err != nil {
			a.serverError(w, err)
			return
		}
		if live > 0 {
			note = "WARNING: this X account already has a request waiting for another Emissio account; " + note
			res.Verdict = vReview
		}
	}
	if platform == "x" {
		// The same post under a different handle in the link is the trick
		// the reviewer is told to look for; flag it up front.
		var reused int64
		if err := a.db.QueryRow(`SELECT COUNT(*) FROM verifications
			WHERE platform = ? AND evidence LIKE ? AND status != 'rejected'`, platform, "%/status/"+xPostID(evidence)).Scan(&reused); err != nil {
			a.serverError(w, err)
			return
		}
		if reused > 0 {
			note = "WARNING: this post is already attached to another verification request; " + note
			res.Verdict = vReview
		}
	}
	// A clean check is the decision, unless the account is held or shares
	// a network address, a browser or a chain address with another account
	// no reviewer has cleared: both are read again inside the approval's
	// transaction (autocredit.go).
	a.seen(user.ID, clientIP(r), a.device(w, r))
	ins, err := a.db.Exec(`INSERT INTO verifications (user_id, platform, handle, evidence, check_note, x_id, created_at)
		VALUES (?,?,?,?,?,?,?)`, user.ID, platform, handle, evidence, note, xid, now())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			a.redirect(w, r, "/account", "", "You already have a "+platformName(platform)+" verification on file.")
			return
		}
		a.serverError(w, err)
		return
	}
	if res.Verdict == vPass {
		id, _ := ins.LastInsertId()
		why, err := a.autoApproveVerification(id, user.ID)
		if errors.Is(err, errXTaken) {
			a.redirect(w, r, "/account", "", xTakenText)
			return
		}
		if err == nil && why == "" {
			a.redirect(w, r, "/account", fmt.Sprintf("Verified: your %s account is linked, and %s SEQ is in your ledger.", platformName(platform), formatSEQ(verificationBonus)), "")
			return
		}
	}
	a.redirect(w, r, "/account", "Verification request received. A reviewer confirms it, and the reward lands in your ledger.", "")
}

func (a *App) handleAddress(w http.ResponseWriter, r *http.Request) {
	user, ok := a.postGuard(w, r)
	if !ok {
		return
	}
	addr := addressOf(r.FormValue("address"))
	if addr == "" {
		if _, err := a.db.Exec("UPDATE users SET mainnet_address = '', address_updated_at = ? WHERE id = ?", now(), user.ID); err != nil {
			a.serverError(w, err)
			return
		}
		a.redirect(w, r, "/account", "Payout address removed.", "")
		return
	}
	if err := validateMainnetAddress(addr); err != nil {
		a.redirect(w, r, "/account", "", "Address not saved: "+err.Error()+".")
		return
	}
	if _, err := a.db.Exec("UPDATE users SET mainnet_address = ?, address_updated_at = ? WHERE id = ?",
		strings.ToLower(addr), now(), user.ID); err != nil {
		a.serverError(w, err)
		return
	}
	a.redirect(w, r, "/account", "Payout address saved. Keep the keys for it safe until launch.", "")
}

// ---------- referrals ----------

const refCookie = "emissio_ref"

// handleReferral records the referral code in a cookie and sends the visitor
// to registration. The code is only attached to the account at register time.
func (a *App) handleReferral(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	var refID int64
	if err := a.db.QueryRow("SELECT id FROM users WHERE claim_code = ?", code).Scan(&refID); err == nil {
		http.SetCookie(w, &http.Cookie{
			Name: refCookie, Value: code, Path: a.cookiePath(),
			HttpOnly: true, Secure: a.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
			MaxAge: 30 * 24 * 3600,
		})
	}
	a.redirect(w, r, "/register", "", "")
}

// attachReferrer links a fresh account to the referrer in the cookie, if any.
func (a *App) attachReferrer(r *http.Request, newUserID int64) {
	c, err := r.Cookie(refCookie)
	if err != nil || c.Value == "" {
		return
	}
	var refID int64
	if err := a.db.QueryRow("SELECT id FROM users WHERE claim_code = ?", c.Value).Scan(&refID); err != nil {
		return
	}
	if refID == newUserID {
		return
	}
	a.db.Exec("UPDATE users SET referred_by = ? WHERE id = ?", refID, newUserID)
}

// ---------- auth ----------

var emailRe = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// registerData says who invited the visitor, when a referral link brought
// them: the page then explains what Emissio is before asking for anything.
type registerData struct {
	InvitedBy string
	RefBonus  int64
	RefMin    int64
}

func (a *App) handleRegisterForm(w http.ResponseWriter, r *http.Request) {
	d := registerData{RefBonus: referralBonus, RefMin: referralThreshold}
	if c, err := r.Cookie(refCookie); err == nil && claimCodeRe.MatchString(c.Value) {
		d.InvitedBy = c.Value
	}
	a.render(w, r, "register", "Create an account", d)
}

func (a *App) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !a.authLimit.allow("reg|" + clientIP(r)) {
		a.redirect(w, r, "/register", "", "Too many attempts. Wait a minute and try again.")
		return
	}
	if err := r.ParseForm(); err != nil {
		a.redirect(w, r, "/register", "", "Could not read the form.")
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	pass := r.FormValue("password")
	if !emailRe.MatchString(email) || len(email) > 254 {
		a.redirect(w, r, "/register", "", "Enter a valid email address.")
		return
	}
	if len(pass) < 10 {
		a.redirect(w, r, "/register", "", "Use a password of at least 10 characters.")
		return
	}
	dev := a.device(w, r)
	if _, err := getUserByEmail(a.db, email); err == nil {
		a.redirect(w, r, "/login", "", "An account with that email already exists. Sign in instead.")
		return
	}
	if mailboxTaken(a.db, email) {
		// The same mailbox under another spelling: a +tag, or dots in Gmail.
		a.redirect(w, r, "/register", "", "An account already uses this mailbox: an address with a +tag, or with dots in a Gmail name, delivers to the same inbox. One account per person; sign in to the one you have.")
		return
	}
	if ok, why := a.registrationAllowed(clientIP(r), dev); !ok {
		a.redirect(w, r, "/register", "", why)
		return
	}
	id, err := createUser(a.db, email, hashPassword(pass), randomHex(5), clientIP(r))
	if err != nil {
		a.redirect(w, r, "/login", "", "An account with that email already exists. Sign in instead.")
		return
	}
	var created int64
	a.db.QueryRow("SELECT created_at FROM users WHERE id = ?", id).Scan(&created)
	a.db.Exec("INSERT OR IGNORE INTO user_devices (user_id, device, first_seen, last_seen) VALUES (?,?,?,?)", id, dev, created, created)
	a.seen(id, clientIP(r), "")
	a.attachReferrer(r, id)
	if err := a.createSession(w, id); err != nil {
		a.serverError(w, err)
		return
	}
	if a.mailOn() {
		if u, err := getUserByID(a.db, id); err == nil && a.mailAllowed("ip|"+clientIP(r)) {
			if err := a.sendVerification(r, u); err != nil {
				log.Printf("mail: verification to user %d: %v", id, err)
			}
		}
		a.redirect(w, r, "/account", "Welcome to Emissio. We sent a link to "+email+": open it to confirm your address, and then you can start earning.", "")
		return
	}
	a.redirect(w, r, "/account", "Welcome to Emissio. Your claim code is on this page; you will use it in task evidence.", "")
}

func (a *App) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, "login", "Sign in", nil)
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !a.authLimit.allow("login|" + clientIP(r)) {
		a.redirect(w, r, "/login", "", "Too many attempts. Wait a minute and try again.")
		return
	}
	if err := r.ParseForm(); err != nil {
		a.redirect(w, r, "/login", "", "Could not read the form.")
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	user, err := getUserByEmail(a.db, email)
	if err != nil || !verifyPassword(user.PassHash, r.FormValue("password")) {
		a.redirect(w, r, "/login", "", "Email or password is wrong.")
		return
	}
	if err := a.createSession(w, user.ID); err != nil {
		a.serverError(w, err)
		return
	}
	a.seen(user.ID, clientIP(r), a.device(w, r))
	a.redirect(w, r, "/account", "", "")
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	_, token, _ := a.currentUser(r)
	r.ParseForm()
	if token != "" && checkCSRF(r, token) {
		a.destroySession(w, token)
	}
	a.redirect(w, r, "/", "", "")
}
