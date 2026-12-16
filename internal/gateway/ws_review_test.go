package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"yzapi/internal/model"
)

const reviewTurn = `{"type":"response.create","model":"gpt-6.3-astra","input":"hi","store":false}`
const reviewCompleted = `{"type":"response.completed","response":{"id":"resp_test","status":"completed",` + nativeUsage + `}}`

func wsTestURL(t *testing.T, e *e2e) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(e.g.HandleResponsesWS))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1/responses"
}

func wsTestDial(t *testing.T, url, key string, want int) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
	if c != nil {
		t.Cleanup(func() { c.CloseNow() })
	}
	if resp == nil || resp.StatusCode != want || (err == nil) != (want == 101) {
		t.Fatalf("expected HTTP %d, got %v err=%v", want, resp, err)
	}
	return c
}

func wsReviewUpstream(t *testing.T, hits *atomic.Int32, events ...string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if _, _, err := c.Read(ctx); err != nil {
			t.Error(err)
			return
		}
		for _, ev := range events {
			if err := writeWS(ctx, c, []byte(ev)); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func wsReviewRead(t *testing.T, c *websocket.Conn, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil || !strings.Contains(string(b), want) {
		t.Fatalf("want %s, got %s (%v)", want, b, err)
	}
}

func wsReviewSend(t *testing.T, c *websocket.Conn) {
	t.Helper()
	if err := writeWS(t.Context(), c, []byte(reviewTurn)); err != nil {
		t.Fatal(err)
	}
}

func TestWSReviewFailover(t *testing.T) {
	var bad, good atomic.Int32
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { bad.Add(1); w.WriteHeader(502) }))
	defer broken.Close()
	e := newE2EAccounts(t, nativeSpec(broken.URL), nativeSpec(wsReviewUpstream(t, &good, reviewCompleted)))
	e.profile(t, 0, "magpie")
	e.profile(t, 1, "cpa")
	e.nativePricing(t)
	url := wsTestURL(t, e)
	for i := 0; i < 2; i++ {
		c := wsTestDial(t, url, e.key, 101)
		wsReviewSend(t, c)
		wsReviewRead(t, c, "response.completed")
		c.CloseNow()
	}
	logs := e.waitLogs(t, 2)
	if bad.Load() != 1 || good.Load() != 2 {
		t.Fatalf("bad=%d good=%d", bad.Load(), good.Load())
	}
	for i, l := range logs {
		var att []attemptRecord
		if json.Unmarshal(l.Attempts, &att) != nil || len(att) != 2-i || l.CostMicros != 1164 || l.AccountName != "acc1" || l.UsageStatus != model.UsageConfirmed {
			t.Fatalf("log %d cost=%d attempts %s", i, l.CostMicros, l.Attempts)
		}
		if i == 0 && (att[0].StatusCode != 502 || att[0].UsageStatus != model.UsageNone) {
			t.Fatalf("bad attempt %s", l.Attempts)
		}
	}
}

func TestWSReviewDisconnectNeverReplays(t *testing.T) {
	var bad, good atomic.Int32
	e := newE2EAccounts(t, nativeSpec(wsReviewUpstream(t, &bad)), nativeSpec(wsReviewUpstream(t, &good, reviewCompleted)))
	e.profile(t, 0, "magpie")
	e.profile(t, 1, "cpa")
	url := wsTestURL(t, e)
	c := wsTestDial(t, url, e.key, 101)
	wsReviewSend(t, c)
	wsReviewRead(t, c, "ws_disconnected")
	if good.Load() != 0 {
		t.Fatal("turn replayed after write")
	}
	c = wsTestDial(t, url, e.key, 101)
	wsReviewSend(t, c)
	wsReviewRead(t, c, "response.completed")
	if bad.Load() != 1 || good.Load() != 1 {
		t.Fatalf("bad=%d good=%d", bad.Load(), good.Load())
	}
	if logs := e.waitLogs(t, 2); logs[0].UsageStatus != model.UsageUnknown {
		t.Fatal(logs[0].UsageStatus)
	}
}

type wsAudit struct {
	data  chan string
	limit int
}

func (a *wsAudit) Enabled() bool      { return true }
func (a *wsAudit) Limits() (int, int) { return 1024, a.limit }
func (a *wsAudit) Record(_ *model.CallLog, _, resp []byte, _, trunc bool) {
	s := string(resp)
	if trunc {
		s += "[truncated]"
	}
	a.data <- s
}

func TestWSReviewCanceledBillingAndAudit(t *testing.T) {
	var hits atomic.Int32
	terminal := strings.ReplaceAll(reviewCompleted, "completed", "canceled")
	const delta = `{"type":"response.output_text.delta","delta":"hi"}`
	e := newE2EAccounts(t, nativeSpec(wsReviewUpstream(t, &hits, delta, terminal)))
	e.profile(t, 0, "magpie")
	e.nativePricing(t)
	sink := &wsAudit{make(chan string, 2), len(delta) + 6}
	e.g.BodySink = sink
	c := wsTestDial(t, wsTestURL(t, e), e.key, 101)
	wsReviewSend(t, c)
	wsReviewRead(t, c, "delta")
	wsReviewRead(t, c, "response.canceled")
	l, _ := e.callLog(t)
	if l.StatusCode != 200 || l.CostMicros != 1164 || l.UsageStatus != model.UsageConfirmed {
		t.Errorf("status %d usage %s cost %d", l.StatusCode, l.UsageStatus, l.CostMicros)
	}
	select {
	case body := <-sink.data:
		if body != delta+"\n"+terminal[:5]+"[truncated]" {
			t.Errorf("audit capture: %q", body)
		}
	case <-time.After(time.Second):
		t.Fatal("no audit")
	}
}

func TestWSReviewAdmission(t *testing.T) {
	for _, tc := range []struct {
		name                string
		limit, rpm, allowed int
	}{{"idle", 1, 2, 1}, {"rpm", 8, 2, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newE2EAccounts(t, nativeSpec("http://unused.invalid"))
			if err := e.db.Model(&model.UserGroup{}).Where("is_default=?", true).Updates(map[string]any{"max_concurrency": tc.limit, "key_max_concurrency": tc.limit, "requests_per_minute": tc.rpm}).Error; err != nil {
				t.Fatal(err)
			}
			e.profile(t, 0, "cpa")
			url := wsTestURL(t, e)
			for i := 0; i < 8; i++ {
				code := 429
				if i < tc.allowed {
					code = 101
				}
				wsTestDial(t, url, e.key, code)
			}
		})
	}
}

func TestWSReviewCatalogPriority(t *testing.T) {
	e := newE2EAccounts(t, nativeSpec("http://first.invalid"), nativeSpec("http://second.invalid"))
	e.profile(t, 0, "magpie", "audio", "websocket", "codex_persistent")
	e.profile(t, 1, "cpa", "codex_persistent")
	e.allowCodex(t, true, 0)
	r := httptest.NewRequest("GET", "/v1/codex/models", nil)
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	e.g.HandleCodexModels(w, r)
	for _, want := range []string{`"prefer_websockets":true`, `"audio"`, `"supports_persistent":true`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatal(w.Body.String())
		}
	}
}

func TestWSReviewAllUpgradesFail(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		name := "failover"
		if disabled {
			name = "retry_disabled"
		}
		t.Run(name, func(t *testing.T) {
			var hits atomic.Int32
			broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); w.WriteHeader(502) }))
			defer broken.Close()
			e := newE2EAccounts(t, nativeSpec(broken.URL), nativeSpec(broken.URL))
			e.profile(t, 0, "magpie")
			e.profile(t, 1, "cpa")
			perf := e.g.settings.Get().Performance
			perf.DisableUpstreamRetry = disabled
			if err := e.g.settings.SetPerformance(perf); err != nil {
				t.Fatal(err)
			}
			c := wsTestDial(t, wsTestURL(t, e), e.key, 101)
			wsReviewSend(t, c)
			wsReviewRead(t, c, "ws_upgrade_failed")
			l, att := e.callLog(t)
			want := 2
			if disabled {
				want = 1
			}
			if int(hits.Load()) != want || len(att) != want || l.StatusCode != 502 || l.UsageStatus != model.UsageNone || l.CostMicros != 0 {
				t.Fatalf("hits=%d status=%d usage=%s attempts=%s", hits.Load(), l.StatusCode, l.UsageStatus, l.Attempts)
			}
		})
	}
}

func TestWSReviewReleaseAndFirstTurn(t *testing.T) {
	var hits atomic.Int32
	e := newE2EAccounts(t, nativeSpec(wsReviewUpstream(t, &hits, reviewCompleted)))
	if err := e.db.Model(&model.UserGroup{}).Where("is_default=?", true).Updates(map[string]any{"max_concurrency": 1, "key_max_concurrency": 1, "requests_per_minute": 3}).Error; err != nil {
		t.Fatal(err)
	}
	e.profile(t, 0, "magpie")
	url := wsTestURL(t, e)
	// A rejected origin must not keep a connection slot.
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}, "Origin": {"https://unrelated.example"}}})
	if err == nil {
		c.CloseNow()
		t.Fatal("cross-origin upgrade succeeded")
	}
	if resp == nil || resp.StatusCode != 403 {
		t.Fatalf("unexpected origin response %v", resp)
	}
	for i := 0; i < 2; i++ {
		c = wsTestDial(t, url, e.key, 101)
		if i == 0 {
			wsReviewSend(t, c)
			wsReviewRead(t, c, "response.completed")
		}
		c.CloseNow()
		for {
			slots := &e.g.wsConnections
			slots.mu.Lock()
			n := len(slots.active)
			slots.mu.Unlock()
			if n == 0 {
				break
			}
			if ctx.Err() != nil {
				t.Fatal("active socket slots leaked")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	wsTestDial(t, url, e.key, 429)
}

func TestWSReviewHardCaps(t *testing.T) {
	e := newE2EAccounts(t, nativeSpec("http://unused.invalid"))
	// Exercise ceilings without opening hundreds of real sockets.
	for _, tc := range []struct {
		name     string
		limit    int
		identity func(int) (uint, uint)
	}{
		{"key", wsMaxPerKey, func(int) (uint, uint) { return 1, 1 }},
		{"user", wsMaxPerUser, func(i int) (uint, uint) { return uint(i + 1), 1 }},
		{"global", wsMaxConnections, func(i int) (uint, uint) { return uint(i + 1), uint(i + 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i <= tc.limit; i++ {
				key, user := tc.identity(i)
				release, err := e.g.admitWS(&Principal{KeyID: key, UserID: user}, &GroupView{ID: 1})
				if i == tc.limit {
					if err == nil || err.Code != "ws_connection_limit" {
						t.Fatalf("cap %d: %v", i, err)
					}
					break
				}
				if err != nil {
					t.Fatalf("at %d: %v", i, err)
				}
				defer release()
			}
		})
	}
}

func TestWSReviewClientHangup(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		if _, _, err = c.Read(ctx); err != nil {
			t.Error(err)
			return
		}
		if hits.Add(1) == 1 {
			if err = writeWS(ctx, c, []byte(`{"type":"response.created","response":{"id":"resp_hangup"}}`)); err != nil {
				t.Error(err)
				return
			}
			// Hold the upstream open until the downstream client goes away.
			_, _, _ = c.Read(ctx)
			return
		}
		if err = writeWS(ctx, c, []byte(reviewCompleted)); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	e := newE2EAccounts(t, nativeSpec(upstream.URL))
	e.profile(t, 0, "magpie")
	url := wsTestURL(t, e)
	first := wsTestDial(t, url, e.key, 101)
	wsReviewSend(t, first)
	wsReviewRead(t, first, "response.created")
	first.CloseNow()
	l, _ := e.callLog(t)
	if l.StatusCode != 499 || l.UsageStatus != model.UsageUnknown {
		t.Fatalf("status %d usage %s", l.StatusCode, l.UsageStatus)
	}
	second := wsTestDial(t, url, e.key, 101)
	wsReviewSend(t, second)
	wsReviewRead(t, second, "response.completed")
	if hits.Load() != 2 {
		t.Fatalf("healthy upstream attempts %d", hits.Load())
	}
}

func TestWSReviewConcurrentAdmission(t *testing.T) {
	e := newE2EAccounts(t, nativeSpec("http://unused.invalid"))
	// All admitted sockets remain open until every contender has a result.
	const attempts = 32
	group := &GroupView{ID: 1, MaxConcurrency: 3}
	granted := make(chan func(), attempts)
	start := make(chan struct{})
	for i := range attempts {
		go func() {
			<-start
			release, _ := e.g.admitWS(&Principal{KeyID: uint(i + 1), UserID: uint(i + 1)}, group)
			granted <- release
		}()
	}
	close(start)
	var releases []func()
	for range attempts {
		if release := <-granted; release != nil {
			releases = append(releases, release)
		}
	}
	for _, release := range releases {
		release()
	}
	if len(releases) != group.MaxConcurrency {
		t.Fatalf("admitted %d sockets", len(releases))
	}
	slots := &e.g.wsConnections
	slots.mu.Lock()
	defer slots.mu.Unlock()
	if len(slots.active) != 0 {
		t.Fatal("leaked WebSocket counters")
	}
}
