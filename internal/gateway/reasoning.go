package gateway

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"yzapi/internal/model"
)

// NativeCapabilities describes a single native protocol, independent of Responses settings.
type NativeCapabilities struct {
	MessagesComplete bool     `json:"messages_complete,omitempty"` // all required flags explicitly reported
	Protocol         string   `json:"protocol"`
	Scoped           bool     `json:"scoped,omitempty"` // explicit per-protocol override, including an empty list
	Thinking         bool     `json:"thinking,omitempty"`
	Levels           []string `json:"levels,omitempty"`
	Features         []string `json:"features,omitempty"`
}

// CommonNative intersects compatible declarations without mutating either snapshot.
func CommonNative(first, other *NativeCapabilities) *NativeCapabilities {
	if first == nil || other == nil {
		// An empty pool intersection must not reopen the shared level list.
		for _, d := range []*NativeCapabilities{first, other} {
			if d != nil && d.Scoped {
				return &NativeCapabilities{Protocol: d.Protocol, Scoped: true}
			}
		}
		return nil
	}
	if first.Protocol != other.Protocol {
		return nil
	}
	n := *first
	n.Scoped = first.Scoped || other.Scoped
	n.MessagesComplete = first.MessagesComplete && other.MessagesComplete
	n.Thinking = first.Thinking && other.Thinking
	n.Levels = slices.DeleteFunc(slices.Clone(n.Levels), func(v string) bool { return !slices.Contains(other.Levels, v) })
	n.Features = slices.DeleteFunc(slices.Clone(n.Features), func(v string) bool { return !slices.Contains(other.Features, v) })
	if !n.MessagesComplete && !n.Scoped && !n.Thinking && len(n.Levels) == 0 && len(n.Features) == 0 {
		return nil
	}
	return &n
}

// Reasoning is an allowlisted view of a catalog entry. Never copy upstream
// instructions, names, descriptions or other free text to downstream clients.
type Reasoning struct {
	// Declarations never implicitly grant routing features. Native remains
	// readable for older snapshots and clients with a single native protocol.
	Declarations map[string]*NativeCapabilities `json:"declarations,omitempty"`
	Native       *NativeCapabilities            `json:"native,omitempty"`
	Levels       []string                       `json:"levels,omitempty"`
	Default      string                         `json:"default,omitempty"`
	MultiVersion string                         `json:"multi_agent_version,omitempty"`
	Ultra        string                         `json:"ultra_effort,omitempty"`
	Persistent   bool                           `json:"persistent,omitempty"`
	Features     []string                       `json:"responses_features,omitempty"`
	// A Persistent-only catalog leaves fixed levels unknown. A key pool
	// with declared but disjoint levels must reject explicit fixed efforts.
	NoCommonLevels bool   `json:"-"`
	PoolLevels     string `json:"pool_levels,omitempty"` // admin explanation, never a grant
}

func (r Reasoning) Declaration(proto string) *NativeCapabilities {
	if d := r.Declarations[proto]; d != nil && d.Protocol == proto {
		return d
	}
	if r.Native != nil && r.Native.Protocol == proto {
		return r.Native
	}
	return nil
}

func (r *Reasoning) Declare(d *NativeCapabilities) {
	if d == nil {
		return
	}
	if r.Declarations == nil {
		r.Declarations = make(map[string]*NativeCapabilities)
	}
	r.Declarations[d.Protocol] = d
	if d.Protocol == model.ProtoAnthropicMessages || d.Protocol == model.ProtoGemini {
		if r.Native == nil || r.Native.Protocol == d.Protocol || d.Protocol == model.ProtoAnthropicMessages {
			r.Native = d
		}
	}
}

// Filter the presentation layer only. Existing manual constraints still apply
// to OpenAI requests, independently of the native protocol declarations.
func (u *Upstream) AllowedLevels(name, proto string, levels []string, grp *GroupView) []string {
	cap, limited := effortRank(grp.MaxReasoningEffort)
	var manual []string
	if proto == model.ProtoOpenAIChat || proto == model.ProtoOpenAIResponses {
		manual = u.MappingLevels[name]
		row := u.DiscoveredReasoning()[u.mapModel(name)]
		if len(manual) == 0 {
			if row.NoCommonLevels {
				return nil
			}
			manual = row.Levels
		}
	}
	return slices.DeleteFunc(slices.Clone(levels), func(l string) bool {
		return !FixedEffort(l) || limited && effortExceeds(l, cap) || len(manual) > 0 && !slices.Contains(manual, l)
	})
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

func (u *Upstream) reasoningFor(name string) Reasoning {
	actual := u.mapModel(name)
	r := u.DiscoveredReasoning()[actual]
	if manual := u.MappingLevels[name]; len(manual) > 0 {
		override := NormalizeReasoning(manual, r.Default, r.Ultra)
		override.Persistent = r.Persistent
		override.Native = r.Native
		override.Declarations = r.Declarations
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
	r.Features = nil // raw declarations are admin-only
	if r.Native != nil || len(r.Declarations) > 0 {
		r.Declarations = maps.Clone(r.Declarations)
		if r.Native != nil {
			r.Declare(r.Native)
		}
		for proto, n := range r.Declarations {
			if n == nil {
				continue
			}
			d := *n
			if proto == model.ProtoOpenAIResponses && slices.Contains(n.Features, "audio_input") && !u.ResponseFeature(name, "audio").Listed {
				d.Features = slices.DeleteFunc(slices.Clone(n.Features), func(f string) bool { return f == "audio_input" })
				if !n.Scoped && len(d.Features) == 0 && !n.Thinking && len(n.Levels) == 0 {
					delete(r.Declarations, proto)
					continue
				}
			}
			d.Levels = u.AllowedLevels(name, proto, n.Levels, grp)
			r.Declare(&d)
		}
	}
	r.Persistent = grp.AllowCodexPersistent && grp.PersistentMaxTokens == 0 &&
		u.HasProtocol(model.ProtoOpenAIResponses) && u.ResponseFeature(name, "codex_persistent").Listed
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

// DisplayFor narrows shared OpenAI hints without changing the routing policy.
// A manual override is authoritative. An explicit empty scope hides inherited
// levels but does not forbid requests on an otherwise compatible relay.
func (r Reasoning) DisplayFor(proto string, manual bool) Reasoning {
	if d := r.Declaration(proto); !manual && d != nil && d.Scoped {
		r.Levels = d.Levels
		if !slices.Contains(r.Levels, r.Ultra) {
			r.Ultra, r.MultiVersion = "", ""
		}
		r = r.withDefault()
	}
	r.Native, r.Declarations, r.PoolLevels = nil, nil, ""
	return r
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

// Native output settings are audit data. They must never become OpenAI
// routing constraints, even when the account also supports OpenAI.
func (r *request) nativeLogEffort() string {
	var v string
	switch r.proto {
	case model.ProtoAnthropicMessages:
		if sp := r.scan.outputConfigSpan; sp.valid() {
			v = jsonString(jsonObject(r.fieldBytes(sp)), "effort")
		}
	case model.ProtoGemini:
		if sp := r.scan.generationConfigSpan; sp.valid() {
			config := jsonObject(r.fieldBytes(sp))
			v = jsonString(jsonObject(config["thinkingConfig"]), "thinkingLevel")
		}
	}
	v = strings.ToLower(strings.TrimSpace(v))
	if FixedEffort(v) {
		return v
	}
	return ""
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
		for _, p := range []string{model.ProtoOpenAIResponses, model.ProtoOpenAIChat} {
			if !u.HasProtocol(p) || (responsesOnly && p == model.ProtoOpenAIChat) {
				continue
			}
			display := info.DisplayFor(p, len(u.MappingLevels[name]) > 0)
			levels = append(levels, display.Levels...)
			if out.Default == "" {
				out.Default = display.Default
			}
			if out.Ultra == "" && display.Ultra != "" && !hideMax {
				out.Ultra, out.MultiVersion = display.Ultra, display.MultiVersion
			}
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

// Never combine native claims across protocols or advertise a level that
// another eligible account on the same protocol did not declare.
func nativeDeclaration(snap *Snapshot, name, proto string, grp *GroupView, conversion bool) *NativeCapabilities {
	var common *NativeCapabilities
	for _, u := range snap.UpstreamsFor(name) {
		if u.Type != model.TypeText || pickProto(u, proto, conversion) == "" {
			continue
		}
		if !u.HasProtocol(proto) {
			return nil // a converted fallback can drop the native settings
		}
		n := u.AllowedReasoning(name, grp).Declaration(proto)
		if n == nil || n.Protocol != proto {
			return nil
		}
		if common == nil {
			common = n
		} else {
			common = CommonNative(common, n)
			if common == nil {
				return nil
			}
		}
	}
	return common
}

// Emit only the native reasoning fields a Models client can use. Never copy
// upstream descriptions, tool availability or instructions into SDK responses.
func addMessagesThinking(entry map[string]any, mi ModelInfo, snap *Snapshot, grp *GroupView, conversion bool) {
	// Anthropic clients validate the complete shape when capabilities is
	// present. Advertise only fields confirmed on every eligible route.
	entry["lifecycle"] = "active"
	if mi.Kind != "model" || mi.Type != model.TypeText {
		return
	}
	n := nativeDeclaration(snap, mi.Name, model.ProtoAnthropicMessages, grp, conversion)
	// The whole block is optional. Omitting it preserves "unknown" on
	// partial catalogs and snapshots cached before presence was tracked.
	if n == nil || !n.MessagesComplete {
		return
	}
	flag := func(ok bool) map[string]bool { return map[string]bool{"supported": ok} }
	has := func(name string) bool { return slices.Contains(n.Features, name) }
	effort := map[string]any{"supported": len(n.Levels) > 0}
	for _, level := range []string{"low", "medium", "high", "max"} {
		effort[level] = flag(slices.Contains(n.Levels, level))
	}
	if slices.Contains(n.Levels, "xhigh") {
		effort["xhigh"] = flag(true)
	}
	entry["capabilities"] = map[string]any{
		"effort": effort,
		"thinking": map[string]any{"supported": n.Thinking, "types": map[string]any{
			"adaptive": flag(has("adaptive")), "between_tools": flag(has("between_tools")),
			"disabled": flag(has("disabled")), "enabled": flag(has("enabled")),
		}},
		"image_input": flag(has("image_input")), "pdf_input": flag(has("pdf_input")),
		"structured_outputs": flag(has("structured_outputs")),
		"server_tools": map[string]any{"supported": has("web_search") || has("code_execution"),
			"web_search": flag(has("web_search")), "code_execution": flag(has("code_execution"))},
		"async_tools": flag(has("async_tools")), "batch": flag(has("batch")), "citations": flag(has("citations")),
		"code_execution": flag(has("programmatic_code_execution")), "context_management": flag(has("context_management")),
	}
}

func addReasoningFields(entry map[string]any, mi ModelInfo, snap *Snapshot, grp *GroupView, version string) {
	if mi.Kind != "model" || mi.Type != model.TypeText {
		return
	}
	info := catalogReasoning(snap, mi.Name, grp, false, oldCodex(version, 144))
	if info.Persistent && !oldCodex(version, 177) {
		entry["supports_persistent"] = true
	}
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
