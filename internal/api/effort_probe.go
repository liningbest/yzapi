package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

// A probe tests a single saved mapping, protocol, fixed effort and credential.
// It cannot write routing settings or mint a Responses capability proof.
func (s *Server) testEffort(c *gin.Context) {
	if !s.admitProbe(c) {
		return
	}
	defer s.releaseProbe()
	id, ok := idParam(c)
	if !ok {
		return
	}
	var in struct {
		capabilityTarget
		Protocol string `json:"protocol"`
		Level    string `json:"level"`
		KeyIndex int    `json:"key_index"`
	}
	if c.ShouldBindJSON(&in) != nil || in.KeyIndex < 0 || !slices.Contains(protocolLevels(in.Protocol), in.Level) {
		badRequest(c, "invalid reasoning probe")
		return
	}
	a, m, rev, err := in.loadProtocol(s.db, id, false, in.Protocol)
	if err != nil {
		capabilityError(c, err)
		return
	}
	keys, err := s.capabilityKeys(a)
	if err != nil {
		serverError(c, err)
		return
	}
	if in.KeyIndex >= len(keys) {
		badRequest(c, "invalid key index")
		return
	}
	up := s.gw.Snapshot().AdminCatalog(id)
	if up == nil || !up.MatchesCatalog(a) || up.Mappings[m.RequestModel] != m.UpstreamModel {
		capabilityError(c, staleProbe)
		return
	}
	actual := m.UpstreamModel
	if actual == "" {
		actual = m.RequestModel
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 45*time.Second)
	defer cancel()
	probe := capabilityProbe{s: s, ctx: ctx, base: strings.TrimRight(a.BaseURL, "/"), proxy: a.ProxyURL, key: keys[in.KeyIndex], name: actual}
	r := probe.checkEffort(in.Protocol, in.Level)
	s.saveProbe(a, m, "effort/"+in.Protocol+"/"+in.Level, in.KeyIndex, r, nil)
	in.Revision = rev
	if _, _, _, err = in.loadProtocol(s.db, id, false, in.Protocol); err != nil {
		capabilityError(c, err)
		return
	}
	s.checks.record(effortScope(up, m.RequestModel, actual, in.Protocol, in.Level), in.KeyIndex, len(keys), r)
	c.JSON(200, gin.H{"revision": rev, "key_count": len(keys), "result": r})
}

func effortScope(up *gateway.Upstream, name, actual, proto, level string) probeScope {
	return probeScope{up.CatalogKey(), name, actual, "effort/" + proto + "/" + level}
}

func (s *Server) verifiedLevels(up *gateway.Upstream, name, actual, proto string) []string {
	return s.verifiedLevelsForKeys(up, name, actual, proto, len(up.APIKeys))
}

func (s *Server) verifiedLevelsForKeys(up *gateway.Upstream, name, actual, proto string, keyCount int) []string {
	s.checks.RLock()
	defer s.checks.RUnlock()
	if len(s.checks.results) == 0 {
		return nil
	}
	var out []string
	for _, l := range protocolLevels(proto) {
		if s.checks.verifiedLocked(effortScope(up, name, actual, proto, l), keyCount) {
			out = append(out, l)
		}
	}
	return out
}

func effortRequest(name, proto, level, challenge string) (string, string, any) {
	prompt := "Reply with exactly " + challenge + " and no other text."
	messages := []gin.H{{"role": "user", "content": prompt}}
	switch proto {
	case model.ProtoOpenAIChat:
		return "/chat/completions", "reasoning_effort", gin.H{"model": name, "messages": messages, "reasoning_effort": level, "max_completion_tokens": 256, "stream": false}
	case model.ProtoOpenAIResponses:
		return "/responses", "reasoning.effort", gin.H{"model": name, "input": prompt, "reasoning": gin.H{"effort": level}, "max_output_tokens": 256, "store": false, "stream": false}
	case model.ProtoAnthropicMessages:
		return "/messages", "output_config.effort", gin.H{"model": name, "messages": messages, "output_config": gin.H{"effort": level}, "max_tokens": 256, "stream": false}
	default:
		return "/models/" + url.PathEscape(name) + ":generateContent", "generationConfig.thinkingConfig.thinkingLevel", gin.H{"contents": []gin.H{{"role": "user", "parts": []gin.H{{"text": prompt}}}}, "generationConfig": gin.H{"thinkingConfig": gin.H{"thinkingLevel": strings.ToUpper(level)}, "maxOutputTokens": 256}}
	}
}

func (p *capabilityProbe) effortCall(proto, level, challenge string) (int, string, []byte) {
	path, param, body := effortRequest(p.name, proto, level, challenge)
	resp, err := p.s.upstreamRequest(p.ctx, http.MethodPost, p.base+path, p.key, proto, p.proxy, body)
	if err != nil {
		return 0, param, nil
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return 0, param, nil
	}
	return resp.StatusCode, param, raw
}

// Only the complete enum message identifies the rejected parameter without
// echoing the candidate. Generic validation errors are not enough.
var effortEnum = regexp.MustCompile(`^output_config\.effort: Input should be '[a-z]+'(, '[a-z]+')* or '[a-z]+'$`)

func effortRejected(status int, raw []byte, param, value string) bool {
	if status != 400 && status != 422 {
		return false
	}
	var r struct {
		Error struct {
			Param, Type, Status, Message string
			Code                         json.RawMessage
			Details                      []struct {
				Violations []struct{ Field, Description string } `json:"fieldViolations"`
			}
		}
	}
	if json.Unmarshal(raw, &r) != nil {
		return false
	}
	e := r.Error
	refers := func(msg string) bool {
		msg = strings.ToLower(msg)
		return strings.Contains(msg, "'"+value+"'") || strings.Contains(msg, "\""+value+"\"") || strings.Contains(msg, "`"+value+"`")
	}
	if param == "output_config.effort" && e.Type == "invalid_request_error" && (e.Param == "" || e.Param == param) && effortEnum.MatchString(e.Message) {
		return !refers(e.Message)
	}
	if strings.EqualFold(e.Param, param) && refers(e.Message) {
		switch strings.Trim(string(e.Code), `"`) {
		case "unsupported_value", "invalid_value", "invalid_enum", "invalid_enum_value":
			return true
		}
	}
	if e.Type == "invalid_request_error" && strings.HasPrefix(e.Message, param+":") && refers(e.Message) && strings.Contains(strings.ToLower(e.Message), "invalid") {
		return true
	}
	if e.Status == "INVALID_ARGUMENT" && param == "generationConfig.thinkingConfig.thinkingLevel" {
		for _, detail := range e.Details {
			for _, v := range detail.Violations {
				if (v.Field == param || v.Field == "generation_config.thinking_config.thinking_level") && refers(v.Description) {
					return true
				}
			}
		}
	}
	return false
}

// Require a completed, protocol-specific response to a fresh challenge.
// Token counts and model-generated claims do not identify the requested level.
func effortReply(raw []byte, proto, challenge string) (string, bool) {
	var r struct {
		Error            any
		Status           string
		Stop             string `json:"stop_reason"`
		Chat             string `json:"reasoning_effort"`
		Reasoning        struct{ Effort string }
		Config           struct{ Effort string } `json:"output_config"`
		GenerationConfig struct {
			ThinkingConfig struct{ ThinkingLevel string }
		}
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct{ Role, Content string }
		}
		Output []struct {
			Type, Role string
			Content    []struct{ Type, Text string }
		}
		Content    []struct{ Type, Text string }
		Candidates []struct {
			FinishReason string
			Content      struct {
				Parts []struct {
					Text    string
					Thought bool
				}
			}
		}
	}
	if json.Unmarshal(raw, &r) != nil || r.Error != nil || (r.Status != "" && r.Status != "completed") {
		return "", false
	}
	var text, reported string
	switch proto {
	case model.ProtoOpenAIChat:
		if len(r.Choices) != 1 || r.Choices[0].Finish != "stop" || r.Choices[0].Message.Role != "assistant" {
			return "", false
		}
		text, reported = r.Choices[0].Message.Content, r.Chat
	case model.ProtoOpenAIResponses:
		if r.Status != "completed" {
			return "", false
		}
		for _, o := range r.Output {
			if o.Type != "message" || o.Role != "assistant" {
				continue
			}
			for _, c := range o.Content {
				if c.Type == "output_text" {
					text += c.Text
				}
			}
		}
		reported = r.Reasoning.Effort
	case model.ProtoAnthropicMessages:
		if r.Stop != "end_turn" {
			return "", false
		}
		for _, c := range r.Content {
			if c.Type == "text" {
				text += c.Text
			}
		}
		reported = r.Config.Effort
	case model.ProtoGemini:
		if len(r.Candidates) != 1 || r.Candidates[0].FinishReason != "STOP" {
			return "", false
		}
		for _, part := range r.Candidates[0].Content.Parts {
			if !part.Thought {
				text += part.Text
			}
		}
		reported = r.GenerationConfig.ThinkingConfig.ThinkingLevel
	}
	return strings.ToLower(reported), strings.TrimSpace(text) == challenge
}

func (p *capabilityProbe) checkEffort(proto, level string) (result capabilityResult) {
	nonce := make([]byte, 8)
	rand.Read(nonce)
	token := hex.EncodeToString(nonce)
	code, param, raw := p.effortCall(proto, level, token)
	defer func() { result.Steps = p.steps; p.checkCancellation(&result) }()
	p.steps = append(p.steps, probeStep{"target", code})
	if code != 200 {
		if effortRejected(code, raw, param, level) {
			return capabilityResult{Status: "unsupported", Reason: "rejected", HTTP: code}
		}
		return capabilityResult{Status: "unknown", Reason: "http", HTTP: code}
	}
	reported, ok := effortReply(raw, proto, token)
	if !ok {
		result = unconfirmed("invalid")
		result.OutputLimit = effortTruncated(raw, proto)
		return result
	}
	defer func() {
		if reported == level {
			result.Reported = "matched"
		} else if reported != "" {
			result.Reported = "mismatch"
		} else {
			result.Reported = "missing"
		}
	}()
	if reported != "" && reported != level {
		return unconfirmed("mismatch")
	}
	// An ignored parameter, automatic fallback or unconditional echo must not
	// pass. Require a specific rejection on the same wire path and key.
	control := "probe_" + token
	negative, _, denial := p.effortCall(proto, control, token)
	p.steps = append(p.steps, probeStep{"control", negative})
	outcome := "rejected"
	defer func() { result.Control = outcome }()
	if !effortRejected(negative, denial, param, control) {
		switch {
		case negative >= 200 && negative < 300:
			_, correct := effortReply(denial, proto, token)
			if correct {
				outcome = "ignored"
			} else {
				outcome = "invalid"
			}
		case negative == 400 || negative == 422:
			outcome = "generic"
		default:
			outcome = "unavailable"
		}
		return unconfirmed("control")
	}
	if reported == "" {
		return capabilityResult{Status: "accepted", Reason: "accepted"}
	}
	return verified()
}

func effortTruncated(raw []byte, proto string) bool {
	var r struct {
		Error   any
		Status  string
		Details struct{ Reason string } `json:"incomplete_details"`
		Stop    string                  `json:"stop_reason"`
		Choices []struct {
			Finish string `json:"finish_reason"`
		}
		Candidates []struct{ FinishReason string }
	}
	if json.Unmarshal(raw, &r) != nil || r.Error != nil {
		return false
	}
	switch proto {
	case model.ProtoOpenAIResponses:
		return r.Status == "incomplete" && r.Details.Reason == "max_output_tokens"
	case model.ProtoOpenAIChat:
		return len(r.Choices) == 1 && r.Choices[0].Finish == "length"
	case model.ProtoAnthropicMessages:
		return r.Stop == "max_tokens"
	case model.ProtoGemini:
		return len(r.Candidates) == 1 && r.Candidates[0].FinishReason == "MAX_TOKENS"
	}
	return false
}
