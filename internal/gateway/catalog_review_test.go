package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yzapi/internal/model"
)

func TestNativeEffortAuditAndCap(t *testing.T) {
	for _, tc := range []struct{ p, path, body, resp, initial, cap string }{
		{model.ProtoGemini, "/v1beta/models/m:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"MINIMAL"}}}`, geminiOK, "minimal", ""},
		{model.ProtoGemini, "/v1beta/models/m:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}`, geminiOK, "high", "medium"},
		{model.ProtoAnthropicMessages, "/v1/messages", `{"model":"m","max_tokens":128,"messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"max"}}`, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`, "max", "medium"},
	} {
		t.Run(tc.p+tc.cap, func(t *testing.T) {
			up := newRecorder(respondJSON(200, tc.resp))
			defer up.srv.Close()
			e := newE2EAccounts(t, acctSpec{URL: up.srv.URL, Provider: "custom", Type: "text", Protocols: []string{tc.p}, Mappings: map[string]string{"m": "m"}})
			want := tc.initial
			if tc.cap != "" {
				want = tc.cap
				if err := e.db.Model(&model.UserGroup{}).Where("is_default = ?", true).Updates(map[string]any{"max_reasoning_effort": tc.cap, "reasoning_effort_action": "downgrade"}).Error; err != nil {
					t.Fatal(err)
				}
				if err := e.g.Reload(); err != nil {
					t.Fatal(err)
				}
			}
			r := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer "+e.key)
			w := httptest.NewRecorder()
			if tc.p == model.ProtoGemini {
				e.g.HandleGemini(w, r)
			} else {
				e.g.HandleMessages(w, r)
			}
			if w.Code != 200 {
				t.Fatal(w.Code, w.Body.String())
			}
			body, _, _ := up.last()
			if tc.p == model.ProtoGemini {
				if body["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)["thinkingLevel"] != strings.ToUpper(want) {
					t.Fatal(body)
				}
			} else if body["output_config"].(map[string]any)["effort"] != want {
				t.Fatal(body)
			}
			l, att := e.callLog(t)
			if l.RequestedEffort != tc.initial || l.EffectiveEffort != want || len(att) != 1 || att[0].RequestedEffort != tc.initial || att[0].EffectiveEffort != want {
				t.Fatal(l.RequestedEffort, l.EffectiveEffort, att)
			}
		})
	}
}

func TestNativeCatalogConvertedFallback(t *testing.T) {
	bad := jsonUpstream(503, `{"error":"retry"}`)
	defer bad.Close()
	up := newRecorder(respondJSON(200, ok200))
	defer up.srv.Close()
	a := acctSpec{URL: bad.URL, Provider: "custom", Type: "text", Protocols: []string{model.ProtoAnthropicMessages}, Mappings: map[string]string{"m": "m"}}
	e := newE2EAccounts(t, a, chatSpec(up.srv.URL))
	basic := e.g.settings.Get().Basic
	basic.ProtocolConversion = true
	if err := e.g.settings.SetBasic(basic); err != nil {
		t.Fatal(err)
	}
	snap := e.g.Snapshot()
	for _, u := range snap.UpstreamsFor("m") {
		if u.HasProtocol(model.ProtoAnthropicMessages) {
			u.PublishReasoning(map[string]Reasoning{"m": {Native: &NativeCapabilities{Protocol: model.ProtoAnthropicMessages, MessagesComplete: true, Levels: []string{"high"}}}})
		}
	}
	for _, conversion := range []bool{false, true} {
		entry := map[string]any{}
		addMessagesThinking(entry, ModelInfo{Name: "m", Kind: "model", Type: "text"}, snap, &GroupView{}, conversion)
		if entry["lifecycle"] != "active" || (entry["capabilities"] == nil) != conversion {
			t.Fatal(entry)
		}
	}
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":128,"messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"high"}}`))
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	e.g.HandleMessages(w, r)
	body, _, _ := up.last()
	l, att := e.callLog(t)
	if w.Code != 200 || body["reasoning_effort"] != nil || len(att) != 2 || att[0].EffectiveEffort != "high" || att[1].EffectiveEffort != "" || l.RequestedEffort != "high" || l.EffectiveEffort != "" {
		t.Fatal(w.Code, body, l.RequestedEffort, l.EffectiveEffort, att)
	}
}

// A disabled account remains available for manual catalog checks only, even
// when passthrough is enabled for the account.
func TestDisabledCatalogNeverRoutes(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, ok200)
	}))
	defer srv.Close()
	e := newE2EAccounts(t, acctSpec{Provider: "custom", Type: "text", URL: srv.URL, Protocols: []string{model.ProtoOpenAIChat}, Mappings: map[string]string{"private": "actual"}, Passthrough: true})
	id := e.g.Snapshot().UpstreamsFor("private")[0].ID
	setEnabled := func(enabled bool) {
		t.Helper()
		if err := e.db.Model(&model.Account{}).Where("id = ?", id).Update("enabled", enabled).Error; err != nil {
			t.Fatal(err)
		}
		if err := e.g.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	check := func(enabled bool) {
		t.Helper()
		r := httptest.NewRequest("GET", "/v1/models", nil)
		r.Header.Set("Authorization", "Bearer "+e.key)
		w := httptest.NewRecorder()
		e.g.HandleModels(w, r)
		if w.Code != 200 || strings.Contains(w.Body.String(), `"private"`) != enabled {
			t.Fatal(w.Code, w.Body.String())
		}
		for _, name := range []string{"private", "unmapped"} {
			before := hits.Load()
			w = e.call(t, "/v1/chat/completions", `{"model":"`+name+`","messages":[{"role":"user","content":"test"}]}`, nil)
			if (w.Code == 200) != enabled || (hits.Load() > before) != enabled {
				t.Fatal(name, w.Code, hits.Load(), w.Body.String())
			}
		}
	}
	setEnabled(false)
	u := e.g.Snapshot().AdminCatalog(id)
	if !e.g.FinishCatalog(u, e.g.BeginCatalog(u, true), map[string]Reasoning{"actual": {Levels: []string{"high"}}}) {
		t.Fatal("manual discovery rejected")
	}
	check(false)
	setEnabled(true)
	check(true)
	setEnabled(false)
	check(false)
	u = e.g.Snapshot().AdminCatalog(id)
	old := *u.reasoning.current.Load()
	old.fetched, old.expires = time.Now().Add(-7*time.Hour), time.Now().Add(-time.Hour)
	u.reasoning.current.Store(&old)
	ticket := e.g.BeginCatalog(u, true)
	if ticket == 0 || u.CatalogStatus().State != "expired" || !e.g.FinishCatalog(u, ticket, nil) || u.CatalogStatus().State != "expired" || len(u.AdminReasoning()) != 1 || u.DiscoveredReasoning() != nil {
		t.Fatal("expired declarations lost or applied", u.CatalogStatus())
	}
}
