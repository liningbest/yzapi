package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"yzapi/internal/gateway/convert"
	"yzapi/internal/metrics"
	"yzapi/internal/model"
	"yzapi/internal/provider"
)

// request carries per-request state through the pipeline.
type request struct {
	id        string
	proto     string // client wire protocol
	apiType   string
	anthropic bool // error format
	w         http.ResponseWriter
	r         *http.Request
	principal *Principal
	group     *GroupView
	snap      *Snapshot

	raw                   map[string]json.RawMessage
	scan                  jsonScan
	body                  []byte
	auditBody             []byte
	images                *imagePlan
	localMode             string
	sampledFrames         int
	localParent           *localConversation
	localInput            []localMessage
	imageWeight           int64
	expandedBytes         int64
	model                 string
	pathModel             string // model taken from the URL (Gemini); overrides the body
	pathStream            bool   // streaming decided by the URL (Gemini streamGenerateContent)
	nativeOnly, longCache bool
	legacyPrevious        bool
	codexPersistent       bool
	requestedEffort       string
	convertedEffort       string
	nativeEffort          string // after group limits, for native audit only
	updatedEfforts        []string
	ws                    *responseSession
	skipSyncBinding       bool
	mappingModel          string
	serverVideo           bool // bound to the restricted staging protocol
	serverReadTool        bool // explicit server execution on a full Files upload
	upload                uploadInfo
	window                string
	bound                 *model.CustomTask
	streamTask            *model.CustomTask
	endpointPath          string         // custom JSON endpoint: client path under /v1, e.g. "/systemone"
	imagePath             string         // images: "/images/generations" | "/images/edits" | "/images/variations"
	form                  *multipartBody // set when the client sent multipart/form-data (image edits / variations, async task creation)
	asyncCreate           bool           // POST to an asynchronous custom endpoint: creates an upstream task
	stream                bool
	includeUsage          bool
	text                  string
	msgCount              int
	textReady             bool

	start    time.Time
	log      *model.CallLog
	attempts []attemptRecord
	wrote    bool
	capture  *capWriter
	reserved int64 // body memory reserved from the budget

	factor       float64     // price coefficient frozen for this call (set in prepare)
	limits       quotaLimits // monthly caps & operation money guards applying to the caller
	skipUnpriced bool        // a candidate account was skipped for lacking a price
	usedKeyIdx   int         // index of pooled API key selected for the winning attempt
	usedKeyHash  string      // stable hash of pooled API key selected for the winning attempt
	// settleTask is an async task whose creation answer was already terminal: its charge
	// is this request's log, and it is marked billed once that log is durable.
	settleTask *model.CustomTask
	priced     bool // the attempts and the bill were priced already (priceCreationCharge)
}

func (g *Gateway) newRequest(w http.ResponseWriter, r *http.Request, proto string) *request {
	req := &request{
		id: uuid.NewString(), proto: proto, apiType: provider.ProtocolType(proto),
		anthropic: proto == model.ProtoAnthropicMessages, w: w, r: r, start: time.Now(),
	}
	req.log = &model.CallLog{RequestID: req.id, APIType: req.apiType, ClientProtocol: proto, ClientIP: g.clientIP(r), CreatedAt: req.start,
		Client: DetectClient(r.Header), UserAgent: truncate(r.Header.Get("User-Agent"), 200)}
	w.Header().Set("X-Request-Id", req.id)
	return req
}

func (g *Gateway) clientIP(r *http.Request) string {
	if g.trustedProxies != nil && g.trustedProxies.Contains(r.RemoteAddr) {
		if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
			if i := strings.IndexByte(xf, ','); i > 0 {
				return strings.TrimSpace(xf[:i])
			}
			return strings.TrimSpace(xf)
		}
		if xr := r.Header.Get("X-Real-Ip"); xr != "" {
			return strings.TrimSpace(xr)
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (g *Gateway) fail(req *request, e *GatewayError) {
	// Preserve diagnostics in the admin log without putting provider, URL or
	// transport details into gateway-generated public errors.
	clientError := e
	if g.settings.Get().Operation.PublicMode {
		switch e.Code {
		case "upstream_failed", "upstream_rejected", "upstream_read_failed", "server_video_failed", "conversion_failed":
			clientError = newErr(e.Status, e.Code, publicUpstreamMessage)
		}
	}
	if req.ws != nil {
		wsError(req.r.Context(), req.ws.client, clientError)
		req.wrote = true
	}
	if !req.wrote {
		proto := req.proto
		if req.isFile() && req.anthropic {
			proto = model.ProtoAnthropicMessages
		}
		writeErrorProto(req.w, proto, clientError)
		req.wrote = true
	}
	req.log.StatusCode = e.Status
	req.log.Error = e.Message
	if e == ErrBadJSON {
		req.log.FailureStage = "parse_json"
	}
	switch {
	case e == ErrContentBlocked:
		req.log.Result = "blocked"
	case e.Status == 429:
		req.log.Result = "rate_limited"
	case e.Status >= 500:
		req.log.Result = "upstream_error"
	default:
		req.log.Result = "client_error"
	}
	g.finish(req)
}

func (g *Gateway) releaseBudget(req *request) {
	if req.images != nil {
		req.images.release()
		req.images = nil
	}
	if req.imageWeight > 0 {
		g.images.releaseWeight(req.imageWeight)
		req.imageWeight = 0
	}
	if req.reserved > 0 {
		g.bodyBudget.release(req.reserved)
		req.reserved = 0
	}
}

func (g *Gateway) finish(req *request) {
	g.releaseBudget(req)
	l := req.log
	l.LatencyMs = time.Since(req.start).Milliseconds()
	// Request-level usage is always derived from the per-attempt records, whatever path
	// led here: retries keep their consumption, error bodies keep their tokens and any
	// attempt whose consumption is undeterminable taints the whole request.
	l.UsageStatus, l.PromptTokens, l.CompletionTokens = usageFromAttempts(req.attempts)
	l.TotalTokens = l.PromptTokens + l.CompletionTokens
	l.TokensKnown = l.UsageStatus == model.UsageConfirmed
	if l.UsageStatus == model.UsagePartial || l.UsageStatus == model.UsageUnknown {
		l.EstPromptTokens = req.inputSize() / 4
	}
	g.Metrics.Requests.With(metrics.Label("result", l.Result) + "," + metrics.Label("api_type", l.APIType)).Inc()
	g.Metrics.Latency.Observe(float64(l.LatencyMs) / 1000)
	if l.TotalTokens > 0 {
		g.Metrics.Tokens.With(metrics.Label("kind", "prompt")).Add(l.PromptTokens)
		g.Metrics.Tokens.With(metrics.Label("kind", "completion")).Add(l.CompletionTokens)
		g.Metrics.Tokens.With(metrics.Label("kind", "cached")).Add(l.CachedTokens)
	}
	if !req.priced { // an async task settled at creation was priced with its task row
		g.priceAttempts(req)
		applyBill(l, req.factor)
	}
	if len(req.attempts) > 0 {
		b, _ := json.Marshal(req.attempts)
		l.Attempts = model.JSON(b)
	}
	if req.principal != nil {
		l.UserID, l.Username, l.APIKeyID, l.APIKeyName = req.principal.UserID, req.principal.Username, req.principal.KeyID, req.principal.KeyName
	}
	if req.group != nil {
		l.GroupID, l.GroupName = req.group.ID, req.group.Name
	}
	if req.group != nil {
		g.quota.add(req.group.ID, l.UserID, l.TotalTokens, l.BillMicros)
	}
	if l.BillMicros > 0 && l.UserID > 0 {
		op := g.settings.Get().Operation
		if op.BalanceEnabled {
			l.PrepaidDebit = true
			g.balance.debit(l.UserID, l.RequestID, l.BillMicros)
		}
		if op.PublicMode || op.BalanceEnabled || op.Window5hMoneyMicros > 0 || op.Window24hMoneyMicros > 0 {
			g.windows.add(l.UserID, l.BillMicros)
		}
	}
	if l.TotalTokens > 0 && req.group != nil {
		g.rates.addTokens("g:"+strconv.FormatUint(uint64(req.group.ID), 10), l.TotalTokens)
	}
	if l.TotalTokens > 0 && req.principal != nil {
		g.rates.addTokens("k:"+strconv.FormatUint(uint64(req.principal.KeyID), 10), l.TotalTokens)
	}
	if g.logs.RecordDurable(l) && req.settleTask != nil {
		g.markCreationSettled(req.settleTask)
	}
	if !req.isFile() && g.BodySink != nil && g.BodySink.Enabled() {
		reqLimit, _ := g.BodySink.Limits()
		rb, rt := req.body, false
		if req.auditBody != nil {
			rb = req.auditBody
		}
		if len(rb) > reqLimit {
			rb, rt = rb[:reqLimit], true
		}
		var resp []byte
		respTrunc := false
		if req.capture != nil {
			resp, respTrunc = req.capture.buf, req.capture.truncated
		}
		g.BodySink.Record(l, rb, resp, rt, respTrunc)
	}
}

// timedWriter accumulates the wall time spent inside Write calls to the client.
type timedWriter struct {
	w     io.Writer
	spent time.Duration
}

func (t *timedWriter) Write(p []byte) (int, error) {
	s := time.Now()
	n, err := t.w.Write(p)
	t.spent += time.Since(s)
	return n, err
}

// capWriter passes writes through while keeping a bounded copy.
type capWriter struct {
	w         io.Writer
	buf       []byte
	limit     int
	truncated bool
}

func (c *capWriter) Write(p []byte) (int, error) {
	if room := c.limit - len(c.buf); room > 0 {
		if len(p) <= room {
			c.buf = append(c.buf, p...)
		} else {
			c.buf = append(c.buf, p[:room]...)
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return c.w.Write(p)
}

// authenticate resolves the API key from Authorization or x-api-key.
func (g *Gateway) authenticate(r *http.Request) (*Principal, *GatewayError) {
	key := ""
	if a := r.Header.Get("Authorization"); a != "" {
		if strings.HasPrefix(strings.ToLower(a), "bearer ") {
			key = strings.TrimSpace(a[7:])
		}
	}
	if key == "" {
		key = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	if key == "" {
		key = strings.TrimSpace(r.Header.Get("api-key")) // Azure-style clients
	}
	if key == "" {
		key = strings.TrimSpace(r.Header.Get("x-goog-api-key")) // Gemini SDKs / Gemini CLI
	}
	if key == "" {
		key = strings.TrimSpace(r.URL.Query().Get("key")) // Gemini REST style ?key=
	}
	if key == "" || !strings.HasPrefix(key, "sk-") {
		return nil, ErrUnauthorized
	}
	p := g.keys.lookup(key)
	if p == nil {
		return nil, ErrUnauthorized
	}
	if !p.KeyEnabled {
		return nil, ErrKeyDisabled
	}
	if p.KeyExpired {
		return nil, ErrKeyExpired
	}
	if !p.UserEnabled {
		return nil, ErrUserDisabled
	}
	if p.UserExpired {
		return nil, ErrUserExpired
	}
	return p, nil
}

// prepare runs the shared front half of the pipeline: auth, body, model, authorization, quota.
// resolveGroup returns the caller's effective enabled group, or nil when access must be
// refused. Only unassigned users (groupID == 0 or unknown id) fall back to DefaultGroup;
// a user explicitly assigned to a disabled group never silently inherits DefaultGroup.
func resolveGroup(snap *Snapshot, groupID uint) *GroupView {
	if groupID != 0 {
		if grp, ok := snap.Groups[groupID]; ok {
			if !grp.Enabled {
				return nil
			}
			return grp
		}
	}
	if snap.DefaultGroup != nil && snap.DefaultGroup.Enabled {
		return snap.DefaultGroup
	}
	return nil
}

func (g *Gateway) prepare(req *request) *GatewayError {
	if req.proto == model.ProtoOpenAIResponses && req.r.Header.Get("X-YZ-Mode") == "local_frames" {
		req.auditBody = []byte(`{"media":"local_frames"}`)
	}
	p, e := g.authenticate(req.r)
	if e != nil {
		return e
	}
	req.principal = p
	req.snap = g.snap.get()
	grp := resolveGroup(req.snap, p.GroupID)
	if grp == nil {
		return ErrGroupDisabled
	}
	req.group = grp
	g.activeUsers.touch(p.UserID)
	g.keys.touch(p.KeyID)

	if req.ws == nil {
		if e := g.readBody(req); e != nil {
			return e
		}
	}
	body := req.body
	if req.isFile() {
		if e := validateUpload(body, req.r.Header.Get("Content-Type"), &req.upload); e != nil {
			return e
		}
		req.form = &multipartBody{outContentType: req.r.Header.Get("Content-Type")}
		if req.upload.imageType != "" && req.anthropic {
			req.upload.local = true
		}
		req.model = strings.TrimSpace(req.r.Header.Get("X-YZ-Model"))
		if req.model == "" {
			req.model = g.fileModel(req)
			if req.model == "" && !req.upload.local && req.upload.imageType != "" {
				req.upload.local = true
				req.model = g.fileModel(req)
			}
			if req.model == "" {
				return newErr(400, "file_model_required", "Set X-YZ-Model to an authorized Responses model")
			}
		}
		req.raw = map[string]json.RawMessage{}
	} else if (req.proto == model.ProtoOpenAIImages || req.asyncCreate) && isMultipart(req.r.Header.Get("Content-Type")) {
		// Image edits / variations upload files: parse the form, take "model" from it and
		// keep every part (files included) for verbatim re-encoding toward the upstream.
		f, err := parseMultipart(body, req.r.Header.Get("Content-Type"))
		if err != nil {
			return newErr(400, "invalid_body", "Could not parse multipart form: "+err.Error())
		}
		req.form = f
		req.model = f.field("model")
		mb, _ := json.Marshal(req.model)
		req.raw = map[string]json.RawMessage{"model": mb}
	} else {
		scan, err := scanJSONFields(body, req.proto == model.ProtoOpenAIResponses || req.proto == model.ProtoOpenAIChat)
		if err != nil {
			if errors.Is(err, errDuplicateKey) {
				return ErrDuplicateJSONKey
			}
			return ErrBadJSON
		}
		req.scan = scan
		req.model = scan.model
		req.stream = scan.stream
		req.includeUsage = scan.includeUsage
	}
	if req.pathModel != "" {
		req.model = req.pathModel
	}
	req.model = strings.TrimSpace(req.model)
	if req.model == "" {
		return newErr(400, "missing_model", "The 'model' field is required")
	}
	if req.pathStream {
		req.stream = true
	}
	if req.proto == model.ProtoGemini {
		req.includeUsage = true // usageMetadata is always part of a Gemini stream
	}
	req.log.Stream = req.stream

	// Clients send many spellings of the same model; resolve to the configured name
	// (or to a pass-through account) before authorisation so allow-lists see one name.
	canonical, mt, st := req.snap.ResolveDetail(req.model, req.apiType)
	switch st {
	case ResolveAmbiguous:
		return newErr(400, "model_ambiguous", "Model '"+req.model+"' matches more than one configured model; use the exact configured name")
	case ResolveUnknown:
		return ErrModelNotFound
	}
	req.model = canonical
	req.log.RequestModel = req.model
	if mt != req.apiType {
		return newErr(400, "model_type_mismatch", "Model '"+req.model+"' is a "+mt+" model and cannot be used with this endpoint")
	}
	if grp.Allowed != nil && !grp.Allowed[req.model] {
		// group names and virtual model are allowed if they are inside an authorized model group
		if mg := req.snap.GroupByName(req.model); mg != nil && grp.ModelGroupNames[mg.Name] {
			// ok
		} else {
			return ErrModelNotAllowed
		}
	}
	if p.KeyModels != nil && !p.KeyModels[req.model] {
		return ErrKeyModelDenied
	}
	req.factor = EffectiveFactor(p.UserFactor, grp.BillingFactor)
	op := g.settings.Get().Operation
	req.limits = quotaLimits{
		GroupTokens: grp.TokenQuota, GroupMoney: grp.MoneyQuota, UserTokens: p.UserTokenQuota, UserMoney: p.UserMoneyQuota,
		EnforcesMoney: op.BalanceEnabled || op.Window5hMoneyMicros > 0 || op.Window24hMoneyMicros > 0,
	}
	if e := g.quota.check(grp.ID, p.UserID, req.limits); e != nil {
		return e
	}
	if op.BalanceEnabled || op.Window5hMoneyMicros > 0 || op.Window24hMoneyMicros > 0 {
		if op.BalanceEnabled {
			if e := g.balance.check(p.UserID); e != nil {
				return e
			}
		}
		if op.Window5hMoneyMicros > 0 || op.Window24hMoneyMicros > 0 {
			if e := g.windows.check(p.UserID, op.Window5hMoneyMicros, op.Window24hMoneyMicros); e != nil {
				return e
			}
		}
	}
	if e := g.rates.admitPair(
		"k:"+strconv.FormatUint(uint64(p.KeyID), 10), p.KeyRPM, p.KeyTPM,
		"g:"+strconv.FormatUint(uint64(grp.ID), 10), grp.RequestsPerMinute, grp.TokensPerMinute,
	); e != nil {
		req.w.Header().Set("Retry-After", "5")
		return e
	}
	if req.isFile() && !req.upload.local && req.upload.imageType != "" && !req.hasNativeFileRoute() {
		req.upload.local = true
	}
	if req.proto == model.ProtoOpenAIResponses && !req.isFile() {
		if e := g.prepareLocal(req); e != nil {
			return e
		}
	}
	if req.scan.hasImageRef {
		if e := g.expandImages(req); e != nil {
			if e.Status == 503 {
				req.w.Header().Set("Retry-After", "1")
			}
			return e
		}
	}
	if req.proto == model.ProtoOpenAIChat {
		req.log.RequestedEffort = logEffort(req.readEffort())
	} else if req.proto == model.ProtoAnthropicMessages || req.proto == model.ProtoGemini {
		req.log.RequestedEffort = req.nativeLogEffort()
		req.nativeEffort = req.log.RequestedEffort
	}
	if e := g.prepareNative(req); e != nil {
		return e
	}
	if e := enforceReasoningEffort(req); e != nil {
		return e
	}
	if req.group.MaxReasoningEffort != "" && (req.proto == model.ProtoAnthropicMessages || req.proto == model.ProtoGemini) {
		req.nativeEffort = req.nativeLogEffort()
	} else if req.proto == model.ProtoOpenAIChat || req.group.MaxReasoningEffort != "" {
		req.requestedEffort = req.readEffort()
	}
	if req.proto == model.ProtoOpenAIResponses && req.scan.configUpdate {
		return req.checkEffortUpdates()
	}
	return nil
}

func (g *Gateway) requestBodyLimit(req *request) int64 {
	perf := g.settings.Get().Performance
	limit := int64(perf.MaxBodyKB) * 1024
	if req.proto == model.ProtoOpenAIResponses && perf.NativeBodyKB > 0 {
		limit = int64(perf.NativeBodyKB) * 1024
	}
	if limit <= 0 {
		limit = 20 << 20
	}
	if req.proto == model.ProtoOpenAIResponses {
		limit = min(limit, 128<<20)
	}
	return limit
}

// readBody enforces the request cap and gateway memory budget.
func (g *Gateway) readBody(req *request) *GatewayError {
	limit := g.requestBodyLimit(req)
	queueTimeout := time.Duration(max(g.settings.Get().Performance.QueueTimeoutSec, 1)) * time.Second
	if req.r.ContentLength > limit {
		return ErrBodyTooLarge
	}
	// Reserve memory for the body before reading it so a burst of large uploads cannot
	// exhaust the process; unknown lengths reserve the per-request cap and shrink to the
	// actual read size immediately after reading.
	reserve := req.r.ContentLength
	if reserve <= 0 || reserve > limit {
		reserve = limit
	}
	if req.isFile() && req.anthropic && req.r.ContentLength > 0 {
		// Reserve against both limits before allocating the upload buffer.
		if !g.images.reserveWeight(reserve) {
			req.w.Header().Set("Retry-After", "1")
			return ErrMemoryBudget
		}
		req.imageWeight = reserve
	} else {
		if !g.bodyBudget.acquire(req.r.Context(), reserve, queueTimeout) {
			return ErrMemoryBudget
		}
		req.reserved = reserve
	}
	readStart := time.Now()
	var reader io.Reader = http.MaxBytesReader(req.w, req.r.Body, limit)
	var idle *uploadReader
	if req.isFile() && req.anthropic {
		idle = &uploadReader{Reader: reader, controller: http.NewResponseController(req.w), idle: 10 * time.Second}
		reader = idle
	}
	body, err := readBodyLimited(reader, req.r.ContentLength, limit)
	if idle != nil && idle.active {
		if !idle.timedOut {
			_ = idle.controller.SetReadDeadline(time.Time{})
		} else {
			req.log.BodyReadMs = time.Since(readStart).Milliseconds()
			req.log.FailureStage = "upload"
			req.w.Header().Set("Connection", "close")
			msg := fmt.Sprintf("Image upload stalled: received %d bytes", idle.received)
			if req.r.ContentLength >= 0 {
				msg += fmt.Sprintf(", expected %d", req.r.ContentLength)
			}
			return newErr(408, "upload_timeout", msg)
		}
	}
	req.log.BodyReadMs = time.Since(readStart).Milliseconds()
	if err != nil {
		req.log.FailureStage = "upload"
		if errors.Is(err, io.ErrUnexpectedEOF) {
			msg := fmt.Sprintf("Incomplete request body: received %d bytes", len(body))
			if req.r.ContentLength >= 0 {
				msg += fmt.Sprintf(", expected %d", req.r.ContentLength)
			}
			if req.r.Context().Err() == context.Canceled {
				return newErr(499, "incomplete_body", msg)
			}
			return newErr(400, "incomplete_body", msg)
		}
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return ErrBodyTooLarge
		}
		if errors.Is(err, context.Canceled) || req.r.Context().Err() == context.Canceled {
			return ErrClientDisconnected
		}
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || req.r.Context().Err() == context.DeadlineExceeded || (errors.As(err, &ne) && ne.Timeout()) {
			return ErrRequestTimeout
		}
		return newErr(400, "invalid_body", "Could not read request body")
	}
	actual := int64(len(body))
	if req.reserved > actual {
		g.bodyBudget.release(req.reserved - actual)
		req.reserved = actual
	}
	req.body = body
	return nil
}

// readBodyLimited reads r into a single preallocated buffer when Content-Length is known,
// avoiding repeated slice growth and copying for large requests.
func readBodyLimited(r io.Reader, contentLen, limit int64) ([]byte, error) {
	if contentLen > 0 && contentLen <= limit {
		buf := make([]byte, contentLen+1)
		n, err := io.ReadFull(r, buf)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			if int64(n) < contentLen {
				return buf[:n], io.ErrUnexpectedEOF
			}
			return buf[:n], nil
		}
		if err != nil {
			return nil, err
		}
		// Body exceeded advertised Content-Length; drain remainder within limit.
		rest, rerr := io.ReadAll(r)
		if rerr != nil {
			return nil, rerr
		}
		return append(buf[:n], rest...), nil
	}
	return io.ReadAll(r)
}

func (req *request) ensureRaw() map[string]json.RawMessage {
	if req.raw == nil && len(req.body) > 0 && req.form == nil {
		_ = json.Unmarshal(req.body, &req.raw)
	}
	return req.raw
}

func (req *request) ensureText() (string, int) {
	if !req.textReady {
		req.text, req.msgCount = extractText(req.proto, req.ensureRaw())
		req.textReady = true
	}
	return req.text, req.msgCount
}

// acquire takes gateway, group and key concurrency slots. Returns a release func.
func (g *Gateway) acquire(req *request) (func(), *GatewayError) {
	perf := g.settings.Get().Performance
	timeout := time.Duration(perf.QueueTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if err := g.gate.acquire(req.r.Context(), timeout); err != nil {
		if ge, ok := err.(*GatewayError); ok {
			return nil, ge
		}
		return nil, ErrQueueTimeout
	}
	grpCtr := g.groups.get(req.group.ID)
	if !grpCtr.tryAcquire(int64(req.group.MaxConcurrency)) {
		g.gate.release()
		return nil, ErrGroupBusy
	}
	keyLimit := req.group.KeyMaxConcurrency
	if req.group.MaxConcurrency > 0 && (keyLimit <= 0 || keyLimit > req.group.MaxConcurrency) {
		keyLimit = req.group.MaxConcurrency
	}
	keyCtr := g.apikeys.get(req.principal.KeyID)
	if !keyCtr.tryAcquire(int64(keyLimit)) {
		grpCtr.release()
		g.gate.release()
		return nil, ErrKeyBusy
	}
	return func() {
		keyCtr.release()
		grpCtr.release()
		g.gate.release()
	}, nil
}

// candidates expands the requested model into an ordered list of concrete models.
func (g *Gateway) candidates(req *request) ([]string, *GatewayError) {
	snap := req.snap
	if snap.VirtualModel != "" && req.model == snap.VirtualModel {
		// Everything smart routing needs comes from the request's snapshot generation.
		sr := snap.SmartRoute
		res := RouteResult{Label: "simple", Source: "fallback", GroupID: sr.SimpleGroupID}
		if rp := g.router.Load(); rp != nil && *rp != nil {
			txt, cnt := req.ensureText()
			if gr, ok := (*rp).(GenerationRouter); ok {
				res = gr.DecideWith(req.r.Context(), req.id, txt, cnt, sr)
			} else {
				res = (*rp).Decide(req.r.Context(), req.id, txt, cnt)
			}
		}
		if res.GroupID == 0 {
			res.GroupID = sr.SimpleGroupID
		}
		mg := snap.ModelGroups[res.GroupID]
		req.log.RouteLabel = res.Label
		if mg == nil {
			return nil, newErr(503, "route_unconfigured", "Smart routing is enabled but no model group is configured for '"+res.Label+"' requests")
		}
		req.log.ModelGroup = mg.Name
		if g.DecisionLogger != nil {
			sel := ""
			if len(mg.Models) > 0 {
				sel = mg.Models[0]
			}
			g.DecisionLogger(&model.RouteDecision{RequestID: req.id, Label: res.Label, Source: res.Source, Confidence: res.Confidence,
				SelectedModel: sel, ModelGroup: mg.Name, NormalizedText: truncate(res.Normalized, 2000), TopK: res.TopK,
				RequestType: shortProto(req.proto), LatencyMs: res.LatencyMs, CreatedAt: time.Now()})
		}
		return mg.Models, nil
	}
	if mg := snap.GroupByName(req.model); mg != nil {
		req.log.ModelGroup = mg.Name
		return mg.Models, nil
	}
	req.log.ModelGroup = snap.ModelGroupNameFor(req.group, req.model)
	return []string{req.model}, nil
}

// shortProto maps a wire protocol to the short request type shown in the UI.
func shortProto(p string) string {
	switch p {
	case model.ProtoOpenAIResponses:
		return "responses"
	case model.ProtoAnthropicMessages:
		return "messages"
	case model.ProtoGemini:
		return "gemini"
	default:
		return "chat"
	}
}

// pickProto chooses the wire protocol to use against an upstream.
func pickProto(up *Upstream, clientProto string, conversion bool) string {
	if up.HasProtocol(clientProto) {
		return clientProto
	}
	if !conversion || provider.ProtocolType(clientProto) != model.TypeText {
		return ""
	}
	for _, p := range []string{model.ProtoOpenAIChat, model.ProtoOpenAIResponses, model.ProtoAnthropicMessages, model.ProtoGemini} {
		if up.HasProtocol(p) {
			return p
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

func (g *Gateway) HandleChat(w http.ResponseWriter, r *http.Request) {
	g.handleText(w, r, model.ProtoOpenAIChat)
}
func (g *Gateway) HandleResponses(w http.ResponseWriter, r *http.Request) {
	g.handleText(w, r, model.ProtoOpenAIResponses)
}
func (g *Gateway) HandleMessages(w http.ResponseWriter, r *http.Request) {
	g.handleText(w, r, model.ProtoAnthropicMessages)
}
func (g *Gateway) HandleEmbeddings(w http.ResponseWriter, r *http.Request) {
	g.handleSimple(w, r, model.ProtoOpenAIEmbeddings)
}

// HandleImages serves POST /v1/images/generations (text to image). The same image
// account and model mapping also serve edits and variations, see HandleImageEdits.
func (g *Gateway) HandleImages(w http.ResponseWriter, r *http.Request) {
	g.handleImages(w, r, "/images/generations")
}

// HandleImageEdits serves POST /v1/images/edits (image to image / inpainting): a
// multipart form with image(s), optional mask, prompt and model, or a JSON body for
// upstreams that take images as URLs / base64. Forwarded verbatim with only "model"
// rewritten.
func (g *Gateway) HandleImageEdits(w http.ResponseWriter, r *http.Request) {
	g.handleImages(w, r, "/images/edits")
}

// HandleImageVariations serves POST /v1/images/variations.
func (g *Gateway) HandleImageVariations(w http.ResponseWriter, r *http.Request) {
	g.handleImages(w, r, "/images/variations")
}

func (g *Gateway) handleImages(w http.ResponseWriter, r *http.Request, path string) {
	req := g.newRequest(w, r, model.ProtoOpenAIImages)
	defer g.releaseBudget(req)
	req.imagePath = path
	if e := g.prepare(req); e != nil {
		g.fail(req, e)
		return
	}
	g.runSimple(req)
}

// HandleCustom serves the /v1 paths declared by custom (non-chat JSON) accounts.
//
// Synchronous endpoints (Account.Endpoints): POST /v1/<path>; the JSON body must carry
// "model"; it is forwarded verbatim (model rewritten to the account's upstream name) to
// <base_url>/<path> and the reply is returned as-is.
//
// Asynchronous endpoints (Account.AsyncEndpoints): POST /v1/<path> creates an upstream
// task whose ID is bound to the caller and the account (custom_tasks); GET / DELETE
// /v1/<path>/{id}[/<sub>] and POST /v1/<path>/{id}/<sub> go back to that account only.
//
// Every method authenticates first, so callers without a valid key cannot tell which
// paths or tasks exist; unknown paths then answer 404. Requests rejected before matching
// a declared custom endpoint (reserved paths, pre-match auth failures, or undeclared
// paths such as client probes like POST /v1/files) return the standard JSON error
// directly without writing call_logs or inflating failure rates (matching HandleModels,
// HandleGemini and Gin's default 404); matched endpoints and task routes log normally.
func (g *Gateway) HandleCustom(w http.ResponseWriter, r *http.Request) {
	ep := CustomEndpointPath(r.URL.Path)
	if ep == "" || IsReservedEndpoint(ep) {
		// The admin API refuses reserved paths on save; the data plane refuses them
		// again so a row edited behind the API cannot shadow a built-in route.
		writeErrorProto(w, model.ProtoCustomJSON, ErrEndpointNotFound)
		return
	}
	p, e := g.authenticate(r)
	if e != nil {
		writeErrorProto(w, model.ProtoCustomJSON, e)
		return
	}
	snap := g.snap.get()
	switch r.Method {
	case http.MethodPost:
		switch {
		case snap.HasAsyncEndpoint(ep):
			req := g.newRequest(w, r, model.ProtoCustomJSON)
			defer g.releaseBudget(req)
			req.endpointPath = ep
			req.asyncCreate = true
			g.handleAsyncCreate(req)
			return
		case snap.HasEndpoint(ep):
			req := g.newRequest(w, r, model.ProtoCustomJSON)
			defer g.releaseBudget(req)
			req.endpointPath = ep
			if e := g.prepareCustom(req); e != nil {
				g.fail(req, e)
				return
			}
			g.runSimple(req)
			return
		}
		// POST /v1/<async path>/{id}/<sub>: a task sub-action (cancel, remix ...). A bare
		// POST /v1/<async path>/{id} is not one: a mistyped endpoint must not become an ID.
		if base, id, sub, ok := snap.MatchAsyncTaskPath(ep); ok && sub != "" {
			req := g.newRequest(w, r, model.ProtoCustomJSON)
			defer g.releaseBudget(req)
			req.endpointPath = ep
			g.handleCustomTask(req, base, id, sub)
			return
		}
	case http.MethodGet, http.MethodDelete:
		// The bare endpoint (an upstream task list) is never relayed: tasks of every
		// tenant sharing the account would leak.
		if base, id, sub, ok := snap.MatchAsyncTaskPath(ep); ok {
			req := g.newRequest(w, r, model.ProtoCustomJSON)
			defer g.releaseBudget(req)
			req.endpointPath = ep
			g.handleCustomTask(req, base, id, sub)
			return
		}
	}
	slog.Debug("unmatched custom endpoint", "method", r.Method, "path", r.URL.Path, "user", p.Username, "client", DetectClient(r.Header))
	writeErrorProto(w, model.ProtoCustomJSON, ErrEndpointNotFound)
}

// ReservedEndpointPrefixes are the built-in /v1 routes a custom endpoint may never
// shadow: neither on save (admin API) nor on dispatch (HandleCustom).
var ReservedEndpointPrefixes = []string{"/chat", "/responses", "/messages", "/embeddings", "/images", "/models"}

// IsReservedEndpoint reports whether a normalised endpoint path is, or sits under, a
// built-in route.
func IsReservedEndpoint(p string) bool {
	for _, r := range ReservedEndpointPrefixes {
		if p == r || strings.HasPrefix(p, r+"/") {
			return true
		}
	}
	return false
}

// CustomEndpointPath normalises a request path to the endpoint key stored on accounts:
// "/v1/systemone/" -> "/systemone". Returns "" for paths outside /v1 or with no remainder.
func CustomEndpointPath(p string) string {
	if !strings.HasPrefix(p, "/v1/") {
		return ""
	}
	p = strings.TrimRight(p[len("/v1"):], "/")
	if p == "" || p == "/" {
		return ""
	}
	return p
}

// prepareCustom is prepare for custom endpoints: the auth step runs first so an unknown
// path never leaks whether it exists to callers without a valid key, then the endpoint is
// checked before the body is read.
func (g *Gateway) prepareCustom(req *request) *GatewayError {
	if _, e := g.authenticate(req.r); e != nil {
		return e
	}
	if !g.snap.get().HasEndpoint(req.endpointPath) {
		return ErrEndpointNotFound
	}
	return g.prepare(req)
}

// HandleModels lists models visible to the caller.
func (g *Gateway) HandleModels(w http.ResponseWriter, r *http.Request) {
	p, e := g.authenticate(r)
	if e != nil {
		writeError(w, false, e)
		return
	}
	snap := g.snap.get()
	grp := resolveGroup(snap, p.GroupID)
	if grp == nil {
		writeError(w, false, ErrGroupDisabled)
		return
	}
	out := []map[string]any{}
	for _, mi := range snap.Models {
		if grp.Allowed != nil && !grp.Allowed[mi.Name] {
			if mi.Kind != "group" || !grp.ModelGroupNames[mi.Name] {
				continue
			}
		}
		if p.KeyModels != nil && !p.KeyModels[mi.Name] {
			continue
		}
		entry := g.visibleModelEntry(mi, snap.BuiltAt)
		addReasoningFields(entry, mi, snap, grp, r.URL.Query().Get("client_version"))
		if r.Header.Get("Anthropic-Version") != "" {
			addMessagesThinking(entry, mi, snap, grp, g.settings.Get().Basic.ProtocolConversion)
		}
		out = append(out, entry)
	}
	// Both list envelopes: OpenAI reads object/data, the Anthropic SDK reads data/has_more.
	w.Header().Set("Content-Type", "application/json")
	payload := map[string]any{"object": "list", "data": out, "has_more": false}
	if r.URL.Query().Has("client_version") {
		payload["models"] = codexRows(snap, grp, p, r.URL.Query().Get("client_version"))
	}
	w.Header().Set("Cache-Control", "private, no-store")
	_ = json.NewEncoder(w).Encode(payload)
}

func (g *Gateway) handleText(w http.ResponseWriter, r *http.Request, proto string) {
	g.handleTextWith(w, r, proto, nil)
}

// handleTextWith runs the text pipeline; setup can seed request state (URL-derived
// model, stream flag) before the body is parsed.
func (g *Gateway) handleTextWith(w http.ResponseWriter, r *http.Request, proto string, setup func(*request)) {
	req := g.newRequest(w, r, proto)
	defer g.releaseBudget(req)
	if setup != nil {
		setup(req)
	}
	if e := g.prepare(req); e != nil {
		g.fail(req, e)
		return
	}

	// Concurrency slots are taken before the (potentially expensive) compliance and
	// routing stages so pre-processing is bounded by the same limits as forwarding.
	tq := time.Now()
	release, e := g.acquire(req)
	req.log.QueueWaitMs = time.Since(tq).Milliseconds()
	if e != nil {
		g.fail(req, e)
		return
	}
	defer release()

	if req.localMode == "local_frames" {
		if e := g.convertLocalVideo(req); e != nil {
			g.fail(req, e)
			return
		}
	}
	// content compliance (full conversation: all user turns, tool results, and optional system prompts)
	if cp := g.checker.Load(); cp != nil && *cp != nil && g.settings.Get().Compliance.Enabled {
		checkText := extractComplianceText(proto, req.ensureRaw(), g.settings.Get().Compliance.CheckSystemPrompt)
		v := (*cp).Check(r.Context(), checkText)
		if v.Degraded {
			g.Metrics.ComplianceDegraded.Inc()
			now := time.Now().Unix()
			g.Metrics.lastDegraded.Store(now)
			// Record the degradation in the audit log at most once every 10s to avoid floods.
			if last := g.Metrics.lastDegradedLog.Load(); now-last >= 10 && g.Metrics.lastDegradedLog.CompareAndSwap(last, now) && g.AuditLogger != nil {
				txt, _ := req.ensureText()
				g.AuditLogger(&model.AuditLog{RequestID: req.id, UserID: req.principal.UserID, Username: req.principal.Username,
					RequestModel: req.model, Protocol: proto, Action: "audit", RiskLevel: "low", DetectMethod: "degraded",
					Evidence: truncate(v.DegradedReason, 500), StatusCode: 200, Snippet: truncate(txt, 200), CreatedAt: time.Now()})
			}
			if g.settings.Get().Compliance.OnFailure == "block" && !v.Block {
				g.fail(req, ErrComplianceDown)
				return
			}
		}
		if v.Hit {
			if g.AuditLogger != nil {
				status := 200
				if v.Block {
					status = ErrContentBlocked.Status
				}
				txt, _ := req.ensureText()
				g.AuditLogger(&model.AuditLog{RequestID: req.id, UserID: req.principal.UserID, Username: req.principal.Username,
					RequestModel: req.model, Protocol: proto, Action: v.Action, RiskLevel: v.RiskLevel, DetectMethod: v.DetectMethod,
					PolicyGroupID: v.PolicyID, PolicyGroup: v.PolicyGroup, Evidence: truncate(v.Evidence, 500), Confidence: v.Confidence,
					StatusCode: status, Hits: v.Hits, Snippet: truncate(txt, 500), CreatedAt: time.Now()})
			}
			if v.Block {
				g.Metrics.ComplianceBlocked.Inc()
				g.fail(req, ErrContentBlocked)
				return
			}
		}
	}

	cands, e := g.candidates(req)
	if e != nil {
		g.fail(req, e)
		return
	}
	g.forward(req, cands)
}

func (g *Gateway) handleSimple(w http.ResponseWriter, r *http.Request, proto string) {
	req := g.newRequest(w, r, proto)
	defer g.releaseBudget(req)
	if e := g.prepare(req); e != nil {
		g.fail(req, e)
		return
	}
	g.runSimple(req)
}

// runSimple is the non-streaming back half shared by embeddings, images and custom endpoints.
func (g *Gateway) runSimple(req *request) {
	req.stream = false
	cands, e := g.candidates(req)
	if e != nil {
		g.fail(req, e)
		return
	}
	tq := time.Now()
	release, e := g.acquire(req)
	req.log.QueueWaitMs = time.Since(tq).Milliseconds()
	if e != nil {
		g.fail(req, e)
		return
	}
	defer release()
	g.forward(req, cands)
}

// forward tries candidate models and accounts in order until one succeeds.
func (g *Gateway) forward(req *request, cands []string) {
	all := g.settings.Get()
	perf := all.Performance
	conversion := all.Basic.ProtocolConversion
	maxTries := perf.MaxRetries
	if maxTries <= 0 {
		maxTries = 3
	}
	if perf.DisableUpstreamRetry {
		maxTries = 1
	}
	cooldown := time.Duration(perf.CooldownSec) * time.Second
	if cooldown <= 0 {
		cooldown = 60 * time.Second
	}
	tries := 0
	preFirstRetries := 0
	var lastMsg string
	var lastStatus int
	var uploadError *GatewayError
	var uploadEligible bool

	var effortError *GatewayError
	var effortEligible bool
	var wsUpgradeFailed bool
	var lastRetryAfter time.Duration
	skey := computeSessionKey(req)
	stickyID := g.sticky.get(skey)
	for ci, cand := range cands {
		ups := req.snap.UpstreamsFor(cand)
		if len(ups) == 0 {
			ups = req.snap.PassthroughFor(req.apiType) // unmapped name: accounts that take anything
		}
		ordered := orderUpstreamsSticky(ups, stickyID)
		effort := req.requestedEffort
		if len(req.updatedEfforts) > 0 {
			effort = req.updatedEfforts[len(req.updatedEfforts)-1]
		}
		preferEffort(ordered, cand, effort, stickyID)
		// Preserve ordering within both passes. Only a new, unbound WS can
		// defer HTTP until the native candidates for this model are exhausted.
		var fallbacks []wsFallback
		freshWS := req.ws != nil && req.ws.pin == nil && req.ws.up == nil && !req.ws.bridge && req.bound == nil && len(ordered) > 1
		for ui := 0; ui < len(ordered)+len(fallbacks); ui++ {
			var up *Upstream
			var fallback *wsFallback
			if ui < len(ordered) {
				if tries >= maxTries {
					if len(fallbacks) == 0 {
						break
					}
					ui = len(ordered) - 1
					continue
				}
				up = ordered[ui]
				if freshWS && up.paused(cand, "websocket") {
					if up.canBridge(req, cand) {
						fallbacks = append(fallbacks, wsFallback{up: up})
					}
					continue
				}
			} else {
				fallback = &fallbacks[ui-len(ordered)]
				up = fallback.up
				if fallback.keyHash == "" && tries >= maxTries {
					continue
				}
			}
			resumeUpgrade := fallback != nil && fallback.keyHash != ""
			if req.bound != nil {
				if up.ID != req.bound.AccountID {
					continue
				}
				if _, _, _, ok := up.nativeKey(req.bound); !ok {
					continue
				}
			}
			if req.proto == model.ProtoCustomJSON && req.endpointPath != "" {
				endpoints := up.Endpoints
				if req.asyncCreate {
					endpoints = up.AsyncEndpoints
				}
				if !endpoints[req.endpointPath] {
					continue
				}
			}
			upstreamModel := up.mapModel(cand)
			protected := req.proto == model.ProtoOpenAIResponses && NativeModel(all.Basic.NativeResponsesModels, req.model, cand, upstreamModel)
			if protected && req.legacyPrevious {
				lastStatus, lastMsg = 400, "Unregistered previous_response_id for protected model"
				continue
			}
			native := req.nativeOnly || protected
			proto := pickProto(up, req.proto, conversion && !native)
			if proto == "" {
				continue
			}
			var ultra string
			if req.requestedEffort == "ultra" {
				ultra = up.reasoningFor(cand).Ultra
				if ultra == "" || (proto != model.ProtoOpenAIResponses && proto != model.ProtoOpenAIChat) {
					if effortError == nil {
						effortError = newErr(400, "unsupported_reasoning_effort", "Ultra is not available for this model")
					}
					continue
				}
				if cap, ok := effortRank(req.group.MaxReasoningEffort); ok && effortExceeds(ultra, cap) {
					if strings.EqualFold(req.group.ReasoningEffortAction, "reject") {
						effortError = newErr(400, "reasoning_effort_exceeded", "Ultra exceeds the group limit")
						continue
					}
					allowed := up.AllowedReasoning(cand, req.group).Levels
					if len(allowed) == 0 {
						effortError = newErr(400, "reasoning_effort_exceeded", "No allowed reasoning level")
						continue
					}
					ultra = allowed[len(allowed)-1]
				}
			} else if !up.acceptsFixed(cand, req.requestedEffort) || !up.acceptsUpdates(cand, req.updatedEfforts) {
				effortError = newErr(400, "unsupported_reasoning_effort", "Requested reasoning effort is not configured for this model")
				continue
			}
			var upload uploadRoute
			if req.isFile() {
				route, invalid := up.uploadRoute(cand, req.upload)
				if route == noUpload {
					if invalid != nil {
						uploadError = invalid
					}
					continue
				}
				upload, uploadEligible = route, true
			} else if !up.supportsRequest(req, proto, cand) {
				continue
			}
			// Only subscription routes interpret disabled as the Codex wire value.
			if req.requestedEffort == "disabled" && proto == model.ProtoOpenAIResponses && up.subscriptionEffort(cand) {
				if req.localMode != "" || req.proto != model.ProtoOpenAIResponses || req.scan.background || req.endpointPath != "" || req.scan.effortSpan.valid() || len(req.updatedEfforts) > 0 {
					effortError = newErr(400, "invalid_persistent", "Codex Persistent requires a synchronous Responses turn")
					continue
				}
				if !req.group.AllowCodexPersistent || req.group.PersistentMaxTokens > 0 {
					effortError = newErr(403, "codex_persistent_disabled", "Codex Persistent is unavailable for this group")
					continue
				}
				if !up.feature(cand, "codex_persistent") {
					continue
				}
			}
			if !req.isFile() && req.limits.money() && !g.priced(up.Provider, upstreamModel) {
				// A spending limit applies: an unpriced call could never be charged to it.
				req.skipUnpriced = true
				continue
			}
			rec := attemptRecord{AccountID: up.ID, AccountName: up.Name, Provider: up.Provider, Protocol: proto, Model: upstreamModel}
			if proto == model.ProtoGemini && req.endpointPath == "" && !validGeminiModel(upstreamModel) {
				// Local validation error: reject before taking account concurrency or half-open
				// probe slots so invalid client input never cools down a healthy upstream.
				rec.Error = "invalid gemini model name"
				req.attempts = append(req.attempts, rec)
				lastMsg, lastStatus = rec.Error, 400
				continue
			}
			var body []byte
			var dropUsage bool
			var err error
			if !g.reserveImageConversion(req, proto, up.BaseURL) {
				req.w.Header().Set("Retry-After", "1")
				g.fail(req, ErrMemoryBudget)
				return
			}
			req.convertedEffort = ""
			var modelPatch byteSpan
			// A single rewrite can stream the immutable original bytes. Leave
			// multi-edit, compressed, media, converted and custom calls alone.
			if len(req.body) >= 128<<10 && proto == req.proto && (proto == model.ProtoOpenAIChat || proto == model.ProtoOpenAIResponses || proto == model.ProtoAnthropicMessages) &&
				req.scan.modelSpan.valid() && req.scan.model != upstreamModel && req.ws == nil && req.images == nil && req.localMode == "" && req.form == nil && req.endpointPath == "" && ultra == "" &&
				!(proto == model.ProtoOpenAIChat && req.stream && !req.includeUsage) && perf.UpstreamGzipHosts == "" {
				modelPatch = req.scan.modelSpan
				body = req.body
			} else if ultra != "" {
				body, dropUsage, err = g.buildUltraBody(req, proto, upstreamModel, ultra)
			} else {
				body, dropUsage, err = g.buildBody(req, proto, upstreamModel)
			}
			if err == nil && req.images != nil {
				// A dropped reference is a local conversion error. Do not
				// count it as an outage on the selected account.
				_, err = req.images.wire(body)
			}
			if err != nil {
				rec.Error = "conversion: " + err.Error()
				req.attempts = append(req.attempts, rec)
				lastMsg, lastStatus = rec.Error, 400
				continue
			}
			if req.convertedEffort != "" && !up.acceptsFixed(cand, req.convertedEffort) {
				effortError = newErr(400, "unsupported_reasoning_effort", "Converted reasoning effort is not available for this model")
				continue
			}
			effortEligible = true
			ctr := g.accounts.get(up.ID)
			if !ctr.tryAcquire(int64(up.MaxConcurrency)) {
				continue
			}
			// If a multi-key account has no healthy keys left, skip it across all models
			// without claiming an account/model half-open probe.
			if len(up.APIKeys) > 1 && !up.hasHealthyKey(g.health) {
				ctr.release()
				if lastStatus == 0 {
					lastStatus = 429
					lastMsg = "all API keys on upstream account are cooling down"
				}
				continue
			}
			// Claim a half-open probe only after all local eligibility checks pass so
			// skipped or incompatible requests never lock the account for probeTimeout.
			if !g.health.availableForModel(up.ID, upstreamModel) {
				ctr.release()
				continue
			}
			if !resumeUpgrade && tries > 0 && perf.RetryBackoffMs > 0 {
				wait := time.Duration(perf.RetryBackoffMs*(1<<min(tries-1, 3))) * time.Millisecond
				if wait > 5*time.Second {
					wait = 5 * time.Second
				}
				t := time.NewTimer(wait)
				select {
				case <-req.r.Context().Done():
					t.Stop()
					g.health.abortProbeModel(up.ID, upstreamModel)
					ctr.release()
					req.log.FailureStage = "retry"
					req.log.Result, req.log.StatusCode, req.log.Error = "client_error", 499, "client disconnected"
					req.wrote = true
					g.finish(req)
					return
				case <-t.C:
				}
			}
			if tries == 0 {
				g.Metrics.Dispatch.Observe(time.Since(req.start).Seconds())
			}
			if !resumeUpgrade {
				tries++
			}
			sent := effort
			switch {
			case req.codexPersistent:
				sent = "disabled"
			case ultra != "":
				sent = ultra
			case req.convertedEffort != "":
				sent = req.convertedEffort
			case proto == req.proto && req.nativeEffort != "":
				sent = req.nativeEffort
			case req.log.RequestedEffort == "persistent" && req.scan.background:
				sent = "persistent"
			}
			req.log.EffectiveEffort = logEffort(sent)
			rec.RequestedEffort, rec.EffectiveEffort = req.log.RequestedEffort, req.log.EffectiveEffort
			done := func() bool {
				defer ctr.release()
				probing := g.health.isProbingModel(up.ID, upstreamModel)
				probeSettled := false
				defer func() {
					if probing && !probeSettled {
						g.health.abortProbeModel(up.ID, upstreamModel)
					}
				}()
				upPath := req.endpointPath
				if upPath == "" {
					upPath = req.imagePath
				}
				contentType := ""
				if req.form != nil {
					contentType = req.form.outContentType
				}

				var ctx context.Context
				var cancel context.CancelFunc
				if !req.stream && perf.RequestTimeoutSec > 0 {
					ctx, cancel = context.WithTimeout(req.r.Context(), time.Duration(perf.RequestTimeoutSec)*time.Second)
				} else {
					ctx, cancel = context.WithCancel(req.r.Context())
				}
				t0 := time.Now()
				var sent atomic.Bool
				var apiKey, keyHash string
				var keyIdx int
				var okKey bool
				if resumeUpgrade {
					apiKey, keyIdx, keyHash, okKey = up.nativeKey(&model.CustomTask{APIKeyHash: fallback.keyHash})
					okKey = okKey && g.health.availableKey(up.ID, keyHash)
				} else {
					apiKey, keyIdx, keyHash, okKey = req.selectKey(up, g.health)
				}
				if !okKey {
					cancel()
					if lastStatus == 0 {
						lastStatus = 429
						lastMsg = "all API keys on upstream account are cooling down"
					}
					return false
				}
				req.usedKeyIdx, req.usedKeyHash = keyIdx, keyHash
				req.mappingModel = cand
				if req.isFile() {
					req.serverVideo = upload == stagedVideo
				}
				req.skipSyncBinding = req.proto != model.ProtoOpenAIResponses || req.scan.noStore || req.localMode != "" || !up.feature(cand, "storage")
				if req.ws != nil {
					defer cancel()
					// A deferred bridge may resume after another account failed.
					// Attribute usage and binding to the actual generator.
					req.log.AccountID, req.log.AccountName, req.log.Provider = up.ID, up.Name, up.Provider
					req.log.UpstreamModel, req.log.UpstreamProtocol = rec.Model, rec.Protocol
					var done bool
					if fallback != nil {
						done = g.bridgeWS(ctx, req, up, rec, apiKey, body, cooldown, t0)
					} else {
						var queue *[]wsFallback
						if freshWS && (len(fallbacks) > 0 || ui+1 < len(ordered) && tries < maxTries) {
							queue = &fallbacks
						}
						done = g.tryWS(ctx, req, up, rec, apiKey, body, cooldown, t0, queue)
					}
					if !done {
						wsUpgradeFailed = true
					}
					// Model cooldown settles a model probe. A half-open account
					// probe still needs the deferred cleanup on failure.
					probeSettled = !probing || !g.health.isProbingModel(up.ID, upstreamModel)
					return done
				}
				resp, err := g.callWithHeaders(ctx, req, &upstreamCall{up: up, apiKey: apiKey, proto: proto, model: upstreamModel, path: upPath, contentType: contentType, body: body, modelPatch: modelPatch, stream: req.stream, headers: req.r.Header, sent: &sent, async: req.asyncCreate})
				// Older OpenAI-compatible servers reject stream_options; retry once without the injection.
				if err == nil && resp.StatusCode == 400 && dropUsage {
					msg, rawErr := readErrorBody(resp)
					if strings.Contains(msg, "stream_options") {
						if b2, e2 := stripStreamOptions(body); e2 == nil {
							body, dropUsage = b2, false
							resp, err = g.callWithHeaders(ctx, req, &upstreamCall{up: up, apiKey: apiKey, proto: proto, model: upstreamModel, path: upPath, contentType: contentType, body: body, stream: req.stream, headers: req.r.Header, sent: &sent, async: req.asyncCreate})
						} else {
							resp.Body = io.NopCloser(bytes.NewReader(rawErr))
							resp.ContentLength = int64(len(rawErr))
						}
					} else {
						resp.Body = io.NopCloser(bytes.NewReader(rawErr))
						resp.ContentLength = int64(len(rawErr))
					}
				}
				rec.LatencyMs = time.Since(t0).Milliseconds()
				req.log.AccountID, req.log.AccountName, req.log.Provider = up.ID, up.Name, up.Provider
				req.log.UpstreamModel, req.log.UpstreamProtocol = upstreamModel, proto
				if err != nil {
					req.log.UpstreamLatencyMs += rec.LatencyMs
					req.log.FailureStage = "wait_headers"
					cancel()
					if req.r.Context().Err() != nil {
						rec.Error = "client disconnected"
						// The client went away, but the upstream may already have processed the request.
						rec.UsageStatus = networkFailureUsage(err, sent.Load())
						req.attempts = append(req.attempts, rec)
						req.log.Result = "client_error"
						req.log.Error = "client disconnected"
						req.log.StatusCode = 499
						req.wrote = true
						g.finish(req)
						return true
					}
					rec.Error = err.Error()
					rec.UsageStatus = networkFailureUsage(err, sent.Load())
					req.attempts = append(req.attempts, rec)
					g.Metrics.UpstreamAttempts.With(metrics.Label("outcome", "network")).Inc()
					g.health.failWithStatus(up.ID, 502, cooldown, err.Error())
					probeSettled = true
					lastMsg, lastStatus = err.Error(), 502
					if (req.asyncCreate || req.isFile() || req.serverVideo) && sent.Load() {
						// The task request reached the upstream, which may have created the
						// task: another account would create a second, separately billed one.
						g.fail(req, newErr(502, "upstream_failed", "Upstream failed after receiving the task request (not retried, to avoid creating a duplicate task): "+truncate(sanitizeUpstreamError(err.Error()), 300)))
						return true
					}
					return false
				}
				rec.StatusCode = resp.StatusCode
				req.log.FailureStage = ""
				if resp.StatusCode >= 300 {
					req.log.FailureStage = "upstream_http"
					retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
					msg, raw := readErrorBody(resp)
					cancel()
					rec.Error = msg
					// Some providers report tokens even on error responses; keep them. For custom
					// JSON endpoints the parser's "known" already means a count field was present,
					// so an explicit zero on an error reply is a confirmed zero, not a guess.
					if u, ok := usageFromJSON(proto, raw); ok && (u.PromptTokens+u.CompletionTokens > 0 || proto == model.ProtoCustomJSON) {
						rec.UsageStatus = model.UsageConfirmed
						if u.Partial {
							rec.UsageStatus = model.UsagePartial
						}
						rec.PromptTokens, rec.CompletionTokens = int64(u.PromptTokens), int64(u.CompletionTokens)
						if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
							rec.CachedTokens = int64(u.PromptTokensDetails.CachedTokens)
						}
						if u.CacheWriteTokens > 0 {
							rec.CacheWriteTokens = int64(u.CacheWriteTokens)
						}
						if req.longCache && !u.CacheWriteSplit {
							u.CacheWriteLongTokens = u.CacheWriteTokens
						}
						if u.CacheWriteLongTokens > 0 {
							rec.CacheWriteLongTokens = int64(u.CacheWriteLongTokens)
						}
						if u.ServiceTier != "" {
							rec.ServiceTier = u.ServiceTier
						}
					} else {
						rec.UsageStatus = httpFailureUsage(resp.StatusCode)
					}
					req.attempts = append(req.attempts, rec)
					req.log.UpstreamLatencyMs += time.Since(t0).Milliseconds()
					if retryable(resp.StatusCode) {
						g.Metrics.UpstreamAttempts.With(metrics.Label("outcome", failureKind(resp.StatusCode))).Inc()
						switch {
						case resp.StatusCode == 404:
							// Model missing at this upstream: try the next account but do not
							// penalise the account; abortProbe releases any claimed probe.
						case resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 402:
							// Credential / billing problem: if the account pools multiple API keys
							// and another key is still healthy, cool down only the failing key.
							if len(up.APIKeys) > 1 {
								g.health.failKeyFor(up.ID, keyHash, credentialCooldown, resp.StatusCode, "credentials rejected: "+msg)
								if !up.hasHealthyKey(g.health) {
									g.health.failForWithStatus(up.ID, resp.StatusCode, credentialCooldown, "all keys rejected: "+msg)
								}
							} else {
								g.health.failForWithStatus(up.ID, resp.StatusCode, credentialCooldown, "credentials rejected: "+msg)
							}
							probeSettled = true
						case resp.StatusCode == 429 && retryAfter > 0:
							lastRetryAfter = retryAfter
							if len(up.APIKeys) > 1 {
								g.health.failKeyFor(up.ID, keyHash, retryAfter, resp.StatusCode, "rate limited (Retry-After): "+msg)
								if !up.hasHealthyKey(g.health) {
									g.health.failModelFor(up.ID, upstreamModel, resp.StatusCode, retryAfter, "rate limited (Retry-After): "+msg)
								}
							} else {
								g.health.failModelFor(up.ID, upstreamModel, resp.StatusCode, retryAfter, "rate limited (Retry-After): "+msg)
							}
							probeSettled = true
						case resp.StatusCode == 429 || resp.StatusCode >= 500:
							g.health.failModel(up.ID, upstreamModel, resp.StatusCode, cooldown, msg)
							probeSettled = true
						default:
							g.health.failWithStatus(up.ID, resp.StatusCode, cooldown, msg)
							probeSettled = true
						}
						lastMsg, lastStatus = msg, resp.StatusCode
						// Once staged, a clip is tied to its original upstream. A failure
						// can occur after uploading frames or running a billable turn.
						if req.serverVideo && !req.isFile() {
							g.fail(req, newErr(resp.StatusCode, "server_video_failed", sanitizeUpstreamError(msg)))
							return true
						}
						if (req.asyncCreate || req.isFile()) && (resp.StatusCode >= 500 || req.proto == model.ProtoOpenAIResponses && resp.StatusCode == http.StatusRequestTimeout) {
							// A 5xx may come after the upstream stored the task; only explicit
							// refusals (401/402/403/404/408/429) move on to another account.
							g.fail(req, newErr(502, "upstream_failed", "Upstream failed after receiving the task request (not retried, to avoid creating a duplicate task): "+truncate(sanitizeUpstreamError(msg), 300)))
							return true
						}
						return false
					}
					// Non-retryable client error: relay it in the client's format.
					g.health.okModel(up.ID, upstreamModel)
					if len(up.APIKeys) > 1 {
						g.health.okKey(up.ID, keyHash)
					}
					probeSettled = true
					req.log.AccountID, req.log.AccountName, req.log.Provider = up.ID, up.Name, up.Provider
					req.log.UpstreamModel, req.log.UpstreamProtocol = upstreamModel, proto
					if g.settings.Get().Operation.PublicMode {
						g.setUpstreamHeaders(req.w, up, upstreamModel, proto)
						writeErrorProto(req.w, req.proto, publicRejection(resp.StatusCode, raw))
					} else if proto == req.proto && json.Valid(raw) {
						g.setUpstreamHeaders(req.w, up, upstreamModel, proto)
						req.w.Header().Set("Content-Type", "application/json")
						req.w.WriteHeader(resp.StatusCode)
						_, _ = req.w.Write(raw)
					} else {
						g.fail(req, newErr(resp.StatusCode, "upstream_rejected", sanitizeUpstreamError(msg)))
						return true
					}
					req.wrote = true
					req.log.StatusCode, req.log.Error, req.log.Result = resp.StatusCode, msg, "client_error"
					g.finish(req)
					return true
				}

				// Pre-first-event streaming failover: before committing HTTP 200 to the
				// client, peek until a real SSE event line arrives (skipping whitespace
				// and ":" keepalive comments) so a reset / idle-timeout / comment-only
				// 200 stream seamlessly fails over to another candidate account.
				// A bounded header-wait (<= 1s) commits HTTP 200 early for slow-thinking
				// models so reverse proxies never time out waiting for headers.
				var prePeeked []byte
				ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
				hasFallback := req.bound == nil && (ui+1 < len(ups) || ci+1 < len(cands))
				if hasFallback && req.stream && !req.asyncCreate && strings.HasPrefix(ct, "text/event-stream") && preFirstRetries < 1 && tries < maxTries {
					idleWait := time.Duration(perf.StreamIdleTimeout) * time.Second
					peeked, nextBody, perr := peekFirstSSE(req.r.Context(), resp.Body, idleWait, cancel)
					if perr != nil {
						req.log.UpstreamLatencyMs += time.Since(t0).Milliseconds()
						req.log.FailureStage = "wait_event"
						resp.Body.Close()
						cancel()
						if req.r.Context().Err() != nil {
							rec.Error = "client disconnected"
							rec.UsageStatus = model.UsageUnknown
							req.attempts = append(req.attempts, rec)
							req.log.Result, req.log.StatusCode, req.log.Error = "client_error", 499, "client disconnected"
							req.wrote = true
							g.finish(req)
							return true
						}
						preFirstRetries++
						errMsg := "upstream stream failed before first event: " + perr.Error()
						rec.Error = errMsg
						rec.UsageStatus = model.UsageUnknown
						req.attempts = append(req.attempts, rec)
						g.Metrics.UpstreamAttempts.With(metrics.Label("outcome", "network")).Inc()
						g.health.failModel(up.ID, upstreamModel, 502, cooldown, errMsg)
						probeSettled = true
						lastMsg, lastStatus = errMsg, 502
						return false
					}
					resp.Body = nextBody
					prePeeked = peeked
				}

				// Success path. The upstream has processed the request, so until a usable
				// usage block is seen this attempt's consumption is undeterminable.
				g.Metrics.UpstreamAttempts.With(metrics.Label("outcome", "ok")).Inc()
				rec.UsageStatus = model.UsageUnknown
				req.attempts = append(req.attempts, rec)
				g.health.okModel(up.ID, upstreamModel)
				if len(up.APIKeys) > 1 {
					g.health.okKey(up.ID, keyHash)
				}
				if skey != "" {
					g.sticky.set(skey, up.ID)
				}
				probeSettled = true
				g.setUpstreamHeaders(req.w, up, upstreamModel, proto)
				g.relay(req, resp, proto, dropUsage, cancel, t0, prePeeked)
				return true
			}()
			if done {
				return
			}
		}
	}
	if uploadError != nil && !uploadEligible {
		g.fail(req, uploadError)
		return
	}
	if wsUpgradeFailed {
		g.fail(req, newErr(502, "ws_upgrade_failed", "WebSocket upgrade failed on all attempted upstreams"))
		return
	}
	if lastStatus == 0 {
		if effortError != nil && !effortEligible && tries == 0 && !req.skipUnpriced {
			g.fail(req, effortError)
			return
		}
		if req.skipUnpriced {
			g.fail(req, ErrUnpricedModel)
			return
		}
		g.fail(req, ErrNoUpstream)
		return
	}
	status := 502
	switch lastStatus {
	case 429:
		status = 429
		if lastRetryAfter > 0 {
			// Let well-behaved clients (all coding agents back off on this) wait the right time.
			req.w.Header().Set("Retry-After", strconv.Itoa(int(lastRetryAfter/time.Second)))
		}
	case 400:
		status = 400 // conversion refused the request (e.g. stateful Responses fields)
	}
	g.fail(req, newErr(status, "upstream_failed", "All upstream attempts failed: "+truncate(sanitizeUpstreamError(lastMsg), 300)))
}

// priceAttempts estimates each attempt's cost with the configured price table and folds
// the sum into the request. Cached prompt tokens belong to the attempt that produced the
// response (the last one with usage). A request is "cost known" only when every attempt
// that consumed tokens had a price.
func (g *Gateway) priceAttempts(req *request) {
	pp := g.pricer.Load()
	if pp == nil || *pp == nil {
		return
	}
	l := req.log
	last := -1
	for i, a := range req.attempts {
		if a.PromptTokens+a.CompletionTokens > 0 {
			last = i
		}
	}
	if last < 0 {
		return
	}
	known := true
	var total int64
	for i := range req.attempts {
		a := &req.attempts[i]
		// An attempt whose consumption is unknown or cut short may have been billed for
		// more than we can price: the request's figure is then a lower bound, not "known".
		if a.UsageStatus == model.UsageUnknown || a.UsageStatus == model.UsagePartial {
			known = false
		}
		if a.PromptTokens+a.CompletionTokens == 0 {
			continue
		}
		if i == last {
			if a.CachedTokens == 0 {
				a.CachedTokens = l.CachedTokens
			}
			if a.CacheWriteTokens == 0 {
				a.CacheWriteTokens = l.CacheWriteTokens
			}
		}
		var micros int64
		var ok bool
		if wp, okWindow := (*pp).(WindowPricer); okWindow && a.CompletionWindow != "" {
			micros, ok = wp.CostWindow(a.Provider, a.Model, a.PromptTokens, a.CompletionTokens, a.CachedTokens, a.CacheWriteTokens, a.CacheWriteLongTokens, a.ServiceTier, a.CompletionWindow)
		} else if dp, isDetailed := (*pp).(DetailedPricer); isDetailed {
			micros, ok = dp.CostDetailed(a.Provider, a.Model, a.PromptTokens, a.CompletionTokens, a.CachedTokens, a.CacheWriteTokens, a.CacheWriteLongTokens, a.ServiceTier)
		} else {
			micros, ok = (*pp).Cost(a.Provider, a.Model, a.PromptTokens, a.CompletionTokens, a.CachedTokens, a.CacheWriteTokens)
		}
		a.CostMicros, a.CostKnown = micros, ok
		if !ok {
			known = false
		}
		total += micros
	}
	l.CostMicros, l.CostKnown, l.CostLedger = total, known, model.CostLedgerUSD
}

// priced reports whether the price table has a price for this provider and model.
func (g *Gateway) priced(provider, upstreamModel string) bool {
	pp := g.pricer.Load()
	if pp == nil || *pp == nil {
		return false
	}
	_, ok := (*pp).Cost(provider, upstreamModel, 1, 1, 0, 0)
	return ok
}

// NormalizeFactor maps an unset coefficient (rows from before the field) to 1.
func NormalizeFactor(f float64) float64 {
	if f <= 0 {
		return 1
	}
	return f
}

// EffectiveFactor is the caller's price coefficient: the user's override, else the group's.
func EffectiveFactor(user, group float64) float64 {
	if user > 0 {
		return user
	}
	return NormalizeFactor(group)
}

// applyBill freezes the coefficient and the billed amount (cost x coefficient) on the log.
func applyBill(l *model.CallLog, factor float64) {
	l.BillFactor = NormalizeFactor(factor)
	l.BillMicros = int64(math.Round(float64(l.CostMicros) * l.BillFactor))
}

// setUpstreamHeaders tells the client which upstream actually served the request, so
// client-side troubleshooting does not need the admin log.
func (g *Gateway) setUpstreamHeaders(w http.ResponseWriter, up *Upstream, upstreamModel, proto string) {
	h := w.Header()
	op := g.settings.Get().Operation
	if op.HideUpstream() {
		return
	}
	if !op.PublicMode {
		h.Set("X-Upstream-Account", up.Name)
	}
	h.Set("X-Upstream-Model", upstreamModel)
	h.Set("X-Upstream-Protocol", proto)
}

// orderUpstreams keeps priority tiers in order (lower first) and, inside a tier, draws
// accounts in weighted-random order, so equal-priority accounts share load by weight and
// a small weight acts as a canary. Input is already sorted by priority.
func orderUpstreams(ups []*Upstream) []*Upstream {
	if len(ups) < 2 {
		return ups
	}
	out := make([]*Upstream, 0, len(ups))
	for i := 0; i < len(ups); {
		j := i + 1
		for j < len(ups) && ups[j].Priority == ups[i].Priority {
			j++
		}
		// Draw without replacement in the private output slice. Uniform
		// tiers need only a shuffle, not repeated weighted scans.
		out = append(out, ups[i:j]...)
		tier := out[i:j]
		if len(tier) > 1 {
			uniform, total := true, 0
			for _, u := range tier {
				total += max(u.Weight, 1)
				uniform = uniform && u.Weight == tier[0].Weight
			}
			if uniform {
				rand.Shuffle(len(tier), func(a, b int) { tier[a], tier[b] = tier[b], tier[a] })
			} else {
				for len(tier) > 1 {
					r := rand.IntN(total)
					for k, u := range tier {
						weight := max(u.Weight, 1)
						r -= weight
						if r < 0 {
							total -= weight
							tier[0], tier[k] = tier[k], tier[0]
							tier = tier[1:]
							break
						}
					}
				}
			}
		}
		i = j
	}
	return out
}

// networkFailureUsage classifies a transport error: a request that was never written
// to the upstream (dial / DNS failure, or cancelled before sending) consumed nothing;
// anything after the request went out is undeterminable.
func networkFailureUsage(err error, sent bool) string {
	if !sent {
		return model.UsageNone
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return model.UsageNone
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return model.UsageNone
	}
	return model.UsageUnknown
}

// httpFailureUsage classifies an error response without usage: 4xx means the upstream
// rejected the request before generating; 5xx may have happened after work was done.
func httpFailureUsage(status int) string {
	if status >= 500 {
		return model.UsageUnknown
	}
	return model.UsageNone
}

// usageFromAttempts folds attempt-level usage into the request-level view: every known
// token is summed across attempts (a failed first try still cost tokens), an undeterminable
// attempt makes the whole request "unknown", a cut-short stream makes it "partial", and
// only requests no upstream ever processed are "none". Attempt records are never
// modified, so the fold can be repeated safely.
func usageFromAttempts(attempts []attemptRecord) (status string, prompt, completion int64) {
	var hasUnknown, hasPartial, hasConfirmed bool
	for _, a := range attempts {
		switch a.UsageStatus {
		case model.UsageConfirmed:
			hasConfirmed = true
			prompt += a.PromptTokens
			completion += a.CompletionTokens
		case model.UsagePartial:
			hasPartial = true
			prompt += a.PromptTokens
			completion += a.CompletionTokens
		case model.UsageUnknown:
			hasUnknown = true
		}
	}
	switch {
	case hasUnknown:
		status = model.UsageUnknown
	case hasPartial:
		status = model.UsagePartial
	case hasConfirmed:
		status = model.UsageConfirmed
	default:
		status = model.UsageNone
	}
	return status, prompt, completion
}

// credentialCooldown is applied when an upstream rejects the account's credentials.
const credentialCooldown = 10 * time.Minute

// parseRetryAfter reads an HTTP Retry-After header (seconds or HTTP date), capped at 15 minutes.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	var d time.Duration
	if secs, err := strconv.Atoi(v); err == nil {
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = time.Until(t)
	}
	if d <= 0 {
		return 0
	}
	if d > 15*time.Minute {
		d = 15 * time.Minute
	}
	return d
}

func failureKind(status int) string {
	switch {
	case status == 401 || status == 403 || status == 402:
		return "credentials"
	case status == 429:
		return "rate_limited"
	case status == 404:
		return "model_missing"
	case status >= 500:
		return "server_error"
	}
	return "other"
}

// stripStreamOptions removes the injected stream_options field.
func stripStreamOptions(body []byte) ([]byte, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	delete(raw, "stream_options")
	return json.Marshal(raw)
}

// buildBody produces the upstream request body for the chosen protocol.
func (g *Gateway) buildBody(req *request, proto, upstreamModel string) (body []byte, dropUsage bool, err error) {
	if proto == req.proto && proto == model.ProtoGemini {
		// Gemini carries the model in the URL and rejects unknown body fields.
		return req.body, false, nil
	}
	if req.isFile() {
		return req.body, false, nil
	}
	if req.form != nil {
		// Multipart (image edits / variations): re-encode every part unchanged, files
		// included, with only the "model" field replaced by the upstream name.
		b, err := req.form.encode(upstreamModel)
		return b, false, err
	}
	if proto == req.proto {
		injectStreamOpts := proto == model.ProtoOpenAIChat && req.stream && !req.includeUsage
		b, dropped := spliceSameProtoBody(req.body, &req.scan, upstreamModel, injectStreamOpts)
		return b, dropped, nil
	}
	// Normalise to a ChatRequest first.
	var chat *convert.ChatRequest
	switch req.proto {
	case model.ProtoOpenAIChat:
		chat = &convert.ChatRequest{}
		if e := json.Unmarshal(req.body, chat); e != nil {
			return nil, false, e
		}
		chat.PreserveToolImages()
	case model.ProtoAnthropicMessages:
		var ar convert.AnthropicRequest
		if e := json.Unmarshal(req.body, &ar); e != nil {
			return nil, false, e
		}
		chat, err = convert.AnthropicToChatRequest(&ar, upstreamModel)
	case model.ProtoOpenAIResponses:
		if req.scan.hasPrevRespID {
			return nil, false, errors.New("previous_response_id needs a native Responses upstream; conversion to another protocol is stateless")
		}
		var rr convert.ResponsesRequest
		if e := json.Unmarshal(req.body, &rr); e != nil {
			return nil, false, e
		}
		chat, err = convert.ResponsesToChatRequest(&rr, upstreamModel)
	case model.ProtoGemini:
		var gr convert.GeminiRequest
		if e := json.Unmarshal(req.body, &gr); e != nil {
			return nil, false, e
		}
		chat, err = convert.GeminiToChatRequest(&gr, upstreamModel)
	}
	if err != nil {
		return nil, false, err
	}
	if (req.proto == model.ProtoAnthropicMessages || req.proto == model.ProtoGemini) && (proto == model.ProtoOpenAIChat || proto == model.ProtoOpenAIResponses) {
		req.convertedEffort = chat.ReasoningEffort
		if req.group != nil {
			if rank, limited := effortRank(req.group.MaxReasoningEffort); limited && effortExceeds(req.convertedEffort, rank) {
				if strings.EqualFold(req.group.ReasoningEffortAction, "reject") {
					return nil, false, errors.New("converted effort exceeds group limit")
				}
				req.convertedEffort = req.group.MaxReasoningEffort
				chat.ReasoningEffort = req.convertedEffort
			}
		}
	}
	chat.Model = upstreamModel
	chat.Stream = req.stream // Gemini decides streaming by URL, so the body flag comes from the request
	switch proto {
	case model.ProtoOpenAIChat:
		if req.stream {
			chat.StreamOptions = json.RawMessage(`{"include_usage":true}`)
		}
		b, e := json.Marshal(chat)
		return b, false, e
	case model.ProtoAnthropicMessages:
		ar, e := convert.ChatToAnthropicRequest(chat, upstreamModel)
		if e != nil {
			return nil, false, e
		}
		b, e := json.Marshal(ar)
		return b, false, e
	case model.ProtoOpenAIResponses:
		rr, e := convert.ChatToResponsesRequest(chat, upstreamModel)
		if e != nil {
			return nil, false, e
		}
		b, e := json.Marshal(rr)
		return b, false, e
	case model.ProtoGemini:
		gr, e := convert.ChatToGeminiRequest(chat)
		if e != nil {
			return nil, false, e
		}
		b, e := json.Marshal(gr)
		return b, false, e
	}
	return nil, false, errors.New("unsupported protocol")
}

// relay streams or copies the upstream response to the client, converting when needed.
func (g *Gateway) relay(req *request, resp *http.Response, upProto string, dropUsage bool, cancel context.CancelFunc, t0 time.Time, prePeeked []byte) {
	defer cancel()
	defer resp.Body.Close()
	perf := g.settings.Get().Performance
	w := req.w
	flusher, _ := w.(http.Flusher)
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	isSSE := strings.HasPrefix(ct, "text/event-stream")

	if req.stream && isSSE {
		g.streamCount.Add(1)
		defer g.streamCount.Add(-1)
		var baseBody io.ReadCloser = resp.Body
		if perf.StreamIdleTimeout > 0 {
			baseBody = newIdleReader(resp.Body, time.Duration(perf.StreamIdleTimeout)*time.Second, cancel)
			defer baseBody.Close()
		}
		var body io.Reader = baseBody
		if len(prePeeked) > 0 {
			body = io.MultiReader(bytes.NewReader(prePeeked), baseBody)
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		if req.sampledFrames > 0 {
			w.Header().Set("X-YZ-Sampled-Frames", strconv.Itoa(req.sampledFrames))
		}
		w.WriteHeader(http.StatusOK)
		req.wrote = true
		if flusher != nil {
			flusher.Flush()
		}

		var rawDst io.Writer = w
		var kw *keepaliveWriter
		flushBase := func() {
			if flusher != nil {
				flusher.Flush()
			}
		}
		if perf.SSEKeepaliveSec > 0 {
			kw = newKeepaliveWriter(w, flushBase, time.Duration(perf.SSEKeepaliveSec)*time.Second)
			defer kw.Close()
			rawDst = kw
		}
		var dst io.Writer = rawDst
		if !req.isFile() && g.BodySink != nil && g.BodySink.Enabled() {
			_, respLimit := g.BodySink.Limits()
			req.capture = &capWriter{w: rawDst, limit: respLimit}
			dst = req.capture
		}
		tw := &timedWriter{w: dst}
		dst = tw
		flush := func() {
			if kw != nil {
				t := time.Now()
				kw.Flush()
				tw.spent += time.Since(t)
			} else if flusher != nil {
				t := time.Now()
				flusher.Flush()
				tw.spent += time.Since(t)
			}
		}
		// FirstContentMs: the Write that completed the first event with generated content
		// was accepted by the connection. Same reference point as the non-stream branch
		// (after a successful Write); neither is "the client has seen text".
		dst = &firstContentWriter{w: dst, proto: req.proto, onFirst: func() {
			req.log.FirstContentMs = max(1, time.Since(req.start).Milliseconds())
		}}

		in := &streamInput{Reader: body, req: req}
		out := &streamOutput{dst: dst, input: in, cancel: cancel}
		body, dst = in, out
		writeFlush := flush
		flush = func() {
			if !out.failed {
				writeFlush()
			}
		}

		var usage convert.Usage
		var known bool
		var err error
		var up *convert.Usage
		switch {
		case upProto == req.proto:
			usage, known, err = passthroughStream(body, dst, flush, upProto, dropUsage, g.responseObserver(req))
		case upProto == model.ProtoOpenAIChat && req.proto == model.ProtoAnthropicMessages:
			up, err = convert.ChatStreamToAnthropic(body, dst, flush, req.model)
		case upProto == model.ProtoOpenAIChat && req.proto == model.ProtoOpenAIResponses:
			up, err = convert.ChatStreamToResponses(body, dst, flush, req.model)
		case upProto == model.ProtoAnthropicMessages && req.proto == model.ProtoOpenAIChat:
			up, err = convert.AnthropicStreamToChat(body, dst, flush, req.model, req.includeUsage)
		case upProto == model.ProtoOpenAIResponses && req.proto == model.ProtoOpenAIChat:
			up, err = convert.ResponsesStreamToChat(body, dst, flush, req.model, req.includeUsage)
		case upProto == model.ProtoAnthropicMessages && req.proto == model.ProtoOpenAIResponses:
			up, err = chainStream(body, dst, flush, req.model, cancel,
				func(r io.Reader, pw io.Writer) (*convert.Usage, error) {
					return convert.AnthropicStreamToChat(r, pw, func() {}, req.model, true)
				},
				func(r io.Reader) (*convert.Usage, error) {
					return convert.ChatStreamToResponses(r, dst, flush, req.model)
				})
		case upProto == model.ProtoOpenAIResponses && req.proto == model.ProtoAnthropicMessages:
			up, err = chainStream(body, dst, flush, req.model, cancel,
				func(r io.Reader, pw io.Writer) (*convert.Usage, error) {
					return convert.ResponsesStreamToChat(r, pw, func() {}, req.model, true)
				},
				func(r io.Reader) (*convert.Usage, error) {
					return convert.ChatStreamToAnthropic(r, dst, flush, req.model)
				})
		case upProto == model.ProtoOpenAIChat && req.proto == model.ProtoGemini:
			up, err = convert.ChatStreamToGemini(body, dst, flush, req.model)
		case upProto == model.ProtoGemini && req.proto == model.ProtoOpenAIChat:
			up, err = convert.GeminiStreamToChat(body, dst, flush, req.model, req.includeUsage)
		case upProto == model.ProtoGemini:
			// Gemini upstream, Anthropic or Responses client: go through chat chunks.
			up, err = chainStream(body, dst, flush, req.model, cancel,
				func(r io.Reader, pw io.Writer) (*convert.Usage, error) {
					return convert.GeminiStreamToChat(r, pw, func() {}, req.model, true)
				},
				func(r io.Reader) (*convert.Usage, error) {
					if req.proto == model.ProtoAnthropicMessages {
						return convert.ChatStreamToAnthropic(r, dst, flush, req.model)
					}
					return convert.ChatStreamToResponses(r, dst, flush, req.model)
				})
		case req.proto == model.ProtoGemini:
			// Anthropic or Responses upstream, Gemini client.
			up, err = chainStream(body, dst, flush, req.model, cancel,
				func(r io.Reader, pw io.Writer) (*convert.Usage, error) {
					if upProto == model.ProtoAnthropicMessages {
						return convert.AnthropicStreamToChat(r, pw, func() {}, req.model, true)
					}
					return convert.ResponsesStreamToChat(r, pw, func() {}, req.model, true)
				},
				func(r io.Reader) (*convert.Usage, error) {
					return convert.ChatStreamToGemini(r, dst, flush, req.model)
				})
		default:
			usage, known, err = passthroughStream(body, dst, flush, upProto, dropUsage)
		}
		if up != nil {
			usage, known = *up, up.TotalTokens > 0 || up.PromptTokens > 0
		}
		req.log.UpstreamLatencyMs += time.Since(t0).Milliseconds()
		req.log.ClientWriteMs = tw.spent.Milliseconds()
		if req.streamTask != nil && req.asyncCreate && req.settleTask == nil {
			req.attempts[len(req.attempts)-1].UsageStatus = model.UsageNone
		} else {
			setUsage(req, usage, known, err == nil)
		}
		if err != nil || out.failed {
			req.log.FailureStage = req.streamFailureStage()
		}
		switch {
		case err == nil && !out.failed:
			req.log.Result, req.log.StatusCode = "success", 200
		case out.failed || req.r.Context().Err() != nil:
			req.log.Result, req.log.StatusCode, req.log.Error = "client_error", 499, "client disconnected"
		case errors.Is(err, convert.ErrIncomplete):
			// Bytes already reached the client; record the truncation instead of pretending success.
			req.log.Result, req.log.StatusCode, req.log.Error = "upstream_error", 200, err.Error()
			cd := time.Duration(perf.CooldownSec) * time.Second
			if cd <= 0 {
				cd = 60 * time.Second
			}
			g.health.failModel(req.log.AccountID, req.log.UpstreamModel, 200, cd, err.Error())
		default:
			req.log.Result, req.log.StatusCode, req.log.Error = "upstream_error", 200, truncate(err.Error(), 500)
		}
		g.finish(req)
		return
	}

	var dst io.Writer = w
	if !req.isFile() && g.BodySink != nil && g.BodySink.Enabled() {
		_, respLimit := g.BodySink.Limits()
		req.capture = &capWriter{w: w, limit: respLimit}
		dst = req.capture
	}
	tw := &timedWriter{w: dst}
	dst = tw
	// Non-streaming (or upstream ignored stream flag).
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	req.log.UpstreamLatencyMs += time.Since(t0).Milliseconds()
	if err != nil {
		req.log.FailureStage = "response_body"
		if req.r.Context().Err() != nil {
			req.wrote = true
			g.fail(req, newErr(499, "client_disconnected", "client disconnected"))
			return
		}
		// Attempt stays "unknown": the upstream answered 2xx, so it consumed the request.
		g.fail(req, newErr(502, "upstream_read_failed", "Failed reading upstream response: "+err.Error()))
		return
	}
	if req.stream && !isSSE {
		// Client wanted a stream but upstream answered with JSON: fall through and send JSON.
		req.stream = false
	}
	// Book the reported usage first so a conversion failure cannot lose it.
	if req.isFile() {
		if e := g.bindResource(req, raw); e != nil {
			g.fail(req, e)
			return
		}
		req.attempts[len(req.attempts)-1].UsageStatus = model.UsageNone
	} else if req.asyncCreate {
		// Asynchronous creation: bind the task (before the client can see its ID) and
		// book usage by the task contract, never by the synchronous custom-json one.
		if e := g.bindAsyncTask(req, raw); e != nil {
			g.fail(req, e)
			return
		}
	} else {
		u, ok := usageFromJSON(upProto, raw)
		setUsage(req, u, ok, true)
		if req.serverVideo && !HasVideoRead(raw) {
			// Read metadata varies across relays. A refusal, clarification or
			// incomplete answer is also a valid result. Keep the body and usage.
			slog.Warn("missing_video_read: no completed server read confirmed", "request_id", req.id, "account", req.log.AccountID, "model", req.log.UpstreamModel)
		}
		if req.proto == model.ProtoOpenAIResponses && upProto == req.proto && req.endpointPath == "" && !req.skipSyncBinding && !req.scan.noStore {
			if e := g.bindResource(req, raw); e != nil {
				g.fail(req, e)
				return
			}
		}
		if upProto == model.ProtoCustomJSON && ok && u.TotalTokens == 0 && len(req.attempts) > 0 {
			// Custom JSON contract: a usage block that explicitly reports zero counts is a
			// known, zero-consumption answer, unlike a reply that reports no usage at all.
			req.attempts[len(req.attempts)-1].UsageStatus = model.UsageConfirmed
		}
	}
	out := raw
	if req.localMode == "local_history" {
		out = g.cacheConversation(req, raw)
	}
	if upProto != req.proto {
		out, err = convertResponse(raw, upProto, req.proto, req.model)
		if err != nil {
			g.fail(req, newErr(502, "conversion_failed", "Failed converting upstream response: "+err.Error()))
			return
		}
	}
	status := http.StatusOK
	if upProto == model.ProtoCustomJSON {
		// "Returned as-is" includes the upstream's success status (200 / 201 / 202 ...);
		// the converting protocols keep normalising to 200 as their clients expect.
		status = resp.StatusCode
	}
	w.Header().Set("Content-Type", "application/json")
	if req.sampledFrames > 0 {
		w.Header().Set("X-YZ-Sampled-Frames", strconv.Itoa(req.sampledFrames))
	}
	w.WriteHeader(status)
	n, werr := dst.Write(out)
	req.log.ClientWriteMs = tw.spent.Milliseconds()
	if werr == nil && n > 0 {
		req.log.FirstContentMs = max(1, time.Since(req.start).Milliseconds()) // body accepted by the connection
	}
	req.wrote = true
	if werr != nil {
		req.log.FailureStage = "response_body"
		req.log.Result, req.log.StatusCode, req.log.Error = "client_error", 499, "client disconnected"
	} else {
		req.log.Result, req.log.StatusCode = "success", status
	}
	g.finish(req)
}

// chainStream pipes a first conversion stage into a second one.
func chainStream(body io.Reader, w io.Writer, flush func(), model string, cancel context.CancelFunc,
	first func(io.Reader, io.Writer) (*convert.Usage, error),
	second func(io.Reader) (*convert.Usage, error)) (*convert.Usage, error) {
	pr, pw := io.Pipe()
	var firstUsage *convert.Usage
	var firstErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		firstUsage, firstErr = first(body, pw)
		pw.Close()
	}()
	u, err := second(pr)
	// The second stage may return on the terminal event before the first stage has
	// stored its usage; closing the read end unblocks pw.Write, and cancelling the
	// upstream context on error unblocks a stalled upstream read immediately.
	if err != nil && cancel != nil {
		cancel()
	}
	pr.Close()
	<-done
	if err == nil && firstErr != nil && !errors.Is(firstErr, io.ErrClosedPipe) {
		err = firstErr
	}
	if u == nil || u.TotalTokens == 0 {
		u = firstUsage
	} else if firstUsage != nil {
		// Internal billing fields are not carried by the intermediate Chat JSON.
		if u.CacheWriteTokens == 0 {
			u.CacheWriteTokens = firstUsage.CacheWriteTokens
		}
		if !u.CacheWriteSplit && u.CacheWriteLongTokens == 0 {
			u.CacheWriteSplit = firstUsage.CacheWriteSplit
			u.CacheWriteLongTokens = firstUsage.CacheWriteLongTokens
		}
		if u.ServiceTier == "" {
			u.ServiceTier = firstUsage.ServiceTier
		}
	}
	return u, err
}

func convertResponse(raw []byte, upProto, clientProto, model string) ([]byte, error) {
	var chat *convert.ChatResponse
	switch upProto {
	case "openai-completions":
		chat = &convert.ChatResponse{}
		if err := json.Unmarshal(raw, chat); err != nil {
			return nil, err
		}
	case "anthropic-messages":
		var ar convert.AnthropicResponse
		if err := json.Unmarshal(raw, &ar); err != nil {
			return nil, err
		}
		chat = convert.AnthropicToChatResponse(&ar, model)
	case "openai-responses":
		var err error
		chat, err = convert.ResponsesToChatResponse(raw, model)
		if err != nil {
			return nil, err
		}
	case "gemini-generate":
		var err error
		chat, err = convert.GeminiToChatResponse(raw, model)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("unsupported upstream protocol " + upProto)
	}
	chat.Model = model
	switch clientProto {
	case "openai-completions":
		return json.Marshal(chat)
	case "anthropic-messages":
		return json.Marshal(convert.ChatToAnthropicResponse(chat, model))
	case "openai-responses":
		return json.Marshal(convert.ChatToResponsesResponse(chat, model))
	case "gemini-generate":
		return json.Marshal(convert.ChatToGeminiResponse(chat, model))
	}
	return raw, nil
}

// setUsage records the usage reported by the attempt that produced the response on that
// attempt's record (the last one) and classifies how trustworthy it is. complete is
// false when the upstream stream ended before its terminal event. The request-level
// numbers are derived later in finish() from all attempts.
func setUsage(req *request, u convert.Usage, known bool, complete bool) {
	if len(req.attempts) == 0 {
		return
	}
	a := &req.attempts[len(req.attempts)-1]
	a.CompletionWindow = req.window
	a.PromptTokens = int64(u.PromptTokens)
	a.CompletionTokens = int64(u.CompletionTokens)
	if u.PromptTokensDetails != nil {
		req.log.CachedTokens = int64(u.PromptTokensDetails.CachedTokens)
	}
	if u.CacheWriteTokens > 0 {
		req.log.CacheWriteTokens = int64(u.CacheWriteTokens)
	}
	if req.longCache && !u.CacheWriteSplit {
		u.CacheWriteLongTokens = u.CacheWriteTokens
	}
	if u.CacheWriteLongTokens > 0 {
		a.CacheWriteLongTokens = int64(u.CacheWriteLongTokens)
	}
	if u.ServiceTier != "" {
		a.ServiceTier = u.ServiceTier
	}
	total := a.PromptTokens + a.CompletionTokens
	if total == 0 && u.TotalTokens > 0 && !u.Partial {
		total = int64(u.TotalTokens)
		a.PromptTokens = total
	}
	switch {
	case known && total > 0 && complete && !u.Partial:
		a.UsageStatus = model.UsageConfirmed
	case known && total > 0:
		a.UsageStatus = model.UsagePartial // e.g. prompt tokens seen, output cut short
	default:
		a.UsageStatus = model.UsageUnknown // the upstream processed the request but reported nothing
	}
}

// extractSystem returns system / developer / instructions text for compliance checks.
func extractSystem(proto string, raw map[string]json.RawMessage) string {
	switch proto {
	case model.ProtoGemini:
		var si convert.GeminiContent
		_ = json.Unmarshal(raw["systemInstruction"], &si)
		var sb strings.Builder
		for _, p := range si.Parts {
			if p.Text != "" {
				sb.WriteString(p.Text)
				sb.WriteByte('\n')
			}
		}
		return strings.TrimSpace(sb.String())
	case model.ProtoAnthropicMessages:
		var s string
		if json.Unmarshal(raw["system"], &s) == nil {
			return s
		}
		var blocks []convert.AnthropicContentBlock
		_ = json.Unmarshal(raw["system"], &blocks)
		var sb strings.Builder
		for _, b := range blocks {
			if b.Type == "text" {
				sb.WriteString(b.Text)
				sb.WriteByte('\n')
			}
		}
		return strings.TrimSpace(sb.String())
	case model.ProtoOpenAIResponses:
		var sb strings.Builder
		var s string
		if json.Unmarshal(raw["instructions"], &s) == nil && s != "" {
			sb.WriteString(s)
			sb.WriteByte('\n')
		}
		var items []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw["input"], &items) == nil {
			for _, it := range items {
				if it.Role != "system" && it.Role != "developer" {
					continue
				}
				if t := extractAnyText(it.Content); t != "" {
					sb.WriteString(t)
					sb.WriteByte('\n')
				}
			}
		}
		return strings.TrimSpace(sb.String())
	default:
		var msgs []convert.ChatMessage
		_ = json.Unmarshal(raw["messages"], &msgs)
		var sb strings.Builder
		for _, m := range msgs {
			if m.Role == "system" || m.Role == "developer" {
				var s string
				if json.Unmarshal(m.Content, &s) == nil {
					sb.WriteString(s)
				} else {
					var parts []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					}
					_ = json.Unmarshal(m.Content, &parts)
					for _, p := range parts {
						if p.Type == "text" {
							sb.WriteString(p.Text)
						}
					}
				}
				sb.WriteByte('\n')
			}
		}
		return strings.TrimSpace(sb.String())
	}
}

// extractText pulls the latest user text and the message count for routing/compliance.
func extractText(proto string, raw map[string]json.RawMessage) (string, int) {
	switch proto {
	case model.ProtoGemini:
		var contents []convert.GeminiContent
		_ = json.Unmarshal(raw["contents"], &contents)
		for i := len(contents) - 1; i >= 0; i-- {
			if contents[i].Role == "model" {
				continue
			}
			var sb strings.Builder
			for _, p := range contents[i].Parts {
				if p.Text != "" {
					sb.WriteString(p.Text)
					sb.WriteByte('\n')
				}
			}
			if sb.Len() > 0 {
				return strings.TrimSpace(sb.String()), len(contents)
			}
		}
		return "", len(contents)
	case model.ProtoAnthropicMessages:
		var msgs []convert.AnthropicMessage
		_ = json.Unmarshal(raw["messages"], &msgs)
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role != "user" {
				continue
			}
			var s string
			if json.Unmarshal(msgs[i].Content, &s) == nil {
				return s, len(msgs)
			}
			var blocks []convert.AnthropicContentBlock
			_ = json.Unmarshal(msgs[i].Content, &blocks)
			var sb strings.Builder
			for _, b := range blocks {
				if b.Type == "text" {
					sb.WriteString(b.Text)
					sb.WriteByte('\n')
				}
			}
			if sb.Len() > 0 {
				return strings.TrimSpace(sb.String()), len(msgs)
			}
		}
		return "", len(msgs)
	case model.ProtoOpenAIResponses:
		var s string
		if json.Unmarshal(raw["input"], &s) == nil {
			return s, 1
		}
		var items []struct {
			Role    string          `json:"role"`
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(raw["input"], &items)
		for i := len(items) - 1; i >= 0; i-- {
			if items[i].Role != "user" {
				continue
			}
			var cs string
			if json.Unmarshal(items[i].Content, &cs) == nil {
				return cs, len(items)
			}
			var parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			_ = json.Unmarshal(items[i].Content, &parts)
			var sb strings.Builder
			for _, p := range parts {
				if p.Type == "input_text" || p.Type == "text" {
					sb.WriteString(p.Text)
					sb.WriteByte('\n')
				}
			}
			if sb.Len() > 0 {
				return strings.TrimSpace(sb.String()), len(items)
			}
		}
		return "", len(items)
	default:
		var msgs []convert.ChatMessage
		_ = json.Unmarshal(raw["messages"], &msgs)
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role != "user" {
				continue
			}
			var s string
			if json.Unmarshal(msgs[i].Content, &s) == nil {
				return s, len(msgs)
			}
			var parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			_ = json.Unmarshal(msgs[i].Content, &parts)
			var sb strings.Builder
			for _, p := range parts {
				if p.Type == "text" {
					sb.WriteString(p.Text)
					sb.WriteByte('\n')
				}
			}
			if sb.Len() > 0 {
				return strings.TrimSpace(sb.String()), len(msgs)
			}
		}
		return "", len(msgs)
	}
}

func extractAnyText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var sb strings.Builder
		for _, p := range parts {
			switch {
			case p.Text != "":
				sb.WriteString(p.Text)
				sb.WriteByte('\n')
			case p.Type == "tool_result" && len(p.Content) > 0:
				if inner := extractAnyText(p.Content); inner != "" {
					sb.WriteString(inner)
					sb.WriteByte('\n')
				}
			}
		}
		return strings.TrimSpace(sb.String())
	}
	return ""
}

// extractComplianceText collects all user-supplied turns and tool outputs across the
// conversation (plus system/developer prompts when includeSystem is true), separate from
// extractText (which returns only the latest user turn for smart routing).
func extractComplianceText(proto string, raw map[string]json.RawMessage, includeSystem bool) string {
	var sb strings.Builder
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(s)
	}
	if includeSystem {
		add(extractSystem(proto, raw))
	}
	switch proto {
	case model.ProtoGemini:
		var contents []convert.GeminiContent
		_ = json.Unmarshal(raw["contents"], &contents)
		for _, c := range contents {
			if c.Role == "model" {
				continue
			}
			for _, p := range c.Parts {
				if p.Text != "" {
					add(p.Text)
				}
				if p.FunctionResponse != nil && len(p.FunctionResponse.Response) > 0 {
					if b, err := json.Marshal(p.FunctionResponse.Response); err == nil {
						add(string(b))
					}
				}
			}
		}
	case model.ProtoAnthropicMessages:
		var msgs []convert.AnthropicMessage
		_ = json.Unmarshal(raw["messages"], &msgs)
		for _, m := range msgs {
			if m.Role != "user" {
				continue
			}
			add(extractAnyText(m.Content))
		}
	case model.ProtoOpenAIResponses:
		var s string
		if json.Unmarshal(raw["input"], &s) == nil {
			add(s)
		} else {
			var items []struct {
				Role    string          `json:"role"`
				Type    string          `json:"type"`
				Content json.RawMessage `json:"content"`
				Output  json.RawMessage `json:"output"`
			}
			_ = json.Unmarshal(raw["input"], &items)
			for _, it := range items {
				switch {
				case it.Role == "user":
					add(extractAnyText(it.Content))
				case it.Type == "function_call_output":
					if t := extractAnyText(it.Output); t != "" {
						add(t)
					} else if len(it.Output) > 0 {
						add(string(it.Output))
					}
				}
			}
		}
	default:
		var msgs []convert.ChatMessage
		_ = json.Unmarshal(raw["messages"], &msgs)
		for _, m := range msgs {
			if m.Role == "user" || m.Role == "tool" {
				add(extractAnyText(m.Content))
			}
		}
	}
	return sb.String()
}
