package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func FrameToolsAvailable() bool {
	for _, tool := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			return false
		}
	}
	return true
}

// One decoder per process. Only a private, bounded local MP4 is accepted.
// No URLs, playlists, external data references, shell or inherited secrets.
var frameSlots = make(chan struct{}, 1)

func sampleFrames(ctx context.Context, video []byte) ([]string, error) {
	dir, err := os.MkdirTemp("", "yz-frames-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err = os.WriteFile(filepath.Join(dir, "in.mp4"), video, 0600); err != nil {
		return nil, err
	}
	ctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	command := func(name string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir = dir
		cmd.Env = []string{"LC_ALL=C"}
		return cmd
	}
	common := []string{"-v", "error", "-max_alloc", "67108864", "-threads", "1", "-protocol_whitelist", "file", "-f", "mov", "-enable_drefs", "0", "-i", "in.mp4"}
	info, err := command("ffprobe", append(common, "-select_streams", "v:0", "-show_entries", "stream=duration,width,height,codec_name:format=duration", "-of", "json")...).Output()
	if err != nil {
		return nil, err
	}
	var desc struct {
		Format  struct{ Duration string }
		Streams []struct {
			Duration      string
			Width, Height int
			Codec         string `json:"codec_name"`
		}
	}
	invalid := fmt.Errorf("invalid or unsupported video")
	if json.Unmarshal(info, &desc) != nil || len(desc.Streams) != 1 {
		return nil, invalid
	}
	v := desc.Streams[0]
	if v.Duration == "" || v.Duration == "N/A" {
		v.Duration = desc.Format.Duration
	}
	seconds, err := strconv.ParseFloat(v.Duration, 64)
	if err != nil || math.IsNaN(seconds) || seconds <= 0 || seconds > 120 || v.Width <= 0 || v.Height <= 0 || v.Width > 4096 || v.Height > 4096 || v.Width*v.Height > 4096*2160 || v.Codec != "h264" && v.Codec != "hevc" {
		return nil, invalid
	}
	filter := fmt.Sprintf("fps=%.8f,scale='min(iw,640)':'min(ih,640)':force_original_aspect_ratio=decrease", math.Min(12, 6/seconds))
	if err = command("ffmpeg", append(common, "-nostdin", "-map", "0:v:0", "-an", "-sn", "-dn", "-filter_threads", "1", "-vf", filter, "-frames:v", "6", "-threads", "1", "-q:v", "4", "f%d.jpg")...).Run(); err != nil {
		return nil, err
	}
	frames := []string{}
	for i := 1; i <= 6; i++ {
		raw, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("f%d.jpg", i)))
		if os.IsNotExist(err) {
			break
		}
		if err != nil || len(raw) > 1<<20 {
			return nil, invalid
		}
		frames = append(frames, "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(raw))
	}
	if len(frames) == 0 {
		return nil, invalid
	}
	return frames, nil
}
func (g *Gateway) convertLocalVideo(r *request) *GatewayError {
	invalid := newErr(400, "invalid_local_video", "Use a text input and yz_video containing a base64 H.264 or HEVC MP4 up to 12 MiB and 120s")
	const maxBytes = 12 << 20
	if len(r.body) > 17<<20 {
		return ErrBodyTooLarge
	}
	// Avoid starting a decoder while ordinary calls are queued.
	if g.Busy() {
		return newErr(503, "video_busy", "Local decoder busy")
	}
	select {
	case frameSlots <- struct{}{}:
		defer func() { <-frameSlots }()
	default:
		return newErr(503, "video_busy", "Local decoder busy")
	}
	extra := int64(len(r.body))*3 + 16<<20
	if !g.bodyBudget.acquire(r.r.Context(), extra, 50*time.Millisecond) {
		return ErrMemoryBudget
	}
	defer g.bodyBudget.release(extra)
	raw := r.ensureRaw()
	var video, prompt string
	if json.Unmarshal(raw["input"], &prompt) != nil || strings.TrimSpace(prompt) == "" || json.Unmarshal(raw["yz_video"], &video) != nil {
		return invalid
	}
	delete(raw, "yz_video")
	for key := range raw {
		switch key {
		case "model", "input", "instructions", "stream", "store", "max_output_tokens", "reasoning", "text", "temperature", "top_p", "service_tier":
		default:
			return invalid
		}
	}
	video = strings.TrimPrefix(video, "data:video/mp4;base64,")
	if len(video) > base64.StdEncoding.EncodedLen(maxBytes) {
		return ErrBodyTooLarge
	}
	b, err := base64.StdEncoding.DecodeString(video)
	if err != nil || len(b) < 12 || !bytes.Equal(b[4:8], []byte("ftyp")) {
		return invalid
	}
	frames, err := sampleFrames(r.r.Context(), b)
	if r.r.Context().Err() != nil {
		return newErr(499, "client_disconnected", "client disconnected")
	}
	if err != nil {
		return invalid
	}
	content := []map[string]string{{"type": "input_text", "text": "Chronological sampled still frames only. No audio or continuous video is available."}}
	for _, frame := range frames {
		content = append(content, map[string]string{"type": "input_image", "image_url": frame})
	}
	content = append(content, map[string]string{"type": "input_text", "text": prompt})
	r.auditBody, _ = json.Marshal(map[string]any{"model": r.model, "input": prompt, "sampled_frames": len(frames)})
	raw["input"], _ = json.Marshal([]any{map[string]any{"role": "user", "content": content}})
	raw["store"] = json.RawMessage("false")
	r.sampledFrames = len(frames)
	return g.replaceLocalBody(r, raw, int(g.requestBodyLimit(r)))
}
