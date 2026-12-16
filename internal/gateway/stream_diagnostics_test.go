package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestUploadLengthAndSyntax(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delta int64
		code  string
	}{
		{"short", 5, "incomplete_body"}, {"malformed", 0, "invalid_json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newE2E(t, "http://127.0.0.1:1")
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"`))
			r.ContentLength += tc.delta
			r.Header.Set("Authorization", "Bearer "+e.key)
			w := httptest.NewRecorder()
			e.g.HandleChat(w, r)
			if w.Code != 400 || !strings.Contains(w.Body.String(), tc.code) {
				t.Fatalf("got %d %s", w.Code, w.Body)
			}
			if _, a := e.callLog(t); len(a) != 0 {
				t.Fatal("unexpected upstream attempt")
			}
		})
	}
	if _, err := readBodyLimited(strings.NewReader(""), 9, 10); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("empty upload: %v", err)
	}
}

func TestDisconnectBeforeHeaders(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		time.Sleep(45 * time.Millisecond)
		cancel()
		<-r.Context().Done()
	}))
	defer up.Close()
	e := newE2E(t, up.URL)
	e.chat(t, ctx, true)
	l, a := e.callLog(t)
	if l.StatusCode != 499 || l.FailureStage != "wait_headers" || len(a) != 1 || l.UpstreamLatencyMs < 40 || l.FirstByteMs != 0 || l.AccountID == 0 {
		t.Fatalf("status=%d elapsed=%d headers=%d account=%d attempts=%+v", l.StatusCode, l.UpstreamLatencyMs, l.FirstByteMs, l.AccountID, a)
	}
}

func TestHeaderHintsKeepFinalStatus(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		time.Sleep(1200 * time.Millisecond)
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"rejected"}}`)
	}))
	defer up.Close()
	e := newE2E(t, up.URL)
	perf := e.g.settings.Get().Performance
	perf.PreHeaderKeepalive = true
	perf.SSEKeepaliveSec = 1
	if err := e.g.settings.SetPerformance(perf); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.POST("/", gin.WrapF(e.g.HandleChat))
	srv := httptest.NewServer(router)
	defer srv.Close()
	req, err := http.NewRequest("POST", srv.URL+"/", strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	var hints atomic.Int32
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
		if code == 103 {
			hints.Add(1)
		}
		return nil
	}}))
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 400 || hints.Load() < 1 || !strings.Contains(string(b), "rejected") {
		t.Fatalf("hints=%d final=%d %s", hints.Load(), res.StatusCode, b)
	}
}

type brokenClient struct{ *httptest.ResponseRecorder }

func (b brokenClient) Write(p []byte) (int, error) { return 0, io.ErrClosedPipe }

func TestDisconnectBufferedTerminalUsage(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.created\"}\n\ndata: "+reviewCompleted+"\n\n")
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.nativePricing(t)
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"hi","store":false}`))
	r.Header.Set("Authorization", "Bearer "+e.key)
	e.g.HandleResponses(brokenClient{httptest.NewRecorder()}, r)
	l, _ := e.callLog(t)
	if l.StatusCode != 499 || l.FailureStage != "wait_content" || l.FirstContentMs != 0 || l.FirstEventMs < 1 || !l.TokensKnown || l.TotalTokens != 110 || l.CostMicros != 1164 {
		t.Fatalf("lost terminal usage: %+v", l)
	}
}

func TestEventTimingExcludesCommentsAndPeek(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, ": keepalive\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(55 * time.Millisecond)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(55 * time.Millisecond)
		io.WriteString(w, sseOK)
	}))
	defer up.Close()
	e := newE2E(t, up.URL, up.URL)
	e.chat(t, context.Background(), true)
	l, _ := e.callLog(t)
	if l.HeaderWaitMs < 1 || l.FirstEventMs < l.FirstByteMs+35 || l.FirstContentMs < l.FirstEventMs+35 {
		t.Fatalf("headers=%d event=%d content=%d", l.FirstByteMs, l.FirstEventMs, l.FirstContentMs)
	}
}

// The last candidate must flush headers without waiting for model output.
// Close the real client at two different points and check the logged phase.
func TestDisconnectAfterHeaders(t *testing.T) {
	for _, phase := range []string{"wait_event", "stream"} {
		t.Run(phase, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				if phase == "stream" {
					io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-time.After(3 * time.Second):
					t.Error("upstream not canceled")
				}
			}))
			defer up.Close()
			e := newE2E(t, up.URL)
			gateway := httptest.NewServer(http.HandlerFunc(e.g.HandleChat))
			defer gateway.Close()
			req, err := http.NewRequest("POST", gateway.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+e.key)
			client := gateway.Client()
			client.Timeout = 900 * time.Millisecond
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if phase == "stream" {
				_, err = io.ReadFull(resp.Body, make([]byte, 1))
			}
			resp.Body.Close()
			if err != nil || resp.StatusCode != 200 {
				t.Fatalf("headers=%d err=%v", resp.StatusCode, err)
			}
			l, a := e.callLog(t)
			if l.StatusCode != 499 || l.FailureStage != phase || l.FirstByteMs == 0 || l.UsageStatus != "unknown" || len(a) != 1 || a[0].StatusCode != 200 {
				t.Fatalf("phase=%s log=%+v", phase, l)
			}
		})
	}
}
