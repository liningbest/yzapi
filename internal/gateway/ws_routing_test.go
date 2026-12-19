package gateway

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yzapi/internal/model"
)

type cancelledUpgradeTransport struct {
	started chan struct{}
	status  int
}

func (rt cancelledUpgradeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	code := 405
	if r.Method == "POST" {
		code = rt.status
		rt.started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}
	return &http.Response{StatusCode: code, Header: make(http.Header), Request: r, Body: io.NopCloser(strings.NewReader("{}"))}, nil
}
func TestWSBridgeConcurrentCancel(t *testing.T) {
	for _, code := range []int{503, 500, 429, 400} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			e := newE2EAccounts(t, nativeSpec("http://127.0.0.1:1"))
			e.profile(t, 0, "openai")
			e.nativePricing(t)
			tr := cancelledUpgradeTransport{make(chan struct{}, 2), code}
			e.g.client.Store(&http.Client{Transport: tr})
			c := wsTestDial(t, wsTestURL(t, e), e.key, 101)
			wsReviewSend(t, c)
			select {
			case <-tr.started:
			case <-time.After(3 * time.Second):
				t.Fatal("no bridge")
			}
			if err := writeWS(t.Context(), c, []byte(`{"type":"response.cancel"}`)); err != nil {
				t.Fatal(err)
			}
			wsReviewRead(t, c, "response_cancelled")
			l := e.waitLogs(t, 1)[0]

			want := model.UsageUnknown
			if code < 500 {
				want = model.UsageNone
			}
			if l.StatusCode != 499 || l.UsageStatus != want || l.BillMicros != 0 {
				t.Fatalf("code=%v usage=%v cost=%v bill=%v", l.StatusCode, l.UsageStatus, l.CostMicros, l.BillMicros)
			}
		})
	}
}

// Only the first, unbound upgrade can choose a different transport.
func TestWSNativeBeforeBridge(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%v", paused), func(t *testing.T) {
			var primaryDials, posts, native atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					primaryDials.Add(1)
					w.WriteHeader(405)
					return
				}
				posts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Write(jsonObject([]byte(reviewCompleted))["response"])
			}))
			defer primary.Close()
			e := newE2EAccounts(t, nativeSpec(primary.URL), nativeSpec(wsReviewUpstream(t, &native, reviewCompleted)))
			e.profile(t, 0, "openai")
			e.profile(t, 1, "cpa")
			e.nativePricing(t)
			u := e.g.Snapshot().UpstreamsFor(astra)[0]
			if paused {
				for range 2 {
					u.ObserveCapability(astra, "websocket", 0, "unknown", 405)
				}
			}
			c := wsTestDial(t, wsTestURL(t, e), e.key, 101)
			wsReviewSend(t, c)
			wsReviewRead(t, c, "response.completed")
			l := e.waitLogs(t, 1)[0]
			if l.AccountName != "acc1" || l.CostMicros != 1164 || native.Load() != 1 || posts.Load() != 0 || paused && primaryDials.Load() != 0 {
				t.Fatalf("account=%s cost=%d primary dials=%d HTTP=%d WS=%d", l.AccountName, l.CostMicros, primaryDials.Load(), posts.Load(), native.Load())
			}
			if w := e.call(t, "/v1/responses", `{"model":"gpt-6.3-astra","input":"ok","store":false}`, nil); w.Code != 200 || posts.Load() != 1 {
				t.Fatalf("ordinary HTTP route changed: %d", w.Code)
			}
		})
	}
}

func TestWSBridgeRetainsOriginalKey(t *testing.T) {
	var dials, posts atomic.Int32
	var auth atomic.Value
	makeUp := func(primary bool) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				dials.Add(1)
				if primary {
					auth.Store(r.Header.Get("Authorization"))
				}
				w.WriteHeader(405)
				return
			}
			if !primary || r.Header.Get("Authorization") != auth.Load() {
				t.Error("wrong bridge account or key")
			}
			posts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\n", reviewCompleted)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	e := newE2EAccounts(t, nativeSpec(makeUp(true)), nativeSpec(makeUp(false)))
	e.profile(t, 0, "openai")
	e.profile(t, 1, "openai")
	e.nativePricing(t)
	u := e.g.Snapshot().UpstreamsFor(astra)[0]
	u.APIKeys = append(u.APIKeys, "extra-fixture")
	u.APIKeyHashes = append(u.APIKeyHashes, "extra-fixture-hash")
	c := wsTestDial(t, wsTestURL(t, e), e.key, 101)
	for range 2 {
		wsReviewSend(t, c)
		wsReviewRead(t, c, "response.completed")
	}
	if dials.Load() != 2 || posts.Load() != 2 {
		t.Fatalf("dials=%d posts=%d", dials.Load(), posts.Load())
	}
	for _, l := range e.waitLogs(t, 2) {
		if l.CostMicros != 1164 || l.AccountName != "acc0" {
			t.Fatal(l.CostMicros, l.AccountName)
		}
	}
}
