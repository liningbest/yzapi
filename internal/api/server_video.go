package api

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"regexp"
	"strings"

	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

// Six seconds of synthetic H.264 video, three solid colors for two seconds each.
//
//go:embed testdata/video-probe.mp4
var videoClip []byte

var clipColors = regexp.MustCompile(`(?i)^\W*blue\W+yellow\W+magenta\W*$`)

func (p *capabilityProbe) upload(name, mime string, data []byte) (string, capabilityResult) {
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	if form.WriteField("purpose", "user_data") != nil {
		return "", unconfirmed("invalid")
	}
	part, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="` + name + `"`},
		"Content-Type":        {mime},
	})
	if err != nil {
		return "", unconfirmed("invalid")
	}
	if _, err = part.Write(data); err != nil || form.Close() != nil {
		return "", unconfirmed("invalid")
	}
	req, err := http.NewRequestWithContext(p.ctx, "POST", p.base+"/files", &buf)
	if err != nil {
		return "", unconfirmed("invalid")
	}
	req.Header.Set("Authorization", "Bearer "+p.key)
	req.Header.Set("x-api-key", p.key)
	req.Header.Set("Content-Type", form.FormDataContentType())
	p.stage = "POST /files"
	raw, r := p.read(p.s.gw.HTTPClientForProxy(strings.TrimSpace(p.proxy)).Do(req))
	if r.Status != "" {
		return "", r
	}
	var file probeResponse
	if json.Unmarshal(raw, &file) != nil || file.Error != nil || !gateway.ValidFileID(file.ID) {
		return "", unconfirmed("invalid")
	}
	return file.ID, r
}

func (p *capabilityProbe) files() capabilityResult {
	token := rand.Text()
	id, r := p.upload("probe.txt", "text/plain", []byte(token))
	if r.Status != "" {
		return r
	}
	path := "/files/" + id
	defer p.cleanup("DELETE", path)
	meta, r := p.request("GET", path, nil)
	if r.Status != "" {
		return r
	}
	if meta.ID != id {
		return unconfirmed("mismatch")
	}
	p.stage = "GET /files/:id/content"
	data, r := p.read(p.s.upstreamRequest(p.ctx, "GET", p.base+path+"/content", p.key, model.ProtoOpenAIResponses, p.proxy, nil))
	// Some providers allow model access but prohibit downloading user_data.
	// Never treat generic permission, network or content errors as that policy.
	restricted := (r.HTTP == 400 || r.HTTP == 403) &&
		strings.Contains(strings.ToLower(p.detail), "not allowed to download files of purpose") &&
		strings.Contains(strings.ToLower(p.detail), "user_data")
	if r.Status != "" && !restricted {
		return r
	}
	if !restricted && string(data) != token {
		return unconfirmed("mismatch")
	}
	out, r := p.complete(p.body(probeInput(map[string]string{"type": "input_file", "file_id": id}, "Read the attached file and reply with only its exact contents.")))
	if r.Status != "" {
		return r
	}
	if out.text() != token {
		return unconfirmed("mismatch")
	}
	if restricted {
		return capabilityResult{Status: "verified", Reason: "downloadRestricted"}
	}
	return verified()
}

func (p *capabilityProbe) serverVideo() capabilityResult {
	id, r := p.upload("probe.mp4", "video/mp4", videoClip)
	if r.Status != "" {
		return r
	}
	defer p.cleanup("DELETE", "/files/"+id)
	body := map[string]any{
		"model": p.name, "store": false, "stream": false,
		"tools": []any{map[string]string{"type": "video_read", "execution": "server"}},
		"input": probeInput(map[string]string{"type": "input_video_reference", "execution": "server", "file_id": id}, "Use video_read to inspect seconds 0 to 6 at 2 fps. Reply with exactly the three English color names in chronological order, separated by commas."),
	}
	p.stage = "POST /responses"
	raw, r := p.read(p.s.upstreamRequest(p.ctx, "POST", p.base+"/responses", p.key, model.ProtoOpenAIResponses, p.proxy, body))
	if r.Status != "" {
		return r
	}
	var out probeResponse
	if json.Unmarshal(raw, &out) != nil || out.Error != nil || out.Status != "completed" {
		return unconfirmed("incomplete")
	}
	if !gateway.HasVideoRead(raw) {
		return unconfirmed("noProof")
	}
	if !clipColors.MatchString(out.text()) {
		return unconfirmed("mismatch")
	}
	return verified()
}

// Keep the original single-probe API and result shape.
func (s *Server) probeServerVideo(ctx context.Context, a *model.Account, key, name string) (bool, string) {
	p := capabilityProbe{s: s, ctx: ctx, base: strings.TrimRight(a.BaseURL, "/"), proxy: a.ProxyURL, key: key, name: name, kind: gateway.ServerVideoFeature}
	r := p.run()
	s.saveQuickProbe(a, &p, r)
	ok := r.Status == "verified"
	msg := "Server video_read · blue, yellow, magenta"
	if !ok {
		msg = "Server video_read · " + r.Reason
		if r.Reason == "mismatch" {
			msg = "Video read completed but color sequence mismatch"
		}
		if r.Reason == "noProof" {
			msg = "Missing completed server video_read_call"
		}
		if p.detail != "" {
			msg += " · " + p.detail
		}
		if r.HTTP != 0 {
			msg += fmt.Sprintf(" · HTTP %d", r.HTTP)
		}
	}
	if r.CleanupFailed {
		msg += " · temporary clip cleanup failed"
	}
	return ok, msg
}
