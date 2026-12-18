package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"yzapi/internal/gateway/convert"
	"yzapi/internal/model"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

func shouldGzipHost(rawURL, patterns string) bool {
	if strings.TrimSpace(patterns) == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, p := range strings.Split(patterns, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if p == "*" || p == host {
			return true
		}
		if strings.HasPrefix(p, "*.") && strings.HasSuffix(host, p[1:]) && len(host) > len(p)-1 {
			return true
		}
	}
	return false
}

func gzipCompress(body []byte) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(len(body) / 3)
	gw := gzipWriterPool.Get().(*gzip.Writer)
	gw.Reset(&buf)
	_, err := gw.Write(body)
	cerr := gw.Close()
	gw.Reset(io.Discard)
	gzipWriterPool.Put(gw)
	if err != nil {
		return nil, err
	}
	if cerr != nil {
		return nil, cerr
	}
	return buf.Bytes(), nil
}

// keepaliveWriter periodically emits SSE comment heartbeats (": keepalive\n\n")
// directly to the underlying http.ResponseWriter while no real stream bytes are
// written, preventing reverse proxies from timing out during long-thinking pauses.
type keepaliveWriter struct {
	mu       sync.Mutex
	w        io.Writer
	flush    func()
	lastSent time.Time
	stop     chan struct{}
	done     chan struct{}
	closed   bool
}

func newKeepaliveWriter(w io.Writer, flush func(), interval time.Duration) *keepaliveWriter {
	kw := &keepaliveWriter{
		w:        w,
		flush:    flush,
		lastSent: time.Now(),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go kw.loop(interval)
	return kw
}

func (k *keepaliveWriter) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.lastSent = time.Now()
	return k.w.Write(p)
}

func (k *keepaliveWriter) Flush() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.closed && k.flush != nil {
		k.flush()
	}
}

func (k *keepaliveWriter) loop(interval time.Duration) {
	defer close(k.done)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-k.stop:
			return
		case <-tick.C:
			k.mu.Lock()
			if !k.closed && time.Since(k.lastSent) >= interval {
				_, _ = k.w.Write([]byte(": keepalive\n\n"))
				if k.flush != nil {
					k.flush()
				}
				k.lastSent = time.Now()
			}
			k.mu.Unlock()
		}
	}
}

func (k *keepaliveWriter) Close() {
	k.mu.Lock()
	if !k.closed {
		k.closed = true
		close(k.stop)
	}
	k.mu.Unlock()
	<-k.done
}

// validGeminiModel checks that a Gemini model identifier is safe to place in a URL path
// segment (no path traversal, slashes, query/fragment injection, or control chars).
func validGeminiModel(m string) bool {
	if m == "" || len(m) > 256 || strings.Contains(m, "..") {
		return false
	}
	for i := 0; i < len(m); i++ {
		c := m[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '-' || c == '_' || c == ':'
		if !ok {
			return false
		}
	}
	return true
}

// protoPath returns the path (and query) appended to an account's base URL for one call.
// Gemini addresses the model in the URL, so it needs the upstream model and stream flag.
func protoPath(proto, upstreamModel string, stream bool) string {
	switch proto {
	case model.ProtoCustomJSON:
		return "/" // never used: custom calls carry their own path (see doUpstream)
	case model.ProtoGemini:
		escaped := url.PathEscape(upstreamModel)
		if stream {
			return "/models/" + escaped + ":streamGenerateContent?alt=sse"
		}
		return "/models/" + escaped + ":generateContent"
	case model.ProtoOpenAIChat:
		return "/chat/completions"
	case model.ProtoOpenAIResponses:
		return "/responses"
	case model.ProtoAnthropicMessages:
		return "/messages"
	case model.ProtoOpenAIEmbeddings:
		return "/embeddings"
	case model.ProtoOpenAIImages:
		return "/images/generations"
	}
	return "/"
}

// upstreamCall is one attempt against one account.
type upstreamCall struct {
	images      *imagePlan
	up          *Upstream
	apiKey      string // overrides up.APIKey when account has multiple pooled keys
	proto       string
	model       string // upstream model name (needed for URL-addressed protocols)
	path        string // request-specific upstream path (custom endpoints, image edits / variations); empty = protocol default
	contentType string // request body media type; empty = application/json
	body        []byte
	stream      bool
	headers     http.Header  // selected client headers to forward
	sent        *atomic.Bool // set once the request has been written to the upstream connection
	async       bool         // creates an asynchronous custom task
}

type attemptRecord struct {
	RequestedEffort string `json:"requested_effort,omitempty"`
	EffectiveEffort string `json:"effective_effort,omitempty"`
	AccountID       uint   `json:"account_id"`
	AccountName     string `json:"account_name"`
	Provider        string `json:"provider"`
	Protocol        string `json:"protocol"`
	Model           string `json:"model"`
	StatusCode      int    `json:"status_code"`
	LatencyMs       int64  `json:"latency_ms"`
	Error           string `json:"error,omitempty"`
	// Per-attempt usage: only the attempt that produced the response carries counts;
	// failed attempts are "none" (rejected before generation) or "unknown".
	UsageStatus          string `json:"usage_status"`
	PromptTokens         int64  `json:"prompt_tokens,omitempty"`
	CompletionTokens     int64  `json:"completion_tokens,omitempty"`
	CachedTokens         int64  `json:"cached_tokens,omitempty"`
	CacheWriteTokens     int64  `json:"cache_write_tokens,omitempty"`
	CacheWriteLongTokens int64  `json:"cache_write_long_tokens,omitempty"`
	CompletionWindow     string `json:"completion_window,omitempty"`
	ServiceTier          string `json:"service_tier,omitempty"`
	CostMicros           int64  `json:"cost_micros,omitempty"` // ledger currency (USD), 1e-6 units
	CostKnown            bool   `json:"cost_known,omitempty"`
}

// doUpstream sends the request and returns the response without reading the body.
func (g *Gateway) doUpstream(ctx context.Context, c *upstreamCall) (*http.Response, error) {
	if c.sent != nil {
		// Once the request is on the wire the upstream may bill it even if we never see
		// a response, so record that moment for usage classification.
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { c.sent.Store(true) }})
	}
	if c.proto == model.ProtoGemini && c.path == "" && !validGeminiModel(c.model) {
		return nil, fmt.Errorf("invalid gemini model name %q", c.model)
	}
	target := c.up.BaseURL + protoPath(c.proto, c.model, c.stream)
	if c.path != "" {
		target = c.up.BaseURL + c.path
	}
	sendBody := c.body
	gzipped := false
	if c.contentType == "" && g.settings != nil {
		perf := g.settings.Get().Performance
		minBytes := perf.UpstreamGzipMinKB * 1024
		if minBytes <= 0 {
			minBytes = 16 * 1024
		}
		if c.images != nil {
			gzipped = c.images.expanded >= int64(minBytes) && shouldGzipHost(target, perf.UpstreamGzipHosts)
		} else if len(sendBody) >= minBytes && shouldGzipHost(target, perf.UpstreamGzipHosts) {
			if gz, gerr := gzipCompress(sendBody); gerr == nil && len(gz) < len(sendBody) {
				sendBody = gz
				gzipped = true
			}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(sendBody))
	if err != nil {
		return nil, err
	}
	if c.contentType != "" {
		req.Header.Set("Content-Type", c.contentType)
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	if gzipped {
		req.Header.Set("Content-Encoding", "gzip")
	}
	req.Header.Set("User-Agent", "yzapi-gateway/1.0")
	req.ContentLength = int64(len(sendBody))
	if c.images != nil {
		if err := c.images.attach(req, sendBody, gzipped); err != nil {
			return nil, err
		}
	}
	apiKey := c.apiKey
	if apiKey == "" {
		apiKey = c.up.APIKey
	}
	if c.proto == model.ProtoGemini {
		// Google validates an Authorization header when present, so send only the
		// API-key header it expects (OpenAI-compatible relays accept it too).
		req.Header.Set("x-goog-api-key", apiKey)
	} else if c.proto == model.ProtoAnthropicMessages {
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		ver := c.headers.Get("anthropic-version")
		if ver == "" {
			ver = "2023-06-01"
		}
		req.Header.Set("anthropic-version", ver)
		if b := c.headers.Get("anthropic-beta"); b != "" {
			req.Header.Set("anthropic-beta", b)
		}
	} else {
		if c.up.AuthHeader == "x-api-key" {
			req.Header.Set("x-api-key", apiKey)
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)
		if b := c.headers.Get("OpenAI-Beta"); b != "" {
			req.Header.Set("OpenAI-Beta", b)
		}
		if c.async {
			// Harmless async-mode switches some task APIs require on creation.
			if v := c.headers.Get("X-DashScope-Async"); v != "" {
				req.Header.Set("X-DashScope-Async", v)
			}
		}
	}
	if c.stream {
		req.Header.Set("Accept", "text/event-stream")
		// Never let an upstream (or a proxy in front of it) gzip an event stream: the
		// compressor batches tokens into blocks, so they arrive late and in bursts. An
		// explicit Accept-Encoding also stops Go's transparent gzip negotiation.
		req.Header.Set("Accept-Encoding", "identity")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	return g.clientForProxy(c.up.ProxyURL).Do(req)
}

// readErrorBody extracts a human-readable message from an upstream error response.
func readErrorBody(resp *http.Response) (string, []byte) {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	var e struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil {
		if e.Error.Message != "" {
			return e.Error.Message, raw
		}
		if e.Message != "" {
			return e.Message, raw
		}
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	if s == "" {
		s = http.StatusText(resp.StatusCode)
	}
	return s, raw
}

// retryable decides whether a failed attempt should move on to the next account.
func retryable(status int) bool {
	switch {
	case status == 401, status == 403, status == 402:
		return true // account-level problem
	case status == 408, status == 429:
		return true
	case status >= 500:
		return true
	case status == 404:
		return true // model not found at this upstream; try another
	}
	return false
}

// idleReader cancels the request when no bytes arrive within the idle timeout.
type idleReader struct {
	r      io.ReadCloser
	timer  *time.Timer
	idle   time.Duration
	cancel context.CancelFunc
	fired  atomic.Bool
}

func newIdleReader(r io.ReadCloser, idle time.Duration, cancel context.CancelFunc) *idleReader {
	ir := &idleReader{r: r, idle: idle, cancel: cancel}
	if idle > 0 {
		ir.timer = time.AfterFunc(idle, func() { ir.fired.Store(true); cancel() })
	}
	return ir
}

func (ir *idleReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if ir.timer != nil && n > 0 {
		ir.timer.Reset(ir.idle)
	}
	if err != nil && ir.fired.Load() {
		return n, errors.New("stream idle timeout")
	}
	return n, err
}

func (ir *idleReader) Close() error {
	if ir.timer != nil {
		ir.timer.Stop()
	}
	return ir.r.Close()
}

// usageFromJSON extracts token usage from a non-streaming response body.
func usageFromJSON(proto string, raw []byte) (u convert.Usage, ok bool) {
	switch proto {
	case model.ProtoGemini:
		var r struct {
			UsageMetadata *convert.GeminiUsage `json:"usageMetadata"`
		}
		if json.Unmarshal(raw, &r) != nil || r.UsageMetadata == nil {
			return u, false
		}
		return geminiUsage(r.UsageMetadata), true
	case model.ProtoAnthropicMessages:
		var r struct {
			Usage convert.AnthropicUsage `json:"usage"`
		}
		if json.Unmarshal(raw, &r) != nil {
			return u, false
		}
		u.PromptTokens = r.Usage.InputTokens + r.Usage.CacheReadInputTokens + r.Usage.CacheCreationInputTokens
		u.CacheWriteTokens = r.Usage.CacheCreationInputTokens
		if r.Usage.ServiceTier != "" {
			u.ServiceTier = r.Usage.ServiceTier
		}
		if r.Usage.CacheCreation != nil {
			if r.Usage.CacheCreation.Ephemeral1hInputTokens > 0 {
				u.CacheWriteLongTokens = r.Usage.CacheCreation.Ephemeral1hInputTokens
			}
			if sum := r.Usage.CacheCreation.Ephemeral5mInputTokens + r.Usage.CacheCreation.Ephemeral1hInputTokens; sum > u.CacheWriteTokens {
				u.CacheWriteTokens = sum
				u.PromptTokens = r.Usage.InputTokens + r.Usage.CacheReadInputTokens + sum
			}
		}
		u.CompletionTokens = r.Usage.OutputTokens
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
		if r.Usage.CacheReadInputTokens > 0 {
			u.PromptTokensDetails = &struct {
				CachedTokens int `json:"cached_tokens"`
			}{CachedTokens: r.Usage.CacheReadInputTokens}
		}
		return u, u.TotalTokens > 0
	case model.ProtoOpenAIResponses:
		var r struct {
			ServiceTier string `json:"service_tier"`
			Usage       *struct {
				InputTokens        int                          `json:"input_tokens"`
				OutputTokens       int                          `json:"output_tokens"`
				TotalTokens        int                          `json:"total_tokens"`
				InputTokensDetails convert.ResponseInputDetails `json:"input_tokens_details"`
			} `json:"usage"`
		}
		if json.Unmarshal(raw, &r) != nil || r.Usage == nil {
			return u, false
		}
		u.PromptTokens, u.CompletionTokens, u.TotalTokens = r.Usage.InputTokens, r.Usage.OutputTokens, r.Usage.TotalTokens
		u.ServiceTier = r.ServiceTier
		r.Usage.InputTokensDetails.ApplyWrites(&u)
		if r.Usage.InputTokensDetails.CachedTokens > 0 {
			u.PromptTokensDetails = &struct {
				CachedTokens int `json:"cached_tokens"`
			}{CachedTokens: r.Usage.InputTokensDetails.CachedTokens}
		}
		return u, true
	case model.ProtoOpenAIImages:
		// Image replies use either the OpenAI chat names (prompt_/completion_tokens with
		// prompt_tokens_details.cached_tokens) or the gpt-image / Responses names
		// (input_/output_tokens with input_tokens_details.cached_tokens). Same alias rule
		// as custom endpoints (OpenAI pair wins, never summed), and the cached count comes
		// from the details block that belongs to the chosen pair, so cached input keeps
		// its own price. A zero total stays "unknown" as it always did for images.
		var r struct {
			Usage *struct {
				PromptTokens        *int `json:"prompt_tokens"`
				CompletionTokens    *int `json:"completion_tokens"`
				InputTokens         *int `json:"input_tokens"`
				OutputTokens        *int `json:"output_tokens"`
				PromptTokensDetails *struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
				InputTokensDetails *struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"input_tokens_details"`
			} `json:"usage"`
		}
		if json.Unmarshal(raw, &r) != nil || r.Usage == nil {
			return u, false
		}
		deref := func(p *int) int {
			if p == nil {
				return 0
			}
			return *p
		}
		cached := 0
		switch {
		case r.Usage.PromptTokens != nil || r.Usage.CompletionTokens != nil:
			u.PromptTokens, u.CompletionTokens = deref(r.Usage.PromptTokens), deref(r.Usage.CompletionTokens)
			if r.Usage.PromptTokensDetails != nil {
				cached = r.Usage.PromptTokensDetails.CachedTokens
			}
		case r.Usage.InputTokens != nil || r.Usage.OutputTokens != nil:
			u.PromptTokens, u.CompletionTokens = deref(r.Usage.InputTokens), deref(r.Usage.OutputTokens)
			if r.Usage.InputTokensDetails != nil {
				cached = r.Usage.InputTokensDetails.CachedTokens
			}
		}
		if cached > 0 {
			u.PromptTokensDetails = &struct {
				CachedTokens int `json:"cached_tokens"`
			}{CachedTokens: cached}
		}
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
		return u, u.TotalTokens > 0
	case model.ProtoCustomJSON:
		// Non-chat APIs report either the OpenAI names (prompt_/completion_tokens) or the
		// Responses / Anthropic names (input_/output_tokens). The two are aliases, never
		// added together: the OpenAI pair wins when any of its fields is present, else the
		// other pair is used. Presence is decided per field (pointers), so an explicit zero
		// is a reported count ("known"), while a usage block with none of the four fields
		// reports nothing. total_tokens is informational only; the counts come from the parts.
		var r struct {
			Usage *struct {
				PromptTokens     *int `json:"prompt_tokens"`
				CompletionTokens *int `json:"completion_tokens"`
				InputTokens      *int `json:"input_tokens"`
				OutputTokens     *int `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(raw, &r) != nil || r.Usage == nil {
			return u, false
		}
		deref := func(p *int) int {
			if p == nil {
				return 0
			}
			return *p
		}
		switch {
		case r.Usage.PromptTokens != nil || r.Usage.CompletionTokens != nil:
			u.PromptTokens, u.CompletionTokens = deref(r.Usage.PromptTokens), deref(r.Usage.CompletionTokens)
		case r.Usage.InputTokens != nil || r.Usage.OutputTokens != nil:
			u.PromptTokens, u.CompletionTokens = deref(r.Usage.InputTokens), deref(r.Usage.OutputTokens)
		default:
			return u, false
		}
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
		return u, true
	default:
		var r struct {
			ServiceTier string         `json:"service_tier"`
			Usage       *convert.Usage `json:"usage"`
		}
		if json.Unmarshal(raw, &r) != nil || r.Usage == nil {
			return u, false
		}
		u = *r.Usage
		u.ServiceTier = r.ServiceTier
		if u.TotalTokens == 0 {
			u.TotalTokens = u.PromptTokens + u.CompletionTokens
		}
		return u, true
	}
}

// passthroughStream copies SSE from upstream to client while sniffing usage.
// dropUsageOnly removes OpenAI usage-only chunks that the client did not ask for.
// It returns convert.ErrIncomplete when the stream ends without its terminal event and
// an upstreamError when the upstream signalled a failure inside the stream.
func passthroughStream(r io.Reader, w io.Writer, flush func(), proto string, dropUsageOnly bool, observe ...func([]byte) error) (convert.Usage, bool, error) {
	var usage convert.Usage
	known := false
	done := false
	var upstreamErr error
	rd := convert.NewSSEReader(r)
	for {
		ev, err := rd.Next()
		if err == io.EOF {
			switch {
			case upstreamErr != nil:
				return usage, known, upstreamErr
			case !done:
				return usage, known, convert.ErrIncomplete
			}
			return usage, known, nil
		}
		if err != nil {
			return usage, known, err
		}
		data := ev.Data
		switch proto {
		case model.ProtoGemini:
			var e struct {
				Candidates []struct {
					FinishReason string `json:"finishReason"`
				} `json:"candidates"`
				UsageMetadata *convert.GeminiUsage `json:"usageMetadata"`
				Error         *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal([]byte(data), &e) == nil {
				if e.Error != nil {
					upstreamErr = &upstreamError{msg: "upstream error event: " + e.Error.Message}
				}
				if e.UsageMetadata != nil {
					usage = geminiUsage(e.UsageMetadata)
					known = true
				}
				for _, c := range e.Candidates {
					if c.FinishReason != "" {
						done = true
					}
				}
			}
		case model.ProtoAnthropicMessages:
			evType := ev.Event
			if evType == "" && strings.HasPrefix(data, "{") {
				var t struct {
					Type string `json:"type"`
				}
				if json.Unmarshal([]byte(data), &t) == nil {
					evType = t.Type
				}
			}
			switch evType {
			case "message_stop":
				done = true
			case "error":
				var e struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				_ = json.Unmarshal([]byte(data), &e)
				upstreamErr = &upstreamError{msg: "upstream error event: " + e.Error.Message}
			}
			if evType == "message_start" || evType == "message_delta" || evType == "error" {
				var e struct {
					Type    string `json:"type"`
					Message *struct {
						Usage convert.AnthropicUsage `json:"usage"`
					} `json:"message"`
					Usage *convert.AnthropicUsage `json:"usage"`
				}
				if json.Unmarshal([]byte(data), &e) == nil {
					if e.Message != nil {
						usage.PromptTokens = e.Message.Usage.InputTokens + e.Message.Usage.CacheReadInputTokens + e.Message.Usage.CacheCreationInputTokens
						usage.CacheWriteTokens = e.Message.Usage.CacheCreationInputTokens
						if e.Message.Usage.CacheCreation != nil && e.Message.Usage.CacheCreation.Ephemeral1hInputTokens > 0 {
							usage.CacheWriteLongTokens = e.Message.Usage.CacheCreation.Ephemeral1hInputTokens
						}
						if e.Message.Usage.ServiceTier != "" {
							usage.ServiceTier = e.Message.Usage.ServiceTier
						}
						if e.Message.Usage.CacheReadInputTokens > 0 {
							usage.PromptTokensDetails = &struct {
								CachedTokens int `json:"cached_tokens"`
							}{CachedTokens: e.Message.Usage.CacheReadInputTokens}
						}
						known = true
					}
					if e.Usage != nil {
						usage.CompletionTokens = e.Usage.OutputTokens
						if e.Usage.ServiceTier != "" {
							usage.ServiceTier = e.Usage.ServiceTier
						}
						if e.Usage.InputTokens > 0 || e.Usage.CacheReadInputTokens > 0 || e.Usage.CacheCreationInputTokens > 0 {
							usage.PromptTokens = e.Usage.InputTokens + e.Usage.CacheReadInputTokens + e.Usage.CacheCreationInputTokens
							usage.CacheWriteTokens = e.Usage.CacheCreationInputTokens
							if e.Usage.CacheCreation != nil && e.Usage.CacheCreation.Ephemeral1hInputTokens > 0 {
								usage.CacheWriteLongTokens = e.Usage.CacheCreation.Ephemeral1hInputTokens
							}
							if e.Usage.CacheReadInputTokens > 0 {
								usage.PromptTokensDetails = &struct {
									CachedTokens int `json:"cached_tokens"`
								}{CachedTokens: e.Usage.CacheReadInputTokens}
							}
						}
						known = true
					}
				}
			}
		case model.ProtoOpenAIResponses:
			evType := ev.Event
			if evType == "" && strings.HasPrefix(data, "{") {
				var t struct {
					Type string `json:"type"`
				}
				if json.Unmarshal([]byte(data), &t) == nil {
					evType = t.Type
				}
			}
			switch evType {
			case "response.completed", "response.incomplete", "response.cancelled", "response.canceled":
				done = true
			case "response.failed", "error":
				var e struct {
					Message  string `json:"message"`
					Response *struct {
						Error *struct {
							Message string `json:"message"`
						} `json:"error"`
					} `json:"response"`
				}
				_ = json.Unmarshal([]byte(data), &e)
				msg := e.Message
				if msg == "" && e.Response != nil && e.Response.Error != nil {
					msg = e.Response.Error.Message
				}
				upstreamErr = &upstreamError{msg: "upstream error event: " + msg}
			}
			if len(observe) > 0 && observe[0] != nil && (evType == "response.created" || evType == "response.queued" || done || evType == "response.failed") {
				var env struct {
					Response json.RawMessage `json:"response"`
				}
				if json.Unmarshal([]byte(data), &env) == nil && len(env.Response) > 0 {
					if err := observe[0](env.Response); err != nil {
						return usage, known, err
					}
				}
			}
			if done || strings.Contains(data, `"usage"`) || strings.Contains(data, `"service_tier"`) {
				var e struct {
					Response *struct {
						ServiceTier string `json:"service_tier"`
						Usage       *struct {
							InputTokens        int                          `json:"input_tokens"`
							OutputTokens       int                          `json:"output_tokens"`
							TotalTokens        int                          `json:"total_tokens"`
							InputTokensDetails convert.ResponseInputDetails `json:"input_tokens_details"`
						} `json:"usage"`
					} `json:"response"`
				}
				if json.Unmarshal([]byte(data), &e) == nil && e.Response != nil {
					if e.Response.ServiceTier != "" {
						usage.ServiceTier = e.Response.ServiceTier
					}
					if e.Response.Usage != nil {
						usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens = e.Response.Usage.InputTokens, e.Response.Usage.OutputTokens, e.Response.Usage.TotalTokens
						e.Response.Usage.InputTokensDetails.ApplyWrites(&usage)
						if e.Response.Usage.InputTokensDetails.CachedTokens > 0 {
							usage.PromptTokensDetails = &struct {
								CachedTokens int `json:"cached_tokens"`
							}{CachedTokens: e.Response.Usage.InputTokensDetails.CachedTokens}
						}
						known = true
					}
				}
			}
		default: // openai chat
			if data == "[DONE]" {
				done = true
			} else if strings.HasPrefix(data, "{") && strings.Contains(data, `"error"`) {
				var e struct {
					Error *struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				if json.Unmarshal([]byte(data), &e) == nil && e.Error != nil {
					upstreamErr = &upstreamError{msg: "upstream error event: " + e.Error.Message}
				}
			}
			if data != "[DONE]" && (strings.Contains(data, `"usage"`) || strings.Contains(data, `"service_tier"`)) {
				var e struct {
					ServiceTier string            `json:"service_tier"`
					Choices     []json.RawMessage `json:"choices"`
					Usage       *convert.Usage    `json:"usage"`
				}
				if json.Unmarshal([]byte(data), &e) == nil {
					if e.ServiceTier != "" {
						usage.ServiceTier = e.ServiceTier
					}
					if e.Usage != nil {
						prevTier := usage.ServiceTier
						usage = *e.Usage
						if e.ServiceTier != "" {
							usage.ServiceTier = e.ServiceTier
						} else if prevTier != "" {
							usage.ServiceTier = prevTier
						}
						if usage.TotalTokens == 0 {
							usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
						}
						known = true
						if dropUsageOnly && len(e.Choices) == 0 {
							continue
						}
					}
				}
			}
		}
		if err := convert.WriteSSE(w, ev.Event, data); err != nil {
			return usage, known, err
		}
		flush()
	}
}

// geminiUsage folds Gemini usageMetadata into the OpenAI usage shape (thoughts count as output).
func geminiUsage(g *convert.GeminiUsage) convert.Usage {
	u := convert.Usage{PromptTokens: g.PromptTokenCount, CompletionTokens: g.CandidatesTokenCount + g.ThoughtsTokenCount, TotalTokens: g.TotalTokenCount}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	if g.CachedContentTokenCount > 0 {
		u.PromptTokensDetails = &struct {
			CachedTokens int `json:"cached_tokens"`
		}{CachedTokens: g.CachedContentTokenCount}
	}
	return u
}

// upstreamError marks a failure the upstream reported inside an otherwise-200 stream.
type upstreamError struct{ msg string }

func (e *upstreamError) Error() string { return e.msg }

func (u *Upstream) mapModel(reqModel string) string {
	if m, ok := u.Mappings[reqModel]; ok && m != "" {
		return m
	}
	return reqModel
}

func fmtErr(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprint(err)
}

const (
	ssePeekMaxBytes   = 64 << 10
	ssePeekHeaderWait = time.Second
)

// isCompleteSSEPayload reports whether a trimmed SSE data payload is complete enough to
// commit and forward to the client (rejecting empty payloads and truncated JSON fragments).
func isCompleteSSEPayload(payload []byte) bool {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 {
		return false
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		return true
	}
	if payload[0] == '{' || payload[0] == '[' {
		return json.Valid(payload)
	}
	return true
}

// hasRealSSELine reports whether b contains a complete, forwardable first SSE event
// (or a complete raw JSON body), ignoring blank lines, ":" keepalive comments, metadata-only
// headers (e.g. bare "event: message\n"), empty "data:" lines, and truncated JSON fragments
// such as `data: {"id":` before EOF.
func hasRealSSELine(b []byte) bool {
	trimmedAll := bytes.TrimSpace(b)
	if len(trimmedAll) > 0 && (trimmedAll[0] == '{' || trimmedAll[0] == '[') && json.Valid(trimmedAll) {
		return true
	}
	var dataLines [][]byte
	for len(b) > 0 {
		idx := bytes.IndexByte(b, '\n')
		if idx < 0 {
			// Incomplete trailing line (no newline yet): only accept if it is already a
			// self-contained complete JSON SSE data payload.
			line := bytes.TrimSpace(b)
			if bytes.HasPrefix(line, []byte("data:")) {
				p := bytes.TrimSpace(line[5:])
				if len(p) > 0 && (p[0] == '{' || p[0] == '[') && json.Valid(p) {
					return true
				}
			}
			break
		}
		line := bytes.TrimSuffix(b[:idx], []byte("\r"))
		b = b[idx+1:]
		if len(bytes.TrimSpace(line)) == 0 {
			if len(dataLines) > 0 {
				if isCompleteSSEPayload(bytes.Join(dataLines, []byte("\n"))) {
					return true
				}
				dataLines = nil
			}
			continue
		}
		if line[0] == ':' {
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			p := line[5:]
			if len(p) > 0 && p[0] == ' ' {
				p = p[1:]
			}
			dataLines = append(dataLines, p)
			// Fast path for standard single-line SSE JSON or [DONE]: commit immediately
			// on the first complete line without waiting for a second read.
			if len(dataLines) == 1 {
				tp := bytes.TrimSpace(p)
				if bytes.Equal(tp, []byte("[DONE]")) || (len(tp) > 0 && (tp[0] == '{' || tp[0] == '[') && json.Valid(tp)) {
					return true
				}
			}
		}
	}
	return false
}

type peekReadRes struct {
	data []byte
	err  error
}

// peekContinuation replays one in-flight read started by peekFirstSSE and then reads
// directly from the underlying body.
type peekContinuation struct {
	pending <-chan peekReadRes
	buf     []byte
	err     error
	body    io.ReadCloser
}

func (p *peekContinuation) Read(dst []byte) (int, error) {
	if p.pending != nil {
		res := <-p.pending
		p.pending = nil
		p.buf = res.data
		p.err = res.err
	}
	if len(p.buf) > 0 {
		n := copy(dst, p.buf)
		p.buf = p.buf[n:]
		if len(p.buf) == 0 && p.err != nil {
			err := p.err
			p.err = nil
			return n, err
		}
		return n, nil
	}
	if p.err != nil {
		err := p.err
		p.err = nil
		return 0, err
	}
	return p.body.Read(dst)
}

func (p *peekContinuation) Close() error {
	return p.body.Close()
}

// peekFirstSSE reads from body until a real SSE event line arrives (skipping blank lines
// and ":" keepalive comments). If the stream ends or errors before any real SSE event,
// it returns a non-nil error so the caller can fail over to another account.
// If the upstream is slow to emit the first event (e.g. long-thinking models), it commits
// early after ssePeekHeaderWait (when shorter than idleWait) without cancelling the stream
// so reverse proxies do not time out waiting for HTTP response headers.
func peekFirstSSE(ctx context.Context, body io.ReadCloser, idleWait time.Duration, cancel context.CancelFunc) ([]byte, io.ReadCloser, error) {
	var acc []byte
	hardTimeout := false
	wait := ssePeekHeaderWait
	if idleWait > 0 && idleWait <= ssePeekHeaderWait {
		wait = idleWait
		hardTimeout = true
	}
	deadline := time.Now().Add(wait)

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if hardTimeout {
				cancel()
				return nil, body, context.DeadlineExceeded
			}
			return acc, body, nil
		}
		ch := make(chan peekReadRes, 1)
		go func() {
			tmp := make([]byte, 4096)
			n, err := body.Read(tmp)
			ch <- peekReadRes{data: tmp[:n], err: err}
		}()

		timer := time.NewTimer(remaining)
		select {
		case res := <-ch:
			timer.Stop()
			if len(res.data) > 0 {
				acc = append(acc, res.data...)
			}
			if hasRealSSELine(acc) {
				if res.err != nil {
					// Keep the real event bytes and surface the trailing read error to relay.
					doneCh := make(chan peekReadRes, 1)
					doneCh <- peekReadRes{err: res.err}
					return acc, &peekContinuation{pending: doneCh, body: body}, nil
				}
				return acc, body, nil
			}
			if res.err != nil {
				return nil, body, res.err
			}
			if len(acc) >= ssePeekMaxBytes {
				return acc, body, nil
			}
		case <-timer.C:
			if hardTimeout {
				cancel()
				return nil, body, context.DeadlineExceeded
			}
			// Soft commit-early: hand the single in-flight read over to relay without dropping bytes.
			return acc, &peekContinuation{pending: ch, body: body}, nil
		case <-ctx.Done():
			timer.Stop()
			cancel()
			return nil, body, ctx.Err()
		}
	}
}
