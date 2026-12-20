package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"yzapi/internal/gateway/convert"
	"yzapi/internal/metrics"
	"yzapi/internal/model"
)

// A socket is pinned after upgrade or when starting its HTTP fallback. Each create still
// runs through fresh authentication, ACLs, admission, compliance and billing.
type responseSession struct {
	client, up       *websocket.Conn
	pin              *model.CustomTask
	baseURL, lastID  string
	failed           bool
	mu               sync.Mutex
	activeID         string
	bridge, unstored bool
	cancelHTTP       context.CancelFunc
	httpCancelled    bool
	active           *websocket.Conn // only the reader pump may forward a cancellation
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
			if s.cancelHTTP != nil && (env.ID == "" || env.ID == s.activeID) {
				s.httpCancelled = true
				s.cancelHTTP()
			} else if s.active != nil && (env.ID == "" || env.ID == s.activeID) {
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
			if resp.Body != nil {
				resp.Body.Close()
			}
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

// A fallback is scoped to one model candidate and one immutable snapshot.
// A failed upgrade already consumed a try and selected a key. A paused
// mapping has done neither and must pass normal admission on its first use.
type wsFallback struct {
	up      *Upstream
	keyHash string
}

// tryWS returns false only if no response.create could have been sent.
func (g *Gateway) tryWS(ctx context.Context, r *request, u *Upstream, a attemptRecord, key string, body []byte, cooldown time.Duration, t time.Time, fallbacks *[]wsFallback) bool {
	if r.ws.bridge || (r.ws.up == nil && u.paused(r.mappingModel, "websocket") && u.canBridge(r, r.mappingModel)) {
		return g.bridgeWS(ctx, r, u, a, key, body, cooldown, t)
	}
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
			if (status == 400 || status == 404 || status == 405 || status == 426) && u.canBridge(r, r.mappingModel) {
				u.ObserveCapability(r.mappingModel, "websocket", r.usedKeyIdx, "unknown", status)
				if fallbacks != nil {
					// Release admission before trying the next native route.
					// No response.create has been sent.
					*fallbacks = append(*fallbacks, wsFallback{up: u, keyHash: r.usedKeyHash})
					if len(u.APIKeys) > 1 {
						g.health.abortProbeKey(u.ID, r.usedKeyHash)
					}
					return false
				}
				a.StatusCode, a.LatencyMs, a.Error = 0, 0, ""
				return g.bridgeWS(ctx, r, u, a, key, body, cooldown, time.Now())
			}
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
	u.ObserveCapability(r.mappingModel, "websocket", r.usedKeyIdx, "verified", 101)
	g.forwardWS(ctx, r, u, a, body, cooldown, t, nil)
	return true
}

func (g *Gateway) forwardWS(ctx context.Context, r *request, u *Upstream, a attemptRecord, body []byte, cooldown time.Duration, t time.Time, events *convert.SSEReader) {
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
		s.mu.Lock()
		cancelled := events != nil && s.httpCancelled
		s.mu.Unlock()
		if cancelled {
			rec.StatusCode = 499
			rec.Error = "HTTP generation cancelled"
		} else if client || ctx.Err() != nil {
			rec.StatusCode = 499
			rec.Error = "client disconnected"
			r.wrote = true
		} else {
			g.health.failModel(u.ID, a.Model, rec.StatusCode, cooldown, rec.Error)
		}
		code := "ws_disconnected"
		if cancelled {
			code = "response_cancelled"
		}
		g.fail(r, newErr(rec.StatusCode, code, rec.Error))
	}
	if events == nil && writeImageWS(ctx, s.up, body, r.images) != nil {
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
		var b []byte
		var err error
		if events != nil {
			event, e := events.Next()
			if e == nil && (strings.TrimSpace(event.Data) == "" || event.Event == "ping" || event.Event == "keepalive") {
				continue
			}
			b, err = []byte(event.Data), e
		} else {
			readCtx, cancel := context.WithTimeout(ctx, idle)
			var kind websocket.MessageType
			kind, b, err = s.up.Read(readCtx)
			cancel()
			if kind != websocket.MessageText {
				err = io.ErrUnexpectedEOF
			}
		}
		if err != nil {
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
				if r.streamTask == nil && ((!r.skipSyncBinding && !r.scan.noStore) || r.asyncCreate) {
					var bindErr *GatewayError
					if r.asyncCreate {
						bindErr = g.bindAsyncTask(r, ev.Response)
					} else {
						bindErr = g.bindResource(r, ev.Response)
					}
					if bindErr != nil {
						g.fail(r, bindErr)
						return
					}
				}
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
				if r.streamTask == nil && ((!r.skipSyncBinding && !r.scan.noStore) || r.asyncCreate) {
					var bindErr *GatewayError
					if r.asyncCreate {
						bindErr = g.bindAsyncTask(r, ev.Response)
					} else {
						bindErr = g.bindResource(r, ev.Response)
					}
					if bindErr != nil {
						g.fail(r, bindErr)
						return
					}
				} else if r.asyncCreate && r.streamTask != nil {
					g.trySettleAsyncTask(r.streamTask, ev.Response)
				}
			}
			usage, known := usageFromJSON(r.proto, ev.Response)
			if r.asyncCreate && r.streamTask != nil && r.settleTask == nil {
				rec.UsageStatus = model.UsageNone
			} else {
				setUsage(r, usage, known, true)
			}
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

// A negotiated socket is never replayed. Bridge only inherited, stateless
// generations before their first upstream write. Explicit transport choices,
// warmups, multiplexing and connection-specific continuations stay native.
func (u *Upstream) canBridge(r *request, name string) bool {
	if r.ws == nil || r.ws.up != nil || u.manualFeature(name, "websocket") || r.codexPersistent || (r.requestedEffort == "disabled" && u.subscriptionEffort(name)) || len(r.scan.fileIDs) > 0 || r.scan.hasPrevRespID || r.bound != nil && !r.ws.bridge {
		return false
	}
	if !ResolveResponseFeature(u.ResponsesMode, u.ResponsesFeatures, u.MappingFeatures[name], "websocket", u.ResponseCatalog(name)).Listed {
		return false
	}
	raw := r.ensureRaw()
	return raw["generate"] == nil && raw["stream_id"] == nil && raw["previous_response_id"] == nil
}

func (g *Gateway) bridgeWS(ctx context.Context, r *request, u *Upstream, a attemptRecord, key string, body []byte, cooldown time.Duration, t time.Time) bool {
	s := r.ws
	if !u.canBridge(r, r.mappingModel) {
		g.fail(r, newErr(400, "ws_native_required", "Use full input or reconnect to a native WebSocket route"))
		return true
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		g.fail(r, ErrBadJSON)
		return true
	}
	delete(fields, "type")
	fields["stream"] = json.RawMessage("true")
	wire, err := json.Marshal(fields)
	if err != nil || int64(len(wire)) > g.requestBodyLimit(r) {
		g.fail(r, ErrBodyTooLarge)
		return true
	}
	ctxHTTP, cancel := context.WithCancel(ctx)
	defer cancel()
	s.mu.Lock()
	s.activeID = ""
	s.httpCancelled = false
	s.cancelHTTP = cancel
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.cancelHTTP = nil; s.mu.Unlock() }()
	s.pin = &model.CustomTask{AccountID: u.ID, APIKeyHash: r.usedKeyHash}
	s.baseURL, s.bridge, s.unstored = u.BaseURL, true, r.skipSyncBinding || r.scan.noStore
	resp, err := g.doUpstream(ctxHTTP, &upstreamCall{up: u, apiKey: key, proto: a.Protocol, model: a.Model, body: wire, stream: true, headers: r.r.Header, images: r.images})
	var stream io.Reader
	if err == nil && resp != nil {
		timeout := time.Duration(g.settings.Get().Performance.StreamIdleTimeout) * time.Second
		if timeout <= 0 {
			timeout = 15 * time.Minute
		}
		reader := newIdleReader(resp.Body, timeout, cancel)
		defer reader.Close()
		resp.Body = reader
	}
	if err == nil && resp.StatusCode == 200 {
		ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
		if strings.HasPrefix(ct, "text/event-stream") {
			stream = resp.Body
		} else if strings.HasPrefix(ct, "application/json") {
			// Some relays ignore stream=true. Use the same terminal-event settlement
			// path for an intact single response, without replaying the request.
			const limit = 8 << 20
			data, readErr := readBodyLimited(io.LimitReader(resp.Body, limit+1), resp.ContentLength, limit)
			if len(data) > limit {
				readErr = ErrBodyTooLarge
			}
			if readErr == nil {
				switch status := jsonString(jsonObject(data), "status"); status {
				case "completed", "failed", "incomplete", "cancelled", "canceled":
					frame, encErr := json.Marshal(map[string]any{"type": "response." + status, "response": json.RawMessage(data)})
					if encErr == nil {
						stream = io.MultiReader(strings.NewReader("data: "), bytes.NewReader(frame), strings.NewReader("\n\n"))
					}
				}
			}
		}
	}
	if stream == nil {
		s.failed = true
		code := 502
		if resp != nil && resp.StatusCode >= 400 {
			code = resp.StatusCode
		}
		s.mu.Lock()
		cancelled := s.httpCancelled
		s.mu.Unlock()
		if ctx.Err() != nil || cancelled {
			code = 499
		}
		a.StatusCode, a.LatencyMs, a.UsageStatus, a.Error = code, time.Since(t).Milliseconds(), model.UsageUnknown, "HTTP stream fallback failed"
		if resp != nil && resp.StatusCode >= 400 {
			// A downstream cancellation changes the client status only.
			a.UsageStatus = httpFailureUsage(resp.StatusCode)
		}
		r.log.UpstreamLatencyMs += a.LatencyMs
		r.attempts = append(r.attempts, a)
		failure := "ws_fallback_failed"
		if code == 499 {
			if cancelled {
				failure = "response_cancelled"
			} else {
				r.wrote = true
			}
		} else {
			if resp != nil && resp.StatusCode >= 400 {
				raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				if readErr == nil {
					if usage, known := usageFromJSON(a.Protocol, raw); known && usage.PromptTokens+usage.CompletionTokens > 0 {
						setUsage(r, usage, true, true)
					}
				}
			}
			g.Metrics.UpstreamAttempts.With(metrics.Label("outcome", failureKind(code))).Inc()
			if retryable(code) || code == 401 || code == 403 || code == 402 {
				delay := cooldown
				if resp != nil && code == 429 {
					delay = max(delay, parseRetryAfter(resp.Header.Get("Retry-After")))
				}
				if len(u.APIKeys) > 1 && (code == 429 || code == 401 || code == 402 || code == 403) {
					if code != 429 {
						delay = credentialCooldown
					}
					g.health.failKeyFor(u.ID, r.usedKeyHash, delay, code, a.Error)
				} else {
					g.health.failModel(u.ID, a.Model, code, delay, a.Error)
				}
			}
		}
		g.fail(r, newErr(code, failure, a.Error))
		return true
	}
	g.Metrics.UpstreamAttempts.With(metrics.Label("outcome", "ok")).Inc()
	g.forwardWS(ctx, r, u, a, wire, cooldown, t, convert.NewSSEReader(stream))
	return true
}
