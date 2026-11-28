package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
)

func TestDisabledGroupDoesNotFallbackToDefault(t *testing.T) {
	up := newRecorder(respondJSON(200, ok200))
	defer up.srv.Close()
	e := newE2E(t, up.srv.URL)

	// Create a disabled group and assign a user to it; default group remains enabled.
	dis := model.UserGroup{Name: "suspended", Enabled: true}
	e.db.Create(&dis)
	e.db.Model(&dis).Update("enabled", false)
	u := model.User{Username: "suspended-user", GroupID: dis.ID, Enabled: true, Role: model.RoleUser}
	e.db.Create(&u)
	rawKey, hash, _ := crypto.GenerateAPIKey()
	e.db.Create(&model.APIKey{UserID: u.ID, Name: "k", KeyHash: hash, Enabled: true})
	_ = e.g.Reload()

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer "+rawKey)
	w := httptest.NewRecorder()
	e.g.HandleChat(w, r)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "group_disabled") {
		t.Fatalf("disabled group must return 403 group_disabled, got %d %s", w.Code, w.Body.String())
	}

	// /v1/models must also reject disabled group
	r2 := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r2.Header.Set("Authorization", "Bearer "+rawKey)
	w2 := httptest.NewRecorder()
	e.g.HandleModels(w2, r2)
	if w2.Code != 403 {
		t.Fatalf("/v1/models for disabled group must return 403, got %d %s", w2.Code, w2.Body.String())
	}
}

func TestLockedUserDataPlaneKeyRemainsValid(t *testing.T) {
	up := newRecorder(respondJSON(200, ok200))
	defer up.srv.Close()
	e := newE2E(t, up.srv.URL)

	// Lock user (web login brute force), keep Enabled=true.
	e.db.Model(&model.User{}).Where("1 = 1").Update("locked", true)
	e.g.InvalidateKeys()

	w := e.chat(t, context.Background(), false)
	if w.Code != 200 {
		t.Fatalf("web-locked user's API key should remain valid, got %d %s", w.Code, w.Body.String())
	}
}

func TestModelsEndpointsFilterByKeyModels(t *testing.T) {
	up := newRecorder(respondJSON(200, ok200))
	defer up.srv.Close()
	e := newE2EAccounts(t, acctSpec{
		URL: up.srv.URL, Provider: "openai", Type: "text",
		Protocols: []string{model.ProtoOpenAIChat},
		Mappings:  map[string]string{"allowed-m": "m1", "denied-m": "m2"},
	})
	e.db.Model(&model.APIKey{}).Where("1 = 1").Update("allowed_models", model.StringList{"allowed-m"})
	e.g.InvalidateKeys()

	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	e.g.HandleModels(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "allowed-m") || strings.Contains(w.Body.String(), "denied-m") {
		t.Fatalf("/v1/models did not enforce KeyModels: %d %s", w.Code, w.Body.String())
	}

	r2 := httptest.NewRequest(http.MethodGet, "/v1/models/denied-m", nil)
	r2.Header.Set("Authorization", "Bearer "+e.key)
	w2 := httptest.NewRecorder()
	e.g.HandleModel(w2, r2)
	if w2.Code != 404 {
		t.Fatalf("/v1/models/denied-m must return 404, got %d %s", w2.Code, w2.Body.String())
	}
}

func TestGeminiPassthroughModelURLValidation(t *testing.T) {
	for _, bad := range []string{"../admin", "gemini?key=x", "gemini#frag", "a/b", "bad model"} {
		if validGeminiModel(bad) {
			t.Fatalf("expected %q to be rejected by validGeminiModel", bad)
		}
	}
	for _, good := range []string{"gemini-2.5-pro", "gemini-2.5-flash-001", "qwen2.5:72b"} {
		if !validGeminiModel(good) {
			t.Fatalf("expected %q to be accepted by validGeminiModel", good)
		}
	}
}

func TestGeminiInvalidModelDoesNotCoolDownOrStealProbe(t *testing.T) {
	up := newRecorder(respondJSON(200, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`))
	defer up.srv.Close()
	e := newE2EAccounts(t, acctSpec{
		URL: up.srv.URL, Provider: "gemini", Type: "text",
		Protocols: []string{model.ProtoGemini},
		Mappings:  map[string]string{"gemini-ok": "gemini-2.5-flash"},
	})
	// Enable passthrough on the Gemini account and put it in expired cooldown (half-open).
	var acc model.Account
	e.db.First(&acc)
	e.db.Model(&acc).Update("passthrough_models", true)
	_ = e.g.Reload()
	e.g.health.failFor(acc.ID, time.Millisecond, "prev err")
	time.Sleep(5 * time.Millisecond)

	// Send a crafted model name via OpenAI Chat -> Gemini passthrough conversion.
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"../admin?foo=1","messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	e.g.HandleChat(w, r)

	if w.Code != 400 {
		t.Fatalf("invalid gemini model must return 400, got %d %s", w.Code, w.Body.String())
	}
	calls := func() int {
		up.mu.Lock()
		defer up.mu.Unlock()
		return len(up.paths)
	}
	// Must NOT have hit upstream, must NOT have cooled down the account, and must NOT have claimed the probe slot!
	if calls() != 0 {
		t.Fatalf("invalid gemini model must not dial upstream, got %d calls", calls())
	}
	if e.g.health.isProbing(acc.ID) {
		t.Fatal("invalid gemini model must not claim half-open probe slot")
	}
	st, _, _ := e.g.health.state(acc.ID)
	if st == model.HealthCooling {
		t.Fatal("invalid gemini model must not re-enter cooldown")
	}
	// A subsequent valid request must immediately succeed as the half-open probe.
	r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-ok","messages":[{"role":"user","content":"hi"}]}`))
	r2.Header.Set("Authorization", "Bearer "+e.key)
	w2 := httptest.NewRecorder()
	e.g.HandleChat(w2, r2)
	if w2.Code != 200 || calls() != 1 {
		t.Fatalf("valid gemini request after invalid one should succeed: status=%d calls=%d body=%s", w2.Code, calls(), w2.Body.String())
	}
}

func TestChunkedBodyBudgetShrinksAfterRead(t *testing.T) {
	up := newRecorder(respondJSON(200, ok200))
	defer up.srv.Close()
	e := newE2E(t, up.srv.URL)

	// Force ContentLength == -1 (chunked) with a tiny body; budget must shrink immediately.
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	r.ContentLength = -1
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	req := e.g.newRequest(w, r, model.ProtoOpenAIChat)
	defer e.g.releaseBudget(req)
	if ge := e.g.prepare(req); ge != nil {
		t.Fatalf("prepare: %v", ge)
	}
	if req.reserved != int64(len(req.body)) {
		t.Fatalf("expected reserved budget to shrink to %d, got %d", len(req.body), req.reserved)
	}
}

func TestHalfOpenProbeNotStolenBySkippedAttempt(t *testing.T) {
	ht := newHealthTracker(nil)
	ht.failFor(1, time.Millisecond, "err")
	time.Sleep(5 * time.Millisecond)

	// Acquire probe, then abort it (simulating 404 or client cancel before upstream answer)
	if !ht.available(1) {
		t.Fatal("expected half-open probe to be granted")
	}
	if !ht.isProbing(1) {
		t.Fatal("expected account to be probing")
	}
	ht.abortProbe(1)
	if ht.isProbing(1) {
		t.Fatal("abortProbe should immediately release probing flag")
	}
	if !ht.available(1) {
		t.Fatal("next request should immediately be able to probe after abortProbe")
	}
}

func TestRateLimiterAdmitPairAtomic(t *testing.T) {
	rl := newRateLimiter()
	// Key limit = 1, Group limit = 5.
	if e := rl.admitPair("k:1", 1, 0, "g:1", 5, 0); e != nil {
		t.Fatalf("first request should succeed: %v", e)
	}
	// Spam 10 more requests from the same key: all rejected by k:1, must NOT burn g:1.
	for i := 0; i < 10; i++ {
		if e := rl.admitPair("k:1", 1, 0, "g:1", 5, 0); e == nil {
			t.Fatalf("request %d should be rate limited by k:1", i)
		}
	}
	// Another key in the same group must still have 4 remaining slots in g:1.
	for i := 0; i < 4; i++ {
		if e := rl.admitPair("k:2", 10, 0, "g:1", 5, 0); e != nil {
			t.Fatalf("k:2 request %d should succeed (group budget untouched by rejected k:1): %v", i, e)
		}
	}
}

func TestComplianceExtractsEarlierTurnsAndToolOutputs(t *testing.T) {
	raw := map[string]json.RawMessage{
		"messages": json.RawMessage(`[
			{"role":"user","content":"secret earlier turn"},
			{"role":"assistant","content":"ok"},
			{"role":"tool","content":"sensitive tool output"},
			{"role":"user","content":"harmless final turn"}
		]`),
	}
	got := extractComplianceText(model.ProtoOpenAIChat, raw, false)
	for _, want := range []string{"secret earlier turn", "sensitive tool output", "harmless final turn"} {
		if !strings.Contains(got, want) {
			t.Fatalf("extractComplianceText missing %q in %q", want, got)
		}
	}
}

func TestLimiterCancelAndTimeoutNoLostWakeup(t *testing.T) {
	g := newGate(1, 10)
	if err := g.acquire(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}
	defer g.release()

	for i := 0; i < 30; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		err := g.acquire(ctx, 10*time.Millisecond)
		cancel()
		if err == nil {
			t.Fatal("expected queue timeout")
		}
	}

	b := newBudget(10)
	if !b.acquire(context.Background(), 10, time.Second) {
		t.Fatal("initial budget acquire failed")
	}
	defer b.release(10)
	for i := 0; i < 30; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		ok := b.acquire(ctx, 5, 10*time.Millisecond)
		cancel()
		if ok {
			t.Fatal("expected budget timeout")
		}
	}
}
