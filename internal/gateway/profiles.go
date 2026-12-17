package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"yzapi/internal/model"
)

func codexEffort(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "persistent", "disabled":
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
	case "basic", "websocket", "compact", "audio", "video", "files", "background", "storage", "cache", "codex_persistent", ServerVideoFeature:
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

func (u *Upstream) feature(name, f string) bool {
	return EffectiveResponseFeature(u.ResponsesMode, u.ResponsesFeatures, u.MappingFeatures[name], f)
}

// Signed entries patch inherited features. Unsigned lists (including "basic")
// are the original complete overrides and must keep their existing semantics.
func InheritsResponseFeatures(features []string) bool {
	return len(features) == 0 || len(features[0]) > 0 && (features[0][0] == '+' || features[0][0] == '-')
}

func (u *Upstream) legacyPassthrough(name string) bool {
	return u.ResponsesMode == "" && InheritsResponseFeatures(u.MappingFeatures[name])
}

// EffectiveResponseFeature also drives the admin probe diff, including legacy inheritance.
func EffectiveResponseFeature(mode string, account, features []string, f string) bool {
	if InheritsResponseFeatures(features) {
		for _, entry := range features {
			if len(entry) > 1 && entry[1:] == f {
				return entry[0] == '+'
			}
		}
		if mode == "" || len(account) == 0 {
			return defaultResponseFeature(mode, f)
		}
		features = account
	}
	return slices.Contains(features, f) || f == ServerVideoFeature && slices.Contains(features, "cpa_video")
}

func (u *Upstream) supportsRequest(r *request, proto, name string) bool {
	if r.ws != nil && (!u.feature(name, "websocket") || r.ws.pin != nil && r.ws.baseURL != u.BaseURL) {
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
	if legacy && len(u.MappingFeatures[name]) == 0 {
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
	canPersist := grp.AllowCodexPersistent && grp.PersistentMaxTokens == 0
	rows := []map[string]any{}
	for _, m := range snap.Models {
		if m.Type != model.TypeText || m.Kind != "model" || grp.Allowed != nil && !grp.Allowed[m.Name] || p.KeyModels != nil && !p.KeyModels[m.Name] {
			continue
		}
		var selected *Upstream
		for _, up := range snap.UpstreamsFor(m.Name) {
			if !up.HasProtocol(model.ProtoOpenAIResponses) || up.legacyPassthrough(m.Name) {
				continue
			}
			// Mappings are priority ordered. Prefer the first usable Persistent
			// account, otherwise keep the first eligible mapping.
			if selected == nil || (canPersist && up.feature(m.Name, "codex_persistent")) {
				selected = up
			}
			if !canPersist || selected.feature(m.Name, "codex_persistent") {
				break
			}
		}
		if selected == nil {
			continue
		}
		modes := []string{"text", "image"}
		if selected.feature(m.Name, "audio") {
			modes = append(modes, "audio")
		}
		row := map[string]any{"slug": m.Name, "display_name": m.Name, "visibility": "list", "supported_in_api": true, "prefer_websockets": selected.feature(m.Name, "websocket"), "input_modalities": modes, "supports_video_read": selected.feature(m.Name, "video")}
		if NativeModel("gpt-6.3-astra", selected.mapModel(m.Name)) {
			row["context_window"] = 272000
			row["max_context_window"] = 872000
			levels := []map[string]string{}
			for _, v := range []string{"low", "medium", "high", "xhigh", "max"} {
				if cap, ok := effortRank(grp.MaxReasoningEffort); ok && effortExceeds(v, cap) {
					continue
				}
				levels = append(levels, map[string]string{"effort": v, "description": v})
			}
			if canPersist && selected.feature(m.Name, "codex_persistent") {
				levels = append(levels, map[string]string{"effort": "disabled", "description": "Persistent"})
				row["supports_persistent"] = true
			}
			row["supported_reasoning_levels"] = levels
		}
		rows = append(rows, row)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"models": rows})
}
