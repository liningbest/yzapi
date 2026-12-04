package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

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
