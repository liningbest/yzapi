package gateway

import (
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"yzapi/internal/model"
)

// Reasoning is an allowlisted view of a catalog entry. Never copy upstream
// instructions, names, descriptions or other free text to downstream clients.
type Reasoning struct {
	Levels       []string `json:"levels,omitempty"`
	Default      string   `json:"default,omitempty"`
	MultiVersion string   `json:"multi_agent_version,omitempty"`
	Ultra        string   `json:"ultra_effort,omitempty"`
	Persistent   bool     `json:"persistent,omitempty"`
	// A Persistent-only catalog leaves fixed levels unknown. A key pool
	// with declared but disjoint levels must reject explicit fixed efforts.
	NoCommonLevels bool `json:"-"`
}

var fixedLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

func FixedEffort(v string) bool { return slices.Contains(fixedLevels, v) }

// Ultra is a Codex client mode. Its wire value must itself be an allowed
// fixed level. Persistent is governed separately by codex_persistent.
func NormalizeReasoning(levels []string, def, multi string) Reasoning {
	clean := func(v string) string { return strings.ToLower(strings.TrimSpace(v)) }
	levels = slices.Clone(levels)
	for i, v := range levels {
		levels[i] = clean(v)
	}
	def, multi = clean(def), clean(multi)
	r := Reasoning{Persistent: slices.Contains(levels, "persistent")}
	for _, v := range fixedLevels {
		if slices.Contains(levels, v) {
			r.Levels = append(r.Levels, v)
		}
	}
	if slices.Contains(r.Levels, def) {
		r.Default = def
	}
	if slices.Contains(levels, "ultra") && len(r.Levels) > 0 {
		r.Ultra = r.Levels[len(r.Levels)-1]
		if slices.Contains(r.Levels, multi) {
			r.Ultra = multi
		}
	}
	return r
}

// The cache survives routing-only reloads. A different credential pool,
// provider, endpoint or proxy always starts with an empty catalog.
type reasoningCache struct {
	current atomic.Pointer[reasoningCatalog]
}
type reasoningCatalog struct {
	models           map[string]Reasoning
	refresh, expires time.Time
}

func (u *Upstream) NeedsReasoningRefresh() bool {
	if u.reasoning == nil {
		return false
	}
	c := u.reasoning.current.Load()
	return c == nil || time.Now().After(c.refresh)
}

// PublishReasoning takes ownership of an immutable, key-pool-wide result.
// An error never replaces working metadata with an empty or partial result.
func (u *Upstream) PublishReasoning(rows map[string]Reasoning) {
	if u.reasoning == nil {
		return
	}
	now := time.Now()
	next := reasoningCatalog{models: rows, refresh: now.Add(3 * time.Hour), expires: now.Add(6 * time.Hour)}
	if rows == nil {
		if c := u.reasoning.current.Load(); c != nil && now.Before(c.expires) {
			next = *c
		}
		next.refresh = now.Add(15 * time.Minute)
	}
	u.reasoning.current.Store(&next)
}

func (u *Upstream) DiscoveredReasoning() map[string]Reasoning {
	if u.reasoning != nil {
		if c := u.reasoning.current.Load(); c != nil && time.Now().Before(c.expires) {
			return c.models
		}
	}
	return nil
}

func (u *Upstream) reasoningFor(name string) Reasoning {
	actual := u.mapModel(name)
	r := u.DiscoveredReasoning()[actual]
	if manual := u.MappingLevels[name]; len(manual) > 0 {
		override := NormalizeReasoning(manual, r.Default, r.Ultra)
		override.Persistent = r.Persistent
		if override.Ultra != "" {
			override.MultiVersion = r.MultiVersion
		}
		return override
	}

	return r
}

func (u *Upstream) AllowedReasoning(name string, grp *GroupView) Reasoning {
	r := u.reasoningFor(name)
	// A directory entry never grants a subscription feature on its own.
	r.Persistent = u.advertisePersistent(name, r.Persistent) && grp.AllowCodexPersistent && grp.PersistentMaxTokens == 0
	if cap, ok := effortRank(grp.MaxReasoningEffort); ok {
		r.Levels = slices.DeleteFunc(slices.Clone(r.Levels), func(l string) bool { return effortExceeds(l, cap) })
		if r.Ultra != "" && !slices.Contains(r.Levels, r.Ultra) {
			if len(r.Levels) > 0 && strings.EqualFold(grp.ReasoningEffortAction, "downgrade") {
				r.Ultra = r.Levels[len(r.Levels)-1]
			} else {
				r.Ultra, r.MultiVersion = "", ""
			}
		}
	}
	return r.withDefault()
}

func (r Reasoning) withDefault() Reasoning {
	if !slices.Contains(r.Levels, r.Default) {
		r.Default = ""
		if slices.Contains(r.Levels, "medium") {
			r.Default = "medium"
		} else if len(r.Levels) > 0 {
			r.Default = r.Levels[0]
		}
	}
	return r
}

func (r *request) readEffort() string {
	var value string
	switch r.proto {
	case model.ProtoOpenAIChat:
		if r.scan.effortSpan.valid() {
			value, _ = decodeJSONStringFast(r.fieldBytes(r.scan.effortSpan))
		}
	case model.ProtoOpenAIResponses:
		if r.scan.reasoningSpan.valid() {
			value = jsonString(jsonObject(r.fieldBytes(r.scan.reasoningSpan)), "effort")
		}
	}
	return strings.ToLower(strings.TrimSpace(value))
}

// Prefer a declared match for explicit levels only. Keep unknown routes and
// legacy automatic mappings as fallbacks: a catalog may be incomplete.
func preferEffort(ordered []*Upstream, name, effort string, stickyID uint) {
	if len(ordered) < 2 || !FixedEffort(effort) {
		return
	}
	at := 0
	for i, u := range ordered {
		if i == 0 || u.Priority != ordered[i-1].Priority {
			at = i
		}
		if u.ID == stickyID {
			at = i + 1
			continue
		}
		levels := u.MappingLevels[name]
		if len(levels) == 0 {
			levels = u.DiscoveredReasoning()[u.mapModel(name)].Levels
		}
		if slices.Contains(levels, effort) {
			copy(ordered[at+1:i+1], ordered[at:i+1])
			ordered[at] = u
			at++
		}
	}
}

func (u *Upstream) acceptsFixed(name, effort string) bool {
	manual := u.MappingLevels[name]
	if effort == "" || effort == "disabled" || codexEffort(effort) {
		return true
	}
	if len(manual) > 0 {
		return FixedEffort(effort) && slices.Contains(manual, effort)
	}
	if !FixedEffort(effort) {
		return true
	}
	row := u.DiscoveredReasoning()[u.mapModel(name)]
	return !row.NoCommonLevels && (len(row.Levels) == 0 || slices.Contains(row.Levels, effort))
}

// Only resolve Ultra for the attempted mapping. A retry must be able to
// resolve the original selection against a different multi-agent default.
func (g *Gateway) buildUltraBody(r *request, proto, upstreamModel, level string) ([]byte, bool, error) {
	tmp := &request{body: r.body, scan: r.scan, proto: r.proto, stream: r.stream, includeUsage: r.includeUsage}
	b, _ := json.Marshal(level)
	if tmp.proto == model.ProtoOpenAIResponses {
		obj := jsonObject(tmp.fieldBytes(tmp.scan.reasoningSpan))
		obj["effort"] = b
		b, _ = json.Marshal(obj)
		spliceSpan(tmp, tmp.scan.reasoningSpan, b)
	} else {
		spliceSpan(tmp, tmp.scan.effortSpan, b)
	}
	return g.buildBody(tmp, proto, upstreamModel)
}

// A Codex history can contain durable effort changes. Validate only actual
// input controls, never function schemas, tool arguments or message text.
func (r *request) checkEffortUpdates() *GatewayError {
	var input []json.RawMessage
	if json.Unmarshal(r.fieldBytes(r.scan.inputSpan), &input) != nil {
		return nil
	}
	cap, limited := effortRank(r.group.MaxReasoningEffort)
	changed := false
	for i, item := range input {
		var header struct{ Type string }
		if json.Unmarshal(item, &header) != nil || header.Type != "configuration_update" {
			continue
		}
		obj := jsonObject(item)
		if !canonicalField(obj, "reasoning") {
			return ErrBadJSON
		}
		reasoning := jsonObject(obj["reasoning"])
		if !canonicalField(reasoning, "effort") || !canonicalField(reasoning, "experimental") {
			return ErrBadJSON
		}
		// Persistent is a turn-level authorization, never a history control.
		for key := range jsonObject(reasoning["experimental"]) {
			if strings.EqualFold(key, "persistent") {
				return newErr(400, "invalid_persistent", "Persistent reasoning is not valid in a configuration update")
			}
		}
		effort := strings.ToLower(strings.TrimSpace(jsonString(reasoning, "effort")))
		if effort == "" {
			continue
		}
		if r.log != nil {
			r.log.RequestedEffort = logEffort(effort)
		}
		if effort == "ultra" || effort == "disabled" || codexEffort(effort) || r.codexPersistent || r.requestedEffort == "ultra" {
			return newErr(400, "invalid_reasoning", "Use top-level reasoning.effort alone for special modes")
		}
		if limited && effortExceeds(effort, cap) {
			if strings.EqualFold(r.group.ReasoningEffortAction, "reject") {
				return newErr(400, "reasoning_effort_exceeded", "Reasoning update exceeds the group limit")
			}
			effort = r.group.MaxReasoningEffort

			reasoning["effort"], _ = json.Marshal(effort)
			obj["reasoning"], _ = json.Marshal(reasoning)
			input[i], _ = json.Marshal(obj)
			changed = true
		}
		r.updatedEfforts = append(r.updatedEfforts, effort)
	}
	if changed {
		body, _ := json.Marshal(input)
		spliceSpan(r, r.scan.inputSpan, body)
		r.raw = nil
	}
	return nil
}

func (u *Upstream) acceptsUpdates(name string, updates []string) bool {
	if len(u.MappingLevels[name]) > 0 {
		for _, effort := range updates {
			if !u.acceptsFixed(name, effort) {
				return false
			}
		}
	}
	return true
}

// Normalize a single unambiguous control key, never leave two spellings after a rewrite.
func canonicalField(obj map[string]json.RawMessage, key string) bool {
	for k, v := range obj {
		if k != key && strings.EqualFold(k, key) {
			if _, exists := obj[key]; exists {
				return false
			}
			delete(obj, k)
			obj[key] = v
		}
	}
	return true
}

// Presets allow forwarding for older installations, but only an explicit
// capability or a model-specific declaration is advertised to clients.
func (u *Upstream) advertisePersistent(name string, reported bool) bool {
	if !u.HasProtocol(model.ProtoOpenAIResponses) || !u.feature(name, "codex_persistent") {
		return false
	}
	f := u.MappingFeatures[name]
	return reported || slices.Contains(f, "codex_persistent") || slices.Contains(f, "+codex_persistent") ||
		InheritsResponseFeatures(f) && slices.Contains(u.ResponsesFeatures, "codex_persistent")
}

// A model may have several independently routable fixed levels. Never merge
// unrelated media capabilities or take Ultra's wire level from a different route.
func catalogReasoning(snap *Snapshot, name string, grp *GroupView, responsesOnly, hideMax bool) Reasoning {
	var out Reasoning
	var levels []string
	for _, u := range snap.UpstreamsFor(name) {
		if !u.HasProtocol(model.ProtoOpenAIResponses) && (responsesOnly || !u.HasProtocol(model.ProtoOpenAIChat)) {
			continue
		}
		info := u.AllowedReasoning(name, grp)
		levels = append(levels, info.Levels...)
		if out.Default == "" {
			out.Default = info.Default
		}
		if out.Ultra == "" && info.Ultra != "" && !hideMax {
			out.Ultra, out.MultiVersion = info.Ultra, info.MultiVersion
		}
		out.Persistent = out.Persistent || info.Persistent
	}
	for _, v := range fixedLevels {
		if (!hideMax || v != "max") && slices.Contains(levels, v) {
			out.Levels = append(out.Levels, v)
		}
	}
	return out.withDefault()
}
func addReasoningFields(entry map[string]any, mi ModelInfo, snap *Snapshot, grp *GroupView, version string) {
	if mi.Kind != "model" || mi.Type != model.TypeText {
		return
	}
	info := catalogReasoning(snap, mi.Name, grp, false, oldCodex(version, 144))
	if len(info.Levels) > 0 {
		entry["reasoning_levels"] = info.Levels
		entry["default_reasoning_level"] = info.Default
	}
}

// Only protocol enums belong in logs. Never record arbitrary user text.
func logEffort(v string) string {
	if FixedEffort(v) || v == "ultra" || v == "persistent" || v == "disabled" {
		return v
	}
	return ""
}
