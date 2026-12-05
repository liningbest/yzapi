package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"gorm.io/gorm"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"yzapi/internal/model"
)

// setBilling changes the default group's and the test user's billing columns and makes
// the gateway see them (snapshot reload + key cache).
func (e *e2e) setBilling(t *testing.T, group, user map[string]any) {
	t.Helper()
	if len(group) > 0 {
		if err := e.db.Model(&model.UserGroup{}).Where("is_default = ?", true).Updates(group).Error; err != nil {
			t.Fatal(err)
		}
	}
	if len(user) > 0 {
		if err := e.db.Model(&model.User{}).Where("username = ?", "u").Updates(user).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	e.g.InvalidateKeys()
}

func (e *e2e) userID(t *testing.T) uint {
	t.Helper()
	var u model.User
	e.db.Where("username = ?", "u").First(&u)
	return u.ID
}

// The billed amount is cost x the caller's coefficient (user override, else group),
// frozen on the log; changing the coefficient later leaves old logs alone; the rollup
// and the monthly counters carry the billed amount.
func TestBillingFactorFrozenAndRolledUp(t *testing.T) {
	up := jsonUpstream(200, ok200) // 25 tokens
	defer up.Close()
	e := newE2E(t, up.URL)
	e.g.SetPricer(testPricer{table: map[string]float64{"m": 100}}) // cost 2500 micros per call

	// A group row from before the field (0) bills at cost.
	e.setBilling(t, map[string]any{"billing_factor": 0}, nil)
	if w := e.chat(t, context.Background(), false); w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	if l, _ := e.lastLog(t, 1); l.CostMicros != 2500 || l.BillMicros != 2500 || l.BillFactor != 1 {
		t.Fatalf("legacy group: cost %d bill %d factor %v", l.CostMicros, l.BillMicros, l.BillFactor)
	}

	e.setBilling(t, map[string]any{"billing_factor": 2}, nil)
	if w := e.chat(t, context.Background(), false); w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	if l, _ := e.lastLog(t, 2); l.CostMicros != 2500 || l.BillMicros != 5000 || l.BillFactor != 2 {
		t.Fatalf("group factor: cost %d bill %d factor %v", l.CostMicros, l.BillMicros, l.BillFactor)
	}

	e.setBilling(t, nil, map[string]any{"billing_factor": 0.5}) // user override below 1
	if w := e.chat(t, context.Background(), false); w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	if l, _ := e.lastLog(t, 3); l.BillMicros != 1250 || l.BillFactor != 0.5 {
		t.Fatalf("user factor: bill %d factor %v", l.BillMicros, l.BillFactor)
	}
	var first model.CallLog
	e.db.Order("id").First(&first)
	if first.BillMicros != 2500 {
		t.Fatalf("an earlier log changed: %d", first.BillMicros)
	}

	var sum struct{ Cost, Bill int64 }
	e.db.Model(&model.UsageHourly{}).Select("SUM(cost_micros) AS cost, SUM(bill_micros) AS bill").Scan(&sum)
	if sum.Cost != 7500 || sum.Bill != 8750 {
		t.Fatalf("rollup cost %d bill %d, want 7500 / 8750", sum.Cost, sum.Bill)
	}
	var grp model.UserGroup
	e.db.Where("is_default = ?", true).First(&grp)
	if g, u := e.g.GroupMonth(grp.ID), e.g.UserMonth(e.userID(t)); g.BillMicros != 8750 || u.BillMicros != 8750 || u.Tokens != 75 {
		t.Fatalf("monthly counters group %+v user %+v", g, u)
	}
	// A refresh from the rollup agrees with the in-memory counters.
	e.g.quota.refresh()
	if u := e.g.UserMonth(e.userID(t)); u.BillMicros != 8750 || u.Tokens != 75 {
		t.Fatalf("after refresh %+v", u)
	}
}

// Each of the four monthly caps blocks on its own, with its own error code, once the
// month's consumption reaches it.
func TestDualQuotasPerGroupAndUser(t *testing.T) {
	cases := []struct {
		name        string
		group, user map[string]any
		code        string
	}{
		{"group tokens", map[string]any{"token_quota": 25}, nil, "quota_exceeded"},
		{"group money", map[string]any{"money_quota_micros": 2500}, nil, "money_quota_exceeded"},
		{"user tokens", nil, map[string]any{"token_quota": 25}, "user_quota_exceeded"},
		{"user money", nil, map[string]any{"money_quota_micros": 2500}, "user_money_quota_exceeded"},
		{"user money with coefficient", map[string]any{"billing_factor": 3}, map[string]any{"money_quota_micros": 7000}, "user_money_quota_exceeded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := jsonUpstream(200, ok200)
			defer up.Close()
			e := newE2E(t, up.URL)
			e.g.SetPricer(testPricer{table: map[string]float64{"m": 100}})
			e.setBilling(t, tc.group, tc.user)
			if w := e.chat(t, context.Background(), false); w.Code != 200 {
				t.Fatalf("first call under the cap: %d %s", w.Code, w.Body.String())
			}
			e.lastLog(t, 1)
			w := e.chat(t, context.Background(), false)
			if w.Code != 429 || !strings.Contains(w.Body.String(), `"`+tc.code+`"`) {
				t.Fatalf("second call: %d %s, want 429 %s", w.Code, w.Body.String(), tc.code)
			}
		})
	}
}

// With a spending limit in force an unpriced upstream is never called (its charge could
// not count against the limit); without one it is served as before.
func TestUnpricedModelBlockedUnderMoneyQuota(t *testing.T) {
	up := jsonUpstream(200, ok200)
	defer up.Close()
	e := newE2E(t, up.URL)
	e.g.SetPricer(testPricer{table: map[string]float64{}})
	if w := e.chat(t, context.Background(), false); w.Code != 200 {
		t.Fatalf("no limit: %d", w.Code)
	}
	e.setBilling(t, nil, map[string]any{"money_quota_micros": 1_000_000})
	w := e.chat(t, context.Background(), false)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "model_unpriced") {
		t.Fatalf("unpriced under a money quota: %d %s", w.Code, w.Body.String())
	}
	if l, att := e.lastLog(t, 2); len(att) != 0 || l.Result == "success" {
		t.Fatalf("upstream was attempted: %+v %+v", l, att)
	}
}

// An asynchronous task is billed at the coefficient in force when it was created, even
// if the coefficient changes before it finishes.
func TestAsyncTaskBillFactorFrozenAtCreation(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	e.g.SetPricer(testPricer{table: map[string]float64{"doubao-seed3d-up": 2}}) // 30000 tokens -> 60000 micros
	e.setBilling(t, map[string]any{"billing_factor": 3}, nil)
	id := e.create(t)
	if task := e.task(t, id); task.BillFactor != 3 {
		t.Fatalf("task factor %v", task.BillFactor)
	}
	e.setBilling(t, map[string]any{"billing_factor": 10}, nil)
	up.set(id, fmt.Sprintf(succeeded30k, id))
	if w := e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", ""); w.Code != 200 {
		t.Fatalf("query: %d", w.Code)
	}
	settle := settlementLogs(e.waitLogs(t, 3))
	if len(settle) != 1 || settle[0].CostMicros != 60000 || settle[0].BillMicros != 180000 || settle[0].BillFactor != 3 {
		t.Fatalf("settlement %+v", settle)
	}
	if u := e.g.UserMonth(e.userID(t)); u.BillMicros != 180000 || u.Tokens != 30000 {
		t.Fatalf("user month %+v", u)
	}
}

// A derived task (remix) is billed at the caller's coefficient like a creation, and
// starting one obeys the monthly caps; polling an existing task does not.
func TestDerivedTaskCoefficientAndQuota(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	up.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/remix") {
			_, _ = io.WriteString(w, `{"id":"cgt-remix","status":"queued"}`)
			return true
		}
		return false
	}
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	e.g.SetPricer(testPricer{table: map[string]float64{"doubao-seed3d-up": 2}})
	e.setBilling(t, map[string]any{"billing_factor": 3}, nil)
	id := e.create(t)
	if w := e.do(http.MethodPost, "/v1"+arkPath+"/"+id+"/remix", e.key, `{"prompt":"x"}`, ""); w.Code != 200 {
		t.Fatalf("remix: %d %s", w.Code, w.Body.String())
	}
	if nt := e.task(t, "cgt-remix"); nt.BillFactor != 3 {
		t.Fatalf("derived task factor %v, want 3", nt.BillFactor)
	}
	up.set("cgt-remix", fmt.Sprintf(succeeded30k, "cgt-remix"))
	if w := e.do(http.MethodGet, "/v1"+arkPath+"/cgt-remix", e.key, "", ""); w.Code != 200 {
		t.Fatalf("poll: %d", w.Code)
	}
	settle := settlementLogs(e.waitLogs(t, 4))
	if len(settle) != 1 || settle[0].CostMicros != 60000 || settle[0].BillMicros != 180000 {
		t.Fatalf("derived settlement %+v", settle)
	}

	// The user's spending limit is now used up: a new remix is refused, a poll is not.
	e.setBilling(t, nil, map[string]any{"money_quota_micros": 100000})
	if w := e.do(http.MethodPost, "/v1"+arkPath+"/"+id+"/remix", e.key, `{"prompt":"x"}`, ""); w.Code != 429 ||
		!strings.Contains(w.Body.String(), "user_money_quota_exceeded") {
		t.Fatalf("remix over the limit: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodGet, "/v1"+arkPath+"/cgt-remix", e.key, "", ""); w.Code != 200 {
		t.Fatalf("poll over the limit: %d", w.Code)
	}

	// With a spending limit, a remix of an unpriced model is refused before the upstream.
	e.setBilling(t, nil, map[string]any{"money_quota_micros": 1_000_000_000})
	e.g.SetPricer(testPricer{table: map[string]float64{}})
	n := up.count()
	if w := e.do(http.MethodPost, "/v1"+arkPath+"/"+id+"/remix", e.key, `{"prompt":"x"}`, ""); w.Code != 403 ||
		!strings.Contains(w.Body.String(), "model_unpriced") || up.count() != n {
		t.Fatalf("unpriced remix: %d %s (upstream calls %d -> %d)", w.Code, w.Body.String(), n, up.count())
	}
}

// A settlement the journal could not take is not marked billed on the spot: the task
// stays in pending_log, the reconciler does not record it a second time while it waits
// in memory, and it is marked billed once the record is committed (one log, one charge).
func TestAsyncSettlementWaitsForDurableLog(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	e.g.SetPricer(testPricer{table: map[string]float64{"doubao-seed3d-up": 2}})
	id := e.create(t)
	e.waitLogs(t, 1)

	restore := e.logs.DetachJournalForTest()
	up.set(id, fmt.Sprintf(succeeded30k, id))
	if w := e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", ""); w.Code != 200 {
		t.Fatalf("poll: %d", w.Code)
	}
	if task := e.task(t, id); task.BillingState != model.TaskBillingPendingLog {
		t.Fatalf("billed before the log was durable: %s", task.BillingState)
	}
	// Reconciler passes while the record waits in memory: no second charge.
	e.db.Model(&model.CustomTask{}).Where("task_id = ?", id).Update("updated_at", time.Now().Add(-time.Hour))
	e.g.ReconcileTasksOnce(context.Background())
	e.g.ReconcileTasksOnce(context.Background())
	if u := e.g.UserMonth(e.userID(t)); u.Tokens != 30000 || u.BillMicros != 60000 {
		t.Fatalf("charged more than once while pending: %+v", u)
	}
	// The overflow may already have been committed to the database by now (the drainer
	// commits it even while the journal is unwritable); either way it is charged once.

	restore()
	settle := settlementLogs(e.waitLogs(t, 3))
	if len(settle) != 1 || settle[0].TotalTokens != 30000 {
		t.Fatalf("settlement %+v", settle)
	}
	e.db.Model(&model.CustomTask{}).Where("task_id = ?", id).Update("updated_at", time.Now().Add(-time.Hour))
	e.g.ReconcileTasksOnce(context.Background())
	if task := e.task(t, id); task.BillingState != model.TaskBillingBilled {
		t.Fatalf("not billed after commit: %s", task.BillingState)
	}
	if u := e.g.UserMonth(e.userID(t)); u.Tokens != 30000 {
		t.Fatalf("user month %+v", u)
	}
}

const createdTerminal = `{"id":"cgt-done","status":"succeeded","usage":{"completion_tokens":30000,"total_tokens":30000}}`

// A creation answer that is already terminal is charged on the creation request's log.
// The task is marked billed only once that log is durable: with the journal unwritable
// it stays pending_log and the reconciler completes it after the log is committed; if
// the log is lost the reconciler writes the settlement under the same request id.
func TestCreationTerminalWaitsForDurableLog(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	// The journal fails while the upstream works (it was writable when the creation was
	// admitted; an unwritable one refuses the creation up front).
	var e *e2e
	var restore func()
	up.createFn = func(w http.ResponseWriter, _ int) {
		restore = e.logs.DetachJournalForTest()
		_, _ = io.WriteString(w, createdTerminal)
	}
	e = newE2EAccounts(t, arkSpec(up.srv.URL))
	e.g.SetPricer(testPricer{table: map[string]float64{"doubao-seed3d-up": 2}})

	id := e.create(t)
	task := e.task(t, id)
	if task.BillingState != model.TaskBillingPendingLog || task.BillRequestID == "" {
		t.Fatalf("billed before the creation log was durable: %+v", task)
	}
	// The charge is frozen by the insert of the task row itself, before the log exists
	// anywhere but in memory.
	var snap TaskBillSnapshot
	if err := json.Unmarshal(task.BillSnapshot, &snap); err != nil || snap.BillMicros != 60000 || snap.CostMicros != 60000 || len(snap.Attempts) == 0 {
		t.Fatalf("charge not frozen with the task row: %s", task.BillSnapshot)
	}
	restore()
	ls := e.waitLogs(t, 1)
	if ls[0].RequestID != task.BillRequestID || ls[0].TotalTokens != 30000 {
		t.Fatalf("creation log %+v", ls[0])
	}
	age := func() {
		e.db.Model(&model.CustomTask{}).Where("task_id = ?", id).Update("updated_at", time.Now().Add(-time.Hour))
	}
	age()
	e.g.ReconcileTasksOnce(context.Background())
	if task = e.task(t, id); task.BillingState != model.TaskBillingBilled {
		t.Fatalf("not billed after the log was committed: %s", task.BillingState)
	}
	if n := len(e.waitLogs(t, 1)); n != 1 {
		t.Fatalf("logs %d", n)
	}
	if u := e.g.UserMonth(e.userID(t)); u.Tokens != 30000 || u.BillMicros != 60000 {
		t.Fatalf("charged %+v, want once", u)
	}

	// The log lost before it was committed (process exit): the reconciler writes it
	// again with the charge of the original, even if the price changed or was removed
	// in the meantime.
	orig := ls[0]
	for _, price := range []map[string]float64{{"doubao-seed3d-up": 2}, {"doubao-seed3d-up": 1}, {}} {
		e.g.SetPricer(testPricer{table: price})
		e.db.Model(&model.CustomTask{}).Where("task_id = ?", id).Update("billing_state", model.TaskBillingPendingLog)
		e.db.Where("request_id = ?", task.BillRequestID).Delete(&model.CallLog{})
		age()
		e.g.ReconcileTasksOnce(context.Background())
		var l model.CallLog
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && e.db.Where("request_id = ?", task.BillRequestID).First(&l).Error != nil {
			time.Sleep(20 * time.Millisecond)
		}
		if l.TotalTokens != 30000 || l.BillMicros != 60000 || l.CostMicros != orig.CostMicros || l.CostKnown != orig.CostKnown ||
			l.BillFactor != orig.BillFactor || string(l.Attempts) != string(orig.Attempts) {
			t.Fatalf("price %v: settlement rewritten as %+v, original %+v", price, l, orig)
		}
		if task = e.task(t, id); task.BillingState != model.TaskBillingBilled {
			t.Fatalf("not billed after the rewrite: %s", task.BillingState)
		}
	}
}

// With a writable journal the creation-terminal task is billed at once, as before.
func TestCreationTerminalBilledAtOnce(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	up.createFn = func(w http.ResponseWriter, _ int) { _, _ = io.WriteString(w, createdTerminal) }
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	id := e.create(t)
	if task := e.task(t, id); task.BillingState != model.TaskBillingBilled {
		t.Fatalf("state %s", task.BillingState)
	}
}

// A task binding that cannot be stored fails the creation: the client never receives a
// task ID the gateway could not account for, and the creation's usage is still charged
// on its own log, exactly once.
func TestTaskBindingStoreFailureWithholdsTask(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer string
		tokens int64
		bill   int64
	}{
		{"terminal", createdTerminal, 30000, 60000},
		{"running", `{"id":"cgt-run","status":"queued"}`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newFakeTaskAPI()
			defer up.srv.Close()
			up.createFn = func(w http.ResponseWriter, _ int) { _, _ = io.WriteString(w, tc.answer) }
			e := newE2EAccounts(t, arkSpec(up.srv.URL))
			e.g.SetPricer(testPricer{table: map[string]float64{"doubao-seed3d-up": 2}})
			if err := e.db.Callback().Create().Before("gorm:create").Register("test:fail_task_insert", func(tx *gorm.DB) {
				if tx.Statement.Table == "custom_tasks" {
					_ = tx.AddError(errors.New("injected task store failure"))
				}
			}); err != nil {
				t.Fatal(err)
			}
			w := e.do(http.MethodPost, "/v1"+arkPath, e.key, `{"model":"seed3d","content":[{"type":"image_url","image_url":{"url":"https://x/y.png"}}]}`, "")
			if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "cgt-") {
				t.Fatalf("binding failure answered %d %s", w.Code, w.Body.String())
			}
			ls := e.waitLogs(t, 1)
			if ls[0].TotalTokens != tc.tokens || ls[0].BillMicros != tc.bill || ls[0].StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("creation log %+v", ls[0])
			}
			var n int64
			e.db.Model(&model.CustomTask{}).Count(&n)
			if u := e.g.UserMonth(e.userID(t)); n != 0 || u.Tokens != tc.tokens || u.BillMicros != tc.bill {
				t.Fatalf("tasks %d, charged %+v", n, u)
			}
		})
	}
}

const remixTerminal = `{"id":"cgt-remix","status":"succeeded","usage":{"completion_tokens":30000,"total_tokens":30000}}`

// A derived task (remix) whose answer is already terminal is charged on the remix
// request's own log, like a creation; if its binding cannot be stored the remix fails
// with 503, the new task is withheld and the charge is still booked once.
func TestDerivedTerminalChargedOnItsLog(t *testing.T) {
	for _, bindFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("bindFails=%v", bindFails), func(t *testing.T) {
			up := newFakeTaskAPI()
			defer up.srv.Close()
			up.extra = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/remix") {
					_, _ = io.WriteString(w, remixTerminal)
					return true
				}
				return false
			}
			e := newE2EAccounts(t, arkSpec(up.srv.URL))
			e.g.SetPricer(testPricer{table: map[string]float64{"doubao-seed3d-up": 2}})
			id := e.create(t)
			e.waitLogs(t, 1)
			if bindFails {
				if err := e.db.Callback().Create().Before("gorm:create").Register("test:fail_task_insert", func(tx *gorm.DB) {
					if tx.Statement.Table == "custom_tasks" {
						_ = tx.AddError(errors.New("injected task store failure"))
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			w := e.do(http.MethodPost, "/v1"+arkPath+"/"+id+"/remix", e.key, `{"prompt":"x"}`, "")
			if bindFails && (w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "cgt-remix")) {
				t.Fatalf("remix with a failed binding answered %d %s", w.Code, w.Body.String())
			}
			if !bindFails && w.Code != 200 {
				t.Fatalf("remix: %d %s", w.Code, w.Body.String())
			}
			ls := e.waitLogs(t, 2)
			var remix *model.CallLog
			for i := range ls {
				if strings.HasSuffix(ls[i].RequestModel, "seed3d") && ls[i].TotalTokens > 0 {
					remix = &ls[i]
				}
			}
			if remix == nil || remix.TotalTokens != 30000 || remix.BillMicros != 60000 {
				t.Fatalf("remix not charged on its log: %+v", ls)
			}
			if u := e.g.UserMonth(e.userID(t)); u.Tokens != 30000 || u.BillMicros != 60000 {
				t.Fatalf("charged %+v, want once", u)
			}
			var n int64
			e.db.Model(&model.CustomTask{}).Where("task_id = ?", "cgt-remix").Count(&n)
			if bindFails && n != 0 {
				t.Fatalf("withheld task stored")
			}
			if !bindFails {
				if nt := e.task(t, "cgt-remix"); nt.BillingState != model.TaskBillingBilled || nt.BillRequestID != remix.RequestID {
					t.Fatalf("derived task %+v", nt)
				}
			}
		})
	}
}

// While usage records cannot reach the journal, work that starts an asynchronous task
// (creation, remix) is refused before the upstream is called; polling stays open.
func TestAsyncRefusedWhileLedgerUnwritable(t *testing.T) {
	up := newFakeTaskAPI()
	defer up.srv.Close()
	e := newE2EAccounts(t, arkSpec(up.srv.URL))
	e.g.SetPricer(testPricer{table: map[string]float64{"doubao-seed3d-up": 2}})
	id := e.create(t)
	e.waitLogs(t, 1)
	restore := e.logs.DetachJournalForTest()
	defer restore()
	n := up.count()
	if w := e.do(http.MethodPost, "/v1"+arkPath, e.key, `{"model":"seed3d","content":[{"type":"image_url","image_url":{"url":"https://x/y.png"}}]}`, ""); w.Code != 503 ||
		!strings.Contains(w.Body.String(), "ledger_unavailable") {
		t.Fatalf("creation: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, "/v1"+arkPath+"/"+id+"/remix", e.key, `{"prompt":"x"}`, ""); w.Code != 503 ||
		!strings.Contains(w.Body.String(), "ledger_unavailable") {
		t.Fatalf("remix: %d %s", w.Code, w.Body.String())
	}
	if up.count() != n {
		t.Fatalf("upstream called while the ledger is unwritable (%d -> %d)", n, up.count())
	}
	up.set(id, `{"id":"`+id+`","status":"running"}`)
	if w := e.do(http.MethodGet, "/v1"+arkPath+"/"+id, e.key, "", ""); w.Code != 200 {
		t.Fatalf("poll: %d %s", w.Code, w.Body.String())
	}
}
