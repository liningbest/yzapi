package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"yzapi/internal/model"
)

func TestProbeEvidence(t *testing.T) {
	s := auditServer(t)
	var cache atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Input     json.RawMessage
			Reasoning struct{ Effort string }
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil {
			t.Error("bad probe")
			return
		}
		output := ""
		switch {
		case strings.Contains(string(b.Input), "data:image/png"):
			var v []struct {
				Content []struct {
					URL string `json:"image_url"`
				}
			}
			if json.Unmarshal(b.Input, &v) != nil || len(v) != 1 || len(v[0].Content) < 1 {
				t.Error("invalid image")
				return
			}
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(v[0].Content[0].URL, "data:image/png;base64,"))
			im, err := png.Decode(bytes.NewReader(raw))
			if err != nil {
				t.Error(err)
				return
			}
			for i := range 6 {
				red, green, blue, _ := im.At(i*128+64, 90).RGBA()
				switch {
				case red > 0 && green > 0:
					output += "yellow "
				case red > 0:
					output += "red "
				case blue > 0:
					output += "blue "
				default:
					output += "green "
				}
			}
		case strings.Contains(string(b.Input), "prompt cache"):
			fmt.Fprintf(w, `{"status":"completed","usage":{"input_tokens_details":{"cached_tokens":%d}}}`, cache.Add(1)*100)
			return
		case b.Reasoning.Effort == "disabled":
			if b.Input[0] == '"' {
				fmt.Fprint(w, `{"status":"completed","output":[{"type":"function_call","name":"yz_read","arguments":"{}","call_id":"call_1"}]}`)
				return
			}
			var v []struct{ Output string }
			if json.Unmarshal(b.Input, &v) != nil || len(v) != 3 {
				t.Error("tool follow-up")
				return
			}
			output = v[2].Output
		default:
			var prompt string
			json.Unmarshal(b.Input, &prompt)
			output = strings.Fields(prompt)[3]
			fmt.Fprintf(w, `{"status":"completed","reasoning":{"effort":%q},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}]}`, b.Reasoning.Effort, output)
			return
		}
		fmt.Fprintf(w, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%q}]}]}`, output)
	}))
	defer up.Close()
	p := func(kind string) *capabilityProbe {
		return &capabilityProbe{s: s, ctx: t.Context(), kind: kind, name: "m", base: up.URL, key: "mock"}
	}
	if r := p("image").run(); r.Status != "verified" || len(r.Steps) != 1 {
		t.Fatal(r)
	}
	if r := p("cache_read").run(); r.Status != "verified" || !r.CacheRead || r.CacheWrite {
		t.Fatal(r)
	}
	if r := p("cache").run(); r.Status != "unknown" || !r.CacheRead || r.CacheWrite {
		t.Fatal(r)
	}
	if r := p("persistent_turns").run(); r.Status != "unknown" || r.Reason != "toolLoop" || len(r.Steps) != 2 {
		t.Fatal(r)
	}
	if r := p("effort").checkEffort(model.ProtoOpenAIResponses, "high"); r.Status != "unknown" || r.Reported != "matched" || r.Control != "ignored" || len(r.Steps) != 2 {
		t.Fatal(r)
	}
	if r := p("video").failure(400, []byte(`{"error":{"message":"ChatGPT: Unsupported tool type: video_read (HTTP 400, invalid_request_error)"}}`)); r.Status != "unsupported" {
		t.Fatal(r)
	}
}
func TestProbeCleanupHistory(t *testing.T) {
	s := auditServer(t)
	user := auditUser(s, "ops")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		if r.Method != "DELETE" || r.URL.Path != "/files/file-private" || r.Header.Get("Authorization") != "Bearer original" {
			t.Error("wrong retry target")
			return
		}
		if hits.Add(1) == 1 {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, `{"deleted":true}`)
	}))
	defer srv.Close()
	w := auditCall(s.createAccount, user, 0, gin.H{"name": "cleanup", "type": "text", "provider": "custom", "protocols": []string{model.ProtoOpenAIResponses}, "api_key": "original", "base_url": srv.URL, "skip_test": true, "mappings": []mappingIn{{RequestModel: "m", UpstreamModel: "m"}}})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var a model.Account
	s.db.Preload("Mappings").First(&a, "name=?", "cleanup")
	m := a.Mappings[0]
	p := capabilityProbe{s: s, ctx: t.Context(), base: srv.URL, key: "original"}
	p.cleanup("DELETE", "/files/file-private")
	if !p.cleanupFailed || len(p.pending) != 1 {
		t.Fatal("missing cleanup")
	}
	s.saveProbe(&a, &m, "files", 0, capabilityResult{Status: "unknown", Proof: "secret-proof", Steps: p.steps, CleanupFailed: true}, p.pending)
	var row model.ProbeHistory
	s.db.Last(&row)
	if row.ID == 0 || strings.Contains(row.Pending+row.Evidence, "file-private") || strings.Contains(row.Evidence, "secret-proof") {
		t.Fatal("unsafe history")
	}
	call := func(fn gin.HandlerFunc) *httptest.ResponseRecorder {
		return auditCall(func(c *gin.Context) {
			c.Request.URL.RawQuery = fmt.Sprintf("mapping_id=%d", m.ID)
			c.Params = append(c.Params, gin.Param{Key: "probe", Value: fmt.Sprint(row.ID)})
			fn(c)
		}, user, a.ID, nil)
	}
	if r := call(s.probeHistory); r.Code != 200 || strings.Contains(r.Body.String(), "file-private") || !strings.Contains(r.Body.String(), `"retry":true`) {
		t.Fatal(r.Body.String())
	}
	changed, _ := s.cipher.Encrypt("replacement")
	s.db.Model(&a).Update("api_key_enc", changed)
	if r := call(s.retryCleanup); r.Code != 409 || hits.Load() != 1 {
		t.Fatal(r.Code)
	}
	original, _ := s.cipher.Encrypt("original")
	// Re-entering identical credentials still invalidates old encrypted identity.
	s.db.Model(&a).Update("api_key_enc", original)
	s.saveProbe(&a, &m, "files", 0, capabilityResult{CleanupFailed: true}, p.pending)
	row = model.ProbeHistory{}
	s.db.Last(&row)
	if r := call(s.retryCleanup); r.Code != 200 || hits.Load() != 2 {
		t.Fatal(r.Body.String())
	}
	if r := call(s.retryCleanup); r.Code != 409 || hits.Load() != 2 {
		t.Fatal("replayed cleanup")
	}
}
