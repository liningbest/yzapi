package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"yzapi/internal/model"
)

func TestCapabilityMappingIsolation(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	var calls atomic.Int32
	var recovered atomic.Bool
	var token atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		if !bytes.Contains(b, []byte(`"model":"actual"`)) {
			t.Errorf("not mapped: %s", b)
		}
		switch r.Header.Get("Authorization") {
		case "Bearer primary":
		case "Bearer extra":
			if !recovered.Load() {
				w.WriteHeader(429)
				return
			}
		default:
			t.Error("wrong key")
		}
		if r.URL.Path == "/responses/compact" {
			var req struct{ Input []struct{ Content string } }
			if json.Unmarshal(b, &req) != nil || len(req.Input) != 2 {
				t.Error("invalid history")
				return
			}
			token.Store(strings.TrimPrefix(req.Input[1].Content, "Your reference code is "))
			fmt.Fprint(w, `{"object":"response.compaction","output":[{"type":"compaction","id":"keepme","encrypted_content":"blob"}]}`)
			return
		}
		code := token.Load().(string)
		if bytes.Contains(b, []byte(code)) || !bytes.Contains(b, []byte("keepme")) || !bytes.Contains(b, []byte("blob")) {
			t.Error("incorrect continuation", string(b))
		}
		fmt.Fprintf(w, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%q}]}]}`, code)
	}))
	defer up.Close()
	in := map[string]any{"name": "demo", "provider": "custom", "type": "text", "protocols": []string{model.ProtoOpenAIResponses}, "api_key": "primary", "extra_api_keys": []string{"extra"}, "base_url": up.URL, "skip_test": true, "responses_mode": "cpa", "responses_features": []string{"audio"}, "mappings": []mappingIn{
		{RequestModel: "m", UpstreamModel: "actual"}, {RequestModel: "sibling", UpstreamModel: "actual", ResponsesFeatures: []string{"cpa_video"}}}}
	if w := auditCall(s.createAccount, admin, 0, in); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var a model.Account
	s.db.Preload("Mappings").First(&a, "name=?", "demo")
	if len(a.Mappings) != 2 {
		t.Fatal(a.Mappings)
	}
	id := a.Mappings[0].ID
	req := map[string]any{"kind": "compact", "mapping_id": id}
	var result struct {
		Result   capabilityResult
		Revision string
		Enabled  []string
		KeyCount int `json:"key_count"`
	}
	proofs := []string{}
	for i, want := range []string{"verified", "unknown"} {
		result.Result = capabilityResult{}
		req["key_index"] = i
		w := auditCall(s.testCapability, admin, a.ID, req)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.KeyCount != 2 || result.Revision == "" || !slices.Equal(result.Enabled, []string{"audio"}) || result.Result.Status != want {
			t.Fatal(w.Body.String())
		}
		req["revision"] = result.Revision
		proofs = append(proofs, result.Result.Proof)
	}
	var got model.ModelMapping
	s.db.First(&got, id)
	if len(got.ResponsesFeatures) != 0 {
		t.Fatal("probe overwrote inheritance")
	}
	req["changes"] = map[string]bool{"compact": true}
	for _, invalid := range [][]string{nil, proofs[:1], proofs, {proofs[0], proofs[0]}} {
		req["proofs"] = map[string][]string{"compact": invalid}
		if w := auditCall(s.applyCapabilities, admin, a.ID, req); w.Code != 409 {
			t.Fatal("accepted incomplete or duplicated key proofs", w.Body.String())
		}
	}
	recovered.Store(true)
	w := auditCall(s.testCapability, admin, a.ID, req)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Result.Status != "verified" {
		t.Fatal(w.Body.String())
	}
	proofs[1] = result.Result.Proof
	req["proofs"] = map[string][]string{"compact": proofs}
	if w := auditCall(s.applyCapabilities, admin, a.ID, req); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var after model.Account
	s.db.Preload("Mappings").First(&after, a.ID)
	if after.ResponsesMode != "cpa" || !slices.Equal(after.ResponsesFeatures, []string{"audio"}) || len(after.Mappings) != 2 || after.Mappings[0].ID != id || !slices.Equal(after.Mappings[0].ResponsesFeatures, []string{"audio", "basic", "compact"}) || after.Mappings[1].ID != a.Mappings[1].ID || !slices.Equal(after.Mappings[1].ResponsesFeatures, []string{"cpa_video"}) {
		t.Fatal(after.Mappings)
	}
	if w := auditCall(s.applyCapabilities, admin, a.ID, req); w.Code != 409 {
		t.Fatal("stale update", w.Code)
	}
	if w := auditCall(s.testCapability, admin, a.ID, req); w.Code != 409 {
		t.Fatal("stale check", w.Code)
	}
	if calls.Load() != 5 {
		t.Fatal(calls.Load())
	}
}

func TestCapabilitySkipsOtherProtocols(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer up.Close()
	for _, pair := range [][2]string{{model.TypeCustom, model.ProtoCustomJSON}, {model.TypeText, model.ProtoOpenAIChat}, {model.TypeImage, model.ProtoOpenAIResponses}, {model.TypeEmbedding, model.ProtoOpenAIEmbeddings}} {
		a := model.Account{Name: pair[0], Provider: "volcengine-tasks", BaseURL: up.URL, Type: pair[0], Protocols: model.StringList{pair[1]}, Mappings: []model.ModelMapping{{RequestModel: "m", UpstreamModel: "actual"}}}
		if err := s.db.Create(&a).Error; err != nil {
			t.Fatal(err)
		}
		req := map[string]any{"mapping_id": a.Mappings[0].ID, "kind": "server_video", "changes": map[string]bool{"files": true}, "revision": "any"}
		if w := auditCall(s.testCapability, admin, a.ID, req); w.Code != 409 {
			t.Fatal(w.Code)
		}
		if w := auditCall(s.applyCapabilities, admin, a.ID, req); w.Code != 409 {
			t.Fatal(w.Code)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("custom or non-Responses upstream was called")
	}
}

func TestCapabilityAmbiguousResponses(t *testing.T) {
	s := auditServer(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"completed","output":[{"type":"function_call","name":"yz_probe"}],"usage":{"input_tokens_details":{"cached_tokens":123}}}`)
	}))
	defer up.Close()
	for _, kind := range append(slices.Clone(capabilities), "function") {
		p := capabilityProbe{s: s, ctx: t.Context(), base: up.URL, kind: kind}
		if got := p.run(); got.Status != "unknown" {
			t.Errorf("ignored %s: %+v", kind, got)
		}
	}
	p := capabilityProbe{kind: "video"}
	for _, status := range []int{401, 403, 404, 408, 429, 500, 502} {
		if p.failure(status, []byte(`{"error":{"message":"Unsupported tool type: video_read"}}`)).Status != "unknown" {
			t.Error(status)
		}
	}
	for _, msg := range []string{"unsupported parameter: tool_choice", "unsupported format for video_read", "video_read is not supported with store", "unknown model"} {
		if p.failure(400, fmt.Appendf(nil, `{"error":{"message":%q}}`, msg)).Status != "unknown" {
			t.Error(msg)
		}
	}
	if p.failure(400, []byte(`{"error":{"message":"Unsupported tool type: video_read"}}`)).Status != "unsupported" {
		t.Error("missed explicit unsupported tool")
	}
}

func TestCapabilityEvidence(t *testing.T) {
	s := auditServer(t)
	var seq, cleanup atomic.Int32
	var restricted atomic.Bool
	var token string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(id, code string) {
			fmt.Fprintf(w, `{"id":%q,"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%q}]}]}`, id, code)
		}
		if r.Method == "DELETE" {
			cleanup.Add(1)
			return
		}
		switch r.URL.Path {
		case "/files":
			f, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			b, _ := io.ReadAll(f)
			token = string(b)
			fmt.Fprint(w, `{"id":"file-demo"}`)
			return
		case "/files/file-demo":
			fmt.Fprint(w, `{"id":"file-demo"}`)
			return
		case "/files/file-demo/content":
			if restricted.Load() {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":{"message":"Not allowed to download files of purpose: user_data"}}`)
				return
			}
			fmt.Fprint(w, token)
			return
		case "/responses/saved":
			reply("saved", token)
			return
		case "/responses/job":
			reply("job", token)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var b struct{ Input json.RawMessage }
		json.Unmarshal(raw, &b)
		var input string
		json.Unmarshal(b.Input, &input)
		switch {
		case bytes.Contains(raw, []byte("input_audio")):
			var a []struct {
				Content []struct {
					URL string `json:"audio_url"`
				}
			}
			json.Unmarshal(b.Input, &a)
			wav, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(a[0].Content[0].URL, "data:audio/wav;base64,"))
			if err != nil || len(wav) != 44+5*25600 {
				t.Error("bad recording")
				return
			}
			var code string
			for i := 44; i < len(wav); i += 25600 {
				for n := 0; n < 10; n++ {
					if bytes.Equal(wav[i:i+25600], spokenDigits[n*25600:(n+1)*25600]) {
						code += fmt.Sprint(n)
					}
				}
			}
			reply("voice", code)
		case bytes.Contains(raw, []byte("input_file")):
			if bytes.Contains(raw, []byte(token)) {
				t.Error("file answer leaked")
			}
			reply("read", token)
		case bytes.Contains(raw, []byte("previous_response_id")):
			if bytes.Contains(raw, []byte(token)) {
				t.Error("answer leaked")
			}
			reply("follow", token)
		case bytes.Contains(raw, []byte("background")):
			token = strings.TrimPrefix(input, "Echo exactly: ")
			fmt.Fprint(w, `{"id":"job","status":"queued"}`)
		case bytes.Contains(raw, []byte("prompt_cache_options")):
			if seq.Add(1) == 1 {
				fmt.Fprint(w, `{"status":"completed","usage":{"input_tokens_details":{"cache_write_tokens_details":{"ttl_30m_tokens":1024}}}}`)
			} else {
				fmt.Fprint(w, `{"status":"completed","usage":{"input_tokens_details":{"cached_tokens":1024}}}`)
			}
		case bytes.Contains(raw, []byte("video_read")):
			var refs []struct {
				Content []struct {
					Type, Execution string
					VideoID         string `json:"video_id"`
				}
			}
			if json.Unmarshal(b.Input, &refs) != nil || len(refs) != 1 || len(refs[0].Content) != 2 {
				t.Error("missing video reference")
				return
			}
			ref := refs[0].Content[0]
			if ref.Type != "input_video_reference" || ref.Execution != "client" || ref.VideoID == "" {
				t.Error(ref)
			}
			fmt.Fprintf(w, `{"status":"completed","output":[{"type":"video_read_call","execution":"client","call_id":"c1","video_id":%q}]}`, ref.VideoID)
		default:
			token = strings.TrimPrefix(input, "Remember this code and echo it exactly: ")
			reply("saved", token)
		}
	}))
	defer up.Close()
	for _, kind := range []string{"storage", "files", "audio", "video", "background", "cache"} {
		p := capabilityProbe{s: s, ctx: t.Context(), base: up.URL, name: "m", kind: kind}
		if got := p.run(); got.Status != "verified" || got.CleanupFailed {
			t.Errorf("%s %+v", kind, got)
		}
	}
	restricted.Store(true)
	p := capabilityProbe{s: s, ctx: t.Context(), base: up.URL, name: "m", kind: "files"}
	if got := p.run(); got.Status != "verified" || got.Reason != "downloadRestricted" {
		t.Fatal(got)
	}
	if cleanup.Load() != 4 {
		t.Error("cleanup", cleanup.Load())
	}
}

func TestCapabilityWSContinuation(t *testing.T) {
	s := auditServer(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		var code string
		for i := 0; i < 2; i++ {
			_, raw, err := ws.Read(r.Context())
			if err != nil {
				t.Error(err)
				return
			}
			var b struct {
				Type, Input string
				Previous    string `json:"previous_response_id"`
			}
			json.Unmarshal(raw, &b)
			if b.Type != "response.create" {
				t.Error(b)
			}
			if i == 0 {
				code = strings.TrimPrefix(b.Input, "Remember this code and echo it exactly: ")
			} else if b.Previous != "resp0" || strings.Contains(b.Input, code) {
				t.Error(b)
			}
			e := fmt.Appendf(nil, `{"type":"response.completed","response":{"id":"resp%d","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%q}]}]}}`, i, code)
			if err := ws.Write(r.Context(), websocket.MessageText, e); err != nil {
				t.Error(err)
			}
		}
	}))
	defer up.Close()
	p := capabilityProbe{s: s, ctx: context.Background(), base: up.URL, kind: "websocket"}
	if got := p.run(); got.Status != "verified" {
		t.Error(got)
	}
}

func TestCapabilityProofAndLegacyAlias(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	a := model.Account{Name: "legacy", Type: model.TypeText, Protocols: model.StringList{model.ProtoOpenAIResponses}, APIKeyEnc: "one", Mappings: []model.ModelMapping{{RequestModel: "m", UpstreamModel: "u", ResponsesFeatures: model.StringList{"cpa_video"}}}}
	if err := s.db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	target := capabilityTarget{MappingID: a.Mappings[0].ID}
	apply := func(kind string, on bool, age int64, want int) {
		t.Helper()
		_, _, rev, err := target.load(s.db, a.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		proof := s.capabilityProof(rev, kind, 0, on, time.Now().Unix()-age)
		req := map[string]any{"mapping_id": target.MappingID, "revision": rev, "changes": map[string]bool{kind: on}, "proofs": map[string][]string{kind: {proof}}}
		if w := auditCall(s.applyCapabilities, admin, a.ID, req); w.Code != want {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	check := func(want ...string) {
		t.Helper()
		var row model.ModelMapping
		if err := s.db.First(&row, target.MappingID).Error; err != nil || !slices.Equal(row.ResponsesFeatures, want) {
			t.Fatal(row, err)
		}
	}
	apply("compact", true, 4000, 409)
	check("cpa_video")
	apply("compact", true, 0, 200)
	check("compact", "cpa_video")
	apply("server_video", false, 0, 200)
	check("compact")
	apply("compact", false, 0, 200)
	check("basic")
}

func TestCapabilityBackgroundCleanup(t *testing.T) {
	s := auditServer(t)
	var cancelled, deleted atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /responses":
			fmt.Fprint(w, `{"id":"temp","status":"queued"}`)
		case "GET /responses/temp":
			w.WriteHeader(503)
		case "POST /responses/temp/cancel":
			cancelled.Add(1)
			fmt.Fprint(w, `{"status":"cancelled"}`)
		case "DELETE /responses/temp":
			deleted.Add(1)
			fmt.Fprint(w, `{"deleted":false}`)
		default:
			t.Error("unexpected path", r.URL)
		}
	}))
	defer up.Close()
	p := capabilityProbe{s: s, ctx: t.Context(), base: up.URL, kind: "background"}
	if r := p.run(); r.Status != "unknown" || !r.CleanupFailed || cancelled.Load() != 1 || deleted.Load() != 1 {
		t.Fatal(r, cancelled.Load(), deleted.Load())
	}
}

func TestCapabilityRejectsUnprovenResults(t *testing.T) {
	s := auditServer(t)
	for kind, reply := range map[string]string{
		"compact":  `{"object":"response.compaction","output":[{"type":"compaction","encrypted_content":"stub"}]}`,
		"function": `{"status":"completed","output":[{"type":"function_call","name":"yz_probe","call_id":"call1","arguments":"NOT JSON"}]}`,
		"video":    `{"status":"completed","output":[{"type":"video_read_call","execution":"client","video_id":"wrong","call_id":"c"}]}`,
	} {
		t.Run(kind, func(t *testing.T) {
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if kind == "compact" && r.URL.Path == "/responses" {
					fmt.Fprint(w, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"wrong"}]}]}`)
					return
				}
				fmt.Fprint(w, reply)
			}))
			defer up.Close()
			p := capabilityProbe{s: s, ctx: t.Context(), base: up.URL, kind: kind}
			if got := p.run(); got.Status != "unknown" || (kind == "compact" && calls.Load() != 2) {
				t.Fatal(got, calls.Load())
			}
		})
	}
	if !matchesDigits("1, 2-3 4 5.", "12345") || matchesDigits("I think 12345.", "12345") || matchesDigits("12435", "12345") {
		t.Fatal("audio mismatch")
	}
}

func TestCapabilityWSHandshake(t *testing.T) {
	s := auditServer(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "abc" || r.Header.Get("Authorization") != "Bearer abc" {
			t.Error("wrong auth")
		}
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":{"message":"WebSocket is not supported"}}`)
	}))
	defer up.Close()
	p := capabilityProbe{s: s, ctx: t.Context(), base: up.URL, authHeader: "x-api-key", key: "abc", kind: "websocket"}
	if got := p.run(); got.Status != "unsupported" || got.Reason != "rejected" {
		t.Fatal(got)
	}
}

func TestCapabilityLegacyPatch(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	a := model.Account{Name: "legacy", Type: model.TypeText, Protocols: model.StringList{model.ProtoOpenAIResponses, model.ProtoOpenAIChat}, APIKeyEnc: "one", Mappings: []model.ModelMapping{{RequestModel: "m", UpstreamModel: "u"}}}
	if err := s.db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	target := capabilityTarget{MappingID: a.Mappings[0].ID}
	apply := func(kind string, on bool, want ...string) {
		t.Helper()
		_, _, rev, err := target.load(s.db, a.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		proof := s.capabilityProof(rev, kind, 0, on, time.Now().Unix())
		req := map[string]any{"mapping_id": target.MappingID, "revision": rev, "changes": map[string]bool{kind: on}, "proofs": map[string][]string{kind: {proof}}}
		if w := auditCall(s.applyCapabilities, admin, a.ID, req); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		account, m, _, err := target.load(s.db, a.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		enabled, _ := s.capabilityState(account, m)
		if !slices.Equal(m.ResponsesFeatures, want) || !slices.Contains(enabled, "files") {
			t.Fatal(m, err)
		}
		old := mappingIn{RequestModel: "m"}
		if old.normalizeFeatures(&model.Account{Mappings: []model.ModelMapping{*m}}) != "" || !slices.Equal(old.ResponsesFeatures, want) {
			t.Fatal(old)
		}
	}
	apply("websocket", true, "+websocket")
	apply("audio", false, "+websocket", "-audio")
	// Returning to a preset value must retain the operator's decision
	// when a future upstream catalog changes.
	apply("websocket", false, "-audio", "-websocket")
	apply("audio", true, "+audio", "-websocket")
	for _, list := range [][]string{{"+audio", "-audio"}, {"+websocket", "files"}, {"audio", "-files"}, {"-basic"}, {"+bad"}} {
		m := mappingIn{ResponsesFeatures: list}
		if m.normalizeFeatures(nil) == "" {
			t.Fatal(list)
		}
	}
}

func TestCapabilityFunctionChallenge(t *testing.T) {
	s := auditServer(t)
	for _, mode := range []string{"valid", "wrong", "extra", "duplicate", "missing_id"} {
		t.Run(mode, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Input string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				code := strings.TrimPrefix(req.Input, "Call yz_probe exactly once with this code: ")
				if len(code) < 12 || code == req.Input {
					t.Error("missing challenge")
					return
				}
				args := map[string]string{"code": code}
				if mode == "wrong" {
					args["code"] = "fixed"
				}
				if mode == "extra" {
					args["extra"] = "value"
				}
				encoded, _ := json.Marshal(args)
				call := map[string]string{"type": "function_call", "name": "yz_probe", "call_id": "c1", "arguments": string(encoded)}
				if mode == "missing_id" {
					delete(call, "call_id")
				}
				output := []any{call}
				if mode == "duplicate" {
					output = append(output, call)
				}
				json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output": output})
			}))
			defer up.Close()
			p := capabilityProbe{s: s, ctx: t.Context(), base: up.URL, kind: "function"}
			if got := p.run(); (got.Status == "verified") != (mode == "valid") {
				t.Fatal(got)
			}
		})
	}
}

func TestCapabilityCompactionRejectsPlaintext(t *testing.T) {
	s := auditServer(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses/compact" {
			t.Error("leaked challenge to follow-up")
			return
		}
		var req struct{ Input []json.RawMessage }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		req.Input = append(req.Input, json.RawMessage(`{"type":"compaction","encrypted_content":"stub"}`))
		json.NewEncoder(w).Encode(map[string]any{"object": "response.compaction", "output": req.Input})
	}))
	defer up.Close()
	p := capabilityProbe{s: s, ctx: t.Context(), base: up.URL, kind: "compact"}
	if got := p.run(); got.Status != "unknown" || got.Reason != "noProof" {
		t.Fatal(got)
	}
}
