package api

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"regexp"
	"strings"
	"time"

	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

// Six seconds of synthetic H.264 video, three solid colors for two seconds each.
//
//go:embed testdata/video-probe.mp4
var videoClip []byte

var clipColors = regexp.MustCompile(`(?i)^\W*blue\W+yellow\W+magenta\W*$`)

func (s *Server) probeServerVideo(ctx context.Context, a *model.Account, key, name string) (ok bool, msg string) {
	base := strings.TrimRight(a.BaseURL, "/")
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	if err := form.WriteField("purpose", "user_data"); err != nil {
		return false, err.Error()
	}
	part, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="probe.mp4"`},
		"Content-Type":        {"video/mp4"},
	})
	if err != nil {
		return false, err.Error()
	}
	if _, err = part.Write(videoClip); err != nil {
		return false, err.Error()
	}
	if err = form.Close(); err != nil {
		return false, err.Error()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/files", &buf)
	if err != nil {
		return false, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("x-api-key", key)
	req.Header.Set("Content-Type", form.FormDataContentType())
	upload, err := s.gw.HTTPClientForProxy(strings.TrimSpace(a.ProxyURL)).Do(req)
	if err != nil {
		return false, "Upload: " + err.Error()
	}
	var file struct {
		ID    string
		Error struct{ Message string }
	}
	err = json.NewDecoder(io.LimitReader(upload.Body, 64<<10)).Decode(&file)
	upload.Body.Close()
	if err != nil || upload.StatusCode/100 != 2 || !gateway.ValidFileID(file.ID) {
		return false, fmt.Sprintf("Upload HTTP %d · expected a valid file ID from POST /files · %s", upload.StatusCode, truncateStr(file.Error.Message, 200))
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		del, err := s.upstreamRequest(clean, http.MethodDelete, base+"/files/"+file.ID, key, model.ProtoOpenAIResponses, a.ProxyURL, nil)
		if err == nil {
			del.Body.Close()
		}
		if err != nil || del.StatusCode/100 != 2 {
			msg += " · temporary clip cleanup failed"
		}
	}()
	body := map[string]any{
		"model": name, "store": false, "stream": false,
		"tools": []any{map[string]string{"type": "video_read", "execution": "server"}},
		"input": []any{map[string]any{"role": "user", "content": []any{
			map[string]string{"type": "input_video_reference", "execution": "server", "file_id": file.ID},
			map[string]string{"type": "input_text", "text": "Use video_read to inspect seconds 0 to 6 at 2 fps. Reply with exactly the three English color names in chronological order, separated by commas."},
		}}},
	}
	resp, err := s.upstreamRequest(ctx, http.MethodPost, base+"/responses", key, model.ProtoOpenAIResponses, a.ProxyURL, body)
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	var result struct {
		Status string
		Error  struct{ Message string }
		Output []struct {
			Type    string
			Content []struct{ Type, Text string }
		}
	}
	if err != nil || json.Unmarshal(raw, &result) != nil || resp.StatusCode != 200 || result.Status != "completed" {
		return false, fmt.Sprintf("Responses HTTP %d · %s · %s", resp.StatusCode, result.Status, truncateStr(result.Error.Message, 300))
	}
	if !gateway.HasVideoRead(raw) {
		return false, "Missing completed server video_read_call"
	}
	var text strings.Builder
	for _, out := range result.Output {
		if out.Type == "message" {
			for _, part := range out.Content {
				if part.Type == "output_text" {
					text.WriteString(part.Text)
				}
			}
		}
	}
	if !clipColors.MatchString(text.String()) {
		return false, "Video read completed but color sequence mismatch: " + truncateStr(text.String(), 120)
	}
	return true, "Server video_read · blue, yellow, magenta"
}
