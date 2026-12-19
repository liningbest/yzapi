package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"yzapi/internal/model"
)

func codexEffort(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "persistent":
		return true
	}
	return false
}

// ServerVideoFeature uses /files plus server-executed video_read. The old
// cpa_video spelling remains valid for stored mappings and probe requests.
const ServerVideoFeature = "server_video"

func CanonicalResponseFeature(f string) string {
	if f == "cpa_video" {
		return ServerVideoFeature
	}
	return f
}

func ValidResponseFeature(f string) bool {
	switch CanonicalResponseFeature(f) {
	case "local_history", "local_frames", "basic", "websocket", "compact", "audio", "video", "files", "background", "storage", "cache", "codex_persistent", ServerVideoFeature:
		return true
	}
	return false
}

// Keep the old defaults explicit. Adding an option to the editor must never
// activate it for unmodified accounts, including compatibility passthrough.
func defaultResponseFeature(mode, f string) bool {
	switch mode {
	case "magpie", "cpa":
		return f == "websocket" || f == "compact" || f == "audio" || f == "codex_persistent"
	case "", "openai":
		switch f {
		case "websocket":
			return mode == "openai"
		case "compact", "audio", "video", "files", "background", "storage", "cache":
			return true
		}
	}
	return false
}

// Only an explicit Responses mapping can opt into catalog discovery.
// Never infer capabilities for a passthrough alias or a different protocol.
func (u *Upstream) ResponseCatalog(name string) Reasoning {
	actual, mapped := u.Mappings[name]
	if !mapped || u.Type != model.TypeText || !u.HasProtocol(model.ProtoOpenAIResponses) || u.HasProtocol(model.ProtoCustomJSON) {
		return Reasoning{}
	}
	if actual == "" {
		actual = name
	}
	return u.DiscoveredReasoning()[actual]
}

func (u *Upstream) feature(name, f string) bool {
	// Preset and manual grants do not require a catalog lookup on the hot path.
	if !u.paused(name, f) && EffectiveResponseFeature(u.ResponsesMode, u.ResponsesFeatures, u.MappingFeatures[name], f) {
		return true
	}
	return u.ResponseFeature(name, f).Enabled
}

func (u *Upstream) ResponseFeature(name, f string) FeatureState {
	state := ResolveResponseFeature(u.ResponsesMode, u.ResponsesFeatures, u.MappingFeatures[name], f, u.ResponseCatalog(name))
	if state.Listed && u.paused(name, f) {
		return FeatureState{}
	}
	return state
}

// Signed entries patch inherited features. Unsigned lists (including "basic")
// are the original complete overrides and must keep their existing semantics.
func InheritsResponseFeatures(features []string) bool {
	return len(features) == 0 || len(features[0]) > 0 && (features[0][0] == '+' || features[0][0] == '-')
}

func (u *Upstream) legacyPassthrough(name string) bool {
	return u.ResponsesMode == "" && InheritsResponseFeatures(u.MappingFeatures[name])
}

// Enabled controls forwarding. Listed excludes permissive compatibility defaults
// and preset-only Persistent. Automatic marks a positive upstream declaration.
type FeatureState struct {
	Enabled, Listed, Automatic bool
}

func EffectiveResponseFeature(mode string, account, features []string, f string) bool {
	return ResolveResponseFeature(mode, account, features, f, Reasoning{}).Enabled
}

func ResolveResponseFeature(mode string, account, features []string, f string, catalog Reasoning) FeatureState {
	if InheritsResponseFeatures(features) {
		for _, entry := range features {
			if len(entry) > 1 && entry[1:] == f {
				on := entry[0] == '+'
				return FeatureState{Enabled: on, Listed: on}
			}
		}
		if mode == "" || len(account) == 0 {
			if !LocalFeature(f) && (f == "codex_persistent" && catalog.Persistent || slices.Contains(catalog.Features, f)) {
				return FeatureState{Enabled: true, Listed: true, Automatic: true}
			}
			on := defaultResponseFeature(mode, f)
			return FeatureState{Enabled: on, Listed: on && mode != "" && f != "codex_persistent"}
		}
		features = account
	}
	on := slices.Contains(features, f) || f == ServerVideoFeature && slices.Contains(features, "cpa_video")
	return FeatureState{Enabled: on, Listed: on}
}

func (u *Upstream) supportsRequest(r *request, proto, name string) bool {
	if r.localMode != "" && (proto != model.ProtoOpenAIResponses || !u.localEnabled(name, r.localMode) || r.localParent != nil && (name != r.localParent.mapping || u.ProbeIdentity != r.localParent.identity || u.mapModel(name) != r.localParent.actual)) {
		return false
	}
	if r.ws != nil && ((!u.feature(name, "websocket") && !(u.paused(name, "websocket") && u.canBridge(r, name))) || r.ws.pin != nil && r.ws.baseURL != u.BaseURL) {
		return false
	}
	if r.codexPersistent && !u.feature(name, "codex_persistent") {
		return false
	}
	if r.proto != model.ProtoOpenAIResponses && r.proto != model.ProtoOpenAIChat {
		return true
	}
	if r.serverVideo {
		return proto == model.ProtoOpenAIResponses && u.feature(name, ServerVideoFeature)
	}
	if len(r.scan.fileIDs) > 0 && !u.feature(name, "files") {
		return false
	}
	if r.proto != model.ProtoOpenAIResponses {
		return true
	}
	if r.endpointPath == compactPath && !u.feature(name, "compact") {
		return false
	}
	if r.asyncCreate && !u.feature(name, "background") {
		return false
	}
	if r.scan.hasPrevRespID && (r.ws == nil || r.ws.lastID != r.scan.previousID) && !u.feature(name, "storage") {
		return false
	}
	legacy := u.legacyPassthrough(name)
	if legacy && len(u.MappingFeatures[name]) == 0 && !u.hasCorrections() {
		return true
	}
	if !legacy && proto != model.ProtoOpenAIResponses && (r.scan.audio || r.scan.video || r.scan.explicitStore || r.scan.cacheOptions.valid()) {
		return false
	}
	if r.scan.audio && !u.feature(name, "audio") {
		return false
	}
	// A server read against a full Files upload may use native streaming.
	// Do not grant client-managed tools to a server-only mapping.
	if r.scan.video && !u.feature(name, "video") && !(r.serverReadTool && u.feature(name, ServerVideoFeature)) {
		return false
	}
	if (r.scan.cacheOptions.valid() || r.scan.shortTTL || r.scan.longTTL || r.scan.defaultTTL) && !u.feature(name, "cache") {
		return false
	}
	if r.scan.explicitStore && !u.feature(name, "storage") && !r.asyncCreate {
		return false
	}
	return legacy || proto == model.ProtoOpenAIResponses || !r.nativeOnly
}

// HandleCodexModels advertises only configured, visible Responses mappings.
// A single account must support each advertised capability combination.
func (g *Gateway) HandleCodexModels(w http.ResponseWriter, r *http.Request) {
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
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"models": codexRows(snap, grp, p, r.URL.Query().Get("client_version"))})
}

// Old Codex builds cannot deserialize newer effort enum values. Leave
// unversioned requests and non-Codex clients on the complete catalog.
func oldCodex(version string, threshold int) bool {
	major, rest, _ := strings.Cut(strings.TrimPrefix(version, "v"), ".")
	minor, _, _ := strings.Cut(rest, ".")
	n, err := strconv.Atoi(minor)
	return major == "0" && err == nil && n >= 0 && n < threshold
}

func codexRows(snap *Snapshot, grp *GroupView, p *Principal, version string) []map[string]any {
	hideMax := oldCodex(version, 144)
	modern := !oldCodex(version, 177)
	canPersist := grp.AllowCodexPersistent && grp.PersistentMaxTokens == 0 && modern
	rows := []map[string]any{}
	for _, m := range snap.Models {
		if m.Type != model.TypeText || m.Kind != "model" || grp.Allowed != nil && !grp.Allowed[m.Name] || p.KeyModels != nil && !p.KeyModels[m.Name] {
			continue
		}
		var selected *Upstream
		for _, up := range snap.UpstreamsFor(m.Name) {
			meta := up.DiscoveredReasoning()[up.mapModel(m.Name)]
			eligible := canPersist && up.ResponseFeature(m.Name, "codex_persistent").Listed
			listed := len(meta.Levels) > 0 || eligible
			// A legacy catalog may declare media or transport without any
			// fixed levels. A permissive passthrough alone remains unlisted.
			if !listed && up.legacyPassthrough(m.Name) {
				for _, f := range meta.Features {
					if (f == "websocket" || f == "video" || modern && f == "audio") && up.ResponseFeature(m.Name, f).Listed {
						listed = true
						break
					}
				}
			}
			if !up.HasProtocol(model.ProtoOpenAIResponses) || (up.legacyPassthrough(m.Name) && !listed && len(up.MappingLevels[m.Name]) == 0) {
				continue
			}
			// Mappings are priority ordered. Prefer the first usable Persistent
			// account, otherwise keep the first eligible mapping.
			// A paused transport may have a native standby. Keep other
			// capabilities tied to the same mapping and respect Persistent.
			preferPersistent := eligible && selected != nil && !selected.ResponseFeature(m.Name, "codex_persistent").Listed
			if selected == nil || preferPersistent || selected.paused(m.Name, "websocket") && up.ResponseFeature(m.Name, "websocket").Listed && (!canPersist || eligible || !selected.ResponseFeature(m.Name, "codex_persistent").Listed) {
				selected = up
			}
			if (!canPersist || eligible) && !selected.paused(m.Name, "websocket") {
				break
			}
		}
		if selected == nil {
			continue
		}
		modes := []string{"text", "image"}
		declared := func(f string) bool {
			return selected.ResponseFeature(m.Name, f).Listed
		}
		if modern && declared("audio") {
			modes = append(modes, "audio")
		}
		row := map[string]any{"slug": m.Name, "display_name": m.Name, "visibility": "list", "supported_in_api": true, "prefer_websockets": declared("websocket"), "input_modalities": modes, "supports_video_read": declared("video")}
		if NativeModel("gpt-6.3-astra", selected.mapModel(m.Name)) {
			row["context_window"] = 272000
			row["max_context_window"] = 872000
		}
		row["base_instructions"] = "You are Codex, a coding assistant. Follow the user’s instructions and the project guidance."
		row["shell_type"] = "unified_exec"
		row["priority"] = len(rows)
		row["support_verbosity"] = false
		row["truncation_policy"] = map[string]any{"mode": "tokens", "limit": 10000}
		row["experimental_supported_tools"] = []string{}
		hints := catalogReasoning(snap, m.Name, grp, true, hideMax)
		levels := make([]map[string]string, 0, len(hints.Levels)+2)
		for _, v := range hints.Levels {
			levels = append(levels, map[string]string{"effort": v, "description": v})
		}
		if hints.Default != "" {
			row["default_reasoning_level"] = hints.Default
		}
		if hints.Ultra != "" {
			levels = append(levels, map[string]string{"effort": "ultra", "description": "Ultra"})
			row["multi_agent_reasoning_effort"] = hints.Ultra
			version := hints.MultiVersion
			if version == "" {
				version = "v2"
			}
			row["multi_agent_version"] = version
		}
		if canPersist && hints.Persistent {
			levels = append(levels, map[string]string{"effort": "persistent", "description": "Persistent"})
			row["supports_persistent"] = true
			// Codex owns the turn timer. Do not forward provider-supplied instructions.
			row["model_messages"] = map[string]any{"persistent_turn_budget": map[string]any{
				"budget_seconds": 86400, "instructions": "Work toward the requested goal within the allotted time.", "deadline_template": "Task deadline: {{ deadline }}",
			}}
		}
		row["supported_reasoning_levels"] = levels
		rows = append(rows, row)
	}
	return rows
}

func (u *Upstream) subscriptionEffort(name string) bool {
	// A manual block must also block the subscription wire spelling.
	return u.ResponsesMode == "magpie" || u.ResponsesMode == "cpa" || u.DiscoveredReasoning()[u.mapModel(name)].Persistent ||
		EffectiveResponseFeature(u.ResponsesMode, u.ResponsesFeatures, u.MappingFeatures[name], "codex_persistent")
}
