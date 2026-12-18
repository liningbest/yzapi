package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"yzapi/internal/model"
	"yzapi/internal/settings"
)

func consoleRead(t *testing.T, u *model.User, h gin.HandlerFunc, query string) string {
	t.Helper()
	w := auditCall(func(c *gin.Context) { c.Request.URL.RawQuery = query; h(c) }, u, 0, nil)
	if w.Code != 200 {
		t.Fatalf("console %d %s", w.Code, w.Body)
	}
	return w.Body.String()
}
func TestConsolePrivateViews(t *testing.T) {
	s := auditServer(t)
	g := model.UserGroup{Name: "team", Enabled: true, TokenQuota: 777777, MaxReasoningEffort: "high", AllowCodexPersistent: true, PersistentMaxTokens: 777777}
	if err := s.db.Create(&g).Error; err != nil {
		t.Fatal(err)
	}
	u := auditUser(s, "user")
	u.GroupID = g.ID
	u.Note = "secret"
	l := model.CallLog{UserID: u.ID, RequestID: "own", RequestModel: "visible", Provider: "secretProvider", UpstreamModel: "secretModel", RouteLabel: "internal", Error: "internal", CostMicros: 98765432, BillMicros: 123}
	if err := s.db.Create(&l).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&model.CallLog{RequestID: "other", UserID: u.ID + 1, RequestModel: "visible"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, op := range []settings.Operation{{}, {PublicMode: true}, {PublicMode: true, ShowUpstreamInfo: true}} {
		if err := s.st.SetOperation(op); err != nil {
			t.Fatal(err)
		}
		group := consoleRead(t, u, s.userGroup, "")
		if !strings.Contains(group, `"codex_persistent":false`) || !strings.Contains(group, `"max_effort":"high"`) || strings.Contains(group, "max_output_tokens") {
			t.Fatal(group)
		}
		logs := consoleRead(t, u, s.userLogs, "q=visible&user_id=1000")
		usage := consoleRead(t, u, s.userUsage, "")
		_, note := s.sessionUser(u)["note"]
		if strings.Contains(group, "777777") == op.PublicMode || note == op.PublicMode || strings.Contains(logs, "internal") == op.PublicMode || strings.Contains(logs, "secret") == op.HideUpstream() || strings.Contains(usage, "by_provider") == op.HideUpstream() || strings.Contains(logs, "other") || !strings.Contains(logs, "own") {
			t.Fatalf("mode %v %s %s", op.PublicMode, group, logs)
		}
		if op.PublicMode && strings.Contains(consoleRead(t, u, s.userLogs, "q=secret"), "own") {
			t.Fatal("hidden search oracle")
		}
	}
}
func TestConsoleBalanceHistory(t *testing.T) {
	s := auditServer(t)
	if err := s.st.SetPricing(settings.Pricing{Currency: "USD", USDToCNY: 7}); err != nil {
		t.Fatal(err)
	}
	u := &model.User{Username: "self", BalanceMicros: 2000000}
	if err := createFundedUser(s.db, u); err != nil {
		t.Fatal(err)
	}
	for _, v := range []any{&model.RedemptionUse{UserID: u.ID, AmountMicros: 333333}, &model.BalanceAdjustment{UserID: u.ID + 1, AmountMicros: 111},
		&model.CallLog{UserID: u.ID, RequestID: "billed", PrepaidDebit: false, CostMicros: 9000000, BillMicros: 600000, CostLedger: "USD"},
		&model.BalanceDebit{RequestID: "billed", UserID: u.ID, Settled: true, BillMicros: 123456},
		&model.BalanceDebit{RequestID: "pending", UserID: u.ID, Settled: false, BillMicros: 520},
		&model.BalanceDebit{RequestID: "expired", UserID: u.ID, Settled: true, BillMicros: 520, CreatedAt: time.Now().Add(-8 * 24 * time.Hour)},
		&model.BalanceDebit{RequestID: "foreign", UserID: u.ID + 1, Settled: true, BillMicros: 123456},
		&model.CallLog{UserID: u.ID, RequestID: "nonprepaid", BillMicros: 555},
		&model.CallLog{UserID: u.ID, RequestID: "legacy", BillMicros: 555, PrepaidDebit: true, CostLedger: model.CostLedgerUnverified},
		&model.CallLog{UserID: u.ID + 1, RequestID: "foreign", BillMicros: 555, PrepaidDebit: true}} {
		if err := s.db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	adjust := func() int { return auditCall(s.adjustUserBalance, u, u.ID, gin.H{"amount": -0.5}).Code }
	if adjust() != 200 {
		t.Fatal("adjustment failed")
	}
	credits := consoleRead(t, u, s.balanceHistory, "kind=credits")
	for _, want := range []string{`"total":3`, `"amount":-0.5`, `"amount":0.333333`, `"amount":2`} {
		if !strings.Contains(credits, want) {
			t.Fatal(credits)
		}
	}
	spend := consoleRead(t, u, s.balanceHistory, "kind=spend&user_id=999")
	if !strings.Contains(spend, `"total":1`) || !strings.Contains(spend, `"amount":-0.123456`) {
		t.Fatal(spend)
	}
	if err := s.db.Where("request_id = ?", "billed").Delete(&model.CallLog{}).Error; err != nil {
		t.Fatal(err)
	}
	if after := consoleRead(t, u, s.balanceHistory, "kind=spend"); !strings.Contains(after, "billed") || strings.Contains(after, "foreign") {
		t.Fatal(after)
	}
	if err := s.db.Migrator().DropTable(&model.BalanceAdjustment{}); err != nil {
		t.Fatal(err)
	}
	var after model.User
	if adjust() == 200 || s.db.First(&after, u.ID).Error != nil || after.BalanceMicros != 1500000 {
		t.Fatal("adjustment did not roll back")
	}
}
func TestConsoleCatalog(t *testing.T) {
	s := auditServer(t)
	g := model.UserGroup{Name: "plan", Enabled: true, BillingFactor: 2}
	if err := s.db.Create(&g).Error; err != nil {
		t.Fatal(err)
	}
	u := &model.User{ID: 7, GroupID: g.ID, BillingFactor: 1.5}
	if err := s.st.SetPricing(settings.Pricing{Currency: "CNY", USDToCNY: 7}); err != nil {
		t.Fatal(err)
	}
	if err := s.st.SetOperation(settings.Operation{PublicMode: true}); err != nil {
		t.Fatal(err)
	}
	for i, f := range []string{"audio", "files"} {
		a := model.Account{Name: f, Enabled: true, Provider: "custom", Type: "text", Protocols: model.StringList{model.ProtoOpenAIResponses}, Mappings: []model.ModelMapping{{RequestModel: "test", UpstreamModel: "internal/" + f, ResponsesFeatures: model.StringList{f, "codex_persistent"}}}}
		if err := s.db.Create(&a).Error; err != nil {
			t.Fatal(err)
		}
		if err := s.db.Create(&model.ModelPrice{Pattern: f, Enabled: true, Currency: "USD", InputPerM: float64(i + 1), OutputPerM: 3, CachedInputPerM: 0.1}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.pricer.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := s.gw.Reload(); err != nil {
		t.Fatal(err)
	}
	raw := consoleRead(t, u, s.userModels, "")
	var data struct {
		Models []struct {
			Rates    *catalogRate
			Profiles []consoleProfile
		}
	}
	if json.Unmarshal([]byte(raw), &data) != nil || len(data.Models) != 1 || strings.Contains(raw, "internal") || strings.Contains(raw, "provider") || strings.Contains(raw, "codex_persistent") || strings.Contains(raw, "factor") {
		t.Fatal(raw)
	}
	m := data.Models[0]
	if m.Rates == nil || m.Rates.Low[0] != 10.5 || m.Rates.High[0] != 21 || m.Rates.Low[2] != 1.05 || len(m.Profiles) != 2 || len(m.Profiles[0].Features) != 1 {
		t.Fatal(raw)
	}
	u.BillingFactor = 0
	if !strings.Contains(consoleRead(t, u, s.userModels, ""), `"low":[14,`) {
		t.Fatal("group factor not used")
	}
	if err := s.db.Model(&g).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.gw.Reload(); err != nil {
		t.Fatal(err)
	}
	if len(s.visibleModels(u)) > 0 || !strings.Contains(consoleRead(t, u, s.userModels, ""), `"models":[]`) {
		t.Fatal("disabled group inherited models")
	}
}
func TestConsoleCheckScope(t *testing.T) {
	var c recentChecks
	k := probeScope{name: "a", kind: "audio"}
	ok := capabilityResult{Status: "verified"}
	c.record(k, 0, 2, ok)
	if c.verified(k, 2) {
		t.Fatal("partial pool")
	}
	c.record(k, 1, 2, ok)
	changed := k
	changed.identity = "different catalog identity"
	if !c.verified(k, 2) || c.verified(changed, 2) {
		t.Fatal("credential scope")
	}
	c.results[k][0] = time.Now().Add(-time.Second)
	if c.verified(k, 2) {
		t.Fatal("expired probe")
	}
	c.record(k, 0, 2, ok)
	c.record(k, 1, 2, unconfirmed("timeout"))
	if c.verified(k, 2) {
		t.Fatal("stale check")
	}
}

func TestConsoleCompatibilityFeatures(t *testing.T) {
	s := auditServer(t)
	g := model.UserGroup{Name: "legacy", Enabled: true, AllowPersistent: true}
	if err := s.db.Create(&g).Error; err != nil {
		t.Fatal(err)
	}
	a := model.Account{Name: "relay", Enabled: true, Provider: "custom", Type: "text", Protocols: model.StringList{model.ProtoOpenAIResponses},
		Mappings: []model.ModelMapping{
			{RequestModel: "legacy", UpstreamModel: "m"},
			{RequestModel: "patch", UpstreamModel: "m2", ResponsesFeatures: model.StringList{"+websocket", "-audio"}},
			{RequestModel: "explicit", UpstreamModel: "m3", ResponsesFeatures: model.StringList{"files"}},
		}}
	if err := s.db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.gw.Reload(); err != nil {
		t.Fatal(err)
	}
	u := &model.User{ID: 3, GroupID: g.ID}
	var out struct {
		Models []struct {
			Name       string
			Profiles   []consoleProfile
			Persistent bool
		}
	}
	raw := consoleRead(t, u, s.userModels, "")
	if err := json.Unmarshal([]byte(raw), &out); err != nil || len(out.Models) != 3 {
		t.Fatal(raw)
	}
	expected := map[string]string{"legacy": "", "patch": "websocket", "explicit": "files"}
	for _, m := range out.Models {
		if m.Persistent || len(m.Profiles) != 1 || strings.Join(m.Profiles[0].Features, ",") != expected[m.Name] {
			t.Errorf("unexpected capabilities for %s: %+v", m.Name, m.Profiles)
		}
	}
}
