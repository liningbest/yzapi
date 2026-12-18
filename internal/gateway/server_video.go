package gateway

import (
	"encoding/json"
	"time"

	"yzapi/internal/model"
)

// ValidFileID keeps management probes and data plane file paths in sync.
func ValidFileID(id string) bool { return validTaskID(id) }

type uploadInfo struct {
	mp4, ftyp, hasExpiry                          bool
	size                                          int64
	filename, imageType, purpose, anchor, seconds string
	local                                         bool
}

type uploadRoute uint8

const (
	noUpload uploadRoute = iota
	fullFiles
	stagedVideo
)

// Check each mapping independently, in normal routing order. A mapping
// with full Files support never loses download or streaming capabilities
// because this mapping or another candidate also advertises staged video.
func (u *Upstream) uploadRoute(name string, info uploadInfo) (uploadRoute, *GatewayError) {
	if !u.HasProtocol(model.ProtoOpenAIResponses) {
		return noUpload, nil
	}
	files := u.ResponseFeature(name, "files")
	staged := info.mp4 && u.feature(name, ServerVideoFeature)
	// Legacy passthrough permits Files without promising full support.
	// Prefer declared staging only for eligible clips in that case.
	if files.Enabled && (files.Listed || !staged || !info.ftyp || info.hasExpiry || info.size > 32<<20) {
		return fullFiles, nil
	}
	if !staged {
		return noUpload, nil
	}
	if info.size > 32<<20 {
		return noUpload, newErr(413, "video_too_large", "Server video uploads are limited to 32 MiB")
	}
	if !info.ftyp || info.hasExpiry {
		return noUpload, newErr(400, "invalid_video", "Server video requires an MP4 and purpose=user_data without expires_after")
	}
	return stagedVideo, nil
}

func expiredVideo(t *model.CustomTask) bool {
	var meta struct {
		ExpiresAt int64 `json:"expires_at"`
	}
	return json.Unmarshal(t.FileMetadata, &meta) == nil && meta.ExpiresAt > 0 && time.Now().Unix() >= meta.ExpiresAt
}

// Check the hosted subset only after resolving an owned staged video. Other
// platforms and ordinary requests never need a second decode of the input.
func (r *request) validateServerVideo() *GatewayError {
	invalid := newErr(400, "invalid_server_video", "Use non-streaming Responses with one server video_read tool, one server input_video_reference and user text only. Omit tool_choice, storage and previous_response_id.")
	if r.proto != model.ProtoOpenAIResponses || r.stream || r.ws != nil || r.endpointPath != "" || r.scan.background || r.scan.hasPrevRespID || r.scan.explicitStore || r.scan.cacheOptions.valid() || r.scan.shortTTL || r.scan.longTTL || r.scan.defaultTTL || len(r.scan.fileIDs) != 1 {
		return invalid
	}
	var body struct {
		Tools  []struct{ Type, Execution string }
		Choice json.RawMessage `json:"tool_choice"`
		Input  []struct {
			Type, Role string
			Content    []struct {
				Type, Execution string
				FileID          string `json:"file_id"`
				Text            *string
			}
		}
	}
	if json.Unmarshal(r.body, &body) != nil || body.Choice != nil || len(body.Tools) != 1 || body.Tools[0].Type != "video_read" || body.Tools[0].Execution != "server" {
		return invalid
	}
	videos := 0
	for _, msg := range body.Input {
		if msg.Role != "user" || msg.Type != "" && msg.Type != "message" || msg.Content == nil {
			return invalid
		}
		for _, p := range msg.Content {
			switch p.Type {
			case "input_text":
				if p.Text == nil {
					return invalid
				}
			case "input_video_reference":
				if p.Execution != "server" || p.FileID != r.bound.TaskID {
					return invalid
				}
				videos++
			default:
				return invalid
			}
		}
	}
	if videos != 1 {
		return invalid
	}
	if expiredVideo(r.bound) {
		return newErr(400, "expired_video", "Video expired. Upload the MP4 again.")
	}
	r.serverVideo = true
	return nil
}

// HasVideoRead distinguishes a real hosted read from a text-only HTTP 200.
func HasVideoRead(raw []byte) bool {
	var res struct {
		Output []struct{ Type, Status, Execution string }
	}
	if json.Unmarshal(raw, &res) != nil {
		return false
	}
	for _, o := range res.Output {
		if o.Type == "video_read_call" && o.Status == "completed" && o.Execution == "server" {
			return true
		}
	}
	return false
}
