package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

func TestCatalogCompatiblePresets(t *testing.T) {
	for _, preset := range []string{"minimax", "custom-anthropic"} {
		t.Run(preset, func(t *testing.T) {
			if !catalogProvider(preset) {
				t.Fatal("discovery unavailable")
			}
			s := auditServer(t)
			admin := auditUser(s, "ops")
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "GET" || r.Header.Get("x-api-key") != "mock" || r.Header.Get("anthropic-version") == "" {
					t.Error("unexpected discovery")
				}
				switch r.URL.RequestURI() {
				case "/models":
					w.WriteHeader(404)
				case "/v1/models":
					fmt.Fprint(w, `{"data":[{"id":"m","capabilities":{"effort":{"medium":{"supported":true}}}}]}`)
				default:
					t.Error(r.URL)
				}
			}))
			defer server.Close()
			input := gin.H{"name": preset, "provider": preset, "type": "text", "base_url": server.URL, "protocols": []string{model.ProtoAnthropicMessages}, "mappings": []mappingIn{{RequestModel: "alias", UpstreamModel: "m"}}, "api_key": "mock", "skip_test": true}
			if preset == "minimax" {
				input["account_type"] = "anthropic"
			}
			if w := auditCall(s.createAccount, admin, 0, input); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			up := s.gw.Snapshot().UpstreamsFor("alias")[0]
			s.refreshReasoning(t.Context(), up)
			w := auditCall(s.discoverModels, admin, 0, gin.H{"account_id": up.ID})
			if w.Code != 200 || calls.Load() != 4 || !strings.Contains(w.Body.String(), `"medium"`) {
				t.Fatal(calls.Load(), w.Body.String())
			}
		})
	}
	if catalogProvider("volcengine-tasks") || catalogProvider("custom-json") {
		t.Fatal("custom task discovery enabled")
	}
}

func TestCatalogAllProtocolsIndependent(t *testing.T) {
	raw := []byte(`{"data":[{"id":"private","protocol_capabilities":{"openai-completions":{"reasoning_effort_levels":["low","medium","ultra","bad"]},"openai-responses":{"supported_reasoning_efforts":["high"]}},"capabilities":{"effort":{"max":{"supported":true}}},"thinking":true,"supportedThinkingLevels":["MINIMAL"],"description":"do not export"},
 {"id":"router","architecture":{"input_modalities":["image","file","audio","video"]},"supported_parameters":["reasoning","tools","unsafe"]},
 {"id":"lite","model_info":{"supports_reasoning":true,"supports_high_reasoning_effort":true,"supports_vision":true}},
 {"id":"off","supports_reasoning":false,"reasoning_effort_levels":["high"]}]}`)
	rows := parseReasoningCatalog(raw)
	readInlineNative(raw, textProtocols, rows)
	if len(rows["router"].Features) != 0 || len(rows["router"].Levels) != 0 || rows["router"].Declaration(model.ProtoOpenAIChat).Thinking || len(rows["router"].Declaration(model.ProtoOpenAIChat).Features) != 6 {
		t.Fatal(rows["router"])
	}
	if _, ok := rows["off"]; ok {
		t.Fatal(rows["off"])
	}
	if r := rows["lite"].Declaration(model.ProtoOpenAIChat); !r.Thinking || !slices.Equal(r.Levels, []string{"high"}) {
		t.Fatal(r)
	}
	if r := rows["private"]; len(r.Levels) != 0 || r.Ultra != "" || r.Persistent {
		t.Fatal("routing altered", r)
	}
	s := auditServer(t)
	admin := auditUser(s, "ops")
	input := gin.H{"name": "pool", "provider": "custom", "type": "text", "base_url": "https://example.invalid/v1", "protocols": textProtocols, "mappings": []mappingIn{{RequestModel: "m", UpstreamModel: "private"}}, "api_key": "mock", "skip_test": true}
	if w := auditCall(s.createAccount, admin, 0, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	up := s.gw.Snapshot().UpstreamsFor("m")[0]
	s.gw.FinishCatalog(up, s.gw.BeginCatalog(up, true), rows)
	restored := reopenCatalog(t, s, up.ID).DiscoveredReasoning()["private"]
	for p, levels := range map[string]string{model.ProtoOpenAIChat: "low,medium", model.ProtoOpenAIResponses: "high", model.ProtoAnthropicMessages: "max", model.ProtoGemini: "minimal"} {
		if n := restored.Declaration(p); n == nil || strings.Join(n.Levels, ",") != levels {
			t.Errorf("%s: %v", p, n)
		}
	}
	item := gin.H{}
	s.addCatalogInfo(item, s.gw.Snapshot(), &gateway.GroupView{MaxReasoningEffort: "medium"}, admin, gateway.ModelInfo{Name: "m", Kind: "model", Type: "text"})
	b, _ := json.Marshal(item)
	for _, v := range []string{"private", "do not export", `"max"`, `"high"`} {
		if strings.Contains(string(b), v) {
			t.Fatal(string(b))
		}
	}
	if !strings.Contains(string(b), "minimal") || !strings.Contains(string(b), "medium") {
		t.Fatal(string(b))
	}
	other := map[string]gateway.Reasoning{}
	readInlineNative([]byte(`{"data":[{"id":"private","capabilities":{"effort":{"max":{"supported":true}}}}]}`), textProtocols, other)
	intersectCatalog(rows, other)
	if len(rows["private"].Declarations) != 1 || rows["private"].Declaration(model.ProtoGemini) != nil {
		t.Fatal(rows)
	}
}

func TestCatalogScopedNativeAndHiddenAudio(t *testing.T) {
	s := auditServer(t)
	proto := model.ProtoGemini
	raw := []byte(`{"models":[{"name":"models/m","thinking":true,"thinkingLevels":["HIGH"],"protocol_capabilities":{"gemini-generate":{"levels":["medium"]}}}]}`)
	rows, _ := s.readNativeCatalog(t.Context(), "", "", "", proto, raw, proto)
	if d := rows["m"].Declaration(proto); d == nil || !slices.Equal(d.Levels, []string{"medium"}) {
		t.Fatal(rows)
	}
	admin := auditUser(s, "ops")
	responses := model.ProtoOpenAIResponses
	input := gin.H{"name": "audio", "provider": "custom", "type": "text", "base_url": "https://example.invalid/v1", "protocols": []string{responses}, "mappings": []gin.H{{"request_model": "alias", "upstream_model": "m", "responses_features": []string{"-audio"}}}, "api_key": "mock", "skip_test": true}
	if w := auditCall(s.createAccount, admin, 0, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	up := s.gw.Snapshot().UpstreamsFor("alias")[0]
	rows = map[string]gateway.Reasoning{}
	readInlineNative([]byte(`{"data":[{"id":"m","supports_audio_input":true,"supports_vision":true}]}`), []string{responses}, rows)
	s.gw.FinishCatalog(up, s.gw.BeginCatalog(up, true), rows)
	visible := up.AllowedReasoning("alias", &gateway.GroupView{}).Declaration(responses)
	if visible == nil || !slices.Equal(visible.Features, []string{"image_input"}) || !slices.Contains(up.DiscoveredReasoning()["m"].Declaration(responses).Features, "audio_input") {
		t.Fatal(visible)
	}
}

func TestEffortProbeAccuracyAndScope(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	var mode atomic.Int32
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Model     string
			Input     string
			Reasoning struct{ Effort string }
			Store     *bool
		}
		if r.URL.Path != "/responses" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "private" || body.Store == nil || *body.Store {
			t.Error("wrong payload")
		}
		challenge := strings.Fields(body.Input)[3]
		l := body.Reasoning.Effort
		scenario := mode.Load()
		if scenario == 5 {
			w.WriteHeader(429)
			return
		}
		if scenario == 4 || (strings.HasPrefix(l, "probe_") && scenario != 1) {
			w.WriteHeader(400)
			fmt.Fprintf(w, `{"error":{"code":"unsupported_value","param":"reasoning.effort","message":"invalid '%s'"}}`, l)
			return
		}
		if scenario == 2 {
			l = "low"
		}
		if scenario == 3 {
			l = ""
		}
		if scenario == 6 {
			challenge = "OK"
		}
		fmt.Fprintf(w, `{"status":"completed","reasoning":{"effort":"%s"},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"%s"}]}]}`, l, challenge)
	}))
	defer server.Close()
	input := gin.H{"name": "pool", "provider": "custom", "type": "text", "base_url": server.URL, "protocols": []string{model.ProtoOpenAIResponses}, "mappings": []mappingIn{{RequestModel: "m", UpstreamModel: "private"}}, "api_key": "mock", "extra_api_keys": []string{"second"}, "skip_test": true}
	if w := auditCall(s.createAccount, admin, 0, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	up := s.gw.Snapshot().UpstreamsFor("m")[0]
	var m model.ModelMapping
	s.db.First(&m)
	in := gin.H{"mapping_id": m.ID, "protocol": model.ProtoOpenAIResponses, "level": "high"}
	for scenario, want := range []string{"verified", "control", "mismatch", "accepted", "rejected", "http", "invalid", "verified"} {
		mode.Store(int32(scenario))
		w := auditCall(s.testEffort, admin, up.ID, in)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"reason":"`+want+`"`) {
			t.Fatal(scenario, w.Body.String())
		}
	}
	if len(s.verifiedLevels(up, "m", "private", model.ProtoOpenAIResponses)) != 0 {
		t.Fatal("partial pool granted")
	}
	in["key_index"] = 1
	if w := auditCall(s.testEffort, admin, up.ID, in); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if len(s.verifiedLevels(up, "m", "private", model.ProtoOpenAIResponses)) != 1 || len(up.DiscoveredReasoning()) != 0 {
		t.Fatal("missing check or catalog changed")
	}
	for limit, want := range map[string]bool{"low": false, "": true} {
		item := gin.H{}
		s.addCatalogInfo(item, s.gw.Snapshot(), &gateway.GroupView{MaxReasoningEffort: limit}, admin, gateway.ModelInfo{Name: "m", Kind: "model", Type: "text"})
		if (item["verified_efforts"] != nil) != want {
			t.Fatal(item)
		}
	}
	before := calls.Load()
	for _, bad := range []gin.H{{"level": "persistent"}, {"level": "ultra"}, {"protocol": model.ProtoOpenAIChat}, {"revision": "stale"}, {"key_index": 2}} {
		body := gin.H{"mapping_id": m.ID, "protocol": model.ProtoOpenAIResponses, "level": "high"}
		for k, v := range bad {
			body[k] = v
		}
		if w := auditCall(s.testEffort, admin, up.ID, body); w.Code == 200 {
			t.Fatal(bad)
		}
	}
	if calls.Load() != before {
		t.Fatal("invalid probe reached upstream")
	}
}

func TestEffortWireFormats(t *testing.T) {
	for _, tc := range []struct{ proto, path, param, fragment, reply string }{
		{model.ProtoOpenAIChat, "/chat/completions", "reasoning_effort", `"reasoning_effort":"high"`, `{"reasoning_effort":"high","choices":[{"message":{"role":"assistant","content":"abc"},"finish_reason":"stop"}]}`},
		{model.ProtoOpenAIResponses, "/responses", "reasoning.effort", `"reasoning":{"effort":"high"}`, `{"status":"completed","reasoning":{"effort":"high"},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"abc"}]}]}`},
		{model.ProtoAnthropicMessages, "/messages", "output_config.effort", `"output_config":{"effort":"high"}`, `{"stop_reason":"end_turn","output_config":{"effort":"high"},"content":[{"type":"thinking","thinking":"discard"},{"type":"text","text":"abc"}]}`},
		{model.ProtoGemini, "/models/m:generateContent", "generationConfig.thinkingConfig.thinkingLevel", `"thinkingLevel":"HIGH"`, `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}},"candidates":[{"finishReason":"STOP","content":{"parts":[{"thought":true,"text":"discard"},{"text":"abc"}]}}]}`},
	} {
		t.Run(tc.proto, func(t *testing.T) {
			path, param, payload := effortRequest("m", tc.proto, "high", "abc")
			raw, _ := json.Marshal(payload)
			if path != tc.path || param != tc.param || !strings.Contains(string(raw), tc.fragment) {
				t.Fatal(path, param, string(raw))
			}
			if level, ok := effortReply([]byte(tc.reply), tc.proto, "abc"); !ok || level != "high" {
				t.Fatal(level, ok)
			}
			if _, ok := effortReply([]byte(tc.reply), tc.proto, "other"); ok {
				t.Fatal("wrong challenge verified")
			}
			if _, ok := effortReply([]byte(`{"status":"incomplete","usage":{"reasoning_tokens":20}}`), tc.proto, "abc"); ok {
				t.Fatal("incomplete verified")
			}
			if effortRejected(400, []byte(`{"error":{"message":"unsupported model","code":"invalid_value"}}`), tc.param, "high") {
				t.Fatal("generic refusal")
			}
		})
	}
}
