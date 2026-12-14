package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"yzapi/internal/config"
	"yzapi/internal/crypto"
	"yzapi/internal/logstore"
	"yzapi/internal/model"
	"yzapi/internal/settings"
)

func makeChatPayload(modelName string, stream bool, approxBytes int) []byte {
	// Build a realistic multi-turn coding conversation payload of approxBytes.
	chunk := strings.Repeat("func processRequest(ctx context.Context, payload []byte) error { return nil }\n", 16)
	var msgs []map[string]any
	msgs = append(msgs, map[string]any{"role": "system", "content": "You are an expert Go engineer helping optimize an AI gateway."})
	total := 120
	for i := 0; total < approxBytes; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": chunk})
		total += len(chunk) + 32
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "Summarize the hot path bottlenecks."})
	req := map[string]any{
		"model":       modelName,
		"stream":      stream,
		"temperature": 0.2,
		"max_tokens":  1024,
		"messages":    msgs,
	}
	if stream {
		req["stream_options"] = map[string]any{"include_usage": true}
	}
	b, _ := json.Marshal(req)
	return b
}

type benchEnv struct {
	g   *Gateway
	key string
}

func newBenchEnv(b *testing.B, specs ...acctSpec) *benchEnv {
	b.Helper()
	dbName := fmt.Sprintf("bench_%s_%d", strings.ReplaceAll(b.Name(), "/", "_"), e2eSeq.Add(1))
	db, err := gorm.Open(sqlite.Open("file:"+dbName+"?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		b.Fatal(err)
	}
	if err := db.AutoMigrate(model.All()...); err != nil {
		b.Fatal(err)
	}
	st, err := settings.New(db)
	if err != nil {
		b.Fatal(err)
	}
	cipher, err := crypto.NewCipher([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		b.Fatal(err)
	}
	logs, err := logstore.New(db, b.TempDir(), func() int { return 30 })
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { logs.Close(context.Background()) })

	grp := model.UserGroup{Name: "default", IsDefault: true, Enabled: true}
	db.Create(&grp)
	user := model.User{Username: "u", Role: "user", GroupID: grp.ID, Enabled: true}
	db.Create(&user)
	key, hash, _ := crypto.GenerateAPIKey()
	db.Create(&model.APIKey{UserID: user.ID, Name: "k", KeyHash: hash, Enabled: true})
	enc, _ := cipher.Encrypt("upstream-secret")
	for i, sp := range specs {
		acc := model.Account{
			Name: fmt.Sprintf("acc%d", i), Provider: sp.Provider, Type: sp.Type, BaseURL: sp.URL, APIKeyEnc: enc,
			Protocols: model.StringList(sp.Protocols), Priority: i, Enabled: true, Health: "available",
			PassthroughModels: sp.Passthrough,
		}
		for rq, up := range sp.Mappings {
			acc.Mappings = append(acc.Mappings, model.ModelMapping{RequestModel: rq, UpstreamModel: up})
		}
		db.Create(&acc)
	}
	g, err := New(&config.Config{DataDir: b.TempDir()}, db, cipher, st, logs)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(g.Close)
	return &benchEnv{g: g, key: key}
}

func BenchmarkEndToEnd_Passthrough_100KB(b *testing.B) {
	benchmarkPassthrough(b, 100*1024, "m", "m")
}

func BenchmarkEndToEnd_PassthroughRewrite_100KB(b *testing.B) {
	benchmarkPassthrough(b, 100*1024, "m", "upstream-gpt-model-v2")
}

func BenchmarkEndToEnd_Passthrough_2MB(b *testing.B) {
	benchmarkPassthrough(b, 2*1024*1024, "m", "m")
}

func BenchmarkEndToEnd_PassthroughRewrite_2MB(b *testing.B) {
	benchmarkPassthrough(b, 2*1024*1024, "m", "upstream-gpt-model-v2")
}

func benchmarkPassthrough(b *testing.B, size int, reqModel, upModel string) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"` + upModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":10,"total_tokens":1010}}`))
	}))
	b.Cleanup(up.Close)

	env := newBenchEnv(b, acctSpec{
		URL: up.URL, Provider: "openai", Type: "text",
		Protocols: []string{model.ProtoOpenAIChat},
		Mappings:  map[string]string{reqModel: upModel},
	})
	payload := makeChatPayload(reqModel, false, size)

	// Warm up auth/key cache.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
	r.Header.Set("Authorization", "Bearer "+env.key)
	r.Header.Set("Content-Type", "application/json")
	env.g.HandleChat(w, r)
	if w.Code != 200 {
		b.Fatalf("warmup failed: %d %s", w.Code, w.Body.String())
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rw := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
		req.ContentLength = int64(len(payload))
		req.Header.Set("Authorization", "Bearer "+env.key)
		req.Header.Set("Content-Type", "application/json")
		env.g.HandleChat(rw, req)
		if rw.Code != 200 {
			b.Fatalf("status %d: %s", rw.Code, rw.Body.String())
		}
	}
}

func BenchmarkEndToEnd_StreamPassthrough_100KB(b *testing.B) {
	sseBody := strings.Join([]string{
		`data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"}}]}`,
		``,
		`data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":" world"}}]}`,
		``,
		`data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":20,"total_tokens":1020}}`,
		``,
		`data: [DONE]`,
		``,
		``,
	}, "\n")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sseBody))
	}))
	b.Cleanup(up.Close)

	env := newBenchEnv(b, chatSpec(up.URL))
	payload := makeChatPayload("m", true, 100*1024)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rw := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
		req.ContentLength = int64(len(payload))
		req.Header.Set("Authorization", "Bearer "+env.key)
		req.Header.Set("Content-Type", "application/json")
		env.g.HandleChat(rw, req)
		if rw.Code != 200 {
			b.Fatalf("status %d: %s", rw.Code, rw.Body.String())
		}
	}
}

func BenchmarkEndToEnd_CrossProtoStream_100KB(b *testing.B) {
	anthSSE := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":1000,"output_tokens":0}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello world"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
		``,
	}, "\n")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(anthSSE))
	}))
	b.Cleanup(up.Close)

	env := newBenchEnv(b, acctSpec{
		URL: up.URL, Provider: "anthropic", Type: "text",
		Protocols: []string{model.ProtoAnthropicMessages},
		Mappings:  map[string]string{"m": "claude-sonnet-4-5"},
	})
	payload := makeChatPayload("m", true, 100*1024)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rw := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
		req.ContentLength = int64(len(payload))
		req.Header.Set("Authorization", "Bearer "+env.key)
		req.Header.Set("Content-Type", "application/json")
		env.g.HandleChat(rw, req)
		if rw.Code != 200 {
			b.Fatalf("status %d: %s", rw.Code, rw.Body.String())
		}
	}
}
