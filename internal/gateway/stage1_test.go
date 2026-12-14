package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScanRequestJSON_DuplicateAndBOM(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr error
	}{
		{"valid_basic", `{"model":"gpt-4","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil},
		{"dup_top_level", `{"model":"cheap","model":"expensive"}`, errDuplicateKey},
		{"dup_escaped_key", `{"model":"cheap","mod\u0065l":"expensive"}`, errDuplicateKey},
		{"dup_nested_object", `{"model":"m","reasoning":{"effort":"low","effort":"high"}}`, errDuplicateKey},
		{"dup_inside_array", `{"model":"m","messages":[{"role":"user","role":"system"}]}`, errDuplicateKey},
		{"utf8_bom", "\xEF\xBB\xBF" + `{"model":"m"}`, errJSONBOM},
		{"trailing_garbage", `{"model":"m"} extra`, errInvalidJSON},
		{"not_object", `["m"]`, errInvalidJSON},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := scanRequestJSON([]byte(tc.body))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err=%v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestScanRequestJSON_MoreThan16Keys(t *testing.T) {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < 20; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"k`)
		b.WriteString(string(rune('a' + i)))
		b.WriteString(`":1`)
	}
	okBody := b.String() + `,"model":"m"}`
	sc, err := scanRequestJSON([]byte(okBody))
	if err != nil || sc.model != "m" {
		t.Fatalf("expected valid 21-key object, got sc=%+v err=%v", sc, err)
	}
	dupBody := b.String() + `,"ka":2}`
	if _, err := scanRequestJSON([]byte(dupBody)); !errors.Is(err, errDuplicateKey) {
		t.Fatalf("expected duplicate key error on 21-key object, got %v", err)
	}
}

func TestSpliceSameProtoBody(t *testing.T) {
	orig := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	sc, err := scanRequestJSON(orig)
	if err != nil {
		t.Fatal(err)
	}
	// Unchanged model and no stream_options injection -> zero-copy (same backing array).
	out, dropped := spliceSameProtoBody(orig, &sc, "m", false)
	if dropped || &out[0] != &orig[0] {
		t.Fatalf("expected zero-copy passthrough, dropped=%v samePtr=%v", dropped, &out[0] == &orig[0])
	}

	// Rewritten model + stream_options injection -> valid JSON with updated fields.
	out2, dropped2 := spliceSameProtoBody(orig, &sc, "upstream-v2", true)
	if !dropped2 {
		t.Fatalf("expected dropUsage=true")
	}
	var parsed map[string]any
	if err := json.Unmarshal(out2, &parsed); err != nil {
		t.Fatalf("spliced JSON invalid: %v\n%s", err, out2)
	}
	if parsed["model"] != "upstream-v2" {
		t.Fatalf("got model=%v", parsed["model"])
	}
	so, _ := parsed["stream_options"].(map[string]any)
	if so["include_usage"] != true {
		t.Fatalf("expected stream_options.include_usage=true, got %v", parsed["stream_options"])
	}
}

func TestGatewayRejectsDuplicateKeysE2E(t *testing.T) {
	called := false
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(200)
	}))
	defer up.Close()
	e := newE2E(t, up.URL)

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","model":"other","messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer "+e.key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.g.HandleChat(w, r)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "duplicate_json_key") {
		t.Fatalf("expected 400 duplicate_json_key, got %d %s", w.Code, w.Body.String())
	}
	if called {
		t.Fatalf("upstream must not be called on duplicate JSON key")
	}
}

func TestSanitizeUpstreamError(t *testing.T) {
	raw := `Post "https://secret-relay.internal.corp:8443/v1/chat/completions": dial tcp 10.20.30.40:8443: i/o timeout (Bearer sk-1234567890abcdef1234)`
	got := sanitizeUpstreamError(raw)
	for _, forbidden := range []string{"secret-relay.internal.corp", "10.20.30.40", "sk-1234567890abcdef1234"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("sanitized error leaked %q: %s", forbidden, got)
		}
	}
}

func TestReadBodyErrorClassification(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer up.Close()
	e := newE2E(t, up.URL)

	// Cancelled context while reading body -> 499.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", errReader{err: context.Canceled}).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	e.g.HandleChat(w, r)
	if w.Code != 499 {
		t.Fatalf("expected 499 on cancelled read, got %d %s", w.Code, w.Body.String())
	}

	// Deadline exceeded -> 408.
	r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", errReader{err: context.DeadlineExceeded})
	r2.Header.Set("Authorization", "Bearer "+e.key)
	w2 := httptest.NewRecorder()
	e.g.HandleChat(w2, r2)
	if w2.Code != 408 {
		t.Fatalf("expected 408 on timeout read, got %d %s", w2.Code, w2.Body.String())
	}

	// Content-Length > limit -> immediate 413 without reading.
	r3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{}`)))
	r3.ContentLength = 100 << 20
	r3.Header.Set("Authorization", "Bearer "+e.key)
	w3 := httptest.NewRecorder()
	e.g.HandleChat(w3, r3)
	if w3.Code != 413 {
		t.Fatalf("expected 413 on excessive ContentLength, got %d %s", w3.Code, w3.Body.String())
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestEffectiveBodyMemoryBytes(t *testing.T) {
	if got := effectiveBodyMemoryBytes(64); got != 64<<20 {
		t.Fatalf("explicit budget mismatch: %d", got)
	}
	if got := effectiveBodyMemoryBytes(0); got < minAutoBodyBudget || got > maxAutoBodyBudget {
		t.Fatalf("auto budget out of bounds: %d", got)
	}
}
