package api

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"yzapi/internal/model"
)

func billingGet(fn gin.HandlerFunc, actor *model.User, url string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, url, nil)
	c.Set(ctxUser, actor)
	fn(c)
	return w
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// A user only ever sees the billed amount for their own calls: logs, usage report and
// console group carry it as "cost", and neither cost price, coefficient nor margin
// appears. Admin reports carry cost, bill and margin.
func TestUserSeesBilledAmountOnly(t *testing.T) {
	s := auditServer(t)
	grp := model.UserGroup{Name: "g", Enabled: true, BillingFactor: 1.5}
	s.db.Create(&grp)
	u := &model.User{Username: "member", Enabled: true, Role: model.RoleUser, GroupID: grp.ID}
	s.db.Create(u)
	now := time.Now()
	s.db.Create(&model.CallLog{RequestID: "r1", UserID: u.ID, GroupID: grp.ID, RequestModel: "m", Result: "success", CreatedAt: now,
		TotalTokens: 10, CostMicros: 1_000_000, CostKnown: true, CostLedger: model.CostLedgerUSD, BillMicros: 1_500_000, BillFactor: 1.5})
	s.db.Create(&model.UsageHourly{Hour: now.Truncate(time.Hour), UserID: u.ID, GroupID: grp.ID, RequestModel: "m", Requests: 1, Success: 1,
		TotalTokens: 10, CostMicros: 1_000_000, BillMicros: 1_500_000})
	cost, bill := s.costOut(1_000_000), s.costOut(1_500_000)

	w := billingGet(s.userLogs, u, "/api/user/logs")
	var logs struct {
		Items []map[string]any `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &logs)
	if w.Code != 200 || len(logs.Items) != 1 || !near(logs.Items[0]["cost"].(float64), bill) {
		t.Fatalf("user logs: %d %s", w.Code, w.Body.String())
	}
	for _, leak := range []string{"bill", "margin", "cost_micros", "factor"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("user logs leak %q: %s", leak, w.Body.String())
		}
	}

	w = billingGet(s.userUsage, u, "/api/user/usage?range=24h")
	var rep struct {
		Summary map[string]any   `json:"summary"`
		ByModel []map[string]any `json:"by_model"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &rep)
	if w.Code != 200 || !near(rep.Summary["cost"].(float64), bill) || len(rep.ByModel) != 1 || !near(rep.ByModel[0]["cost"].(float64), bill) {
		t.Fatalf("user usage: %d %s", w.Code, w.Body.String())
	}
	for _, leak := range []string{`"bill"`, `"margin"`} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("user usage leaks %s: %s", leak, w.Body.String())
		}
	}

	admin := auditUser(s, "boss")
	w = billingGet(s.adminUsage, admin, "/api/admin/usage?range=24h")
	_ = json.Unmarshal(w.Body.Bytes(), &rep)
	if !near(rep.Summary["cost"].(float64), cost) || !near(rep.Summary["bill"].(float64), bill) || !near(rep.Summary["margin"].(float64), bill-cost) ||
		!near(rep.ByModel[0]["margin"].(float64), bill-cost) {
		t.Fatalf("admin usage: %s", w.Body.String())
	}

	// The /me view never carries the user's coefficient or caps.
	w = billingGet(s.me, u, "/api/auth/me")
	if strings.Contains(w.Body.String(), "billing_factor") || strings.Contains(w.Body.String(), "quota") {
		t.Fatalf("/me leaks billing fields: %s", w.Body.String())
	}
}

// Coefficients are 0.01-100 with 4 decimals; a group needs one, a user may inherit (0);
// quotas may not be negative; a money quota round-trips through the display currency.
func TestBillingFieldValidation(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "boss")
	grp := model.UserGroup{Name: "g", Enabled: true}
	s.db.Create(&grp)
	u := &model.User{Username: "member", Enabled: true, Role: model.RoleUser, GroupID: grp.ID}
	s.db.Create(u)

	for _, f := range []float64{0, 0.004, 100.01, -1} {
		if w := auditCall(s.updateUserGroup, admin, grp.ID, map[string]any{"name": "g", "billing_factor": f}); w.Code != 400 {
			t.Fatalf("group factor %v: %d %s", f, w.Code, w.Body.String())
		}
	}
	w := auditCall(s.updateUserGroup, admin, grp.ID, map[string]any{"name": "g", "billing_factor": 1.23456, "money_quota": 100})
	var gv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &gv)
	if w.Code != 200 || gv["billing_factor"].(float64) != 1.2346 || math.Abs(gv["money_quota"].(float64)-100) > 0.01 {
		t.Fatalf("group update: %d %s", w.Code, w.Body.String())
	}
	// An update that leaves the fields out keeps them.
	w = auditCall(s.updateUserGroup, admin, grp.ID, map[string]any{"name": "g2"})
	_ = json.Unmarshal(w.Body.Bytes(), &gv)
	if w.Code != 200 || gv["billing_factor"].(float64) != 1.2346 || math.Abs(gv["money_quota"].(float64)-100) > 0.01 {
		t.Fatalf("partial group update: %d %s", w.Code, w.Body.String())
	}

	for _, body := range []map[string]any{{"billing_factor": -1}, {"billing_factor": 0.001}, {"billing_factor": 101}, {"token_quota": -1}, {"money_quota": -5}} {
		if w := auditCall(s.updateUser, admin, u.ID, body); w.Code != 400 {
			t.Fatalf("user %v: %d %s", body, w.Code, w.Body.String())
		}
	}
	w = auditCall(s.updateUser, admin, u.ID, map[string]any{"billing_factor": 0.8, "token_quota": 5000, "money_quota": 20})
	var uv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &uv)
	if w.Code != 200 || uv["billing_factor"].(float64) != 0.8 || uv["token_quota"].(float64) != 5000 || math.Abs(uv["money_quota"].(float64)-20) > 0.01 {
		t.Fatalf("user update: %d %s", w.Code, w.Body.String())
	}
	if w := auditCall(s.updateUser, admin, u.ID, map[string]any{"billing_factor": 0}); w.Code != 200 || !strings.Contains(w.Body.String(), `"billing_factor":0`) {
		t.Fatalf("user inherit: %d %s", w.Code, w.Body.String())
	}
}
