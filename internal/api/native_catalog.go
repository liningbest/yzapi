package api

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	"yzapi/internal/gateway"
	"yzapi/internal/model"
	"yzapi/internal/provider"
)

// Mixed OpenAI relays keep their existing discovery protocol. Never send
// alternate auth headers or request Codex paths on a native endpoint.
func nativeCatalogProtocol(typ string, protocols []string) string {
	if typ != model.TypeText || slices.Contains(protocols, model.ProtoCustomJSON) || hasReasoningProtocol(typ, protocols) {
		return ""
	}
	claude, gemini := slices.Contains(protocols, model.ProtoAnthropicMessages), slices.Contains(protocols, model.ProtoGemini)
	if !claude && !gemini {
		return ""
	}
	if claude && !gemini {
		return model.ProtoAnthropicMessages
	}
	return model.ProtoGemini
}

func catalogProvider(key string) bool {
	p, ok := provider.Get(key)
	return !ok || p.Discover && p.DiscoverProbe == "" && p.DiscoverAPI == ""
}

type nativePage struct {
	Error  json.RawMessage
	Data   []json.RawMessage `json:"data"`
	Models []json.RawMessage `json:"models"`
	More   bool              `json:"has_more"`
	Last   string            `json:"last_id"`
	Next   string            `json:"nextPageToken"`
}

type nativeFlag struct {
	Supported *bool `json:"supported"`
}

func (f nativeFlag) enabled() bool { return f.Supported != nil && *f.Supported }

type nativeEntry struct {
	ID                         string
	Name                       string
	Thinking                   json.RawMessage
	ThinkingLevels             []string
	SupportedThinkingLevels    []string
	SupportedGenerationMethods []string
	Capabilities               struct {
		Thinking struct {
			nativeFlag
			Types map[string]nativeFlag
		}
		Effort     map[string]json.RawMessage
		Images     nativeFlag `json:"image_input"`
		PDF        nativeFlag `json:"pdf_input"`
		Structured nativeFlag `json:"structured_outputs"`
		Async      nativeFlag `json:"async_tools"`
		Batch      nativeFlag
		Citations  nativeFlag
		Code       nativeFlag `json:"code_execution"`
		Context    nativeFlag `json:"context_management"`
		Tools      struct {
			nativeFlag
			Web  nativeFlag `json:"web_search"`
			Code nativeFlag `json:"code_execution"`
		} `json:"server_tools"`
	}
}

func parseNativeEntry(raw json.RawMessage, proto string) (string, *gateway.NativeCapabilities) {
	var row nativeEntry
	if json.Unmarshal(raw, &row) != nil {
		return "", nil
	}
	id := row.ID
	n := &gateway.NativeCapabilities{Protocol: proto}
	add := func(name string, ok bool) {
		if ok {
			n.Features = append(n.Features, name)
		}
	}
	if proto == model.ProtoAnthropicMessages {
		c := row.Capabilities
		// A partial declaration is still useful for reasoning controls, but
		// cannot be turned into the strict Models API capabilities object.
		n.Thinking = c.Thinking.enabled()
		effortSupported := string(c.Effort["supported"])
		n.MessagesComplete = (effortSupported == "true" || effortSupported == "false") &&
			c.Thinking.Supported != nil && c.Tools.Supported != nil
		for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
			var v nativeFlag
			if json.Unmarshal(c.Effort[level], &v) != nil || v.Supported == nil {
				if level != "xhigh" { // optional in the SDK
					n.MessagesComplete = false
				}
				continue
			}
			if effortSupported != "false" && v.enabled() {
				n.Levels = append(n.Levels, level)
			}
		}
		add("effort", effortSupported == "true")
		record := func(name string, v nativeFlag) {
			if v.Supported == nil {
				n.MessagesComplete = false
			}
			add(name, v.enabled())
		}
		for _, typ := range []string{"adaptive", "between_tools", "disabled", "enabled"} {
			record(typ, c.Thinking.Types[typ])
		}
		record("image_input", c.Images)
		record("pdf_input", c.PDF)
		record("structured_outputs", c.Structured)
		record("web_search", c.Tools.Web)
		record("code_execution", c.Tools.Code)
		record("async_tools", c.Async)
		record("batch", c.Batch)
		record("citations", c.Citations)
		record("programmatic_code_execution", c.Code)
		record("context_management", c.Context)
		if c.Tools.Supported != nil && c.Tools.enabled() != (c.Tools.Web.enabled() || c.Tools.Code.enabled()) {
			n.MessagesComplete = false
		}
	} else {
		if row.Name != "" {
			id = strings.TrimPrefix(row.Name, "models/")
		}
		n.Thinking = string(row.Thinking) == "true"
		// Gemini's standard boolean does not specify a budget or effort range.
		// Some compatible catalogs additionally enumerate accepted levels.
		if string(row.Thinking) != "false" {
			levels := row.SupportedThinkingLevels
			if len(levels) == 0 {
				levels = row.ThinkingLevels
			}
			for _, level := range []string{"minimal", "low", "medium", "high"} {
				if slices.ContainsFunc(levels, func(v string) bool { return strings.EqualFold(v, level) }) {
					n.Levels = append(n.Levels, level)
					n.Thinking = true
				}
			}
		}
		for _, method := range []string{"generateContent", "streamGenerateContent", "countTokens", "createCachedContent"} {
			add(method, slices.Contains(row.SupportedGenerationMethods, method))
		}
	}
	if len(id) > 512 {
		return "", nil
	}
	if !n.MessagesComplete && !n.Thinking && len(n.Features) == 0 && len(n.Levels) == 0 {
		return id, nil
	}
	return id, n
}

// Native negative declarations always override generic compatibility fields.
func compatibleNative(raw json.RawMessage, proto string) *gateway.NativeCapabilities {
	var flags struct {
		Capabilities struct{ Effort struct{ Supported *bool } }
		Thinking     *bool
	}
	if json.Unmarshal(raw, &flags) != nil || flags.Capabilities.Effort.Supported != nil && !*flags.Capabilities.Effort.Supported || flags.Thinking != nil && !*flags.Thinking {
		return nil
	}
	return compatibleDeclaration(raw, proto, true)
}

func versionedNativeFallback(proto, base string, status int) bool {
	return proto == model.ProtoAnthropicMessages && (status == 404 || status == 405) && !strings.HasSuffix(base, "/v1")
}

// Follow only opaque cursors, never upstream URLs. Incomplete pagination
// must not turn an older complete catalog into a negative result.
func (s *Server) readNativeCatalog(ctx context.Context, base, key, proxy, proto string, first []byte, protocols ...string) (map[string]gateway.Reasoning, []string) {
	rows := map[string]gateway.Reasoning{}
	names := []string{}
	// A failed continuation invalidates capabilities, but completed pages
	// still provide useful names for manual mapping.
	var completed []string
	seen := map[string]bool{}
	cursors := map[string]bool{}
	path := base + "/models"
	budget := 8 << 20
	for page := 0; page < 20; page++ {
		raw := first
		if page != 0 || raw == nil {
			var code int
			raw, code = s.fetchCatalogProtocol(ctx, path, key, proxy, proto)
			if page == 0 && versionedNativeFallback(proto, base, code) {
				base += "/v1"
				path = base + "/models"
				raw, code = s.fetchCatalogProtocol(ctx, path, key, proxy, proto)
			}
			if code != 200 {
				return nil, completed
			}
		}
		budget -= len(raw)
		var p nativePage
		if budget < 0 || json.Unmarshal(raw, &p) != nil || len(p.Error) > 0 && string(p.Error) != "null" {
			return nil, completed
		}
		values, cursor, param := p.Models, p.Next, "pageToken"
		if proto == model.ProtoAnthropicMessages && p.Data != nil || p.Models == nil {
			values, cursor, param = p.Data, "", "after_id"
			if p.More {
				if p.Last == "" {
					return nil, completed
				}
				cursor = p.Last
			}
		}
		if values == nil {
			var obj map[string]json.RawMessage
			if page == 0 && json.Unmarshal(raw, &obj) == nil && obj != nil && len(obj) == 0 {
				return nil, []string{}
			}
			return nil, completed
		}
		if len(protocols) > 1 {
			readInlineNative(raw, protocols, rows)
		}
		for _, v := range values {
			id, n := parseNativeEntry(v, proto)
			if id == "" {
				var fallback struct{ ID, Name, Slug string }
				if json.Unmarshal(v, &fallback) != nil {
					return nil, completed
				}
				id = fallback.ID
				if id == "" {
					id = strings.TrimPrefix(fallback.Name, "models/")
				}
				if id == "" {
					id = fallback.Slug
				}
				if len(id) > 512 {
					return nil, completed
				}
			}
			// A protocol-specific entry takes precedence over generic fields,
			// including an explicitly empty declaration on a single-protocol relay.
			var scoped struct {
				ByProtocol map[string]json.RawMessage `json:"protocol_capabilities"`
			}
			if json.Unmarshal(v, &scoped) == nil && scoped.ByProtocol[proto] != nil {
				v = scoped.ByProtocol[proto]
				_, n = parseNativeEntry(v, proto)
			}
			if n == nil {
				n = compatibleNative(v, proto)
			}
			if id == "" {
				return nil, completed
			}
			if !seen[id] {
				seen[id] = true
				names = append(names, id)
			}
			if n != nil {
				r := rows[id]
				r.Declare(n)
				rows[id] = r
			}
		}
		completed = names
		if cursor == "" {
			return rows, names
		}
		if len(cursor) > 4096 || cursors[cursor] {
			return nil, completed
		}
		cursors[cursor] = true
		path = base + "/models?" + param + "=" + url.QueryEscape(cursor)
	}
	return nil, completed
}
