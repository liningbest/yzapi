package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"yzapi/internal/model"
)

func (e *e2e) profile(t *testing.T, i int, mode string, features ...string) {
	t.Helper()
	if err := e.db.Model(&model.Account{}).Where("name=?", fmt.Sprintf("acc%d", i)).Updates(map[string]any{"responses_mode": mode, "responses_features": model.StringList(features)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
}
func (e *e2e) allowCodex(t *testing.T, allowed bool, cap int) {
	t.Helper()
	if err := e.db.Model(&model.UserGroup{}).Where("is_default = ?", true).Updates(map[string]any{"allow_codex_persistent": allowed, "persistent_max_tokens": cap}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
}
func TestProfilesRouting(t *testing.T) {
	for _, mode := range []string{"magpie", "cpa"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			sub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if !strings.Contains(string(b), `"effort":"disabled"`) {
					t.Errorf("unexpected subscription request %s", b)
				}
				calls.Add(1)
				fmt.Fprint(w, `{"id":"resp_sub","status":"completed",`+nativeUsage+`}`)
			}))
			defer sub.Close()
			api := jsonUpstream(200, `{"id":"resp_api","status":"completed",`+nativeUsage+`}`)
			defer api.Close()
			e := newE2EAccounts(t, nativeSpec(sub.URL), nativeSpec(api.URL))
			e.profile(t, 0, mode)
			e.profile(t, 1, "openai")
			input := `{"model":"gpt-6.3-astra","reasoning":{"effort":"persistent"}}`
			e.native(t, "POST", responsesPath, e.key, input, "", 403)
			e.allowCodex(t, true, 0)
			for _, eff := range []string{"persistent", "disabled"} {
				e.native(t, "POST", responsesPath, e.key, strings.Replace(input, "persistent", eff, 1), "", 200)
			}
			for _, field := range []string{`"background":true`, `"store":true`, `"tools":[{"type":"video_read","execution":"client"}]`, `"prompt_cache_options":{"ttl":"12h"}`} {
				w := e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra",`+field+"}", "", 200)
				if !strings.Contains(w.Body.String(), "resp_api") {
					t.Fatal(w.Body.String())
				}
			}
			e.g.Snapshot().UpstreamsFor(astra)[0].PublishReasoning(map[string]Reasoning{astra: {Persistent: true}})
			req := httptest.NewRequest("GET", "/v1/codex/models", nil)
			req.Header.Set("Authorization", "Bearer "+e.key)
			w := httptest.NewRecorder()
			e.g.HandleCodexModels(w, req)
			if !strings.Contains(w.Body.String(), `"supports_persistent":true`) {
				t.Fatal(w.Body.String())
			}
			e.allowCodex(t, true, 500)
			e.native(t, "POST", responsesPath, e.key, input, "", 403)
			e.allowCodex(t, true, 0)
			e.profile(t, 0, mode, "basic")
			e.native(t, "POST", responsesPath, e.key, input, "", 503)
			if calls.Load() != 2 {
				t.Fatal(calls.Load())
			}
		})
	}
}

func TestResponsesWebSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var dials atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-secret" || r.URL.Path != "/responses" {
			t.Error("wrong upstream handshake")
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		dials.Add(1)
		for i := 1; i <= 2; i++ {
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			if !strings.Contains(string(b), `"model":"gpt-6.3-astra"`) || i == 2 && !strings.Contains(string(b), "resp_1") {
				t.Errorf("upstream got %s", b)
			}
			if i == 2 {
				if err := writeWS(ctx, c, []byte(`{"type":"response.output_text.delta","delta":"hi"}`)); err != nil {
					t.Error(err)
				}
			}
			if err := writeWS(ctx, c, fmt.Appendf(nil, `{"type":"response.completed","response":{"id":"resp_%d","status":"completed",`+nativeUsage+`}}`, i)); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	defer up.Close()
	sp := nativeSpec(up.URL)
	sp.Mappings = map[string]string{"alias": astra}
	e := newE2EAccounts(t, sp)
	e.profile(t, 0, "magpie")
	e.nativePricing(t)
	server := httptest.NewServer(http.HandlerFunc(e.g.HandleResponsesWS))
	defer server.Close()
	url := server.URL + "/v1/responses"
	if c, _, err := websocket.Dial(ctx, url, nil); err == nil {
		c.CloseNow()
		t.Fatal("accepted unauthenticated socket")
	}
	c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	for _, tc := range []struct{ fields, want string }{
		{`"background":true`, "invalid_ws_request"}, {`"store":false`, "resp_1"}, {`"previous_response_id":"unowned"`, "unknown_reference"}, {`"previous_response_id":"resp_1"`, "resp_2"},
	} {
		if err := writeWS(ctx, c, []byte(`{"type":"response.create","model":"alias","input":"hi",`+tc.fields+"}")); err != nil {
			t.Fatal(err)
		}
		_, b, err := c.Read(ctx)
		if tc.want == "resp_2" && strings.Contains(string(b), "delta") {
			_, b, err = c.Read(ctx)
		}
		if err != nil || !strings.Contains(string(b), tc.want) {
			t.Fatalf("%s: %s %v", tc.want, b, err)
		}
	}
	logs := e.waitLogs(t, 4)
	if dials.Load() != 1 || logs[1].CostMicros != 1164 || logs[3].CostMicros != 1164 {
		t.Fatalf("dials=%d costs=%d %d", dials.Load(), logs[1].CostMicros, logs[3].CostMicros)
	}
}

func TestWebSocketCancelOnlyCurrentResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		if _, _, err = c.Read(ctx); err != nil {
			t.Error(err)
			return
		}
		if err = writeWS(ctx, c, []byte(`{"type":"response.created","response":{"id":"resp_active"}}`)); err != nil {
			t.Error(err)
			return
		}
		_, b, err := c.Read(ctx)
		if err != nil || !strings.Contains(string(b), "resp_active") {
			t.Errorf("unexpected cancel %s %v", b, err)
			return
		}
		_ = writeWS(ctx, c, []byte(`{"type":"response.cancelled","response":{"id":"resp_active","status":"cancelled",`+nativeUsage+`}}`))
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.profile(t, 0, "cpa")
	e.nativePricing(t)
	server := httptest.NewServer(http.HandlerFunc(e.g.HandleResponsesWS))
	defer server.Close()
	c, _, err := websocket.Dial(ctx, server.URL+"/v1/responses", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	for _, tc := range []struct{ body, want string }{
		{`{"type":"response.create","model":"gpt-6.3-astra","input":"hi"}`, "response.created"},
		{`{"type":"response.cancel","response_id":"resp_other"}`, "no_active_response"},
		{`{"type":"response.cancel","response_id":"resp_active"}`, "response.cancelled"},
	} {
		if err := writeWS(ctx, c, []byte(tc.body)); err != nil {
			t.Fatal(err)
		}
		if _, b, err := c.Read(ctx); err != nil || !strings.Contains(string(b), tc.want) {
			t.Fatalf("expected %s: %s %v", tc.want, b, err)
		}
	}
	log, _ := e.callLog(t)
	if log.CostMicros != 1164 {
		t.Fatal(log.CostMicros)
	}
}

func TestLegacyCapabilityPatchPreservesConversionAndCatalog(t *testing.T) {
	up := jsonUpstream(200, `{}`)
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	const name = "gpt-6.3-astra"
	for _, patch := range []model.StringList{nil, {"+websocket"}, {"+websocket", "-video"}} {
		if err := e.db.Model(&model.ModelMapping{}).Where("request_model=?", name).Update("responses_features", patch).Error; err != nil {
			t.Fatal(err)
		}
		if err := e.g.Reload(); err != nil {
			t.Fatal(err)
		}
		u := e.g.Snapshot().UpstreamsFor(name)[0]
		r := request{proto: model.ProtoOpenAIResponses}
		r.scan.audio = true
		if !u.supportsRequest(&r, model.ProtoOpenAIChat, name) || u.feature(name, "websocket") != (len(patch) > 0) {
			t.Fatal(patch, u.MappingFeatures)
		}
		r.scan.video = true
		if u.supportsRequest(&r, model.ProtoOpenAIChat, name) != (len(patch) < 2) {
			t.Fatal("unexpected video behavior", patch)
		}
		req := httptest.NewRequest("GET", "/v1/codex/models", nil)
		req.Header.Set("Authorization", "Bearer "+e.key)
		w := httptest.NewRecorder()
		e.g.HandleCodexModels(w, req)
		if w.Code != 200 || strings.Contains(w.Body.String(), name) {
			t.Fatal(w.Body.String())
		}
	}
}
