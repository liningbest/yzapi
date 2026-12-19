package api

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/coder/websocket"
	"yzapi/internal/gateway"
	"yzapi/internal/gateway/convert"
	"yzapi/internal/model"
)

type capabilityProbe struct {
	s                            *Server
	ctx                          context.Context
	base, proxy, key, name, kind string
	authHeader                   string
	cleanupFailed                bool
	detail                       string
	stage                        string
	steps                        []probeStep
	pending                      []string
}

type probeStep struct {
	Stage string `json:"stage"`
	HTTP  int    `json:"http"`
}
type capabilityResult struct {
	Steps       []probeStep `json:"steps,omitempty"`
	Reported    string      `json:"reported,omitempty"`
	Control     string      `json:"control,omitempty"`
	Correction  string      `json:"correction,omitempty"`
	CacheRead   bool        `json:"cache_read,omitempty"`
	OutputLimit bool        `json:"output_limit,omitempty"`
	CacheWrite  bool        `json:"cache_write,omitempty"`

	Proof         string `json:"proof,omitempty"`
	Status        string `json:"status"`
	Reason        string `json:"reason"`
	HTTP          int    `json:"http,omitempty"`
	CleanupFailed bool   `json:"cleanup_failed,omitempty"`
}

func unconfirmed(why string) capabilityResult {
	return capabilityResult{Status: "unknown", Reason: why}
}
func verified() capabilityResult { return capabilityResult{Status: "verified", Reason: "verified"} }

// A refusal must name the capability. A generic 400, missing route, quota
// error, ignored field or parse failure is not evidence that it is unsupported.
func (p *capabilityProbe) failure(status int, raw []byte) capabilityResult {
	r := capabilityResult{Status: "unknown", Reason: "http", HTTP: status}
	if status == 0 {
		r.Reason = "network"
	}
	var e struct {
		Error struct{ Message, Code, Param string }
	}
	if json.Unmarshal(raw, &e) != nil {
		return r
	}
	p.detail = truncateStr(e.Error.Message, 300)
	if status != 400 && status != 422 {
		return r
	}
	msg := strings.Trim(strings.ToLower(e.Error.Message), " .")
	token := map[string]string{
		"image": "input_image", "audio": "input_audio", "compact": "compaction", "cache": "prompt_cache_options",
		"background": "background", "storage": "previous_response_id", "files": "input_file",
		"websocket": "websocket", "codex_persistent": "reasoning.effort",
		"server_video": "video_read", "video": "video_read",
	}[p.kind]
	// An unsupported format, TTL, or combination is not a blanket rejection.
	// Only accept a known, anchored relay wrapper. Do not match arbitrary substrings.
	msg = strings.TrimPrefix(msg, "chatgpt: ")
	for _, suffix := range []string{" (http 400, invalid_request_error)", " (http 422, invalid_request_error)"} {
		msg = strings.TrimSuffix(msg, suffix)
	}
	msg = strings.NewReplacer("'", "", "`", "", "\"", "").Replace(msg)
	// Require an explicit refusal of the exact Persistent wire value.
	refusedDisabled := p.kind == "codex_persistent" && e.Error.Code == "unsupported_value" && e.Error.Param == token &&
		(msg == "unsupported value: disabled" || msg == "unsupported value: reasoning.effort does not support disabled with this model" || msg == "unsupported value: reasoning.effort does not support disabled")
	rejected := refusedDisabled || e.Error.Code == "unsupported_parameter" && e.Error.Param == token ||
		msg == token+" is not supported" || msg == "this model does not support "+token ||
		msg == "unsupported parameter: "+token || msg == "unsupported tool type: "+token ||
		msg == "unsupported input type: "+token
	if token != "" && rejected {
		r.Status = "unsupported"
		r.Reason = "rejected"
	}
	return r
}

type probeResponse struct {
	ID, Status, Object string
	Error              *struct{ Message string }
	Reasoning          struct{ Effort string }
	Output             []struct {
		Type, Name, Execution, Status string
		Arguments                     string
		VideoID                       string `json:"video_id"`
		CallID                        string `json:"call_id"`
		Encrypted                     string `json:"encrypted_content"`
		Content                       []struct{ Type, Text string }
	}
	Usage struct {
		Details convert.ResponseInputDetails `json:"input_tokens_details"`
	}
}

func (r probeResponse) text() string {
	var b strings.Builder
	for _, o := range r.Output {
		if o.Type == "message" {
			for _, part := range o.Content {
				if part.Type == "output_text" {
					b.WriteString(part.Text)
				}
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func (p *capabilityProbe) read(resp *http.Response, err error) ([]byte, capabilityResult) {
	code := 0
	if resp != nil {
		code = resp.StatusCode
	}
	p.steps = append(p.steps, probeStep{p.stage, code})
	if err != nil {
		return nil, p.failure(0, nil)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (2<<20)+1))
	if err != nil || len(raw) > 2<<20 {
		return nil, unconfirmed("invalid")
	}
	if resp.StatusCode/100 != 2 {
		return nil, p.failure(resp.StatusCode, raw)
	}
	return raw, capabilityResult{}
}
func (p *capabilityProbe) request(method, path string, body any) (probeResponse, capabilityResult) {
	p.stage = method + " " + safeProbePath(path)
	raw, r := p.read(p.s.upstreamRequest(p.ctx, method, p.base+path, p.key, model.ProtoOpenAIResponses, p.proxy, body))
	var res probeResponse
	if r.Status == "" && (json.Unmarshal(raw, &res) != nil || res.Error != nil) {
		return res, unconfirmed("invalid")
	}
	return res, r
}

func (p *capabilityProbe) body(input any) map[string]any {
	return map[string]any{"model": p.name, "store": false, "stream": false, "input": input, "max_output_tokens": 256}
}
func (p *capabilityProbe) complete(body map[string]any) (probeResponse, capabilityResult) {
	out, r := p.request("POST", "/responses", body)
	if r.Status == "" && out.Status != "completed" {
		return out, unconfirmed("incomplete")
	}
	return out, r
}

// Only clean up IDs returned by this probe. Limit cleanup even when the
// operator closes the dialog or a proxy times out mid-turn.
func (p *capabilityProbe) cleanup(method, path string) {
	ok := false
	status := 0
	defer func() {
		p.steps = append(p.steps, probeStep{method + " " + safeProbePath(path), status})
		if !ok {
			p.pending = append(p.pending, method+" "+path)
		}
	}()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), 4*time.Second)
	defer cancel()
	resp, err := p.s.upstreamRequest(ctx, method, p.base+path, p.key, model.ProtoOpenAIResponses, p.proxy, nil)
	if err != nil {
		p.cleanupFailed = true
		return
	}
	defer resp.Body.Close()
	status = resp.StatusCode
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var ack struct {
		Deleted *bool
		Error   *struct{}
	}
	if err != nil || resp.StatusCode/100 != 2 || (len(raw) > 0 && (json.Unmarshal(raw, &ack) != nil || ack.Error != nil || ack.Deleted != nil && !*ack.Deleted)) {
		p.cleanupFailed = true
	} else {
		ok = true
	}
}

func safeProbePath(path string) string {
	parts := strings.Split(path, "/")
	if len(parts) > 2 {
		parts[2] = ":id"
	}
	return strings.Join(parts, "/")
}

func (p *capabilityProbe) checkCancellation(r *capabilityResult) {
	if p.ctx.Err() != nil {
		r.Status = "unknown"
		r.Reason = "timeout"
		if p.ctx.Err() == context.Canceled {
			r.Reason = "cancelled"
		}
	}
}

func (p *capabilityProbe) run() (r capabilityResult) {
	defer func() {
		r.CleanupFailed = p.cleanupFailed
		r.Steps = p.steps
		p.checkCancellation(&r)
		if r.CleanupFailed && r.Status == "verified" {
			r.Status = "unknown"
			r.Reason = "cleanup"
		}
	}()
	switch p.kind {
	case "image":
		return p.imageChallenge()
	case "persistent_turns":
		return p.persistentTurns()
	case "server_video":
		return p.serverVideo()
	case "files":
		return p.files()
	case "background":
		return p.background()
	case "storage":
		return p.storage()
	case "websocket":
		return p.websocket()
	case "cache_read":
		return p.cacheRead()
	case "cache":
		return p.cache()
	case "compact":
		return p.compact()
	case "audio":
		audio, answer := digitAudio()
		out, r := p.complete(p.body(probeInput(map[string]string{"type": "input_audio", "audio_url": audio}, "Transcribe the spoken digits in order. Reply with digits only.")))
		if r.Status != "" {
			return r
		}
		if matchesDigits(out.text(), answer) {
			return verified()
		}
		return unconfirmed("mismatch")
	case "video":
		id := "clip_" + rand.Text()
		body := p.body(probeInput(map[string]string{"type": "input_video_reference", "execution": "client", "video_id": id},
			"Use video_read to request frames from the first second of the attached video. Do not guess the contents."))
		body["tools"] = []any{map[string]string{"type": "video_read", "execution": "client"}}
		out, r := p.complete(body)
		if r.Status != "" {
			return r
		}
		for _, v := range out.Output {
			if v.Type == "video_read_call" && v.Execution == "client" && v.VideoID == id && strings.TrimSpace(v.CallID) != "" && (v.Status == "" || v.Status == "completed" || v.Status == "in_progress") {
				return verified()
			}
		}
		return unconfirmed("noProof")
	case "codex_persistent":
		body := p.body("Reply with OK.")
		body["reasoning"] = map[string]string{"effort": "disabled"}
		_, r := p.complete(body)
		if r.Status != "" {
			return r
		}
		// A short request cannot distinguish persistence from a stripped parameter.
		return unconfirmed("acceptedOnly")
	case "function":
		return p.function(false)
	default:
		return unconfirmed("invalid")
	}
}

func (p *capabilityProbe) function(persistent bool) capabilityResult {
	code := rand.Text()
	body := p.body("Call yz_probe exactly once with this code: " + code)
	body["tools"] = []any{map[string]any{"type": "function", "name": "yz_probe", "strict": true,
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"code": map[string]string{"type": "string"}},
			"required": []string{"code"}, "additionalProperties": false}}}
	body["tool_choice"] = map[string]string{"type": "function", "name": "yz_probe"}
	if persistent {
		body["reasoning"] = map[string]string{"effort": "disabled"}
	}
	out, r := p.complete(body)
	if r.Status != "" {
		return r
	}
	matched := false
	for _, item := range out.Output {
		if item.Type != "function_call" {
			continue
		}
		var args map[string]string
		if matched || item.Name != "yz_probe" || strings.TrimSpace(item.CallID) == "" || (item.Status != "" && item.Status != "completed") ||
			json.Unmarshal([]byte(item.Arguments), &args) != nil || len(args) != 1 || args["code"] != code {
			return unconfirmed("mismatch")
		}
		matched = true
	}
	if !matched {
		return unconfirmed("noProof")
	}
	return verified()
}

func (p *capabilityProbe) compact() capabilityResult {
	// User messages can be retained verbatim. Put the secret in assistant
	// history and never accept a plaintext replay as proof of compaction.
	code := rand.Text()
	body := map[string]any{"model": p.name, "input": []map[string]string{
		{"role": "user", "content": "Assign a reference code. Remember it exactly for the next turn."},
		{"role": "assistant", "content": "Your reference code is " + code},
	}}
	p.stage = "POST /responses/compact"
	raw, r := p.read(p.s.upstreamRequest(p.ctx, "POST", p.base+"/responses/compact", p.key, model.ProtoOpenAIResponses, p.proxy, body))
	if r.Status != "" {
		return r
	}
	var window struct {
		Object string
		Output []json.RawMessage
		Error  *struct{}
	}
	if json.Unmarshal(raw, &window) != nil || window.Object != "response.compaction" || window.Error != nil {
		return unconfirmed("noProof")
	}
	found := false
	for _, rawItem := range window.Output {
		var item struct {
			Type      string
			Encrypted string `json:"encrypted_content"`
		}
		if json.Unmarshal(rawItem, &item) != nil {
			return unconfirmed("invalid")
		}
		if item.Type == "compaction" && strings.TrimSpace(item.Encrypted) != "" {
			found = true
		}
	}
	if !found || bytes.Contains(raw, []byte(code)) {
		return unconfirmed("noProof")
	}
	// Continue with the full returned window, preserving opaque item fields.
	input := append(window.Output, json.RawMessage(`{"role":"user","content":"Reply with only the exact reference code from the previous turn."}`))
	follow, r := p.complete(p.body(input))
	if r.Status != "" {
		return r
	}
	if follow.text() != code {
		return unconfirmed("mismatch")
	}
	return verified()
}

func matchesDigits(text, answer string) bool {
	digits := strings.Map(func(c rune) rune {
		if unicode.IsSpace(c) || strings.ContainsRune(",.-，。、", c) {
			return -1
		}
		return c
	}, text)
	return digits == answer
}

func probeInput(part map[string]string, instruction string) []any {
	return []any{map[string]any{"role": "user", "content": []any{part, map[string]string{"type": "input_text", "text": instruction}}}}
}

// English digits 0–9 synthesized locally with eSpeak NG (en-US, 150 wpm).
// Ten 800ms slots, mono signed 16-bit little-endian PCM at 16 kHz.
//
//go:embed testdata/digits.pcm
var spokenDigits []byte

func digitAudio() (string, string) {
	var random [5]byte
	rand.Read(random[:])
	pcm := []byte{}
	answer := ""
	const size = 25600
	for _, v := range random {
		digit := int(v) % 10
		answer += string(rune('0' + digit))
		pcm = append(pcm, spokenDigits[digit*size:(digit+1)*size]...)
	}
	return pcmWAV(pcm), answer
}

func (p *capabilityProbe) cache() (result capabilityResult) {
	body := p.body(rand.Text() + "\n" + strings.Repeat("Example row for the prompt cache.\n", 300) + "Reply with OK.")
	body["prompt_cache_options"] = map[string]string{"ttl": "30m"}
	first, r := p.complete(body)
	if r.Status != "" {
		return r
	}
	second, r := p.complete(body)
	if r.Status != "" {
		return r
	}
	d := first.Usage.Details
	defer func() {
		result.CacheRead = d.CachedTokens >= 0 && second.Usage.Details.CachedTokens > 0 && second.Usage.Details.CachedTokens > d.CachedTokens
		result.CacheWrite = d.CacheWriteTokens > 0 || d.Split != nil && (d.Split.Short > 0 || d.Split.Long > 0)
	}()
	if d.Split != nil && d.Split.Short > 0 && d.Split.Long == 0 && (d.CacheWriteTokens == 0 || d.CacheWriteTokens == d.Split.Short) && d.CachedTokens >= 0 && second.Usage.Details.CachedTokens > 0 && second.Usage.Details.CachedTokens > d.CachedTokens {
		return verified()
	}
	return unconfirmed("noProof")
}

func (p *capabilityProbe) storage() capabilityResult {
	token := rand.Text()
	body := p.body("Remember this code and echo it exactly: " + token)
	body["store"] = true
	first, r := p.request("POST", "/responses", body)
	if r.Status != "" {
		return r
	}
	if !gateway.ValidFileID(first.ID) {
		return unconfirmed("invalid")
	}
	path := "/responses/" + first.ID
	defer p.cleanup("DELETE", path)
	if first.Status != "completed" || first.text() != token {
		return unconfirmed("mismatch")
	}
	got, r := p.request("GET", path, nil)
	if r.Status != "" {
		return r
	}
	if got.ID != first.ID || got.Status != "completed" || got.text() != token {
		return unconfirmed("mismatch")
	}
	next := p.body("Repeat the code from the previous turn. Return only the code.")
	next["previous_response_id"] = first.ID
	follow, r := p.complete(next)
	if r.Status != "" {
		return r
	}
	if follow.text() != token || follow.ID == first.ID {
		return unconfirmed("mismatch")
	}
	return verified()
}

func (p *capabilityProbe) background() capabilityResult {
	token := rand.Text()
	body := p.body("Echo exactly: " + token)
	body["store"] = true
	body["background"] = true
	out, r := p.request("POST", "/responses", body)
	if r.Status != "" {
		return r
	}
	if !gateway.ValidFileID(out.ID) {
		return unconfirmed("invalid")
	}
	id := out.ID
	path := "/responses/" + id
	pending := out.Status == "queued" || out.Status == "in_progress"
	defer func() {
		if pending {
			p.cleanup("POST", path+"/cancel")
		}
		p.cleanup("DELETE", path)
	}()
	if !pending {
		return unconfirmed("noProof")
	}
	for i := 0; i < 8; i++ {
		if i > 0 {
			select {
			case <-p.ctx.Done():
				return unconfirmed("timeout")
			case <-time.After(time.Duration(min(i, 4)) * time.Second):
			}
		}
		got, r := p.request("GET", path, nil)
		if r.Status != "" {
			return r
		}
		if got.ID != id {
			return unconfirmed("mismatch")
		}
		if got.Status == "queued" || got.Status == "in_progress" {
			continue
		}
		pending = false
		if got.Status == "completed" && got.text() == token {
			return verified()
		}
		return unconfirmed("incomplete")
	}
	return unconfirmed("timeout")
}

func (p *capabilityProbe) websocket() capabilityResult {
	header := http.Header{}
	header.Set("Authorization", "Bearer "+p.key)
	if p.authHeader == "x-api-key" {
		header.Set("x-api-key", p.key)
	}
	ws, resp, err := websocket.Dial(p.ctx, p.base+"/responses", &websocket.DialOptions{HTTPClient: p.s.gw.HTTPClientForProxy(p.proxy), HTTPHeader: header})
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	if err == nil {
		status = 101
	}
	p.steps = append(p.steps, probeStep{"WS /responses", status})
	if err != nil {
		if resp != nil {
			var raw []byte
			if resp.Body != nil {
				raw, _ = io.ReadAll(io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
			}
			r := p.failure(resp.StatusCode, raw)
			if r.Status == "unknown" {
				r.Reason = "handshake"
			}
			return r
		}
		return unconfirmed("network")
	}
	defer ws.CloseNow()
	ws.SetReadLimit(2 << 20)
	code := rand.Text()
	previous := ""
	for turn := 0; turn < 2; turn++ {
		body := p.body("Remember this code and echo it exactly: " + code)
		delete(body, "stream")
		body["type"] = "response.create"
		if turn == 1 {
			body["input"] = "Repeat the code from the previous turn. Return only the code."
			body["previous_response_id"] = previous
		}
		raw, _ := json.Marshal(body)
		if ws.Write(p.ctx, websocket.MessageText, raw) != nil {
			return unconfirmed("network")
		}
		for {
			_, b, err := ws.Read(p.ctx)
			if err != nil {
				return unconfirmed("network")
			}
			var event struct {
				Type     string
				Response probeResponse
			}
			if json.Unmarshal(b, &event) != nil {
				return unconfirmed("invalid")
			}
			switch event.Type {
			case "response.completed", "response.done":
				v := event.Response
				if v.Status != "completed" || v.Error != nil || !gateway.ValidFileID(v.ID) || v.ID == previous || v.text() != code {
					return unconfirmed("mismatch")
				}
				previous = v.ID
			case "error", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
				return unconfirmed("incomplete")
			default:
				continue
			}
			break
		}
	}
	return verified()
}
