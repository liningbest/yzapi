package gateway

import (
	"encoding/base64"
	"strings"

	"github.com/google/uuid"

	"yzapi/internal/model"
)

// Only follow protocol content arrays. Tool arguments, metadata, schemas and
// arbitrary JSON strings may contain identical file IDs and must stay opaque.
type imageEdit struct {
	span          byteSpan
	before, after string
}

// The body was already validated (including duplicate keys). Locate the exact
// original byte ranges so tool signatures and unrelated fields stay intact.
func imageParts(body []byte, span byteSpan, visit func(byteSpan, string, map[string]byteSpan) *GatewayError) *GatewayError {
	if !span.valid() {
		return nil
	}
	s := jsonScanner{b: body, pos: span.start}
	switch body[span.start] {
	case '[':
		s.pos++
	case '{':
		// A Gemini functionResponse wraps its media parts in an object.
	default:
		return nil
	}
	s.skipWS()
	for s.pos < span.end-1 {
		start := s.pos
		if body[start] != '{' {
			if s.scanValue(0) != nil {
				return ErrBadJSON
			}
		} else {
			s.pos++
			s.skipWS()
			fields := map[string]byteSpan{}
			for s.pos < span.end && body[s.pos] != '}' {
				k := s.pos
				if _, err := s.scanString(); err != nil {
					return ErrBadJSON
				}
				key, _ := decodeJSONStringFast(body[k:s.pos])
				s.skipWS()
				s.pos++
				s.skipWS()
				v := s.pos
				if s.scanValue(0) != nil {
					return ErrBadJSON
				}
				switch key {
				case "type", "content", "output", "parts", "functionResponse", "function_response", "fileData", "file_data", "file", "image_file", "source", "file_id", "image_url", "detail":
					fields[key] = byteSpan{v, s.pos}
				}
				s.skipWS()
				if body[s.pos] == ',' {
					s.pos++
					s.skipWS()
				}
			}
			s.pos++
			typ := fields["type"]
			name, _ := decodeJSONStringFast(body[typ.start:typ.end])
			if err := visit(byteSpan{start, s.pos}, name, fields); err != nil {
				return err
			}
		}
		s.skipWS()
		if s.pos < span.end-1 {
			s.pos++
			s.skipWS()
		}
	}
	return nil
}

func (g *Gateway) expandImages(r *request) *GatewayError {
	span := r.scan.messagesSpan
	switch r.proto {
	case model.ProtoOpenAIResponses:
		span = r.scan.inputSpan
	case model.ProtoGemini:
		span = r.scan.contentsSpan
	case model.ProtoAnthropicMessages, model.ProtoOpenAIChat:
	default:
		return nil
	}
	var edits []imageEdit
	plan := &imagePlan{store: &g.images}
	committed := false
	defer func() {
		if !committed {
			plan.release()
		}
	}()
	size := int64(len(r.body))
	limit := g.requestBodyLimit(r)
	var walk func(byteSpan, int) *GatewayError
	walk = func(list byteSpan, level int) *GatewayError {
		if list.valid() && r.body[list.start] == '{' && !(r.proto == model.ProtoGemini && level == 2) {
			return nil
		}
		return imageParts(r.body, list, func(block byteSpan, typ string, m map[string]byteSpan) *GatewayError {
			if r.proto == model.ProtoGemini {
				if level == 0 || level == 2 {
					return walk(m["parts"], 1+level)
				}
				if level == 1 {
					for _, key := range []string{"functionResponse", "function_response"} {
						if x := m[key]; x.valid() && r.body[x.start] == '{' {
							return walk(x, 2)
						}
					}
				}
			}
			if level == 0 && (typ == "" || typ == "message") {
				return walk(m["content"], 1)
			}
			if level == 1 && typ == "tool_result" && r.anthropic {
				return walk(m["content"], 2)
			}
			if level == 0 && typ == "function_call_output" && r.proto == model.ProtoOpenAIResponses {
				return walk(m["output"], 1)
			}
			var id string
			detail := r.fieldBytes(m["detail"])
			edit := imageEdit{span: block}
			switch {
			case r.proto == model.ProtoGemini:
				// Only locally issued IDs resolve here. Never dereference a
				// client URL or interpret function arguments as media.
				file := m["fileData"]
				if !file.valid() {
					file = m["file_data"]
				}
				if !file.valid() || file.end-file.start > 4096 {
					return nil
				}
				src := jsonObject(r.fieldBytes(file))
				id = jsonString(src, "fileUri")
				if id == "" {
					id = jsonString(src, "file_uri")
				}
			case r.anthropic && typ == "image":
				edit.span = m["source"]
				if !edit.span.valid() || edit.span.end-edit.span.start > 4096 {
					return nil
				}
				src := jsonObject(r.fieldBytes(edit.span))
				if jsonString(src, "type") != "file" {
					return nil
				}
				id = jsonString(src, "file_id")
			case r.proto == model.ProtoOpenAIResponses && (typ == "input_image" || typ == "input_file"):
				id, _ = decodeJSONStringFast(r.fieldBytes(m["file_id"]))
			case r.proto == model.ProtoOpenAIChat && (typ == "file" || typ == "image_file" || typ == "image_url"):
				id, _ = decodeJSONStringFast(r.fieldBytes(m["file_id"]))
				for _, key := range []string{"file", "image_file", "image_url"} {
					if x := m[key]; x.valid() && x.end-x.start <= 4096 {
						src := jsonObject(r.fieldBytes(x))
						if val := jsonString(src, "file_id"); val != "" {
							id = val
							if len(detail) == 0 {
								detail = src["detail"]
							}
						}
					}
				}
			default:
				return nil
			}
			if !strings.HasPrefix(id, imagePrefix) {
				return nil
			}
			f, _ := g.images.get(r.principal, id, false)
			if f == nil {
				return newErr(400, "unknown_reference", "File not found or expired for this key: "+truncate(id, 100))
			}

			plan.files = append(plan.files, f)
			switch r.proto {
			case model.ProtoGemini:
				edit.before = `{"inlineData":{"mimeType":"` + f.MediaType + `","data":"`
				edit.after = `"}}`
			case model.ProtoAnthropicMessages:
				edit.before = `{"type":"base64","media_type":"` + f.MediaType + `","data":"`
				edit.after = `"}`
			case model.ProtoOpenAIResponses:
				edit.before = `{"type":"input_image","image_url":"data:` + f.MediaType + `;base64,`
				edit.after = `"`
				if len(detail) != 0 {
					edit.after += `,"detail":` + string(detail)
				}
				edit.after += "}"
			case model.ProtoOpenAIChat:
				edit.before = `{"type":"image_url","image_url":{"url":"data:` + f.MediaType + `;base64,`
				edit.after = `"`
				if len(detail) != 0 {
					edit.after += `,"detail":` + string(detail)
				}
				edit.after += `}}`
			}
			size += int64(len(edit.before) + base64.StdEncoding.EncodedLen(int(f.Size)) + len(edit.after) - (edit.span.end - edit.span.start))
			if size > limit || len(edits) >= 1024 {
				return ErrBodyTooLarge
			}
			edits = append(edits, edit)
			return nil
		})
	}
	if e := walk(span, 0); e != nil || len(edits) == 0 {
		return e
	}
	// Serialize only unique per-request markers until the final wire format
	// has been selected. The full, expanded size still governs the body limit.
	plan.marker = []byte(strings.ReplaceAll(uuid.NewString(), "-", ""))
	plan.expanded = size
	var encoded int64
	checked := make(map[*imageFile]bool)
	for _, f := range plan.files {
		if !checked[f] && !g.images.available(f) {
			return errImageRead
		}
		checked[f] = true
		encoded += int64(base64.StdEncoding.EncodedLen(int(f.Size)))
	}
	compact := size - encoded + int64(len(edits))*(int64(len(plan.marker))+4)
	// Charge the small JSON copy, streaming buffers and a size-dependent share
	// of transfer capacity. Never queue for a second budget while holding one.
	if !plan.reserve(compact + 128<<10 + encoded/8) {
		return ErrMemoryBudget
	}
	buf := make([]byte, 0, compact)
	pos := 0
	for i, e := range edits {
		buf = append(buf, r.body[pos:e.span.start]...)
		buf = append(buf, e.before...)
		buf = append(buf, plan.marker...)
		buf = appendIndex(buf, i)
		buf = append(buf, e.after...)
		pos = e.span.end
	}
	buf = append(buf, r.body[pos:]...)
	scan, err := scanJSONFields(buf, r.proto == model.ProtoOpenAIResponses || r.proto == model.ProtoOpenAIChat)
	if err != nil {
		return ErrBadJSON
	}
	r.auditBody, r.body, r.scan, r.raw = r.body, buf, scan, nil
	r.images = plan
	r.expandedBytes = size
	committed = true
	// A Messages-only upstream need not understand the Files beta. Preserve
	// all unrelated beta flags, and retain Files when another ID is in use.
	if r.anthropic && !scan.hasOtherFileID {
		var keep []string
		for _, flag := range strings.Split(r.r.Header.Get("anthropic-beta"), ",") {
			if flag = strings.TrimSpace(flag); flag != "" && !strings.HasPrefix(flag, "files-api-") {
				keep = append(keep, flag)
			}
		}
		r.r = r.r.Clone(r.r.Context())
		r.r.Header.Del("anthropic-beta")
		if len(keep) > 0 {
			r.r.Header.Set("anthropic-beta", strings.Join(keep, ","))
		}
	}
	return nil
}

func (b *budget) tryReserve(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit > 0 && b.used+n > b.limit {
		return false
	}
	b.used += n
	return true
}
