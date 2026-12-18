package gateway

import (
	"net/http/httptest"
	"strings"
	"testing"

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
