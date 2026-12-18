package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
)

const pixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func imageCall(t *testing.T, g *Gateway, key, method, path, body, ct string, anthropic bool, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "/v1"+path, strings.NewReader(body))
	if anthropic {
		r.Header.Set("x-api-key", key)
		r.Header.Set("anthropic-beta", "files-api-2025-04-14, another-beta")
		r.Header.Set("anthropic-version", "2023-06-01")
	} else {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if ct == "" {
		ct = "application/json"
	}
	r.Header.Set("Content-Type", ct)
	w := httptest.NewRecorder()
	switch r.URL.Path {
	case "/v1/files":
		g.HandleFiles(w, r)
	case "/v1/messages":
		g.HandleMessages(w, r)
	case "/v1/messages/count_tokens":
		g.HandleCountTokens(w, r)
	case "/v1/chat/completions":
		g.HandleChat(w, r)
	case "/v1/responses":
		g.HandleResponses(w, r)
	default:
		g.HandleResource(w, r)
	}
	if w.Code != want {
		t.Fatalf("%s %s got %d want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	return w
}

func uploadPixel(t *testing.T, e *e2e, purpose string) string {
	t.Helper()
	raw, _ := base64.StdEncoding.DecodeString(pixelPNG)
	fields := map[string]string{"expires_after[anchor]": "created_at", "expires_after[seconds]": "604800"}
	if purpose != "" {
		fields["purpose"] = purpose
	}
	form, ct := buildForm(t, fields, map[string][]formFile{"file": {{"截图.png", "application/octet-stream", raw}}})
	w := imageCall(t, e.g, e.key, "POST", "/files", form.String(), ct, purpose == "", 200)
	obj := jsonObject(w.Body.Bytes())
	id := jsonString(obj, "id")
	if !strings.HasPrefix(id, imagePrefix) || jsonString(obj, "filename") != "截图.png" {
		t.Fatal(w.Body.String())
	}
	if purpose == "" {
		if _, err := time.Parse(time.RFC3339, jsonString(obj, "created_at")); err != nil || string(obj["size_bytes"]) != fmt.Sprint(len(raw)) || jsonString(obj, "mime_type") != "image/png" || jsonString(obj, "type") != "file" {
			t.Fatal(w.Body.String())
		}
	} else if jsonString(obj, "purpose") != purpose || jsonString(obj, "object") != "file" {
		t.Fatal(w.Body.String())
	}
	return id
}

func TestImageFilesMessages(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if r.Header.Get("anthropic-beta") != "another-beta" {
			t.Errorf("beta flags %q", r.Header.Get("anthropic-beta"))
		}
		if bytes.Count(raw, []byte(pixelPNG)) != 2 || !bytes.Contains(raw, []byte(`"media_type":"image/png"`)) || !bytes.Contains(raw, []byte(`"cache_control"`)) || bytes.Count(raw, []byte(imagePrefix)) != 1 || !json.Valid(raw) {
			t.Errorf("bad images %s", raw)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/messages/count_tokens" {
			fmt.Fprint(w, `{"input_tokens":5}`)
			return
		}
		if r.URL.Path != "/messages" {
			t.Errorf("unexpected upstream %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"type":"message","model":"remote","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":5,"output_tokens":1}}`)
	}))
	defer up.Close()
	spec := chatSpec(up.URL)
	spec.Protocols = []string{model.ProtoAnthropicMessages}
	spec.Mappings = map[string]string{"deepseek-flash": "remote"}
	e := newE2EAccounts(t, spec)
	id := uploadPixel(t, e, "")
	l, a := e.callLog(t)
	if l.APIType != "files" || l.ClientProtocol != model.ProtoAnthropicMessages || l.BillMicros != 0 || len(a) != 0 || l.StatusCode != 200 {
		t.Fatalf("%+v", l)
	}
	block := `{"type":"image","source":{"type":"file","file_id":"` + id + `"},"cache_control":{"type":"ephemeral"}}`
	body := `{"model":"deepseek-flash","max_tokens":100,"messages":[{"role":"user","content":[` + block + `,{"type":"tool_result","tool_use_id":"x","content":[` + block + `]}]}],"metadata":{"example":` + block + `}}`
	imageCall(t, e.g, e.key, "POST", "/messages", body, "", true, 200)
	imageCall(t, e.g, e.key, "POST", "/messages/count_tokens", body, "", true, 200)
	w := imageCall(t, e.g, e.key, "GET", "/files/"+id+"/content", "", "", true, 200)
	if base64.StdEncoding.EncodeToString(w.Body.Bytes()) != pixelPNG {
		t.Fatal("not original image")
	}
	imageCall(t, e.g, e.key, "GET", "/files/"+id, "", "", true, 200)
	id2 := uploadPixel(t, e, "")
	w = imageCall(t, e.g, e.key, "GET", "/files?limit=1", "", "", true, 200)
	if !strings.Contains(w.Body.String(), id2) || !strings.Contains(w.Body.String(), `"has_more":true`) {
		t.Fatal(w.Body.String())
	}
	w = imageCall(t, e.g, e.key, "GET", "/files?limit=1&after_id="+id2, "", "", true, 200)
	if !strings.Contains(w.Body.String(), id) || strings.Contains(w.Body.String(), id2) {
		t.Fatal(w.Body.String())
	}
	key, hash, _ := crypto.GenerateAPIKey()
	e.db.Create(&model.APIKey{UserID: l.UserID, Name: "second", KeyHash: hash, Enabled: true})
	for _, k := range []string{key, e.addUser(t, "someone")} {
		imageCall(t, e.g, k, "GET", "/files/"+id+"/content", "", "", true, 404)
		imageCall(t, e.g, k, "DELETE", "/files/"+id, "", "", true, 404)
		imageCall(t, e.g, k, "POST", "/messages", body, "", true, 400)
		if strings.Contains(imageCall(t, e.g, k, "GET", "/files", "", "", true, 200).Body.String(), id) {
			t.Fatal("leak")
		}
	}
	w = imageCall(t, e.g, e.key, "DELETE", "/files/"+id, "", "", true, 200)
	if !strings.Contains(w.Body.String(), "file_deleted") {
		t.Fatal(w.Body.String())
	}
	imageCall(t, e.g, e.key, "POST", "/messages", body, "", true, 400)
	e.g.images.prune(time.Now().Add(8 * 24 * time.Hour))
	imageCall(t, e.g, e.key, "GET", "/files/"+id2, "", "", true, 404)
	if calls.Load() != 2 {
		t.Fatal(calls.Load())
	}
}

func TestImageFilesConversion(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if !json.Valid(raw) || !bytes.Contains(raw, []byte("data:image/png;base64,"+pixelPNG)) || bytes.Contains(raw, []byte(imagePrefix)) {
			t.Errorf("bad image %s", raw)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"chatcmpl-1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	}))
	defer up.Close()
	e := newE2E(t, up.URL)
	for _, purpose := range []string{"vision", "user_data", "assistants", ""} {
		id := uploadPixel(t, e, purpose)
		body := `{"model":"m","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"` + id + `"}}]}]}`
		imageCall(t, e.g, e.key, "POST", "/chat/completions", body, "", false, 200)
		body = `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","file_id":"` + id + `","detail":"high"}]}]}`
		imageCall(t, e.g, e.key, "POST", "/responses", body, "", false, 200)
		body = `{"model":"m","input":[{"type":"function_call_output","call_id":"test","output":[{"type":"input_image","file_id":"` + id + `"}]}]}`
		imageCall(t, e.g, e.key, "POST", "/responses", body, "", false, 200)
		body = `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":[{"type":"image","source":{"type":"file","file_id":"` + id + `"}}]}]}]}`
		imageCall(t, e.g, e.key, "POST", "/messages", body, "", true, 200)
	}
	if calls.Load() != 16 {
		t.Fatal(calls.Load())
	}
}

func TestImageFilesInvalid(t *testing.T) {
	e := newE2E(t, "http://127.0.0.1:1")
	raw, _ := base64.StdEncoding.DecodeString(pixelPNG)
	img := formFile{"img.png", "image/png", raw}
	for _, tc := range []struct {
		fields map[string]string
		files  []formFile
	}{
		{nil, []formFile{{"a", "image/png", []byte("bogus")}}},
		{nil, []formFile{img, img}},
		{map[string]string{"expires_after[seconds]": "-1"}, []formFile{img}},
		{map[string]string{"purpose": "batch"}, []formFile{img}},
		{map[string]string{"other": "bad"}, []formFile{img}},
	} {
		form, ct := buildForm(t, tc.fields, map[string][]formFile{"file": tc.files})
		imageCall(t, e.g, e.key, "POST", "/files", form.String(), ct, true, 400)
	}
	if len(e.g.images.files) != 0 {
		t.Fatal("stored invalid image")
	}
}

type imageDeadlineWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *imageDeadlineWriter) SetReadDeadline(d time.Time) error {
	w.deadlines = append(w.deadlines, d)
	return nil
}

type stalledUpload struct{}

func (stalledUpload) Read([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

func TestImageFilesStalledUpload(t *testing.T) {
	e := newE2E(t, "http://127.0.0.1:1")
	prefix := "------formdata-undici-051485304279\r\nContent-Disposition: form-data; name=\"expires_after[anchor]\"\r\n\r\ncreated_at\r\n"
	r := httptest.NewRequest("POST", "/v1/files", io.MultiReader(strings.NewReader(prefix), stalledUpload{}))
	r.ContentLength = 31413
	r.Header.Set("Content-Type", "multipart/form-data; boundary=----formdata-undici-051485304279")
	r.Header.Set("Authorization", "Bearer "+e.key)
	r.Header.Set("User-Agent", "deepseek-harness/0.2")
	w := &imageDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	e.g.HandleFiles(w, r)
	l, a := e.callLog(t)
	if w.Code != 408 || !strings.Contains(w.Body.String(), "112 bytes, expected 31413") || len(w.deadlines) != 2 || l.APIType != "files" || l.FailureStage != "upload" || len(a) != 0 || len(e.g.images.files) != 0 {
		t.Fatalf("%s %v %+v", w.Body, w.deadlines, l)
	}
}

func TestImageFilesBudgetAndLimits(t *testing.T) {
	e := newE2E(t, "http://127.0.0.1:1")
	id := uploadPixel(t, e, "")
	msg := `{"model":"m","messages":[{"role":"user","content":[{"type":"image","source":{"type":"file","file_id":"` + id + `"}}]}]}`
	e.g.bodyBudget.configure(int64(len(msg) + 1))
	imageCall(t, e.g, e.key, "POST", "/messages", msg, "", true, 503)
	if e.g.bodyBudget.used != 0 {
		t.Fatal("memory leaked")
	}
	e.g.bodyBudget.configure(1 << 20)
	perf := e.g.settings.Get().Performance
	perf.MaxBodyKB = 1
	if err := e.g.settings.SetPerformance(perf); err != nil {
		t.Fatal(err)
	}
	img := `{"type":"image","source":{"type":"file","file_id":"` + id + `"}}`
	body := `{"model":"m","messages":[{"role":"user","content":[` + strings.Repeat(img+",", 7) + img + `]}]}`
	if len(body) > 1024 {
		t.Fatal("fixture too large")
	}
	imageCall(t, e.g, e.key, "POST", "/messages", body, "", true, 413)
	if e.g.bodyBudget.used != 0 {
		t.Fatal("memory leaked")
	}
}

func TestImageFilesNativeStillWins(t *testing.T) {
	raw, _ := base64.StdEncoding.DecodeString(pixelPNG)
	form, ct := buildForm(t, map[string]string{"purpose": "user_data"}, map[string][]formFile{"file": {{"pixel.png", "image/png", raw}}})
	var called atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Add(1)
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/files" || string(b) != form.String() || r.Header.Get("Content-Type") != ct {
			t.Errorf("native form changed")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"file-native","purpose":"user_data","object":"file","filename":"pixel.png"}`)
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	imageCall(t, e.g, e.key, "POST", "/files", form.String(), ct, false, 200)
	local := uploadPixel(t, e, "vision")
	msg := uploadPixel(t, e, "")
	for _, tc := range []struct {
		q, want  string
		messages bool
	}{{"?limit=1", "file-native", false}, {"?limit=1&after=file-native", local, false}, {"?purpose=vision", local, false}, {"", msg, true}} {
		w := imageCall(t, e.g, e.key, "GET", "/files"+tc.q, "", "", tc.messages, 200)
		var result struct{ Data []struct{ ID string } }
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Data) != 1 || result.Data[0].ID != tc.want {
			t.Fatal(w.Body.String())
		}
	}
	if called.Load() != 1 {
		t.Fatal("unexpected file forwarding")
	}
}

func TestImageFilesTypes(t *testing.T) {
	e := newE2E(t, "http://127.0.0.1:1")
	for mt, header := range map[string]string{"image/png": "\x89PNG\r\n\x1a\n", "image/jpeg": "\xff\xd8\xff\xe0", "image/gif": "GIF89a", "image/webp": "RIFF\x20\x00\x00\x00WEBPVP8 "} {
		form, ct := buildForm(t, nil, map[string][]formFile{"file": {{"image", "application/octet-stream", []byte(header + "test payload")}}})
		w := imageCall(t, e.g, e.key, "POST", "/files", form.String(), ct, true, 200)
		if jsonString(jsonObject(w.Body.Bytes()), "mime_type") != mt {
			t.Fatal(w.Body.String())
		}
	}
}

type imageAudit struct{ bodies []string }

func (*imageAudit) Enabled() bool      { return true }
func (*imageAudit) Limits() (int, int) { return 4096, 4096 }
func (a *imageAudit) Record(_ *model.CallLog, req, _ []byte, _, _ bool) {
	a.bodies = append(a.bodies, string(req))
}

func TestImageFilesGeminiStreamAndAudit(t *testing.T) {
	up := newRecorder(func(w http.ResponseWriter, r *http.Request, body []byte) {
		if !bytes.Contains(body, []byte(`"inlineData"`)) || !bytes.Contains(body, []byte(pixelPNG)) || bytes.Contains(body, []byte(imagePrefix)) {
			t.Errorf("missing Gemini image %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+geminiOK+"\n\n")
	})
	defer up.srv.Close()
	e := newE2EAccounts(t, acctSpec{URL: up.srv.URL, Provider: "gemini", Type: "text", Protocols: []string{model.ProtoGemini}, Mappings: map[string]string{"m": "gemini-2.5-flash"}})
	audit := new(imageAudit)
	e.g.BodySink = audit
	id := uploadPixel(t, e, "")
	body := `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"file","file_id":"` + id + `"}}]}]}`
	w := imageCall(t, e.g, e.key, "POST", "/messages", body, "", true, 200)
	if !strings.Contains(w.Body.String(), "event: message_stop") || len(audit.bodies) != 1 || audit.bodies[0] != body {
		t.Fatalf("stream: %s audit: %v", w.Body.String(), audit.bodies)
	}
}

func TestImageFilesGeminiLocalAndToolParts(t *testing.T) {
	var requests atomic.Int32
	up := newRecorder(func(w http.ResponseWriter, r *http.Request, body []byte) {
		requests.Add(1)
		if bytes.Count(body, []byte(pixelPNG)) != 2 || bytes.Count(body, []byte("image/png")) != 2 || !json.Valid(body) {
			t.Errorf("image lost: %s", body)
		}
		if bytes.Contains(body, []byte(imagePrefix)) {
			t.Errorf("unexpanded reference %s", body)
		}
		respondJSON(200, imageChatReply)(w, r, body)
	})
	defer up.srv.Close()
	e := newE2E(t, up.srv.URL)
	id := uploadPixel(t, e, "vision")
	body := `{"contents":[{"role":"user","parts":[{"fileData":{"fileUri":"` + id + `"}}]},{"role":"model","parts":[{"functionCall":{"name":"shot","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"shot","response":{"ok":true},"parts":[{"file_data":{"file_uri":"` + id + `"}}]}}]}]}`
	for _, action := range []string{"countTokens", "generateContent"} {
		w := e.call(t, "/v1beta/models/m:"+action, body, nil)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		checkImageDrained(t, e.g)
	}
	bad := strings.Replace(body, id, imagePrefix+"missing", 1)
	if w := e.call(t, "/v1beta/models/m:generateContent", bad, nil); w.Code != 400 || requests.Load() != 1 {
		t.Fatal(w.Code, requests.Load())
	}
	checkImageDrained(t, e.g)
}

func TestImageFilesRelativeExpiry(t *testing.T) {
	e := newE2E(t, "http://unused.invalid")
	raw, _ := base64.StdEncoding.DecodeString(pixelPNG)
	upload := func(fields map[string]string, want int) string {
		form, ct := buildForm(t, fields, map[string][]formFile{"file": {{"pic.png", "image/png", raw}}})
		w := imageCall(t, e.g, e.key, "POST", "/files", form.String(), ct, true, want)
		return jsonString(jsonObject(w.Body.Bytes()), "id")
	}
	id := upload(map[string]string{"expires_in_seconds": "120"}, 200)
	e.g.images.prune(time.Now().Add(121 * time.Second))
	imageCall(t, e.g, e.key, "GET", "/files/"+id, "", "", true, 404)
	upload(map[string]string{"expires_in_seconds": "0"}, 400)
	upload(map[string]string{"expires_in_seconds": "1", "expires_after[seconds]": "2", "expires_after[anchor]": "created_at"}, 400)
}

func TestImageFilesChatNestedDetail(t *testing.T) {
	up := newRecorder(func(w http.ResponseWriter, r *http.Request, body []byte) {
		if !bytes.Contains(body, []byte(pixelPNG)) || !bytes.Contains(body, []byte(`"detail":"high"`)) {
			t.Errorf("missing image or detail: %s", body)
		}
		respondJSON(200, imageChatReply)(w, r, body)
	})
	defer up.srv.Close()
	e := newE2E(t, up.srv.URL)
	id := uploadPixel(t, e, "vision")
	body := `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"file_id":"` + id + `","detail":"high"}}]}]}`
	if w := e.call(t, "/v1/chat/completions", body, nil); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	checkImageDrained(t, e.g)
}

// Check the visual fields, not just HTTP 200 or base64 somewhere in a string.
// A client can send two different images interleaved with text.
func TestAgentImageProtocolMatrix(t *testing.T) {
	inputs := map[string]string{
		model.ProtoOpenAIChat:        `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,+/8="}},{"type":"text","text":"compare"},{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,AAAA"}}]}]}`,
		model.ProtoOpenAIResponses:   `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,+/8="},{"type":"input_text","text":"compare"},{"type":"input_image","image_url":"data:image/jpeg;base64,AAAA"}]}]}`,
		model.ProtoAnthropicMessages: `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"+/8="}},{"type":"text","text":"compare"},{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"AAAA"}}]}]}`,
		model.ProtoGemini:            `{"contents":[{"role":"user","parts":[{"inlineData":{"mime_type":"image/png","data":"-_8="}},{"text":"compare"},{"inlineData":{"mimeType":"image/jpeg","data":"AAAA"}}]}]}`,
	}
	g := new(Gateway)
	for from, raw := range inputs {
		for to := range inputs {
			t.Run(from+"-to-"+to, func(t *testing.T) {
				b := []byte(raw)
				scan, err := scanJSONFields(b, from == model.ProtoOpenAIChat || from == model.ProtoOpenAIResponses)
				if err != nil {
					t.Fatal(err)
				}
				req := &request{proto: from, body: b, scan: scan}
				body, _, err := g.buildBody(req, to, "vision-model")
				if err != nil {
					t.Fatal(err)
				}
				root, content := "messages", "content"
				if to == model.ProtoOpenAIResponses {
					root = "input"
				}
				if to == model.ProtoGemini {
					root, content = "contents", "parts"
				}
				var msgs []map[string]json.RawMessage
				var parts []map[string]json.RawMessage
				if json.Unmarshal(jsonObject(body)[root], &msgs) != nil || len(msgs) != 1 || json.Unmarshal(msgs[0][content], &parts) != nil || len(parts) != 3 || jsonString(parts[1], "text") != "compare" {
					t.Fatal(string(body))
				}
				for i, mime := range []string{"image/png", "image/jpeg"} {
					p := parts[2*i]
					data := []string{"+/8=", "AAAA"}[i]
					url := "data:" + mime + ";base64," + data
					var ok bool
					switch to {
					case model.ProtoOpenAIChat:
						ok = jsonString(p, "type") == "image_url" && jsonString(jsonObject(p["image_url"]), "url") == url
					case model.ProtoOpenAIResponses:
						ok = jsonString(p, "type") == "input_image" && jsonString(p, "image_url") == url
					case model.ProtoAnthropicMessages:
						src := jsonObject(p["source"])
						ok = jsonString(p, "type") == "image" && jsonString(src, "media_type") == mime && jsonString(src, "data") == data
					case model.ProtoGemini:
						src := jsonObject(p["inlineData"])
						if from == to && i == 0 {
							ok = jsonString(src, "mime_type") == mime && jsonString(src, "data") == "-_8="
						} else {
							ok = jsonString(src, "mimeType") == mime && jsonString(src, "data") == data
						}
					}
					if !ok {
						t.Fatalf("image %d: %s", i, body)
					}
				}
			})
		}
	}
}
