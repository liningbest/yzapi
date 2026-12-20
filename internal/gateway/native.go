package gateway

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"gorm.io/gorm"

	"yzapi/internal/model"
)

const (
	responsesPath = "/responses"
	filesPath     = "/files"
	compactPath   = "/responses/compact"
)

// NativeModel matches configured model names including version suffixes.
func NativeModel(list string, names ...string) bool {
	for _, pattern := range strings.Split(list, ",") {
		p := strings.TrimSpace(pattern)
		if p == "" {
			continue
		}
		for _, n := range names {
			if !strings.Contains(p, "/") {
				n = n[strings.LastIndex(n, "/")+1:]
			}
			if strings.EqualFold(n, p) || len(n) > len(p) && strings.EqualFold(n[:len(p)], p) && strings.IndexByte("-@:", n[len(p)]) >= 0 {
				return true
			}
		}
	}
	return false
}

func (req *request) isFile() bool {
	return req.proto == model.ProtoOpenAIResponses && req.endpointPath == filesPath
}

func (req *request) fieldBytes(span byteSpan) []byte { return req.body[span.start:span.end] }

// prepareNative runs after authentication and model authorization, before any
// conversion, retry or upstream call. Never downgrade stateful operations.
func (g *Gateway) prepareNative(req *request) *GatewayError {
	if req.isFile() {
		req.nativeOnly = true
		return nil
	}
	s := &req.scan
	if req.proto != model.ProtoOpenAIResponses && req.proto != model.ProtoOpenAIChat {
		return nil
	}
	if s.reasoningSpan.valid() {
		obj := jsonObject(req.fieldBytes(s.reasoningSpan))
		for key := range obj {
			if (key != "effort" && strings.EqualFold(key, "effort")) || (key != "experimental" && strings.EqualFold(key, "experimental")) {
				return ErrBadJSON
			}
		}
		for key := range jsonObject(obj["experimental"]) {
			if key != "persistent" && strings.EqualFold(key, "persistent") {
				return ErrBadJSON
			}
		}
	}
	for _, id := range s.fileIDs {
		if e := g.pinResource(req, filesPath, id); e != nil {
			return e
		}
		if req.bound.ServerVideo {
			if e := req.validateServerVideo(); e != nil {
				return e
			}
		}
	}
	if req.ws != nil {
		if s.background || req.endpointPath != "" {
			return newErr(400, "invalid_ws_request", "Use HTTP for background or compact requests")
		}
		if req.ws.pin != nil {
			if req.bound != nil && (req.bound.AccountID != req.ws.pin.AccountID || req.bound.APIKeyHash != req.ws.pin.APIKeyHash) {
				return newErr(400, "incompatible_resources", "Resource not available on this connection")
			}
			req.bound = req.ws.pin
		}
	}
	if effort, _ := decodeJSONStringFast(req.fieldBytes(s.effortSpan)); s.effortSpan.valid() && codexEffort(effort) {
		return newErr(400, "invalid_reasoning", "Use reasoning.effort on Responses")
	}
	if req.proto != model.ProtoOpenAIResponses {
		if s.reasoningSpan.valid() && codexEffort(jsonString(jsonObject(req.fieldBytes(s.reasoningSpan)), "effort")) {
			return newErr(400, "invalid_reasoning", "Use Responses for Codex Persistent")
		}
		if req.bound != nil {
			req.nativeOnly = true
		}
		if s.background || s.hasPrevRespID || (s.reasoningSpan.valid() && jsonObject(jsonObject(req.fieldBytes(s.reasoningSpan))["experimental"])["persistent"] != nil) {
			return newErr(400, "responses_required", "Use /v1/responses for stateful requests")
		}
		return nil
	}
	if req.ws != nil && req.ws.bridge && s.hasPrevRespID && req.ws.lastID == s.previousID && req.ws.unstored {
		return newErr(400, "previous_response_not_found", "Resend full input for a stateless HTTP fallback")
	}
	if s.hasPrevRespID && !(req.ws != nil && req.ws.lastID != "" && s.previousID == req.ws.lastID) {
		if e := g.pinResource(req, responsesPath, s.previousID); e != nil {
			return e
		}
	}
	// Keep stateless conversion available outside the protected model list.
	req.nativeOnly = req.localMode != "" || req.ws != nil || req.bound != nil || req.endpointPath != "" || s.background
	var tools []struct {
		Type      string          `json:"type"`
		Execution json.RawMessage `json:"execution"`
	}
	clock := false
	if s.tools.valid() {
		if json.Unmarshal(req.fieldBytes(s.tools), &tools) != nil {
			return ErrBadJSON
		}
		hasClientRead := false
		for _, t := range tools {
			if t.Type == "video_read" {
				execution, _ := decodeJSONStringFast(t.Execution)
				hasClientRead = hasClientRead || execution != "server"
				req.serverReadTool = !hasClientRead && len(s.fileIDs) > 0
				s.video = true
			}
			if t.Type == "clock" {
				clock = true
			}
		}
	}
	if req.endpointPath == compactPath && (req.stream || s.background) {
		return newErr(400, "invalid_compact", "Compaction is synchronous")
	}
	var options struct {
		TTL  string `json:"ttl"`
		Mode string `json:"mode"`
	}
	if s.cacheOptions.valid() {
		if json.Unmarshal(req.fieldBytes(s.cacheOptions), &options) != nil {
			return ErrBadJSON
		}
	}
	// Mixed TTLs use the upstream split. Only infer 12h for unambiguous legacy usage.
	usesDefault := s.defaultTTL || options.Mode != "explicit"
	req.longCache = s.longTTL || (usesDefault && options.TTL == "12h")
	if req.longCache && (s.shortTTL || (usesDefault && options.TTL != "12h")) {
		req.longCache = false
	}
	if s.reasoningSpan.valid() {
		reasoning := jsonObject(req.fieldBytes(s.reasoningSpan))
		persistent := jsonObject(reasoning["experimental"])["persistent"]
		req.requestedEffort = strings.ToLower(strings.TrimSpace(jsonString(reasoning, "effort")))
		if req.log != nil {
			req.log.RequestedEffort = logEffort(req.requestedEffort)
			if persistent != nil {
				req.log.RequestedEffort = "persistent"
			}
		}
		if req.localMode != "" && (codexEffort(req.requestedEffort) || persistent != nil) {
			return newErr(400, "invalid_local_mode", "Persistent requires a native request")
		}
		if codexEffort(req.requestedEffort) {
			if !req.group.AllowCodexPersistent {
				return newErr(403, "codex_persistent_disabled", "Codex Persistent is disabled for this group")
			}
			if persistent != nil || s.background || s.effortSpan.valid() || req.endpointPath != "" {
				return newErr(400, "invalid_persistent", "Codex Persistent requires a synchronous Responses turn")
			}
			if req.group.PersistentMaxTokens > 0 {
				return newErr(403, "persistent_limit_unsupported", "Subscription relays cannot guarantee the configured output limit")
			}
			req.codexPersistent, req.nativeOnly = true, true
			reasoning["effort"] = json.RawMessage(`"disabled"`)
			b, _ := json.Marshal(reasoning)
			spliceSpan(req, s.reasoningSpan, b)
			req.raw = nil
		}
		if persistent != nil {
			if !req.group.AllowPersistent {
				return newErr(403, "persistent_disabled", "Persistent reasoning is disabled for this group")
			}
			if reasoning["effort"] != nil || s.effortSpan.valid() || !clock || jsonString(jsonObject(persistent), "deadline") != "24h" || !s.background {
				return newErr(400, "invalid_persistent", "Use background=true, clock, deadline=24h and omit effort")
			}
			if cap := req.group.PersistentMaxTokens; cap > 0 {
				var n int
				if json.Unmarshal(req.fieldBytes(s.maxOutput), &n) != nil || n <= 0 || n > cap {
					return newErr(400, "persistent_output_limit", "Set max_output_tokens between 1 and "+strconv.Itoa(cap))
				}
			}
		}
	}
	if s.background {
		if s.backgroundOptions.valid() {
			req.window = jsonString(jsonObject(req.fieldBytes(s.backgroundOptions)), "completion_window")
			switch req.window {
			case "", "soonest":
				req.window = ""
			case "2h", "8h":
				if req.stream {
					return newErr(400, "invalid_completion_window", "Discounted completion windows require non-streaming background requests")
				}
			default:
				return newErr(400, "invalid_completion_window", "Unsupported completion window")
			}
		}
		if e := rejectCallbackFields(req.ensureRaw(), nil); e != nil {
			return e
		}
		if e := g.checkAsyncInflightLimit(req.principal.UserID); e != nil {
			return e
		}
		if !g.ledgerWritable() {
			return ErrLedgerUnavailable
		}
		req.asyncCreate = true
		req.endpointPath = responsesPath
	}
	return nil
}

func (g *Gateway) pinResource(req *request, endpoint, id string) *GatewayError {
	missing := newErr(400, "unknown_reference", "Unknown file_id or previous_response_id for this key. Use an ID created through this gateway.")
	if !validTaskID(id) {
		return missing
	}
	var t model.CustomTask
	err := g.db.Where("user_id = ? AND api_key_id = ? AND endpoint = ? AND task_id = ? AND native = ?", req.principal.UserID, req.principal.KeyID, endpoint, id, true).First(&t).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if endpoint != responsesPath {
			return missing
		}
		// Distinguish legacy IDs from an existing binding owned by another tenant.
		var count int64
		if err := g.db.Model(&model.CustomTask{}).Where("endpoint = ? AND task_id = ? AND native = ?", endpoint, id, true).Count(&count).Error; err != nil {
			return ErrTaskStore
		}
		if count != 0 || req.ws != nil || NativeModel(g.settings.Get().Basic.NativeResponsesModels, req.model) {
			return missing
		}
		req.legacyPrevious = true
		return nil
	}
	if err != nil {
		return ErrTaskStore
	}
	if t.TaskID != id {
		return missing
	}
	if b := req.bound; b != nil && (b.AccountID != t.AccountID || b.APIKeyHash != t.APIKeyHash) {
		return newErr(400, "incompatible_resources", "References belong to different upstream accounts or keys")
	}
	req.bound = &t
	return nil
}

func (u *Upstream) nativeKey(t *model.CustomTask) (string, int, string, bool) {
	for i, h := range u.APIKeyHashes {
		if h != "" && h == t.APIKeyHash && i < len(u.APIKeys) {
			return u.APIKeys[i], i, h, true
		}
	}
	return "", 0, "", false
}

func (req *request) selectKey(u *Upstream, h *healthTracker) (string, int, string, bool) {
	if req.bound != nil {
		key, i, hash, ok := u.nativeKey(req.bound)
		return key, i, hash, ok && h.availableKey(u.ID, hash)
	}
	if req.isFile() {
		// Keep consecutive uploads on the same healthy project where possible.
		for i, hash := range u.APIKeyHashes {
			if h.availableKey(u.ID, hash) {
				return u.APIKeys[i], i, hash, true
			}
		}
	}
	return u.pickKey(h)
}

func (g *Gateway) HandleCompact(w http.ResponseWriter, r *http.Request) {
	g.handleTextWith(w, r, model.ProtoOpenAIResponses, func(req *request) { req.endpointPath = compactPath })
}

func (g *Gateway) HandleFiles(w http.ResponseWriter, r *http.Request) {
	snap := g.snap.get()
	if snap.HasEndpoint(filesPath) || snap.HasAsyncEndpoint(filesPath) {
		g.HandleCustom(w, r)
		return
	}
	req := g.newRequest(w, r, model.ProtoOpenAIResponses)
	defer g.releaseBudget(req)
	req.endpointPath = filesPath
	req.markFileRequest()
	if r.Method == http.MethodGet {
		g.listFiles(req)
		return
	}
	if !isMultipart(r.Header.Get("Content-Type")) {
		g.HandleCustom(w, r)
		return
	}
	if e := g.prepare(req); e != nil {
		g.fail(req, e)
		return
	}
	if req.upload.local {
		g.storeImage(req)
		return
	}
	g.runSimple(req)
}

// Never relay a project-wide list. Return metadata saved at upload for this key.
func (g *Gateway) admitFileRead(req *request) func() {
	p, e := g.authenticate(req.r)
	if e != nil {
		g.fail(req, e)
		return nil
	}
	req.principal = p
	grp := resolveGroup(g.snap.get(), p.GroupID)
	if grp == nil {
		g.fail(req, ErrGroupDisabled)
		return nil
	}
	req.group = grp
	g.activeUsers.touch(p.UserID)
	g.keys.touch(p.KeyID)
	if e := g.rates.admitPair("k:"+strconv.FormatUint(uint64(p.KeyID), 10), p.KeyRPM, p.KeyTPM, "g:"+strconv.FormatUint(uint64(grp.ID), 10), grp.RequestsPerMinute, grp.TokensPerMinute); e != nil {
		g.fail(req, e)
		return nil
	}
	release, e := g.acquire(req)
	if e != nil {
		g.fail(req, e)
		return nil
	}
	return release
}

func (g *Gateway) listFiles(req *request) {
	release := g.admitFileRead(req)
	if release == nil {
		return
	}
	defer release()
	q := req.r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	p, grp := req.principal, req.group
	db := g.db.Model(&model.CustomTask{}).Where("user_id = ? AND api_key_id = ? AND endpoint = ? AND native = ?", p.UserID, p.KeyID, filesPath, true)
	if p.KeyModels != nil || grp.Allowed != nil {
		allowed := []string{}
		names := p.KeyModels
		if names == nil {
			names = map[string]bool{}
			for n := range grp.Allowed {
				names[n] = true
			}
			for n := range grp.ModelGroupNames {
				names[n] = true
			}
		}
		for name := range names {
			if grp.Allowed == nil || grp.Allowed[name] || grp.ModelGroupNames[name] {
				allowed = append(allowed, name)
			}
		}
		db = db.Where("request_model IN ?", allowed)
	}
	if purpose := q.Get("purpose"); purpose != "" && purpose != "user_data" {
		db = db.Where("1=0")
	}
	asc := q.Get("order") == "asc"
	// Native rows keep their existing cursor order. Local images form a
	// second page sequence. Messages clients only see Messages metadata.
	local := g.images.list(req, asc)
	cursor := q.Get("after")
	if req.anthropic {
		cursor = q.Get("after_id")
		if before := q.Get("before_id"); before != "" {
			i := slices.IndexFunc(local, func(f *imageFile) bool { return f.ID == before })
			if i < 0 || cursor != "" {
				g.fail(req, ErrEndpointNotFound)
				return
			}
			local = local[:i]
		}
		db = db.Where("1=0")
	}
	if strings.HasPrefix(cursor, imagePrefix) {
		i := slices.IndexFunc(local, func(f *imageFile) bool { return f.ID == cursor })
		if i < 0 {
			g.fail(req, ErrEndpointNotFound)
			return
		}
		local = local[i+1:]
		db = db.Where("1=0")
	} else if cursor != "" {
		var row model.CustomTask
		if db.Session(&gorm.Session{}).Where("task_id = ?", cursor).First(&row).Error != nil {
			g.fail(req, ErrEndpointNotFound)
			return
		}
		if asc {
			db = db.Where("id > ?", row.ID)
		} else {
			db = db.Where("id < ?", row.ID)
		}
	}
	if asc {
		db = db.Order("id asc")
	} else {
		db = db.Order("id desc")
	}
	var rows []model.CustomTask
	if err := db.Limit(limit + 1).Find(&rows).Error; err != nil {
		g.fail(req, ErrTaskStore)
		return
	}
	data := make([]json.RawMessage, 0, len(rows))
	first, last := "", ""
	for i, t := range rows {
		if i >= limit {
			break
		}
		if i == 0 {
			first = t.TaskID
		}
		last = t.TaskID
		data = append(data, json.RawMessage(t.FileMetadata))
	}
	for _, f := range local {
		if len(data) >= limit {
			break
		}
		if first == "" {
			first = f.ID
		}
		last = f.ID
		b, _ := json.Marshal(f.metadata())
		data = append(data, b)
	}
	result := map[string]any{"data": data, "first_id": first, "last_id": last, "has_more": len(rows)+len(local) > limit}
	if !req.anthropic {
		result["object"] = "list"
	} else if len(data) == 0 {
		result["first_id"] = nil
		result["last_id"] = nil
	}
	g.fileJSON(req, result)
}

func (g *Gateway) HandleResource(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	if len(parts) < 2 || len(parts) > 3 || !validTaskID(parts[1]) {
		writeErrorProto(w, model.ProtoOpenAIResponses, ErrEndpointNotFound)
		return
	}
	ep, sub := "/"+parts[0], ""
	if len(parts) == 3 {
		sub = "/" + parts[2]
	}
	if ep == filesPath && (g.snap.get().HasAsyncEndpoint(ep) || g.snap.get().HasEndpoint(ep)) {
		g.HandleCustom(w, r)
		return
	}
	req := g.newRequest(w, r, model.ProtoOpenAIResponses)
	defer g.releaseBudget(req)
	req.endpointPath = ep
	if ep == responsesPath && strings.HasPrefix(parts[1], localPrefix) {
		g.deleteContinuation(req, parts[1], sub)
		return
	}
	if ep == filesPath {
		req.markFileRequest()
		if strings.HasPrefix(parts[1], imagePrefix) {
			g.imageResource(req, parts[1], sub)
			return
		}
	}
	g.handleCustomTask(req, ep, parts[1], sub)
}

// Synchronous results only need an ownership binding. Their creating call
// accounts for the usage. Background calls use the durable settlement path.
func (g *Gateway) bindResource(req *request, raw []byte) *GatewayError {
	var obj struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if json.Unmarshal(raw, &obj) != nil || !validTaskID(obj.ID) {
		if req.isFile() || req.asyncCreate {
			return newErr(502, "missing_resource_id", "Upstream did not return a valid resource ID")
		}
		return nil
	}
	t := g.newTaskRecord(req, obj.ID, obj.Status)
	if t.Endpoint == "" {
		t.Endpoint = responsesPath
	}
	t.Native = true
	t.BillingState = model.TaskBillingBilled
	if req.isFile() {
		if len(raw) > 16384 {
			return newErr(502, "invalid_file_metadata", "Oversized file metadata")
		}
		t.FileMetadata = model.JSON(raw)
	}
	var saved bool
	if req.isFile() || req.asyncCreate {
		saved = g.insertTask(t)
	} else {
		saved = g.insertSyncBinding(t)
	}
	if !saved {
		if req.isFile() || req.asyncCreate {
			return ErrTaskStore
		}
		slog.Warn("sync response binding unavailable; returning upstream result", "request_id", req.id, "account", t.AccountID)
	}
	req.streamTask = t
	return nil
}

// Observe response.created before forwarding the ID, including when the caller
// disconnects before the final event. Subsequent GET and SSE settlement race on
// the same pending -> pending_log compare-and-set.
func (g *Gateway) responseObserver(req *request) func([]byte) error {
	if req.proto != model.ProtoOpenAIResponses || ((req.skipSyncBinding || req.scan.noStore) && !req.asyncCreate) {
		return nil
	}
	return func(raw []byte) error {
		if req.streamTask == nil {
			if req.asyncCreate {
				if e := g.bindAsyncTask(req, raw); e != nil {
					return e
				}
			} else if e := g.bindResource(req, raw); e != nil {
				return e
			}
		} else if req.asyncCreate && req.streamTask.BillingState == model.TaskBillingPending {
			g.trySettleAsyncTask(req.streamTask, raw)
		}
		return nil
	}
}

// fileModel chooses a permitted routing hint when the SDK omits X-YZ-Model.
// Only the upstream credential is pinned for subsequent model calls.
func (g *Gateway) fileModel(req *request) string {
	names := strings.Split(g.settings.Get().Basic.NativeResponsesModels, ",")
	for _, m := range req.snap.Models {
		if m.Type == model.TypeText && (m.Kind == "model" || req.group.ModelGroupNames[m.Name]) {
			names = append(names, m.Name)
		}
	}
	var permitted []string
	for n := range req.principal.KeyModels {
		permitted = append(permitted, n)
	}
	for n := range req.group.Allowed {
		permitted = append(permitted, n)
	}
	slices.Sort(permitted)
	fallback := ""
	for _, n := range append(names, permitted...) {
		n = strings.TrimSpace(n)
		if n == "" || req.principal.KeyModels != nil && !req.principal.KeyModels[n] || req.group.Allowed != nil && !req.group.Allowed[n] && !req.group.ModelGroupNames[n] {
			continue
		}
		models := []string{n}
		if mg := req.snap.GroupByName(n); mg != nil {
			models = mg.Models
		}
		for _, name := range models {
			ups := req.snap.UpstreamsFor(name)
			if len(ups) == 0 {
				ups = req.snap.PassthroughFor(model.TypeText)
			}
			for _, u := range ups {
				if req.upload.local && u.Type == model.TypeText {
					return n
				}
				route, invalid := u.uploadRoute(name, req.upload)
				if route != noUpload {
					return n
				}
				// Preserve the useful 400/413 when only restricted uploads exist.
				if invalid != nil && fallback == "" {
					fallback = n
				}
			}
		}
	}
	return fallback
}
