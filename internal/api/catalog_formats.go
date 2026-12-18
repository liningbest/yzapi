package api

import (
	"encoding/json"
	"slices"
	"strings"

	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

var textProtocols = []string{model.ProtoOpenAIChat, model.ProtoOpenAIResponses, model.ProtoAnthropicMessages, model.ProtoGemini}

func protocolLevels(p string) []string {
	switch p {
	case model.ProtoAnthropicMessages:
		return []string{"low", "medium", "high", "xhigh", "max"}
	case model.ProtoGemini:
		return []string{"minimal", "low", "medium", "high"}
	case model.ProtoOpenAIChat, model.ProtoOpenAIResponses:
		return []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
	}
	return nil
}

// Read only explicit catalog fields. These hints are for display and selection,
// never input to the Responses feature resolver or mandatory effort validation.
func compatibleDeclaration(raw json.RawMessage, proto string, scoped bool) *gateway.NativeCapabilities {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	var info, arch map[string]json.RawMessage
	json.Unmarshal(fields["model_info"], &info)
	json.Unmarshal(fields["architecture"], &arch)
	get := func(key string) json.RawMessage {
		if value, ok := fields[key]; ok {
			return value
		}
		return info[key]
	}
	yes := func(key string) bool { return string(get(key)) == "true" }
	list := func(raw json.RawMessage) []string {
		var out []string
		if len(raw) > 16384 || json.Unmarshal(raw, &out) != nil {
			return nil
		}
		return out
	}
	params := list(get("supported_parameters"))
	inputs := list(arch["input_modalities"])
	if inputs == nil {
		inputs = list(get("input_modalities"))
	}
	n := &gateway.NativeCapabilities{Protocol: proto}
	if string(get("supports_reasoning")) != "false" {
		var levels []string
		explicit := false
		keys := []string{"reasoning_effort_levels", "supported_reasoning_efforts", "supported_reasoning_effort_levels", "reasoning_efforts"}
		if scoped {
			keys = append(keys, "supported_reasoning_levels", "reasoning_levels", "levels")
		}
		for _, key := range keys {
			if b := get(key); b != nil {
				levels = catalogLevels(b)
				explicit = true
				break
			}
		}
		for _, l := range protocolLevels(proto) {
			if explicit && slices.Contains(levels, l) || !explicit && yes("supports_"+l+"_reasoning_effort") {
				n.Levels = append(n.Levels, l)
			}
		}
		n.Thinking = len(n.Levels) > 0 || yes("supports_reasoning") || yes("supports_thinking")
		if slices.Contains(params, "reasoning") || slices.Contains(params, "reasoning_effort") {
			n.Features = append(n.Features, "reasoning_parameter")
		}
	}
	add := func(name, key, modality, param string) {
		if string(get(key)) == "false" {
			return
		}
		if yes(key) || modality != "" && slices.Contains(inputs, modality) || param != "" && slices.Contains(params, param) {
			n.Features = append(n.Features, name)
		}
	}
	add("image_input", "supports_vision", "image", "")
	add("pdf_input", "supports_pdf_input", "", "")
	add("audio_input", "supports_audio_input", "audio", "")
	add("file_input", "supports_file_input", "file", "")
	add("video_input", "supports_video_input", "video", "")
	add("tools", "supports_function_calling", "", "tools")
	add("structured_outputs", "supports_response_schema", "", "structured_outputs")
	add("prompt_caching", "supports_prompt_caching", "", "")
	if !n.Thinking && len(n.Features) == 0 {
		return nil
	}
	return n
}

func readInlineNative(raw []byte, protocols []string, rows map[string]gateway.Reasoning) {
	var page nativePage
	if json.Unmarshal(raw, &page) != nil {
		return
	}
	for _, item := range append(page.Data, page.Models...) {
		var fields struct {
			ID, Slug, Name                                                                              string
			Capabilities, Thinking, SupportedThinkingLevels, ThinkingLevels, SupportedGenerationMethods json.RawMessage
			ByProtocol                                                                                  map[string]json.RawMessage `json:"protocol_capabilities"`
		}
		if json.Unmarshal(item, &fields) != nil {
			continue
		}
		id := fields.ID
		if id == "" {
			id = fields.Slug
		}
		if id == "" && strings.HasPrefix(fields.Name, "models/") {
			id = strings.TrimPrefix(fields.Name, "models/")
		}
		if id == "" || len(id) > 512 {
			continue
		}
		row := rows[id]
		for _, proto := range protocols {
			if !slices.Contains(textProtocols, proto) {
				continue
			}
			data := item
			scoped := fields.ByProtocol[proto]
			if scoped != nil {
				data = scoped
			}
			var n *gateway.NativeCapabilities
			switch proto {
			case model.ProtoAnthropicMessages:
				if scoped == nil && fields.Capabilities == nil {
					continue
				}
				_, n = parseNativeEntry(data, proto)
			case model.ProtoGemini:
				if scoped == nil && fields.SupportedThinkingLevels == nil && fields.ThinkingLevels == nil && fields.SupportedGenerationMethods == nil && string(fields.Thinking) != "true" {
					continue
				}
				_, n = parseNativeEntry(data, proto)
			default:
				n = compatibleDeclaration(data, proto, scoped != nil)
				if scoped != nil {
					if n == nil {
						n = &gateway.NativeCapabilities{Protocol: proto}
					}
					n.Scoped = true
				}
			}
			if n == nil && scoped != nil && (proto == model.ProtoAnthropicMessages || proto == model.ProtoGemini) {
				n = compatibleNative(data, proto)
			}
			if n != nil {
				row.Declare(n)
			}
		}
		if len(row.Declarations) > 0 {
			rows[id] = row
		}
	}
}
