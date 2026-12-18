package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"yzapi/internal/metrics"
	"yzapi/internal/model"
)

// A socket is pinned only after successful upstream upgrade. Each create still
// runs through fresh authentication, ACLs, admission, compliance and billing.
type responseSession struct {
	client, up      *websocket.Conn
	pin             *model.CustomTask
	baseURL, lastID string
	failed          bool
	mu              sync.Mutex
	activeID        string
	active          *websocket.Conn // only the reader pump may forward a cancellation
}

type wsFrame struct {
	body     []byte
	reserved int64
}

func writeWS(ctx context.Context, c *websocket.Conn, b []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return c.Write(ctx, websocket.MessageText, b)
}
func wsError(ctx context.Context, c *websocket.Conn, e *GatewayError) {
	b, _ := json.Marshal(map[string]any{"type": "error", "status": e.Status, "error": e})
	_ = writeWS(ctx, c, b)
}

// Read control frames while generation is in flight so disconnect cancels
// upstream work. A second create waits for the previous terminal event.
func (g *Gateway) readWS(ctx context.Context, s *responseSession, frames chan<- wsFrame) {
	for {
		kind, rd, err := s.client.Reader(ctx)
		if err != nil || kind != websocket.MessageText {
			return
		}
		perf := g.settings.Get().Performance
		limit := int64(perf.NativeBodyKB) * 1024
		if limit <= 0 {
			limit = int64(perf.MaxBodyKB) * 1024
		}
		if limit <= 0 {
			limit = 20 << 20
		}
		limit = min(limit, 128<<20)
		if !g.bodyBudget.acquire(ctx, limit, time.Duration(max(perf.QueueTimeoutSec, 1))*time.Second) {
			wsError(ctx, s.client, ErrMemoryBudget)
			return
		}
		b, err := io.ReadAll(io.LimitReader(rd, limit+1))
		if err != nil || int64(len(b)) > limit {
			g.bodyBudget.release(limit)
			wsError(ctx, s.client, ErrBodyTooLarge)
			return
		}
		n := int64(len(b))
		g.bodyBudget.release(limit - n)
		var env struct {
			Type string `json:"type"`
			ID   string `json:"response_id"`
		}
		if json.Unmarshal(b, &env) != nil || env.Type != "response.create" && env.Type != "response.cancel" {
			g.bodyBudget.release(n)
			wsError(ctx, s.client, newErr(400, "invalid_event", "Expected a response.create event"))
			continue
		}
		if env.Type == "response.cancel" {
			// Re-encode only allowed fields. Never pass an unvalidated client frame.
			out, _ := json.Marshal(struct {
				Type string `json:"type"`
				ID   string `json:"response_id,omitempty"`
			}{env.Type, env.ID})
			s.mu.Lock()
			if s.active != nil && (env.ID == "" || env.ID == s.activeID) {
				err = writeWS(ctx, s.active, out)
			} else {
				wsError(ctx, s.client, newErr(400, "no_active_response", "No active turn"))
			}
			s.mu.Unlock()
			g.bodyBudget.release(n)
			if err != nil {
				return
			}
			continue
		}
		select {
		case frames <- wsFrame{b, n}:
		case <-ctx.Done():
			g.bodyBudget.release(n)
			return
		}
	}
}

func (g *Gateway) HandleResponsesWS(w http.ResponseWriter, r *http.Request) {
	g.handleResponsesWS(w, r, time.Hour)
}

func (g *Gateway) handleResponsesWS(w http.ResponseWriter, r *http.Request, idleTimeout time.Duration) {
	p, e := g.authenticate(r)
	if e != nil {
		writeError(w, false, e)
		return
	}
	grp := resolveGroup(g.snap.get(), p.GroupID)
	if grp == nil {
		writeError(w, false, ErrGroupDisabled)
		return
	}
	release, e := g.admitWS(p, grp)
	if e != nil {
		writeError(w, false, e)
		return
	}
	defer release()
	// Preserve the default same-origin check for browser handshakes.
	client, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}

	client.SetReadLimit(128 << 20)
	s := &responseSession{client: client}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(g.stopCtx, cancel)
	defer stop()
	frames := make(chan wsFrame)
	done := make(chan struct{})
	go func() { defer close(done); defer cancel(); g.readWS(ctx, s, frames) }()
	defer func() {
		cancel()
		client.CloseNow()
		<-done
		if s.up != nil {
			s.up.CloseNow()
		}
	}()
	// Only time out while waiting for a new turn. The reader stays live for
	// cancellation; upstream progress is governed by StreamIdleTimeout.
	idle := time.NewTimer(idleTimeout)
	defer idle.Stop()
	for !s.failed {
		select {
		case <-ctx.Done():
			return
		case <-idle.C:
			return
		case f := <-frames:
			idle.Stop()
			turn := r.Clone(ctx)
			turn.Method = http.MethodPost
			turn.ContentLength = int64(len(f.body))
			turn.Header.Set("Content-Type", "application/json")
			g.handleTextWith(w, turn, model.ProtoOpenAIResponses, func(req *request) {
				req.ws = s
				req.pathStream = true
				req.body = f.body
				req.reserved = f.reserved
			})
			idle.Reset(idleTimeout)
		}
	}
}

// dialWS performs only the HTTP upgrade. No generation payload is sent here.
// A failed upgrade may use the next candidate; once upgraded we never replay.
func (g *Gateway) dialWS(ctx context.Context, r *request, u *Upstream, key string) (status int, retryAfter time.Duration) {
	s := r.ws
	h := http.Header{}
	h.Set("Authorization", "Bearer "+key)
	if u.AuthHeader == "x-api-key" {
		h.Set("x-api-key", key)
	}
	if beta := r.r.Header.Get("OpenAI-Beta"); beta != "" {
		h.Set("OpenAI-Beta", beta)
	}
	dialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	conn, resp, err := websocket.Dial(dialCtx, u.BaseURL+responsesPath, &websocket.DialOptions{HTTPClient: g.clientForProxy(u.ProxyURL), HTTPHeader: h})
	cancel()

	if err != nil {
		if resp != nil {
			return resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After"))
		}
		return 502, 0
	}
	conn.SetReadLimit(32 << 20)
	s.up = conn
	s.baseURL = u.BaseURL
	s.pin = &model.CustomTask{AccountID: u.ID, APIKeyHash: r.usedKeyHash}
	return 0, 0
}

// tryWS returns false only if no response.create could have been sent.
func (g *Gateway) tryWS(ctx context.Context, r *request, u *Upstream, a attemptRecord, key string, body []byte, cooldown time.Duration, t time.Time) bool {
	r.log.AccountID, r.log.AccountName, r.log.Provider = u.ID, u.Name, u.Provider
	r.log.UpstreamModel, r.log.UpstreamProtocol = a.Model, a.Protocol
	if r.ws.up == nil {
		status, retryAfter := g.dialWS(ctx, r, u, key)
		if status != 0 {
			a.LatencyMs = time.Since(t).Milliseconds()
			r.log.UpstreamLatencyMs += a.LatencyMs
			a.StatusCode, a.UsageStatus, a.Error = status, model.UsageNone, "WebSocket upgrade failed"
			if ctx.Err() != nil {
				a.Error = "client disconnected"
				r.log.FailureStage = "ws_upgrade"
				r.attempts = append(r.attempts, a)
				r.wrote = true
				g.fail(r, newErr(499, "client_disconnected", a.Error))
				return true
			}
			r.attempts = append(r.attempts, a)
			g.Metrics.UpstreamAttempts.With(metrics.Label("outcome", failureKind(status))).Inc()
			switch {
			case len(u.APIKeys) > 1 && (status == 401 || status == 402 || status == 403):
				g.health.failKeyFor(u.ID, r.usedKeyHash, credentialCooldown, status, a.Error)
			case status == 429 && retryAfter > 0:
				if len(u.APIKeys) > 1 {
					g.health.failKeyFor(u.ID, r.usedKeyHash, retryAfter, status, a.Error)
				} else {
					g.health.failModelFor(u.ID, a.Model, status, retryAfter, a.Error)
				}
			default:
				g.health.failModel(u.ID, a.Model, status, cooldown, a.Error)
			}
			return false
		}
	}
	g.Metrics.UpstreamAttempts.With(metrics.Label("outcome", "ok")).Inc()
	g.forwardWS(ctx, r, u, a, body, cooldown, t)
	return true
}

func (g *Gateway) forwardWS(ctx context.Context, r *request, u *Upstream, a attemptRecord, body []byte, cooldown time.Duration, t time.Time) {
	s := r.ws
	if g.BodySink != nil && g.BodySink.Enabled() {
		_, limit := g.BodySink.Limits()
		r.capture = &capWriter{w: io.Discard, limit: limit}
	}
	a.UsageStatus = model.UsageUnknown
	r.attempts = append(r.attempts, a)
	rec := &r.attempts[len(r.attempts)-1]
	fail := func(client bool) {
		s.failed = true
		r.log.FailureStage = r.streamFailureStage()
		if rec.StatusCode == 0 {
			rec.LatencyMs = time.Since(t).Milliseconds()
			r.log.UpstreamLatencyMs += rec.LatencyMs
		}
		rec.Error = "Upstream WebSocket disconnected before terminal event"
		rec.StatusCode = 502
		if client || ctx.Err() != nil {
			rec.StatusCode = 499
			rec.Error = "client disconnected"
			r.wrote = true
		} else {
			g.health.failModel(u.ID, a.Model, rec.StatusCode, cooldown, rec.Error)
		}
		g.fail(r, newErr(rec.StatusCode, "ws_disconnected", rec.Error))
	}
	if writeImageWS(ctx, s.up, body, r.images) != nil {
		fail(false)
		return
	}
	s.mu.Lock()
	s.activeID = ""
	s.active = s.up
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.active = nil; s.mu.Unlock() }()
	idle := time.Duration(g.settings.Get().Performance.StreamIdleTimeout) * time.Second
	if idle <= 0 {
		idle = 15 * time.Minute
	}
	for {
		readCtx, cancel := context.WithTimeout(ctx, idle)
		kind, b, err := s.up.Read(readCtx)
		cancel()
		if err != nil || kind != websocket.MessageText {
			fail(false)
			return
		}
		var ev struct {
			Type     string          `json:"type"`
			Response json.RawMessage `json:"response"`
		}
		if json.Unmarshal(b, &ev) != nil {
			fail(false)
			return
		}
		if r.log.FirstEventMs == 0 {
			r.log.FirstEventMs = max(1, time.Since(r.start).Milliseconds())
		}
		terminal := false
		switch ev.Type {
		case "response.created":
			var created struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(ev.Response, &created) == nil && validTaskID(created.ID) {
				s.mu.Lock()
				s.activeID = created.ID
				s.mu.Unlock()
			}
		case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled", "error":
			terminal = true
			var result struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(ev.Response, &result)
			if validTaskID(result.ID) {
				s.lastID = result.ID
				if !r.skipSyncBinding && !r.scan.noStore {
					_ = g.bindResource(r, ev.Response)
				}
			}
			usage, known := usageFromJSON(r.proto, ev.Response)
			setUsage(r, usage, known, true)
			rec.StatusCode = 200
			r.log.Result, r.log.StatusCode = "success", 200
			if ev.Type == "error" || ev.Type == "response.failed" {
				s.failed = true
				rec.StatusCode = 502
				r.log.Result, r.log.StatusCode, r.log.Error = "upstream_error", 502, ev.Type
			}
			rec.LatencyMs = time.Since(t).Milliseconds()
			r.log.UpstreamLatencyMs += rec.LatencyMs
			if rec.StatusCode == 200 {
				g.health.okModel(u.ID, a.Model)
				g.health.okKey(u.ID, r.usedKeyHash)
			}
		}
		if r.capture != nil {
			// One frame per line, bounded by the existing per-turn audit limit.
			_, _ = r.capture.Write(b)
			_, _ = r.capture.Write([]byte{'\n'})
		}
		writeStart := time.Now()
		err = writeWS(ctx, s.client, b)
		r.log.ClientWriteMs += time.Since(writeStart).Milliseconds()
		if err != nil {
			fail(true)
			return
		}
		if r.log.FirstContentMs == 0 && payloadHasContent(r.proto, ev.Type, string(b)) {
			r.log.FirstContentMs = max(1, time.Since(r.start).Milliseconds())
		}
		if terminal {
			r.wrote = true
			g.finish(r)
			return
		}
	}
}
