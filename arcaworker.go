package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

const arcaJobSchema = `
CREATE TABLE IF NOT EXISTS arca_jobs (
 id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id),
 purpose TEXT NOT NULL, kind TEXT NOT NULL, target TEXT NOT NULL DEFAULT '',
 asset TEXT NOT NULL DEFAULT '', atoms INTEGER NOT NULL DEFAULT 0,
 send_id INTEGER NOT NULL DEFAULT 0, idempotency_key TEXT NOT NULL UNIQUE,
 state TEXT NOT NULL CHECK(state IN ('queued','running','done','failed')),
 error TEXT NOT NULL DEFAULT '', result TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS arca_jobs_user_purpose ON arca_jobs(user_id,purpose,id);
CREATE INDEX IF NOT EXISTS arca_jobs_queue ON arca_jobs(state,id);
CREATE UNIQUE INDEX IF NOT EXISTS arca_jobs_pending ON arca_jobs(user_id,purpose)
 WHERE state IN ('queued','running');
`
const arcaQueueLimit = 128
const arcaPending = "Your wallet request is queued. Refresh this page shortly for its result."

type arcaWorker struct {
	mu                sync.RWMutex
	operator, genesis string
	balance           map[string]map[string]string
	balanceAt         time.Time
	wake              chan struct{}
	done              chan struct{}
}

func (a *App) walletContext() context.Context {
	if a.arcaContext != nil {
		return a.arcaContext
	}
	return context.Background()
}

// startArcaWorker is called once, before serving HTTP. Its returned channel
// closes only after the active subprocess has exited and its job is recorded.
func (a *App) startArcaWorker(ctx context.Context) (<-chan struct{}, error) {
	if a.arcaWorker != nil {
		return nil, errors.New("wallet worker already started")
	}
	// A crash before the begun write is safe to resume. After it, never resend.
	tx, err := a.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE arca_jobs SET state='done', error='', result='Payment sent.', updated_at=? WHERE state IN ('queued','running') AND send_id IN (SELECT id FROM arca_sends WHERE state='sent')`, now()); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(`UPDATE arca_jobs SET state='failed', error='Payment released.', updated_at=?
 WHERE state IN ('queued','running') AND send_id IN (SELECT id FROM arca_sends WHERE state='released')`, now()); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(`UPDATE arca_jobs SET state='failed', error='Payment interrupted; reconciliation required', updated_at=?
 WHERE state IN ('queued','running') AND send_id IN (SELECT id FROM arca_sends WHERE state NOT IN ('reserved','released'))`, now()); err != nil {
		return nil, err
	}
	if _, err = tx.Exec("UPDATE arca_jobs SET state='queued', updated_at=? WHERE state='running'", now()); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(`DELETE FROM arca_sends WHERE state='reserved' AND id NOT IN (SELECT send_id FROM arca_jobs WHERE state='queued')`); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	w := &arcaWorker{wake: make(chan struct{}, 1), done: make(chan struct{})}
	a.arcaWorker = w
	// A separate execution object keeps request paths from issuing CLI calls.
	runner := &App{cfg: a.cfg, db: a.db, arcaContext: ctx}
	go func() {
		defer close(w.done)
		if ctx.Err() == nil && a.arcaOn() {
			runner.reconcileBegunRows(0)
		}
		next := time.Time{}
		burst := 0
		for ctx.Err() == nil {
			if (burst < 8 || time.Now().Before(next)) && runner.runArcaJob() {
				burst++
				continue
			}
			if time.Now().After(next) && a.arcaOn() {
				// Yield one job before every maintenance CLI step. Jobs themselves run
				// uninterrupted, so live checks and send remain adjacent.
				burst = 0
				runner.arcaYield = funcYield(runner)
				runner.arcaAddress()
				op, gen := runner.arcaChain()
				var bal struct {
					Arca map[string]map[string]string `json:"arca"`
				}
				if runner.arca(time.Minute, &bal, "balance", "--without-bitcoin") == nil {
					w.mu.Lock()
					w.balance = bal.Arca
					w.balanceAt = time.Now()
					w.mu.Unlock()
				}
				w.mu.Lock()
				if op != "" && gen != "" {
					w.operator, w.genesis = op, gen
				}
				w.mu.Unlock()
				runner.invoiceCaps()
				runner.capsMu.Lock()
				a.capsMu.Lock()
				a.caps = runner.caps
				a.capsMu.Unlock()
				runner.capsMu.Unlock()
				next = time.Now().Add(runner.followArca())
				runner.arcaYield = nil
				continue
			}
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
			case <-w.wake:
			case <-timer.C:
			}
			timer.Stop()
		}
	}()
	return w.done, nil
}
func funcYield(a *App) func() {
	return func() {
		a.arcaYield = nil
		if a.walletContext().Err() == nil {
			a.runArcaJob()
		}
		a.arcaYield = funcYield(a)
	}
}

func (a *App) releaseArcaReservation(id int64) {
	a.db.Exec(`DELETE FROM arca_sends WHERE id=? AND state='reserved' AND id NOT IN (SELECT send_id FROM arca_jobs WHERE state IN ('queued','running'))`, id)
}
func (a *App) codeMessage(done string) string {
	if a.arcaWorker != nil {
		return arcaPending
	}
	return done
}

func (a *App) enqueueCode(uid int64, purpose, asset string, atoms int64) error {
	var previous int64
	a.db.QueryRow("SELECT COALESCE(MAX(id),0) FROM arca_codes WHERE user_id=? AND purpose=?", uid, purpose).Scan(&previous)
	return a.enqueueArca(uid, purpose, "new_code", "", asset, atoms, 0, fmt.Sprintf("code:%d:%s:%d", uid, purpose, previous))
}
func (a *App) enqueueArca(uid int64, purpose, kind, target, asset string, atoms, sendID int64, key string) error {
	if kind == "pay_lnaddr" {
		key = fmt.Sprintf("name:%d", sendID)
	}
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing int64
	var state string
	var unsafe bool
	err = tx.QueryRow(`SELECT id,state,EXISTS(SELECT 1 FROM arca_sends WHERE id=arca_jobs.send_id
		AND state!='reserved' AND (state!='released' OR purpose='invoice'))
		FROM arca_jobs WHERE idempotency_key=? OR (user_id=? AND purpose=? AND state IN ('queued','running')) LIMIT 1`, key, uid, purpose).Scan(&existing, &state, &unsafe)
	if err == nil && (state != "failed" || unsafe) {
		return nil
	}
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	var n int
	if err = tx.QueryRow("SELECT COUNT(*) FROM arca_jobs WHERE state IN ('queued','running')").Scan(&n); err != nil {
		return err
	}
	if n >= arcaQueueLimit {
		return errors.New("Wallet queue is full. Try again later.")
	}
	if existing != 0 {
		_, err = tx.Exec("UPDATE arca_jobs SET state='queued',send_id=?,error='',result='',updated_at=? WHERE id=?", sendID, now(), existing)
	} else {
		_, err = tx.Exec(`INSERT INTO arca_jobs(user_id,purpose,kind,target,asset,atoms,send_id,idempotency_key,state,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,'queued',?,?)`, uid, purpose, kind, target, asset, atoms, sendID, key, now(), now())
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	select {
	case a.arcaWorker.wake <- struct{}{}:
	default:
	}
	return nil
}
func (a *App) queuePayment(w http.ResponseWriter, r *http.Request, back string, slot *paySlot, kind, target string) {
	if a.pendingArca(slot.userID, slot.purpose, target, w, r, back) {
		return
	}
	key := fmt.Sprintf("pay:%d:%s:%s", slot.userID, slot.purpose, target)
	if err := a.enqueueArca(slot.userID, slot.purpose, kind, target, "", 0, slot.id, key); err != nil {
		log.Printf("arca: enqueue payment: %v", err)
		a.redirect(w, r, back, "", "Could not queue your wallet request. Try again later.")
		return
	}
	a.redirect(w, r, back, arcaPending, "")
}
func (a *App) pendingArca(uid int64, purpose, target string, w http.ResponseWriter, r *http.Request, back string) bool {
	var state, result, why string
	target = strings.TrimSpace(target)
	if purpose == "invoice" {
		target = strings.ToLower(target)
	}
	err := a.db.QueryRow(`SELECT state,result,error FROM arca_jobs WHERE user_id=? AND purpose=?
		AND (state IN ('queued','running') OR ((target=? OR (purpose='invoice' AND target=? COLLATE NOCASE))
		AND kind NOT IN ('new_code','pay_lnaddr') AND (state!='failed' OR EXISTS(
			SELECT 1 FROM arca_sends WHERE id=arca_jobs.send_id AND state NOT IN ('reserved','released')))))
		ORDER BY id DESC LIMIT 1`, uid, purpose, target, target).Scan(&state, &result, &why)
	if err != nil {
		return false
	}
	if state == "queued" || state == "running" {
		result = arcaPending
	} else if purpose == "invoice" {
		result, why = "", errInvoiceUsed.Error()
	}
	a.redirect(w, r, back, result, why)
	return true
}

type jobResponse struct{ h http.Header }

func (w *jobResponse) Header() http.Header         { return w.h }
func (w *jobResponse) Write(p []byte) (int, error) { return len(p), nil }
func (w *jobResponse) WriteHeader(int)             {}

func (a *App) runArcaJob() (ran bool) {
	if a.walletContext().Err() != nil {
		return false
	}
	var id, uid, atoms, sendID int64
	var purpose, kind, target, asset string
	err := a.db.QueryRow(`SELECT id,user_id,purpose,kind,target,asset,atoms,send_id FROM arca_jobs WHERE state='queued' ORDER BY id LIMIT 1`).Scan(&id, &uid, &purpose, &kind, &target, &asset, &atoms, &sendID)
	if err != nil {
		return false
	}
	res, err := a.db.Exec("UPDATE arca_jobs SET state='running',updated_at=? WHERE id=? AND state='queued'", now(), id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return false
	}
	result, why := "", ""
	defer func() {
		if v := recover(); v != nil {
			log.Printf("arca: job %d panic: %v\n%s", id, v, debug.Stack())
			why = "Wallet request interrupted; please check its status."
			ran = true
		}
		state := "done"
		if why != "" {
			state = "failed"
		}
		for {
			_, e := a.db.Exec("UPDATE arca_jobs SET state=?,result=?,error=?,updated_at=? WHERE id=?", state, result, why, now(), id)
			if e == nil {
				a.releaseArcaReservation(sendID)
				break
			}
			log.Printf("arca: job %d outcome not persisted: %v", id, e)
			select {
			case <-a.walletContext().Done():
				return
			case <-time.After(time.Second):
			}
		}
	}()

	if kind == "new_code" {
		// If receive was persisted before a crash, its job needs no second code.
		var key string
		a.db.QueryRow("SELECT idempotency_key FROM arca_jobs WHERE id=?", id).Scan(&key)
		parts := strings.Split(key, ":")
		previous, _ := strconv.ParseInt(parts[len(parts)-1], 10, 64)
		c := a.codeOf(uid, purpose)
		if c == nil || c.ID <= previous {
			_, err = a.newCode(uid, purpose, asset, atoms)
		}
		if err != nil {
			why = err.Error()
		} else {
			result = "Your receive code from Emissio is below."
		}
	} else {
		var state, ip string
		err = a.db.QueryRow("SELECT state,ip FROM arca_sends WHERE id=?", sendID).Scan(&state, &ip)
		if err != nil || state != "reserved" {
			why = "Payment requires reconciliation; it will not be retried."
		} else if !a.arcaPaymentEligible(uid, purpose) {
			why = "This account or task is no longer eligible for a wallet payment."
		} else {
			req, _ := http.NewRequest(http.MethodPost, "http://localhost/", nil)
			req.Form = url.Values{"code": {target}}
			out := &jobResponse{h: make(http.Header)}
			slot := &paySlot{id: sendID, userID: uid, purpose: purpose, ip: ip}
			user := &User{ID: uid}
			switch kind {
			case "send":
				a.payCode(out, req, user, "/", purpose, target, "Emissio has paid your receive code. Send back what arrived.", slot)
			case "pay_invoice":
				a.payInvoice(out, req, user, "/", purpose, slot)
			case "pay_lnaddr":
				a.payName(out, req, user, "/", purpose, slot)
			default:
				why = "Unknown wallet job"
			}
			u, _ := url.Parse(out.h.Get("Location"))
			if u != nil {
				result = u.Query().Get("m")
				if e := u.Query().Get("e"); e != "" {
					why = e
				}
			}
		}
	}
	return true
}

// balanceSnapshot is advisory only. Every spend reads live funds again.
func (a *App) balanceSnapshot() (map[string]int64, time.Time) {
	out := map[string]int64{}
	if a.arcaWorker == nil {
		return out, time.Time{}
	}
	w := a.arcaWorker
	w.mu.RLock()
	defer w.mu.RUnlock()
	for asset, st := range w.balance {
		out[asset], _ = strconv.ParseInt(st["live"], 10, 64)
	}
	return out, w.balanceAt
}

// Recheck mutable eligibility immediately before any payment work.
func (a *App) arcaPaymentEligible(uid int64, purpose string) bool {
	u, err := getUserByID(a.db, uid)
	if err != nil || u.Held || !hasVerified(a.db, uid) || walletLinkOf(a.db, uid) == nil || !walletLinkApproved(a.db, uid) {
		return false
	}
	tasks, err := listTasks(a.db, true)
	if err != nil {
		return false
	}
	for _, task := range tasks {
		if task.CheckKind != "arca-"+purpose {
			continue
		}
		if !task.Active || (task.Cap > 0 && task.Awarded >= task.Cap) {
			return false
		}
		var n int
		if a.db.QueryRow("SELECT COUNT(*) FROM submissions WHERE user_id=? AND task_id=? AND status='approved'", uid, task.ID).Scan(&n) != nil {
			return false
		}
		return n == 0
	}
	return false
}
