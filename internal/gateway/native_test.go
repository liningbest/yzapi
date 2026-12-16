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

	"yzapi/internal/model"
	"yzapi/internal/pricing"
)

const astra = "gpt-6.3-astra"
const nativeUsage = `"usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110,"input_tokens_details":{"cached_tokens":10,"cache_write_tokens":20}}`

func nativeSpec(url string) acctSpec {
	return acctSpec{URL: url, Provider: "openai", Type: "text", Protocols: []string{model.ProtoOpenAIResponses}, Mappings: map[string]string{astra: astra}}
}

func (e *e2e) native(t *testing.T, method, path, key, body, ct string, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "/v1"+path, strings.NewReader(body))
	if ct == "" {
		ct = "application/json"
	}
	r.Header.Set("Content-Type", ct)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	switch path {
	case responsesPath:
		e.g.HandleResponses(w, r)
	case compactPath:
		e.g.HandleCompact(w, r)
	case filesPath:
		e.g.HandleFiles(w, r)
	default:
		e.g.HandleResource(w, r)
	}
	if w.Code != want {
		t.Fatalf("%s %s: %d want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	return w
}

func (e *e2e) nativePricing(t *testing.T) {
	if err := pricing.Seed(e.db); err != nil {
		t.Fatal(err)
	}
	p, err := pricing.New(e.db, e.g.settings)
	if err != nil {
		t.Fatal(err)
	}
	e.g.SetPricer(p)
}

func TestNativeProtectedRoutes(t *testing.T) {
	var calls atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer bad.Close()
	chat := chatSpec(bad.URL)
	chat.Mappings = map[string]string{"alias": astra, "m": "m"}
	e := newE2EAccounts(t, chat)
	for _, input := range []string{`{"model":"alias","input":"hi"}`, `{"model":"alias","tools":[{"type":"web_search"}]}`, `{"model":"alias","input":[{"content":[{"type":"input_audio","audio_url":"data:audio/mpeg;base64,abc"}]}]}`} {
		e.native(t, "POST", responsesPath, e.key, input, "", ErrNoUpstream.Status)
	}
	if calls.Load() != 0 {
		t.Fatal("converted native request")
	}
}

func TestNativeFilesAndSync(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case filesPath:
			if err := r.ParseMultipartForm(1 << 20); err != nil || r.FormValue("purpose") != "user_data" || r.FormValue("model") != "" {
				t.Errorf("upload %v", err)
			}
			fmt.Fprint(w, `{"id":"file-1","purpose":"user_data","filename":"clip.mp4","object":"file"}`)
		case "/files/file-1/content":
			fmt.Fprint(w, "movie")
		case "/files/file-1":
			fmt.Fprint(w, `{"id":"file-1","deleted":true}`)
		case responsesPath:
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), "video_read") {
				t.Error("lost video tool")
			}
			fmt.Fprint(w, `{"id":"resp_a","status":"completed",`+nativeUsage+`}`)
		case compactPath:
			fmt.Fprint(w, `{"object":"response.compaction",`+nativeUsage+`}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.nativePricing(t)
	other := e.addUser(t, "other")
	form, ct := buildForm(t, map[string]string{"purpose": "user_data"}, map[string][]formFile{"file": {{"clip.mp4", "video/mp4", []byte("movie")}}})
	e.native(t, "POST", filesPath, e.key, form.String(), ct, 200)
	for _, key := range []string{e.key, other} {
		w := e.native(t, "GET", filesPath, key, "", "", 200)
		if strings.Contains(w.Body.String(), "file-1") != (key == e.key) {
			t.Fatal(w.Body.String())
		}
	}
	e.native(t, "GET", "/files/file-1/content", other, "", "", 404)
	w := e.native(t, "GET", "/files/file-1/content", e.key, "", "", 200)
	if w.Body.String() != "movie" {
		t.Fatal(w.Body.String())
	}
	input := `{"model":"gpt-6.3-astra","input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"file-1"}]}],"tools":[{"type":"video_read","execution":"server"}]}`
	e.native(t, "POST", responsesPath, other, input, "", 400)
	e.native(t, "POST", responsesPath, e.key, input, "", 200)
	prev := `{"model":"gpt-6.3-astra","previous_response_id":"resp_a"}`
	e.native(t, "POST", compactPath, other, prev, "", 400)
	e.native(t, "POST", compactPath, e.key, prev, "", 200)
	e.native(t, "DELETE", "/files/file-1", e.key, "", "", 200)
	e.native(t, "POST", responsesPath, e.key, input, "", 400)
	if calls.Load() != 5 {
		t.Fatal(calls.Load())
	}
}

func TestNativeBackgroundLifecycle(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case responsesPath:
			fmt.Fprint(w, `{"id":"resp_bg","status":"queued","usage":null}`)
		case "/responses/resp_bg/cancel", "/responses/resp_bg":
			fmt.Fprint(w, `{"id":"resp_bg","status":"cancelled","service_tier":"fast",`+nativeUsage+`}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.nativePricing(t)
	in := `{"model":"gpt-6.3-astra","background":true,"tools":[{"type":"clock"}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"max_output_tokens":500,"prompt_cache_options":{"ttl":"12h"}}`
	e.native(t, "POST", responsesPath, e.key, in, "", 403)
	if err := e.db.Model(&model.UserGroup{}).Where("is_default = ?", true).Updates(map[string]any{"allow_persistent": true, "persistent_max_tokens": 500}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{strings.Replace(in, "24h", "2h", 1), strings.Replace(in, "500", "501", 1), strings.Replace(in, "clock", "function", 1), strings.Replace(in, `"experimental"`, `"effort":"low","experimental"`, 1)} {
		e.native(t, "POST", responsesPath, e.key, bad, "", 400)
	}
	e.native(t, "POST", responsesPath, e.key, in, "", 200)
	e.native(t, "GET", "/responses/resp_bg", e.addUser(t, "x"), "", "", 404)
	e.native(t, "DELETE", "/responses/resp_bg", e.key, "", "", 409)
	e.native(t, "POST", "/responses/resp_bg/cancel", e.key, "", "", 200)
	e.native(t, "GET", "/responses/resp_bg", e.key, "", "", 200)
	logs := settlementLogs(e.waitLogs(t, 11))
	// 70*8 + 10*0.4 + 20*20 + 10*40, Fast x2.
	if len(logs) != 1 || logs[0].CostMicros != 2728 || logs[0].CacheWriteTokens != 20 || logs[0].UpstreamProtocol != model.ProtoOpenAIResponses {
		t.Fatalf("settlement %+v", logs)
	}
}

func TestNativeStreamRecovery(t *testing.T) {
	for _, kind := range []string{"sync", "background", "reconcile"} {
		t.Run(kind, func(t *testing.T) {
			terminal := `{"id":"resp_stream","status":"incomplete",` + nativeUsage + `}`
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					fmt.Fprint(w, terminal)
					return
				}
				w.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
				fmt.Fprint(w, "data: "+`{"type":"response.created","response":{"id":"resp_stream","status":"in_progress"}}`+"\n\n")
				if kind != "reconcile" {
					fmt.Fprint(w, "data: "+`{"type":"response.incomplete","response":`+terminal+"}\n\n")
				}
			}))
			defer up.Close()
			e := newE2EAccounts(t, nativeSpec(up.URL))
			e.nativePricing(t)
			input := fmt.Sprintf(`{"model":"gpt-6.3-astra","stream":true,"background":%t}`, kind != "sync")
			e.native(t, "POST", responsesPath, e.key, input, "", 200)
			if kind == "reconcile" {
				e.db.Model(&model.CustomTask{}).Where("task_id = ?", "resp_stream").Update("next_poll_at", time.Now().Add(-time.Minute))
				e.g.ReconcileTasksOnce(context.Background())
			}
			n := 2
			if kind == "sync" {
				n = 1
			}
			logs := e.waitLogs(t, n)
			var cost int64
			for _, l := range logs {
				cost += l.CostMicros
			}
			if cost != 1164 {
				t.Fatalf("cost %d logs %+v", cost, logs)
			}
		})
	}
}

func TestNativeResumeAfterRestartAndKeyRotation(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer upstream-secret" {
			t.Error("credential changed")
		}
		if r.Method == "POST" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"resp_resume","status":"in_progress"}`)
			return
		}
		if r.URL.Query().Get("starting_after") != "9" {
			t.Error("lost cursor")
		}
		w.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
		fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"resp_resume","status":"completed",`+nativeUsage+`}}`+"\n\n")
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.native(t, "POST", responsesPath, e.key, `{"background":true,"model":"gpt-6.3-astra","input":"hi"}`, "", 200)
	e.g.Close()
	primary, _ := e.g.cipher.Encrypt("different-key")
	extras, _ := e.g.cipher.Encrypt(`["upstream-secret"]`)
	e.db.Model(&model.Account{}).Where("name = ?", "acc0").Updates(map[string]any{"api_key_enc": primary, "api_keys_enc": extras})
	newGateway, err := New(e.g.cfg, e.db, e.g.cipher, e.g.settings, e.logs)
	if err != nil {
		t.Fatal(err)
	}
	defer newGateway.Close()
	e.g = newGateway
	e.nativePricing(t)
	w := e.native(t, "GET", "/responses/resp_resume?stream=true&starting_after=9", e.key, "", "", 200)
	if !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatal(w.Body.String())
	}
	e.db.Model(&model.Account{}).Where("name = ?", "acc0").Update("api_keys_enc", "")
	if err = e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	e.native(t, "GET", "/responses/resp_resume", e.key, "", "", ErrNoUpstream.Status)
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","previous_response_id":"resp_resume"}`, "", 503)
	logs := settlementLogs(e.waitLogs(t, 5))
	if calls.Load() != 2 || len(logs) != 1 || logs[0].CostMicros != 1164 {
		t.Fatalf("calls=%d settlement=%+v", calls.Load(), logs)
	}
}

func TestNativeLimitsAndImmediateSettlement(t *testing.T) {
	up := jsonUpstream(200, `{"id":"resp_early","status":"completed","service_tier":"fast",`+nativeUsage+`}`)
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.nativePricing(t)
	perf := e.g.settings.Get().Performance
	perf.MaxBodyKB = 1
	perf.NativeBodyKB = 4
	if err := e.g.settings.SetPerformance(perf); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"gpt-6.3-astra","background":true,"input":"` + strings.Repeat("a", 2050) + `"}`
	e.native(t, "POST", responsesPath, e.key, body, "", 200)
	e.native(t, "GET", "/responses/resp_early", e.key, "", "", 200)
	e.native(t, "POST", responsesPath, e.key, strings.Repeat("a", 4100), "", 413)
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","tools":[{"type":"code_interpreter","container":{"file_ids":["file-unowned"]}}]}`, "", 400)
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","input":[{"prompt_cache_breakpoint":{"ttl":"30m"}}],"prompt_cache_options":{"ttl":"12h"}}`, "", 200)
	logs := e.waitLogs(t, 5)
	if logs[0].CostMicros != 2328 || len(settlementLogs(logs)) != 0 {
		t.Fatalf("logs %+v", logs)
	}
}
