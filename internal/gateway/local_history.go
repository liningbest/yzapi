package gateway

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"yzapi/internal/model"
)

const localPrefix = "resp_yzlocal_"
const turnLimit = 256 << 10

type localMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type localConversation struct {
	user, key, account           uint
	model, mapping, actual, hash string
	identity                     [32]byte
	messages                     []localMessage
	expires                      time.Time
	timer                        *time.Timer
}
type localConversations struct {
	sync.Mutex
	rows map[string]*localConversation
}

func LocalFeature(f string) bool { return f == "local_history" || f == "local_frames" }
func (u *Upstream) localEnabled(name, mode string) bool {
	_, mapped := u.Mappings[name]
	return mapped && u.Type == model.TypeText && u.HasProtocol(model.ProtoOpenAIResponses) && !u.HasProtocol(model.ProtoCustomJSON) && LocalFeature(mode) && u.manualFeature(name, mode) && u.feature(name, mode)
}
func (r *request) localCandidates() []string {
	if mg := r.snap.GroupByName(r.model); mg != nil {
		return mg.Models
	}
	return []string{r.model}
}
func (g *Gateway) prepareLocal(r *request) *GatewayError {
	mode := r.r.Header.Get("X-YZ-Mode")
	prev := r.scan.previousID
	if !LocalFeature(mode) {
		if strings.HasPrefix(prev, localPrefix) {
			return newErr(400, "local_mode_required", "Use X-YZ-Mode: local_history")
		}
		return nil
	}
	invalid := newErr(400, "invalid_local_mode", "Use synchronous text input without tools, attachments or background settings for this mode")
	if mode == "local_frames" {
		r.auditBody = []byte(`{"media":"local_frames"}`)
	}
	if r.ws != nil || r.endpointPath != "" || r.scan.background || r.scan.tools.valid() || r.scan.configUpdate || len(r.scan.fileIDs) > 0 || r.model == r.snap.VirtualModel || r.scan.hasImageRef || r.scan.cacheOptions.valid() {
		return invalid
	}
	if mode == "local_history" && (r.stream || r.scan.explicitStore || r.scan.noStore || len(r.body) > turnLimit) || mode == "local_frames" && (r.scan.hasPrevRespID || r.scan.explicitStore) {
		return invalid
	}
	if mode == "local_frames" && !FrameToolsAvailable() {
		return newErr(503, "frame_decoder_unavailable", "Local video decoder unavailable")
	}
	allowed := false
	for _, name := range r.localCandidates() {
		for _, u := range r.snap.UpstreamsFor(name) {
			if u.localEnabled(name, mode) {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		return newErr(400, "local_mode_unavailable", "No eligible mapping for this mode")
	}
	r.localMode = mode
	if mode == "local_frames" {
		return nil
	}
	obj := r.ensureRaw()
	for k := range obj {
		switch k {
		case "input", "model", "stream", "store", "instructions", "max_output_tokens", "reasoning", "text", "temperature", "top_p", "previous_response_id", "service_tier":
		default:
			return invalid
		}
	}
	var input string
	if json.Unmarshal(obj["input"], &input) != nil || strings.TrimSpace(input) == "" {
		return invalid
	}
	if r.scan.hasPrevRespID {
		g.continuations.Lock()
		old := g.continuations.rows[prev]
		g.continuations.Unlock()
		if old == nil || !time.Now().Before(old.expires) || old.user != r.principal.UserID || old.key != r.principal.KeyID || old.model != r.model {
			return newErr(400, "unknown_reference", "Unknown or expired local response")
		}
		r.localParent = old
		r.bound = &model.CustomTask{AccountID: old.account, APIKeyHash: old.hash}
		r.localInput = append(r.localInput, old.messages...)
		delete(obj, "previous_response_id")
	}
	r.localInput = append(r.localInput, localMessage{"user", input})
	if len(r.localInput) > 31 {
		return newErr(400, "history_limit", "Start a new conversation after 16 turns")
	}
	r.auditBody = r.body
	obj["input"], _ = json.Marshal(r.localInput)
	obj["store"] = json.RawMessage("false")
	return g.replaceLocalBody(r, obj, turnLimit)
}
func (g *Gateway) replaceLocalBody(r *request, obj map[string]json.RawMessage, limit int) *GatewayError {
	wire, e := json.Marshal(obj)
	if e != nil {
		return ErrBadJSON
	}
	if len(wire) > limit || int64(len(wire)) > g.requestBodyLimit(r) {
		return ErrBodyTooLarge
	}
	if !g.bodyBudget.acquire(r.r.Context(), int64(len(wire)), time.Millisecond*50) {
		return ErrMemoryBudget
	}
	r.reserved += int64(len(wire))
	scan, e := scanRequestJSON(wire)
	if e != nil {
		return ErrBadJSON
	}
	r.scan, r.body, r.raw = scan, wire, nil
	return nil
}

// Retain only completed text. A full cache never turns a billed success into
// an error. The response header makes a non-resumable turn explicit.
func (g *Gateway) cacheConversation(r *request, raw []byte) []byte {
	r.w.Header().Set("X-YZ-Continuation", "unavailable")
	r.w.Header().Set("Cache-Control", "private, no-store")
	if len(r.localInput) >= 31 {
		r.w.Header().Set("X-YZ-Continuation", "limit")
		return raw
	}
	if len(raw) > turnLimit {
		return raw
	}
	var result struct {
		Status string
		Output []struct {
			Type, Role string
			Content    []struct{ Type, Text string }
		}
	}
	if json.Unmarshal(raw, &result) != nil || result.Status != "completed" {
		return raw
	}
	var text strings.Builder
	for _, item := range result.Output {
		if item.Type == "reasoning" {
			continue
		}
		if item.Type != "message" || item.Role != "assistant" {
			return raw
		}
		for _, part := range item.Content {
			if part.Type != "output_text" {
				return raw
			}
			text.WriteString(part.Text)
		}
	}
	if text.Len() == 0 {
		return raw
	}
	messages := append(r.localInput, localMessage{"assistant", text.String()})
	if b, _ := json.Marshal(messages); len(b) > turnLimit {
		return raw
	}
	up := r.snap.Accounts[r.log.AccountID]
	if up == nil || !up.localEnabled(r.mappingModel, "local_history") {
		return raw
	}
	c := &localConversation{user: r.principal.UserID, key: r.principal.KeyID, account: up.ID, model: r.model, mapping: r.mappingModel, actual: r.log.UpstreamModel, hash: r.usedKeyHash, identity: up.ProbeIdentity, messages: messages, expires: time.Now().Add(15 * time.Minute)}
	id := localPrefix + rand.Text()
	cache := &g.continuations
	cache.Lock()
	if cache.rows == nil {
		cache.rows = map[string]*localConversation{}
	}
	count := 0
	for _, v := range cache.rows {
		if v.user == c.user {
			count++
		}
	}
	if count >= 32 || len(cache.rows) >= 256 {
		cache.Unlock()
		return raw
	}
	cache.rows[id] = c
	c.timer = time.AfterFunc(time.Until(c.expires), func() { cache.Lock(); delete(cache.rows, id); cache.Unlock() })
	cache.Unlock()
	obj := jsonObject(raw)
	obj["id"], _ = json.Marshal(id)
	if r.localParent != nil {
		obj["previous_response_id"] = jsonObject(r.auditBody)["previous_response_id"]
	}
	out, _ := json.Marshal(obj)
	r.w.Header().Set("X-YZ-Continuation", "local; ttl=900")
	return out
}
func (g *Gateway) deleteContinuation(r *request, id, sub string) {
	release := g.admitFileRead(r)
	if release == nil {
		return
	}
	defer release()
	cache := &g.continuations
	cache.Lock()
	c := cache.rows[id]
	ok := c != nil && r.r.Method == http.MethodDelete && sub == "" && c.user == r.principal.UserID && c.key == r.principal.KeyID && time.Now().Before(c.expires)
	if ok {
		c.timer.Stop()
		delete(cache.rows, id)
	}
	cache.Unlock()
	if !ok {
		g.fail(r, ErrEndpointNotFound)
		return
	}
	g.fileJSON(r, map[string]any{"id": id, "deleted": true, "object": "response.deleted"})
}
