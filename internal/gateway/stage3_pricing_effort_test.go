package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"yzapi/internal/model"
	"yzapi/internal/pricing"
	"yzapi/internal/settings"
)

func TestPrecisionPricingDetailed(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:precision_pricing_test?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(model.All()...); err != nil {
		t.Fatal(err)
	}
	st, err := settings.New(db)
	if err != nil {
		t.Fatal(err)
	}
	db.Create(&model.ModelPrice{
		Pattern:               "claude-test",
		Provider:              "anthropic",
		InputPerM:             10,
		OutputPerM:            50,
		CachedInputPerM:       1,
		CacheWritePerM:        12.5,
		CacheWrite1hPerM:      20,
		LongContextThreshold:  200000,
		LongContextMultiplier: 2,
		FastMultiplier:        2,
		UltrafastMultiplier:   6,
		FlexMultiplier:        0.5,
		Currency:              "USD",
		Enabled:               true,
	})
	pr, err := pricing.New(db, st)
	if err != nil {
		t.Fatal(err)
	}

	// 1) Split 5m vs 1h cache writes: prompt=100k (plain=50k, cached=20k, write5m=20k, write1h=10k), output=10k
	// plain: 50k * 10 / 1M = $0.50
	// cached: 20k * 1 / 1M = $0.02
	// write5m: 20k * 12.5 / 1M = $0.25
	// write1h: 10k * 20 / 1M = $0.20
	// out: 10k * 50 / 1M = $0.50
	// total = $1.47 = 1,470,000 micros
	got, ok := pr.CostDetailed("anthropic", "claude-test", 100000, 10000, 20000, 30000, 10000, "")
	if !ok || got != 1470000 {
		t.Fatalf("split cache write cost: got=%d ok=%v, want 1470000", got, ok)
	}

	// 2) Long context (>200k): prompt=250k plain, output=0 -> base $2.50 * 2x = $5.00 = 5,000,000 micros
	gotLong, ok := pr.CostDetailed("anthropic", "claude-test", 250000, 0, 0, 0, 0, "")
	if !ok || gotLong != 5000000 {
		t.Fatalf("long context cost: got=%d ok=%v, want 5000000", gotLong, ok)
	}

	// 3) Fast tier 2x & Ultrafast 6x & Flex 0.5x on base $1.00 (100k plain input)
	gotFast, _ := pr.CostDetailed("anthropic", "claude-test", 100000, 0, 0, 0, 0, "fast")
	gotUltra, _ := pr.CostDetailed("anthropic", "claude-test", 100000, 0, 0, 0, 0, "ultrafast")
	gotFlex, _ := pr.CostDetailed("anthropic", "claude-test", 100000, 0, 0, 0, 0, "flex")
	if gotFast != 2000000 || gotUltra != 6000000 || gotFlex != 500000 {
		t.Fatalf("tier multipliers mismatch: fast=%d ultra=%d flex=%d", gotFast, gotUltra, gotFlex)
	}
}

func TestReasoningEffortCap(t *testing.T) {
	var seenEffort string
	var seenRespEffort string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if v, ok := body["reasoning_effort"].(string); ok {
			seenEffort = v
		}
		if rObj, ok := body["reasoning"].(map[string]any); ok {
			if v, ok := rObj["effort"].(string); ok {
				seenRespEffort = v
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	defer up.Close()

	e := newE2EAccounts(t, acctSpec{
		URL: up.URL, Provider: "openai", Type: "text",
		Protocols: []string{model.ProtoOpenAIChat, model.ProtoOpenAIResponses},
		Mappings:  map[string]string{"m": "m"},
	})
	// Cap default group to "medium" with downgrade.
	e.db.Model(&model.UserGroup{}).Where("is_default = ?", true).Updates(map[string]any{
		"max_reasoning_effort": "medium", "reasoning_effort_action": "downgrade",
	})
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}

	// Chat Completions: xhigh -> downgraded to medium.
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","reasoning_effort":"xhigh","messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	e.g.HandleChat(w, r)
	if w.Code != 200 || seenEffort != "medium" {
		t.Fatalf("expected chat effort downgraded to medium, code=%d seen=%q body=%s", w.Code, seenEffort, w.Body.String())
	}

	// Responses API: max -> downgraded to medium.
	r2 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","reasoning":{"effort":"max","summary":"auto"},"input":"hi"}`))
	r2.Header.Set("Authorization", "Bearer "+e.key)
	w2 := httptest.NewRecorder()
	e.g.HandleResponses(w2, r2)
	if w2.Code != 200 || seenRespEffort != "medium" {
		t.Fatalf("expected responses effort downgraded to medium, code=%d seen=%q body=%s", w2.Code, seenRespEffort, w2.Body.String())
	}

	// Switch action to reject -> 400 reasoning_effort_exceeded.
	e.db.Model(&model.UserGroup{}).Where("is_default = ?", true).Update("reasoning_effort_action", "reject")
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	r3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`))
	r3.Header.Set("Authorization", "Bearer "+e.key)
	w3 := httptest.NewRecorder()
	e.g.HandleChat(w3, r3)
	if w3.Code != 400 || !strings.Contains(w3.Body.String(), "reasoning_effort_exceeded") {
		t.Fatalf("expected 400 reasoning_effort_exceeded, got %d %s", w3.Code, w3.Body.String())
	}

	// Unrecognized/typo effort string must also be rejected in reject mode (no silent bypass).
	rTypo := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","reasoning_effort":"ultra_typo","messages":[{"role":"user","content":"hi"}]}`))
	rTypo.Header.Set("Authorization", "Bearer "+e.key)
	wTypo := httptest.NewRecorder()
	e.g.HandleChat(wTypo, rTypo)
	if wTypo.Code != 400 || !strings.Contains(wTypo.Body.String(), "reasoning_effort_exceeded") {
		t.Fatalf("expected 400 for unrecognized effort in reject mode, got %d %s", wTypo.Code, wTypo.Body.String())
	}

	// Anthropic thinking.budget_tokens & output_config.effort and Gemini thinkingConfig.
	mkReq := func(body string, action string) *request {
		sc, err := scanRequestJSON([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return &request{
			body:  []byte(body),
			scan:  sc,
			group: &GroupView{MaxReasoningEffort: "medium", ReasoningEffortAction: action},
		}
	}
	// Anthropic thinking budget 32000 -> downgraded to medium budget cap (10000), output_config.effort max -> medium.
	anthReq := mkReq(`{"model":"claude","thinking":{"type":"enabled","budget_tokens":32000},"output_config":{"effort":"max"},"messages":[]}`, "downgrade")
	if ge := enforceReasoningEffort(anthReq); ge != nil {
		t.Fatalf("unexpected error on anthropic downgrade: %v", ge)
	}
	if !strings.Contains(string(anthReq.body), `"budget_tokens":10000`) || !strings.Contains(string(anthReq.body), `"effort":"medium"`) {
		t.Fatalf("expected anthropic thinking & output_config downgraded, got %s", anthReq.body)
	}
	// Anthropic reject mode rejects high budget.
	if ge := enforceReasoningEffort(mkReq(`{"model":"claude","thinking":{"type":"enabled","budget_tokens":32000}}`, "reject")); ge == nil || ge.Status != 400 {
		t.Fatalf("expected 400 rejecting high anthropic budget, got %v", ge)
	}
	// Anthropic adaptive thinking without explicit output_config.effort defaults to high:
	// downgrade injects output_config.effort = maxEff; reject returns 400.
	adaptDown := mkReq(`{"model":"claude","thinking":{"type":"adaptive"},"messages":[]}`, "downgrade")
	if ge := enforceReasoningEffort(adaptDown); ge != nil {
		t.Fatalf("unexpected error on anthropic adaptive downgrade: %v", ge)
	}
	if !strings.Contains(string(adaptDown.body), `"output_config":{"effort":"medium"}`) {
		t.Fatalf("expected output_config.effort injected on adaptive downgrade, got %s", adaptDown.body)
	}
	if ge := enforceReasoningEffort(mkReq(`{"model":"claude","thinking":{"type":"adaptive"},"messages":[]}`, "reject")); ge == nil || ge.Status != 400 {
		t.Fatalf("expected 400 rejecting anthropic adaptive thinking under medium cap, got %v", ge)
	}
	// Group cap "minimal" must map to Anthropic's lowest valid effort ("low"), not "minimal".
	scMin, _ := scanRequestJSON([]byte(`{"model":"claude","thinking":{"type":"adaptive"},"messages":[]}`))
	minAdapt := &request{
		body:  []byte(`{"model":"claude","thinking":{"type":"adaptive"},"messages":[]}`),
		scan:  scMin,
		group: &GroupView{MaxReasoningEffort: "minimal", ReasoningEffortAction: "downgrade"},
	}
	if ge := enforceReasoningEffort(minAdapt); ge != nil {
		t.Fatalf("unexpected error on anthropic minimal adaptive downgrade: %v", ge)
	}
	if !strings.Contains(string(minAdapt.body), `"output_config":{"effort":"low"}`) {
		t.Fatalf("expected minimal cap mapped to low for Anthropic, got %s", minAdapt.body)
	}
	// Gemini thinkingConfig: thinkingLevel HIGH -> MEDIUM, thinkingBudget 50000 -> 10000.
	gemReq := mkReq(`{"contents":[],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH","thinkingBudget":50000}}}`, "downgrade")
	if ge := enforceReasoningEffort(gemReq); ge != nil {
		t.Fatalf("unexpected error on gemini downgrade: %v", ge)
	}
	if !strings.Contains(string(gemReq.body), `"thinkingLevel":"MEDIUM"`) || !strings.Contains(string(gemReq.body), `"thinkingBudget":10000`) {
		t.Fatalf("expected gemini thinkingConfig downgraded, got %s", gemReq.body)
	}
}
