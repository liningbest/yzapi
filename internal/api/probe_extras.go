package api

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
)

func (p *capabilityProbe) imageChallenge() capabilityResult {
	// No text labels or metadata. Six independent choices, 1/4096 blind odds.
	palette := []color.RGBA{{255, 0, 0, 255}, {0, 195, 0, 255}, {0, 0, 255, 255}, {255, 255, 0, 255}}
	labels := []string{"red", "green", "blue", "yellow"}
	canvas := image.NewRGBA(image.Rect(0, 0, 768, 192))
	var answer []string
	raw := make([]byte, 6)
	rand.Read(raw)
	for i, v := range raw {
		n := v % 4
		draw.Draw(canvas, image.Rect(i*128+5, 5, i*128+123, 187), image.NewUniform(palette[n]), image.Point{}, draw.Src)
		answer = append(answer, labels[n])
	}
	var buf bytes.Buffer
	if png.Encode(&buf, canvas) != nil {
		return unconfirmed("invalid")
	}
	part := map[string]string{"type": "input_image", "image_url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())}
	out, r := p.complete(p.body(probeInput(part, "Name the six rectangles from left to right. Use only red, green, blue or yellow. Return six space-separated words.")))
	if r.Status != "" {
		return r
	}
	text := strings.ToLower(strings.ReplaceAll(out.text(), ",", " "))
	if strings.Join(strings.Fields(strings.TrimSuffix(text, ".")), " ") != strings.Join(answer, " ") {
		return unconfirmed("mismatch")
	}
	return verified()
}

// A client-managed second turn proves tool-loop compatibility only. Never
// infer elapsed-time reasoning or issue a grant from this observation.
func (p *capabilityProbe) persistentTurns() capabilityResult {
	first := p.body("Call yz_read with no arguments. Then return only the tool result.")
	reasoning := map[string]string{"effort": "disabled"}
	first["reasoning"] = reasoning
	first["tools"] = []any{map[string]any{"type": "function", "name": "yz_read", "parameters": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}, "strict": true}}
	first["tool_choice"] = map[string]string{"type": "function", "name": "yz_read"}
	reply, r := p.complete(first)
	if r.Status != "" {
		return r
	}
	if level := reply.Reasoning.Effort; level != "" && level != "disabled" && level != "persistent" {
		return unconfirmed("mismatch")
	}
	id := ""
	for _, i := range reply.Output {
		if i.Type != "function_call" {
			continue
		}
		var args map[string]any
		if id != "" || i.Name != "yz_read" || i.CallID == "" || len(i.CallID) > 256 || json.Unmarshal([]byte(i.Arguments), &args) != nil || args == nil || len(args) != 0 {
			return unconfirmed("mismatch")
		}
		id = i.CallID
	}
	if id == "" {
		return unconfirmed("noProof")
	}
	nonce := rand.Text()
	next := p.body([]any{map[string]any{"role": "user", "content": first["input"]}, map[string]string{"type": "function_call", "name": "yz_read", "call_id": id, "arguments": "{}"}, map[string]string{"type": "function_call_output", "call_id": id, "output": nonce}})
	next["reasoning"] = reasoning
	next["tools"] = first["tools"]
	out, r := p.complete(next)
	if r.Status != "" {
		return r
	}
	if level := out.Reasoning.Effort; level != "" && level != "disabled" && level != "persistent" {
		return unconfirmed("mismatch")
	}
	if out.text() != nonce {
		return unconfirmed("mismatch")
	}
	return unconfirmed("toolLoop")
}

func (p *capabilityProbe) cacheRead() capabilityResult {
	body := p.body(rand.Text() + "\n" + strings.Repeat("Example row for the prompt cache.\n", 300) + "Reply with OK.")
	first, r := p.complete(body)
	if r.Status != "" {
		return r
	}
	second, r := p.complete(body)
	if r.Status != "" {
		return r
	}
	if first.Usage.Details.CachedTokens < 0 || second.Usage.Details.CachedTokens <= first.Usage.Details.CachedTokens {
		return unconfirmed("noProof")
	}
	r = verified()
	r.CacheRead = true
	return r
}
