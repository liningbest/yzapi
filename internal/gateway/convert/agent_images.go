package convert

import (
	"bytes"
	"cmp"
	"encoding/json"
	"strings"
)

// Clients sometimes reuse a Chat image_url object in Responses or send
// the Responses string form in Chat. Keep detail when both APIs support it.
type imageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

func (u *imageURL) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &u.URL)
	}
	type plain imageURL
	return json.Unmarshal(b, (*plain)(u))
}

func (u imageURL) chatPart() map[string]any {
	return map[string]any{"type": "image_url", "image_url": u}
}

// Only inspect structured content blocks. Tool output strings can contain
// arbitrary JSON examples and must stay opaque.
func toolImage(raw json.RawMessage) (imageURL, bool) {
	var p struct {
		Type    string   `json:"type"`
		Image   imageURL `json:"image_url"`
		Detail  string   `json:"detail"`
		Data    string   `json:"data"`
		Mime    string   `json:"mimeType"`
		MimeAlt string   `json:"mime_type"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return imageURL{}, false
	}
	switch p.Type {
	case "input_image", "image_url":
		p.Image.Detail = cmp.Or(p.Detail, p.Image.Detail)
		return p.Image, p.Image.URL != ""
	case "image": // MCP ImageContent
		mime := cmp.Or(p.Mime, p.MimeAlt)
		if p.Data != "" && strings.HasPrefix(mime, "image/") {
			return imageURL{URL: "data:" + mime + ";base64," + standardImageData(p.Data)}, true
		}
	}
	return imageURL{}, false
}

// Keep parallel tool replies adjacent. Some converted protocols accept only
// text tool results, so send screenshots in a following user message.
func (r *ChatRequest) PreserveToolImages() {
	var pending []map[string]any
	var out []ChatMessage
	start := 0
	flush := func(end int) {
		if len(pending) == 0 {
			return
		}
		out = append(out, r.Messages[start:end]...)
		out = append(out, userPartsMessage(pending))
		start = end
		pending = nil
	}
	for i := range r.Messages {
		m := &r.Messages[i]
		if m.Role != "tool" {
			flush(i)
			continue
		}
		if len(m.Content) == 0 || m.Content[0] != '[' || !bytes.Contains(m.Content, []byte("image")) {
			continue
		}
		var parts []json.RawMessage
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		rest := parts[:0]
		for _, p := range parts {
			if image, ok := toolImage(p); ok {
				pending = append(pending, image.chatPart())
			} else {
				rest = append(rest, p)
			}
		}
		if len(rest) != len(parts) {
			m.Content, _ = json.Marshal(rest)
		}
	}
	flush(len(r.Messages))
	if out != nil {
		r.Messages = append(out, r.Messages[start:]...)
	}
}
