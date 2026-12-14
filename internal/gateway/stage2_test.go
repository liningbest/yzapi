package gateway

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yzapi/internal/gateway/convert"
	"yzapi/internal/model"
)

func TestStickySessionPrefixAffinity(t *testing.T) {
	var hitsA, hitsB atomic.Int64
	mkUp := func(counter *atomic.Int64, tag string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"` + tag + `","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
		}))
	}
	upA := mkUp(&hitsA, "A")
	defer upA.Close()
	upB := mkUp(&hitsB, "B")
	defer upB.Close()

	e := newE2EAccounts(t, chatSpec(upA.URL), chatSpec(upB.URL))
	// Give both accounts equal priority (0) so random load-balancing would normally split traffic.
	e.db.Model(&model.Account{}).Where("1 = 1").Update("priority", 0)
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}

	// Simulate a 6-turn growing conversation with the same system prompt & opening user turn.
	turns := []string{
		`{"model":"m","messages":[{"role":"system","content":"You are a Go expert."},{"role":"user","content":"Turn 1"}]}`,
		`{"model":"m","messages":[{"role":"system","content":"You are a Go expert."},{"role":"user","content":"Turn 1"},{"role":"assistant","content":"A1"},{"role":"user","content":"Turn 2"}]}`,
		`{"model":"m","messages":[{"role":"system","content":"You are a Go expert."},{"role":"user","content":"Turn 1"},{"role":"assistant","content":"A1"},{"role":"user","content":"Turn 2"},{"role":"assistant","content":"A2"},{"role":"user","content":"Turn 3"}]}`,
		`{"model":"m","messages":[{"role":"system","content":"You are a Go expert."},{"role":"user","content":"Turn 1"},{"role":"assistant","content":"A1"},{"role":"user","content":"Turn 2"},{"role":"assistant","content":"A2"},{"role":"user","content":"Turn 3"},{"role":"assistant","content":"A3"},{"role":"user","content":"Turn 4"}]}`,
		`{"model":"m","messages":[{"role":"system","content":"You are a Go expert."},{"role":"user","content":"Turn 1"},{"role":"assistant","content":"A1"},{"role":"user","content":"Turn 2"},{"role":"assistant","content":"A2"},{"role":"user","content":"Turn 3"},{"role":"assistant","content":"A3"},{"role":"user","content":"Turn 4"},{"role":"assistant","content":"A4"},{"role":"user","content":"Turn 5"}]}`,
		`{"model":"m","messages":[{"role":"system","content":"You are a Go expert."},{"role":"user","content":"Turn 1"},{"role":"assistant","content":"A1"},{"role":"user","content":"Turn 2"},{"role":"assistant","content":"A2"},{"role":"user","content":"Turn 3"},{"role":"assistant","content":"A3"},{"role":"user","content":"Turn 4"},{"role":"assistant","content":"A4"},{"role":"user","content":"Turn 5"},{"role":"assistant","content":"A5"},{"role":"user","content":"Turn 6"}]}`,
	}
	for i, body := range turns {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+e.key)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		e.g.HandleChat(w, r)
		if w.Code != 200 {
			t.Fatalf("turn %d failed: %d %s", i, w.Code, w.Body.String())
		}
	}
	a, b := hitsA.Load(), hitsB.Load()
	if (a == 6 && b == 0) || (b == 6 && a == 0) {
		return
	}
	t.Fatalf("expected all 6 turns pinned to one account, got A=%d B=%d", a, b)
}

func TestChatToAnthropicAutoCacheControl(t *testing.T) {
	cr := convert.ChatRequest{
		Model:    "claude",
		Messages: []convert.ChatMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}},
	}
	ar, err := convert.ChatToAnthropicRequest(&cr, "claude-sonnet-4-5")
	if err != nil {
		t.Fatal(err)
	}
	if string(ar.CacheControl) != `{"type":"ephemeral"}` {
		t.Fatalf("expected default auto cache_control, got %s", ar.CacheControl)
	}

	// Explicit false disables auto cache_control.
	cr.CacheControl = json.RawMessage(`false`)
	ar2, err := convert.ChatToAnthropicRequest(&cr, "claude-sonnet-4-5")
	if err != nil {
		t.Fatal(err)
	}
	if len(ar2.CacheControl) != 0 {
		t.Fatalf("expected empty cache_control when opted out, got %s", ar2.CacheControl)
	}

	// Explicit custom cache_control is preserved verbatim.
	cr.CacheControl = json.RawMessage(`{"type":"ephemeral","ttl":"1h"}`)
	ar3, err := convert.ChatToAnthropicRequest(&cr, "claude-sonnet-4-5")
	if err != nil {
		t.Fatal(err)
	}
	if string(ar3.CacheControl) != `{"type":"ephemeral","ttl":"1h"}` {
		t.Fatalf("expected custom cache_control preserved, got %s", ar3.CacheControl)
	}
}

func TestModelLevelCooldownIsolatesSingleModel(t *testing.T) {
	var acc0M1, acc0M2, acc1M1 atomic.Int64
	up0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == "m1" {
			acc0M1.Add(1)
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"message":"m1 rate limited"}}`))
			return
		}
		acc0M2.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok0","object":"chat.completion","model":"m2","choices":[{"index":0,"message":{"role":"assistant","content":"from0"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":5,"total_tokens":10}}`))
	}))
	defer up0.Close()

	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acc1M1.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok1","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"from1"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":5,"total_tokens":10}}`))
	}))
	defer up1.Close()

	e := newE2EAccounts(t,
		acctSpec{URL: up0.URL, Provider: "openai", Type: "text", Protocols: []string{model.ProtoOpenAIChat}, Mappings: map[string]string{"m1": "m1", "m2": "m2"}},
		acctSpec{URL: up1.URL, Provider: "openai", Type: "text", Protocols: []string{model.ProtoOpenAIChat}, Mappings: map[string]string{"m1": "m1", "m2": "m2"}},
	)

	send := func(mdl string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+mdl+`","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer "+e.key)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		e.g.HandleChat(w, r)
		return w
	}

	// Call m1 twice: first hits up0 (429 -> cools m1 only) and fails over to up1; second skips up0 for m1.
	if w := send("m1"); w.Code != 200 {
		t.Fatalf("first m1 failed: %d %s", w.Code, w.Body.String())
	}
	if w := send("m1"); w.Code != 200 {
		t.Fatalf("second m1 failed: %d %s", w.Code, w.Body.String())
	}
	if acc0M1.Load() != 1 || acc1M1.Load() != 2 {
		t.Fatalf("expected acc0M1=1 acc1M1=2, got %d %d", acc0M1.Load(), acc1M1.Load())
	}

	// Call m2: must STILL hit up0 because only (acc0, m1) is cooled down!
	if w := send("m2"); w.Code != 200 || !strings.Contains(w.Body.String(), "from0") {
		t.Fatalf("expected m2 served by acc0, got %d %s", w.Code, w.Body.String())
	}
	if acc0M2.Load() != 1 {
		t.Fatalf("expected acc0M2=1, got %d", acc0M2.Load())
	}
}

func TestPreFirstEventStreamingFailover(t *testing.T) {
	var hits0, hits1 atomic.Int64
	up0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits0.Add(1)
		// Returns 200 SSE header, then closes immediately with 0 bytes!
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
	}))
	defer up0.Close()

	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits1.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer up1.Close()

	e := newE2E(t, up0.URL, up1.URL)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer "+e.key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.g.HandleChat(w, r)

	if w.Code != 200 || !strings.Contains(w.Body.String(), "recovered") {
		t.Fatalf("expected seamless pre-first failover, got %d %s", w.Code, w.Body.String())
	}
	if hits0.Load() != 1 || hits1.Load() != 1 {
		t.Fatalf("expected hits0=1 hits1=1, got %d %d", hits0.Load(), hits1.Load())
	}
}

func TestSSEKeepaliveAndUpstreamGzip(t *testing.T) {
	var gotGzip atomic.Bool
	var gotModel atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var bodyBytes []byte
		if r.Header.Get("Content-Encoding") == "gzip" {
			gotGzip.Store(true)
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "bad gzip", 400)
				return
			}
			bodyBytes, _ = io.ReadAll(gr)
			_ = gr.Close()
		} else {
			bodyBytes, _ = io.ReadAll(r.Body)
		}
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(bodyBytes, &req)
		gotModel.Store(req.Model)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(1200 * time.Millisecond)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"}}]}\n\ndata: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer up.Close()

	e := newE2E(t, up.URL)
	perf := e.g.settings.Get().Performance
	perf.SSEKeepaliveSec = 1
	perf.UpstreamGzipHosts = "127.0.0.1"
	perf.UpstreamGzipMinKB = 1
	if err := e.g.settings.SetPerformance(perf); err != nil {
		t.Fatal(err)
	}

	payload := makeChatPayload("m", true, 4096)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
	r.ContentLength = int64(len(payload))
	r.Header.Set("Authorization", "Bearer "+e.key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.g.HandleChat(w, r)

	if w.Code != 200 {
		t.Fatalf("expected 200, got %d %s", w.Code, w.Body.String())
	}
	if !gotGzip.Load() {
		t.Fatalf("expected upstream request body to be gzip-compressed")
	}
	if gotModel.Load() != "m" {
		t.Fatalf("expected decompressed model 'm', got %v", gotModel.Load())
	}
	if !strings.Contains(w.Body.String(), ": keepalive\n\n") {
		t.Fatalf("expected SSE keepalive heartbeat in response, got:\n%s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "done") {
		t.Fatalf("expected final content 'done', got:\n%s", w.Body.String())
	}
}
