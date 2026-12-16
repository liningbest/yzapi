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

func (u *Upstream) subscription() bool {
	return u.ResponsesMode == "magpie" || u.ResponsesMode == "cpa"
}

// "basic" permits an explicit empty selection, distinct from preset defaults.
func ValidResponseFeature(mode, f string) bool {
	switch f {
	case "basic", "websocket", "compact", "audio", "video":
		return true
	case "files", "background", "storage", "cache":
		return mode == "openai"
	case "codex_persistent":
		return mode == "magpie" || mode == "cpa"
	}
	return false
}

func (u *Upstream) feature(f string) bool {
	if u.ResponsesMode == "" {
		return f != "codex_persistent" && f != "websocket"
	}
	if !ValidResponseFeature(u.ResponsesMode, f) {
		return false
	}
	if len(u.ResponsesFeatures) > 0 {
		return slices.Contains(u.ResponsesFeatures, f)
	}
	return !u.subscription() || f != "video"
}

func (u *Upstream) supportsRequest(r *request, proto string) bool {
	if r.ws != nil && (!u.feature("websocket") || r.ws.pin != nil && r.ws.baseURL != u.BaseURL) {
		return false
	}
	if r.codexPersistent && !u.feature("codex_persistent") {
		return false
	}
	if r.proto != model.ProtoOpenAIResponses && r.proto != model.ProtoOpenAIChat {
		return true
	}
	if len(r.scan.fileIDs) > 0 && !u.feature("files") {
		return false
	}
	if r.proto != model.ProtoOpenAIResponses {
		return true
	}
	if r.isFile() {
		return u.feature("files")
	}
	if r.endpointPath == compactPath && !u.feature("compact") {
		return false
	}
	if r.asyncCreate && !u.feature("background") {
		return false
	}
	if r.scan.hasPrevRespID && (r.ws == nil || r.ws.lastID != r.scan.previousID) && !u.feature("storage") {
		return false
	}
	if u.ResponsesMode == "" {
		return true
	}
	if proto != model.ProtoOpenAIResponses && (r.scan.audio || r.scan.video || r.scan.explicitStore || r.scan.cacheOptions.valid()) {
		return false
	}
	if r.scan.audio && !u.feature("audio") || r.scan.video && !u.feature("video") {
		return false
	}
	if (r.scan.cacheOptions.valid() || r.scan.shortTTL || r.scan.longTTL || r.scan.defaultTTL) && !u.feature("cache") {
		return false
	}
	if r.scan.explicitStore && !u.feature("storage") && !r.asyncCreate {
		return false
	}
	return proto == model.ProtoOpenAIResponses || !r.nativeOnly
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
			if !up.HasProtocol(model.ProtoOpenAIResponses) || up.ResponsesMode == "" {
				continue
			}
			// Mappings are priority ordered. Prefer the first usable Persistent
			// account, otherwise keep the first eligible mapping.
			if selected == nil || (canPersist && up.feature("codex_persistent")) {
				selected = up
			}
			if !canPersist || selected.feature("codex_persistent") {
				break
			}
		}
		if selected == nil {
			continue
		}
		modes := []string{"text", "image"}
		if selected.feature("audio") {
			modes = append(modes, "audio")
		}
		row := map[string]any{"slug": m.Name, "display_name": m.Name, "visibility": "list", "supported_in_api": true, "prefer_websockets": selected.feature("websocket"), "input_modalities": modes, "supports_video_read": selected.feature("video")}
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
			if canPersist && selected.feature("codex_persistent") {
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
