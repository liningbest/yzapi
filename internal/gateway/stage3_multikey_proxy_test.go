package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"yzapi/internal/model"
)

func TestMultiKeyRoundRobinAndPerKeyCooldown(t *testing.T) {
	var mu sync.Mutex
	seenKeys := map[string]int{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		seenKeys[auth]++
		mu.Unlock()
		if auth == "bad-key-1" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid key"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":5,"total_tokens":10}}`))
	}))
	defer up.Close()

	e := newE2E(t, up.URL)
	encPrimary, _ := e.g.cipher.Encrypt("bad-key-1")
	extraJSON, _ := json.Marshal([]string{"good-key-2", "good-key-3"})
	encExtras, _ := e.g.cipher.Encrypt(string(extraJSON))
	e.db.Model(&model.Account{}).Where("1 = 1").Updates(map[string]any{
		"api_key_enc":  encPrimary,
		"api_keys_enc": encExtras,
	})
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}

	// Send 5 requests: bad-key-1 should fail once (401 -> cooled down individually),
	// leaving good-key-2 and good-key-3 serving all subsequent calls without killing the account!
	okCount := 0
	for i := 0; i < 5; i++ {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer "+e.key)
		w := httptest.NewRecorder()
		e.g.HandleChat(w, r)
		if w.Code == 200 {
			okCount++
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if seenKeys["bad-key-1"] != 1 {
		t.Fatalf("expected bad-key-1 hit once then cooled down, got %d (all=%v)", seenKeys["bad-key-1"], seenKeys)
	}
	if seenKeys["good-key-2"] == 0 || seenKeys["good-key-3"] == 0 || okCount < 4 {
		t.Fatalf("expected good-key-2 and good-key-3 to both serve traffic, okCount=%d seen=%v", okCount, seenKeys)
	}

	// Verify account error history captured the 401 key error.
	var acc model.Account
	e.db.First(&acc)
	hist := e.g.AccountErrorHistory(acc.ID)
	if len(hist) == 0 || hist[0].Scope != "key" || hist[0].StatusCode != 401 {
		t.Fatalf("expected key error in history, got %+v", hist)
	}
}

func TestPerAccountProxyRouting(t *testing.T) {
	proxyHit := false
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"via-proxy","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"proxied"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":5,"total_tokens":10}}`))
	}))
	defer proxySrv.Close()

	e := newE2EAccounts(t, acctSpec{
		URL:       "http://upstream.example.invalid/v1",
		Provider:  "openai",
		Type:      "text",
		Protocols: []string{model.ProtoOpenAIChat},
		Mappings:  map[string]string{"m": "m"},
	})
	e.db.Model(&model.Account{}).Where("1 = 1").Update("proxy_url", proxySrv.URL)
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	e.g.HandleChat(w, r)
	if !proxyHit || w.Code != 200 || !strings.Contains(w.Body.String(), "proxied") {
		t.Fatalf("expected request routed via per-account proxy, hit=%v code=%d body=%s", proxyHit, w.Code, w.Body.String())
	}
}
