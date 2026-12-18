package gateway

import (
	"encoding/json"
	"strings"

	"yzapi/internal/model"
)

// effortRank orders reasoning effort levels from lowest to highest.
func effortRank(e string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(e)) {
	case "none":
		return 0, true
	case "minimal":
		return 1, true
	case "low":
		return 2, true
	case "medium":
		return 3, true
	case "high":
		return 4, true
	case "xhigh":
		return 5, true
	case "max":
		return 6, true
	case "persistent":
		return 7, true
	}
	return 0, false
}

// effortBudgetCap maps a named reasoning effort cap to an equivalent thinking token
// budget ceiling for Anthropic thinking.budget_tokens and Gemini thinkingBudget.
func effortBudgetCap(maxEff string) int {
	switch strings.ToLower(strings.TrimSpace(maxEff)) {
	case "none":
		return 0
	case "minimal":
		return 1024
	case "low":
		return 4096
	case "medium":
		return 10000
	case "high":
		return 24576
	case "xhigh":
		return 32768
	case "max":
		return 65536
	case "persistent":
		return 131072
	default:
		return 0
	}
}

// anthropicEffortValue maps a group max_reasoning_effort to a valid Anthropic
// output_config.effort value ("low" | "medium" | "high" | "max"). Returns "" for "none".
func anthropicEffortValue(maxEff string) string {
	switch strings.ToLower(strings.TrimSpace(maxEff)) {
	case "none":
		return ""
	case "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "max", "persistent":
		return "max"
	default:
		return "low"
	}
}

// ValidReasoningEffort reports whether e is a valid group max_reasoning_effort value.
func ValidReasoningEffort(e string) bool {
	if e == "" {
		return true
	}
	_, ok := effortRank(e)
	return ok
}

func spliceSpan(req *request, sp byteSpan, replacement []byte) {
	out := make([]byte, 0, len(req.body)-(sp.end-sp.start)+len(replacement))
	out = append(out, req.body[:sp.start]...)
	out = append(out, replacement...)
	out = append(out, req.body[sp.end:]...)
	req.body = out
	req.raw = nil
	if sc, err := scanJSONFields(req.body, req.proto == model.ProtoOpenAIResponses || req.proto == model.ProtoOpenAIChat); err == nil {
		// prepareNative also derives video from tools, not only input media.
		sc.video = sc.video || req.scan.video
		req.scan = sc
	}
}

func effortExceeds(cur string, maxRank int) bool {
	if strings.EqualFold(strings.TrimSpace(cur), "disabled") {
		return false
	}
	r, ok := effortRank(cur)
	if !ok {
		// Unrecognized effort values cannot bypass the group cap.
		return strings.TrimSpace(cur) != ""
	}
	return r > maxRank
}

// enforceReasoningEffort checks or caps reasoning/thinking effort across OpenAI Chat
// (reasoning_effort), OpenAI Responses (reasoning.effort), Anthropic (output_config.effort
// and thinking.budget_tokens), and Gemini (generationConfig.thinkingConfig).
// Fast path: returns nil immediately with 0 allocations when the group has no cap
// or the request declares none of these fields.
func enforceReasoningEffort(req *request) *GatewayError {
	if req == nil || req.proto == model.ProtoCustomJSON || (req.apiType != "" && req.apiType != model.TypeText) || req.codexPersistent || req.group == nil || req.group.MaxReasoningEffort == "" || req.form != nil {
		return nil
	}
	if !req.scan.effortSpan.valid() &&
		!req.scan.reasoningSpan.valid() &&
		!req.scan.outputConfigSpan.valid() &&
		!req.scan.thinkingSpan.valid() &&
		!req.scan.generationConfigSpan.valid() {
		return nil
	}
	maxEff := strings.ToLower(strings.TrimSpace(req.group.MaxReasoningEffort))
	maxRank, ok := effortRank(maxEff)
	if !ok {
		return nil
	}
	budgetCap := effortBudgetCap(maxEff)
	reject := strings.EqualFold(req.group.ReasoningEffortAction, "reject")

	// 1. Top-level "reasoning_effort": "<level>" (OpenAI Chat Completions)
	if req.scan.effortSpan.valid() {
		if cur, ok := decodeJSONStringFast(req.body[req.scan.effortSpan.start:req.scan.effortSpan.end]); ok && !(req.proto == model.ProtoOpenAIChat && strings.EqualFold(strings.TrimSpace(cur), "ultra")) && effortExceeds(cur, maxRank) {
			if reject {
				return newErr(400, "reasoning_effort_exceeded", "Requested reasoning effort '"+cur+"' exceeds group limit '"+maxEff+"'")
			}
			quoted, _ := json.Marshal(maxEff)
			spliceSpan(req, req.scan.effortSpan, quoted)
		}
	}

	// 2. Top-level "reasoning": {"effort": "<level>", ...} (OpenAI Responses API)
	if req.scan.reasoningSpan.valid() {
		seg := req.body[req.scan.reasoningSpan.start:req.scan.reasoningSpan.end]
		var obj map[string]json.RawMessage
		if json.Unmarshal(seg, &obj) == nil && obj != nil {
			if rawEff, exists := obj["effort"]; exists {
				if cur, ok := decodeJSONStringFast(rawEff); ok && !(req.proto == model.ProtoOpenAIResponses && strings.EqualFold(strings.TrimSpace(cur), "ultra")) && effortExceeds(cur, maxRank) {
					if reject {
						return newErr(400, "reasoning_effort_exceeded", "Requested reasoning effort '"+cur+"' exceeds group limit '"+maxEff+"'")
					}
					obj["effort"], _ = json.Marshal(maxEff)
					if updated, err := json.Marshal(obj); err == nil {
						spliceSpan(req, req.scan.reasoningSpan, updated)
					}
				}
			}
		}
	}

	// 3. Top-level "output_config": {"effort": "<level>", ...} (Anthropic Messages API)
	hasOutputConfigEffort := false
	if req.scan.outputConfigSpan.valid() {
		seg := req.body[req.scan.outputConfigSpan.start:req.scan.outputConfigSpan.end]
		var obj map[string]json.RawMessage
		if json.Unmarshal(seg, &obj) == nil && obj != nil {
			if rawEff, exists := obj["effort"]; exists {
				hasOutputConfigEffort = true
				if cur, ok := decodeJSONStringFast(rawEff); ok && effortExceeds(cur, maxRank) {
					if reject {
						return newErr(400, "reasoning_effort_exceeded", "Requested output_config.effort '"+cur+"' exceeds group limit '"+maxEff+"'")
					}
					if anthEff := anthropicEffortValue(maxEff); anthEff == "" {
						delete(obj, "effort")
					} else {
						obj["effort"], _ = json.Marshal(anthEff)
					}
					if updated, err := json.Marshal(obj); err == nil {
						spliceSpan(req, req.scan.outputConfigSpan, updated)
					}
				}
			}
		}
	}

	// 4. Top-level "thinking": {"type": "enabled"|"adaptive", "budget_tokens": N} (Anthropic)
	if req.scan.thinkingSpan.valid() {
		seg := req.body[req.scan.thinkingSpan.start:req.scan.thinkingSpan.end]
		var obj map[string]json.RawMessage
		if json.Unmarshal(seg, &obj) == nil && obj != nil {
			var typ string
			_ = json.Unmarshal(obj["type"], &typ)
			typ = strings.ToLower(strings.TrimSpace(typ))
			changed := false
			needAdaptiveEffortCap := false
			if maxRank == 0 && (typ == "enabled" || typ == "adaptive") {
				if reject {
					return newErr(400, "reasoning_effort_exceeded", "Extended thinking is not allowed under group limit 'none'")
				}
				obj["type"], _ = json.Marshal("disabled")
				delete(obj, "budget_tokens")
				changed = true
			} else if rawBudget, exists := obj["budget_tokens"]; exists {
				var budget int
				if json.Unmarshal(rawBudget, &budget) == nil && budget > budgetCap {
					if reject {
						return newErr(400, "reasoning_effort_exceeded", "Requested thinking.budget_tokens exceeds group limit '"+maxEff+"'")
					}
					if budgetCap <= 0 {
						obj["type"], _ = json.Marshal("disabled")
						delete(obj, "budget_tokens")
					} else {
						obj["budget_tokens"], _ = json.Marshal(budgetCap)
					}
					changed = true
				}
			} else if typ == "adaptive" && maxRank < 4 && !hasOutputConfigEffort {
				// Anthropic adaptive thinking without explicit output_config.effort defaults
				// to high effort (rank 4); enforce the group's lower ceiling.
				if reject {
					return newErr(400, "reasoning_effort_exceeded", "Adaptive thinking defaults to high effort and exceeds group limit '"+maxEff+"'")
				}
				needAdaptiveEffortCap = true
			}
			if changed {
				if updated, err := json.Marshal(obj); err == nil {
					spliceSpan(req, req.scan.thinkingSpan, updated)
				}
			}
			if needAdaptiveEffortCap {
				anthEff := anthropicEffortValue(maxEff)
				if req.scan.outputConfigSpan.valid() {
					ocSeg := req.body[req.scan.outputConfigSpan.start:req.scan.outputConfigSpan.end]
					var oc map[string]json.RawMessage
					if json.Unmarshal(ocSeg, &oc) == nil && oc != nil {
						oc["effort"], _ = json.Marshal(anthEff)
						if updated, err := json.Marshal(oc); err == nil {
							spliceSpan(req, req.scan.outputConfigSpan, updated)
						}
					}
				} else if req.scan.closeBrace > 0 {
					effJSON, _ := json.Marshal(anthEff)
					prefix := []byte(`"output_config":{"effort":`)
					if req.scan.hasFields {
						prefix = []byte(`,"output_config":{"effort":`)
					}
					ins := make([]byte, 0, len(prefix)+len(effJSON)+1)
					ins = append(ins, prefix...)
					ins = append(ins, effJSON...)
					ins = append(ins, '}')
					spliceSpan(req, byteSpan{start: req.scan.closeBrace, end: req.scan.closeBrace}, ins)
				}
			}
		}
	}

	// 5. Top-level "generationConfig": {"thinkingConfig": {"thinkingLevel": ..., "thinkingBudget": ...}} (Gemini)
	if req.scan.generationConfigSpan.valid() {
		seg := req.body[req.scan.generationConfigSpan.start:req.scan.generationConfigSpan.end]
		var genCfg map[string]json.RawMessage
		if json.Unmarshal(seg, &genCfg) == nil && genCfg != nil {
			if rawTC, exists := genCfg["thinkingConfig"]; exists {
				var tc map[string]json.RawMessage
				if json.Unmarshal(rawTC, &tc) == nil && tc != nil {
					changed := false
					if rawLvl, ok := tc["thinkingLevel"]; ok {
						if cur, ok := decodeJSONStringFast(rawLvl); ok && effortExceeds(cur, maxRank) {
							if reject {
								return newErr(400, "reasoning_effort_exceeded", "Requested thinkingLevel '"+cur+"' exceeds group limit '"+maxEff+"'")
							}
							replacement := maxEff
							if cur == strings.ToUpper(cur) {
								replacement = strings.ToUpper(maxEff)
							}
							tc["thinkingLevel"], _ = json.Marshal(replacement)
							changed = true
						}
					}
					if rawBud, ok := tc["thinkingBudget"]; ok {
						var bud int
						if json.Unmarshal(rawBud, &bud) == nil && (bud > budgetCap || (bud < 0 && budgetCap == 0)) {
							if reject {
								return newErr(400, "reasoning_effort_exceeded", "Requested thinkingBudget exceeds group limit '"+maxEff+"'")
							}
							tc["thinkingBudget"], _ = json.Marshal(budgetCap)
							changed = true
						}
					}
					if changed {
						if tcBytes, err := json.Marshal(tc); err == nil {
							genCfg["thinkingConfig"] = tcBytes
							if updated, err := json.Marshal(genCfg); err == nil {
								spliceSpan(req, req.scan.generationConfigSpan, updated)
							}
						}
					}
				}
			}
		}
	}

	return nil
}
