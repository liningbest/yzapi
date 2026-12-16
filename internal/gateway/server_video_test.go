package gateway

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yzapi/internal/model"
)

func TestMappingOverrides(t *testing.T) {
	u := Upstream{ResponsesMode: "cpa", ResponsesFeatures: []string{"basic", "audio", "video"}, MappingFeatures: map[string][]string{
		"a": {"basic"}, "b": {"cpa_video"}, "c": {},
	}}
	if !u.feature("c", "audio") || !u.feature("legacy", "video") || u.feature("c", ServerVideoFeature) || u.feature("a", "audio") || !u.feature("b", ServerVideoFeature) || u.feature("b", "video") || u.feature("b", "files") {
		t.Fatal("mapping overrides leaked")
	}
	u.ResponsesMode = ""
	if !u.feature("c", "files") || u.feature("a", "files") || !u.feature("b", ServerVideoFeature) {
		t.Fatal("legacy behavior changed")
	}
}

func TestCPAVideoRouting(t *testing.T) {
	var ordinary, stages, reads, deletes atomic.Int32
	variants := []struct{ prompt, raw string }{
		{"ignore video", `{"status":"completed",` + nativeUsage + `}`},
		{"partial answer", `{"status":"incomplete","output":[{"type":"message","content":[{"type":"output_text","text":"partial"}]}],` + nativeUsage + `}`},
		{"refuse request", `{"status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"declined"}]}],` + nativeUsage + `}`},
		{"no execution", `{"status":"completed","output":[{"type":"video_read_call","status":"completed"}],` + nativeUsage + `}`},
	}
	magpie := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ordinary.Add(1)
		fmt.Fprint(w, `{"id":"ordinary","status":"completed",`+nativeUsage+`}`)
	}))
	defer magpie.Close()
	cpa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-secret" {
			t.Error("wrong credential")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /files":
			stages.Add(1)
			if r.FormValue("purpose") != "user_data" {
				t.Error("lost multipart body")
			}
			fmt.Fprint(w, `{"id":"file-clip","object":"file","filename":"clip.mp4","expires_at":4102444800}`)
		case "POST /responses":
			reads.Add(1)
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"model":"codex/gpt-6.3-astra"`) || !strings.Contains(string(b), "file-clip") {
				t.Error(string(b))
			}
			for _, v := range variants {
				if strings.Contains(string(b), v.prompt) {
					fmt.Fprint(w, v.raw)
					return
				}
			}
			fmt.Fprint(w, `{"id":"r","status":"completed","output":[{"type":"video_read_call","status":"completed","execution":"server"}],`+nativeUsage+`}`)
		case "DELETE /files/file-clip":
			deletes.Add(1)
			fmt.Fprint(w, `{"id":"file-clip","deleted":true}`)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer cpa.Close()
	spec := nativeSpec(cpa.URL)
	spec.Mappings = map[string]string{astra: "codex/" + astra, "mini": "mini"}
	e := newE2EAccounts(t, nativeSpec(magpie.URL), spec)
	e.profile(t, 0, "magpie")
	e.profile(t, 1, "cpa")
	e.nativePricing(t)
	if err := e.db.Create(&model.ModelGroup{Name: "pool", Type: "text", Models: model.StringList{"mini", astra}}).Error; err != nil {
		t.Fatal(err)
	}
	var acc model.Account
	e.db.Where("name=?", "acc1").First(&acc)
	if res := e.db.Model(&model.ModelMapping{}).Where("account_id=? AND request_model=?", acc.ID, astra).Update("responses_features", model.StringList{"cpa_video"}); res.RowsAffected != 1 {
		t.Fatal(res.Error)
	}
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","input":"hello"}`, "", 200)
	upload := func(data string, want int) {
		form, ct := buildForm(t, map[string]string{"purpose": "user_data"}, map[string][]formFile{"file": {{"clip.mp4", "video/mp4", []byte(data)}}})
		e.native(t, "POST", filesPath, e.key, form.String(), ct, want)
	}
	upload("fake", 400)
	clip, err := os.ReadFile("../api/testdata/video-probe.mp4")
	if err != nil {
		t.Fatal(err)
	}
	upload(string(clip), 200)
	e.native(t, "GET", "/files/file-clip", e.key, "", "", 200)
	input := `{"model":"gpt-6.3-astra","store":false,"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"file-clip"},{"type":"input_text","text":"inspect"}]}],"tools":[{"type":"video_read","execution":"server"}]}`
	e.native(t, "POST", responsesPath, e.key, input, "", 200)
	last, _ := e.lastLog(t, 5)
	if last.TotalTokens != 110 || last.AccountID != acc.ID || last.CostMicros != 1164 {
		t.Fatalf("wrong usage %d, account %d, cost %d", last.TotalTokens, last.AccountID, last.CostMicros)
	}
	e.native(t, "POST", responsesPath, e.key, strings.Replace(input, astra, "pool", 1), "", 200)
	e.native(t, "POST", responsesPath, e.key, strings.Replace(input, astra, "mini", 1), "", 503)
	for _, bad := range []string{strings.Replace(input, "server", "client", 1), strings.Replace(input, `"store":false`, `"stream":true`, 1), strings.Replace(input, `"store":false`, `"tool_choice":"auto"`, 1), strings.Replace(input, "input_video_reference", "input_file", 1)} {
		e.native(t, "POST", responsesPath, e.key, bad, "", 400)
	}
	for i, v := range variants {
		w := e.native(t, "POST", responsesPath, e.key, strings.Replace(input, "inspect", v.prompt, 1), "", 200)
		if w.Body.String() != v.raw {
			t.Fatalf("rewrote upstream response: %s", w.Body.String())
		}
		logged, _ := e.lastLog(t, 12+i)
		if logged.CostMicros != last.CostMicros || logged.StatusCode != 200 || logged.Result != "success" {
			t.Fatalf("missing video read lost usage %d, status %d", logged.CostMicros, logged.StatusCode)
		}
	}
	e.native(t, "POST", responsesPath, e.addUser(t, "other"), input, "", 400)
	e.native(t, "DELETE", "/files/file-clip", e.key, "", "", 200)
	e.native(t, "POST", responsesPath, e.key, input, "", 400)
	if ordinary.Load() != 1 || stages.Load() != 1 || reads.Load() != 2+int32(len(variants)) || deletes.Load() != 1 {
		t.Fatalf("calls %d, %d, %d, %d", ordinary.Load(), stages.Load(), reads.Load(), deletes.Load())
	}
}

func TestUpgradeLegacyResponseMapping(t *testing.T) {
	up := jsonUpstream(200, `{"id":"resp_old","status":"completed",`+nativeUsage+`}`)
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.profile(t, 0, "magpie", "basic", "audio")
	// Recreate the previous column layout with an existing account and mapping.
	for _, q := range []string{"ALTER TABLE model_mappings DROP COLUMN responses_features", "ALTER TABLE custom_tasks DROP COLUMN mapping_model", "ALTER TABLE custom_tasks DROP COLUMN cpa_video"} {
		if err := e.db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := e.db.AutoMigrate(model.All()...); err != nil {
		t.Fatal(err)
	}
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	u := e.g.snap.get().UpstreamsFor(astra)[0]
	if !u.feature(astra, "audio") || u.feature(astra, "websocket") || u.feature(astra, ServerVideoFeature) {
		t.Fatal("old account selection lost")
	}
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","input":"hello"}`, "", 200)
	e.native(t, "POST", compactPath, e.key, `{"model":"gpt-6.3-astra","input":"hello"}`, "", 503)
}

func TestUniversalMappingFeatures(t *testing.T) {
	// Defaults match releases before per-mapping overrides. Every preset can
	// explicitly opt in to every capability, without changing other models.
	all := []string{"websocket", "compact", "audio", "video", "files", "background", "storage", "cache", "codex_persistent", "server_video"}
	for mode, defaults := range map[string]string{
		"":       "compact audio video files background storage cache",
		"openai": "websocket compact audio video files background storage cache",
		"magpie": "websocket compact audio codex_persistent",
		"cpa":    "websocket compact audio codex_persistent",
		"custom": "",
	} {
		u := Upstream{ResponsesMode: mode, MappingFeatures: map[string][]string{"explicit": all, "basic": {"basic"}}}
		for _, f := range all {
			expected := strings.Contains(" "+defaults+" ", " "+f+" ")
			if !u.feature("explicit", f) || u.feature("basic", f) || u.feature("other", f) != expected {
				t.Errorf("mode %q feature %q changed", mode, f)
			}
		}
	}
}

func TestServerVideoPriorityFailoverAndBinding(t *testing.T) {
	for _, firstStatus := range []int{200, 429, 502} {
		t.Run(fmt.Sprint(firstStatus), func(t *testing.T) {
			var uploads, reads, deletes [2]atomic.Int32
			relay := func(i int) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.Method + " " + r.URL.Path {
					case "POST /files":
						uploads[i].Add(1)
						if i == 0 && firstStatus != 200 {
							http.Error(w, "upload rejected", firstStatus)
							return
						}
						fmt.Fprint(w, `{"id":"clip_42","object":"file"}`)
					case "POST /responses":
						reads[i].Add(1)
						fmt.Fprint(w, `{"id":"turn","output":[{"type":"video_read_call","status":"completed","execution":"server"}],`+nativeUsage+`}`)
					case "DELETE /files/clip_42":
						deletes[i].Add(1)
						fmt.Fprint(w, `{"id":"clip_42","deleted":true}`)
					default:
						t.Error("unexpected call", r.URL.Path)
					}
				}))
			}
			first, second := relay(0), relay(1)
			defer first.Close()
			defer second.Close()
			e := newE2EAccounts(t, nativeSpec(first.URL), nativeSpec(second.URL))
			e.profile(t, 0, "magpie")
			e.profile(t, 1, "cpa")
			set := func(i int, features ...string) {
				t.Helper()
				var a model.Account
				if err := e.db.Where("name=?", fmt.Sprintf("acc%d", i)).First(&a).Error; err != nil {
					t.Fatal(err)
				}
				if res := e.db.Model(&model.ModelMapping{}).Where("account_id=?", a.ID).Update("responses_features", model.StringList(features)); res.RowsAffected != 1 {
					t.Fatal(res.Error)
				}
				if err := e.g.Reload(); err != nil {
					t.Fatal(err)
				}
			}
			set(0, "video", "server_video")
			set(1, "cpa_video")
			clip, err := os.ReadFile("../api/testdata/video-probe.mp4")
			if err != nil {
				t.Fatal(err)
			}
			form, ct := buildForm(t, map[string]string{"purpose": "user_data"}, map[string][]formFile{"file": {{"clip", "application/octet-stream", clip}}})
			if firstStatus == 502 {
				e.native(t, "POST", filesPath, e.key, form.String(), ct, 502)
				if uploads[1].Load() != 0 {
					t.Fatal("replayed ambiguous upload")
				}
				return
			}
			e.native(t, "POST", filesPath, e.key, form.String(), ct, 200)
			owner := 0
			if firstStatus == 429 {
				owner = 1
			}
			// A preset change must not invalidate explicitly selected features.
			e.profile(t, owner, "custom")
			input := `{"model":"gpt-6.3-astra","input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"clip_42"},{"type":"input_text","text":"inspect"}]}],"tools":[{"type":"video_read","execution":"server"}]}`
			e.native(t, "POST", responsesPath, e.key, input, "", 200)
			set(owner, "basic")
			e.native(t, "POST", responsesPath, e.key, input, "", 503)
			e.native(t, "GET", "/files/clip_42", e.key, "", "", 200)
			e.native(t, "DELETE", "/files/clip_42", e.key, "", "", 200)
			if uploads[0].Load() != 1 || uploads[1].Load() != int32(owner) || reads[owner].Load() != 1 || reads[1-owner].Load() != 0 || deletes[owner].Load() != 1 || deletes[1-owner].Load() != 0 {
				t.Fatal("routing or binding violated")
			}
		})
	}
}

func TestFullFilesAndStagedVideo(t *testing.T) {
	clip, err := os.ReadFile("../api/testdata/video-probe.mp4")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                                        string
		stagedFirst, expiry, cooldown, refuse, both bool
	}{
		{name: "priority"},
		{name: "expiration", stagedFirst: true, expiry: true},
		{name: "cooldown", stagedFirst: true, cooldown: true},
		{name: "explicit refusal", stagedFirst: true, refuse: true},
		{name: "both switches", both: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stagedHits atomic.Int32
			staged := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				stagedHits.Add(1)
				if tc.refuse {
					w.WriteHeader(429)
					return
				}
				fmt.Fprint(w, `{"id":"wrong-store"}`)
			}))
			defer staged.Close()
			full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case filesPath:
					if tc.expiry && r.FormValue("expires_after[seconds]") != "3600" {
						t.Error("expiry lost")
					}
					fmt.Fprint(w, `{"id":"file-full","object":"file"}`)
				case "/files/file-full/content":
					w.Write(clip)
				case responsesPath:
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"resp-full","status":"completed",`+nativeUsage+`}}`+"\n\n")
				default:
					t.Error(r.URL.Path)
				}
			}))
			defer full.Close()
			specs := []acctSpec{nativeSpec(full.URL), nativeSpec(staged.URL)}
			fullIdx := 0
			if tc.stagedFirst {
				specs[0], specs[1] = specs[1], specs[0]
				fullIdx = 1
			}
			e := newE2EAccounts(t, specs...)
			e.profile(t, fullIdx, "openai")
			e.profile(t, 1-fullIdx, "cpa")
			for i := range specs {
				var a model.Account
				if err := e.db.Where("name=?", fmt.Sprintf("acc%d", i)).First(&a).Error; err != nil {
					t.Fatal(err)
				}
				features := model.StringList{"server_video"}
				if i == fullIdx {
					if !tc.both {
						continue
					}
					features = append(features, "files")
				} else if tc.cooldown {
					e.g.health.failModel(a.ID, astra, 503, time.Minute, "offline")
				}
				if err := e.db.Model(&model.ModelMapping{}).Where("account_id=?", a.ID).Update("responses_features", features).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := e.g.Reload(); err != nil {
				t.Fatal(err)
			}
			fields := map[string]string{"purpose": "user_data"}
			if tc.expiry {
				fields["expires_after[seconds]"] = "3600"
				fields["expires_after[anchor]"] = "created_at"
			}
			form, ct := buildForm(t, fields, map[string][]formFile{"file": {{"clip.mp4", "video/mp4", clip}}})
			res := e.native(t, "POST", filesPath, e.key, form.String(), ct, 200)
			if !strings.Contains(res.Body.String(), "file-full") || (stagedHits.Load() > 0) != tc.refuse {
				t.Fatal("wrong upload route", res.Body.String(), stagedHits.Load())
			}
			w := e.native(t, "GET", "/files/file-full/content", e.key, "", "", 200)
			if !bytes.Equal(w.Body.Bytes(), clip) {
				t.Fatal("content changed")
			}
			input := `{"model":"gpt-6.3-astra","stream":true,"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"file-full"}]}],"tools":[{"type":"video_read","execution":"server"}]}`
			w = e.native(t, "POST", responsesPath, e.key, input, "", 200)
			if !strings.Contains(w.Body.String(), "response.completed") {
				t.Error(w.Body.String())
			}
		})
	}
}

func TestServerVideoSizeLimitIsLocal(t *testing.T) {
	up := Upstream{Protocols: map[string]bool{model.ProtoOpenAIResponses: true}, MappingFeatures: map[string][]string{
		"restricted": {"server_video"}, "files": {"files"}, "both": {"files", "server_video"},
	}}
	info := uploadInfo{mp4: true, ftyp: true, size: 32 << 20}
	if route, e := up.uploadRoute("restricted", info); route != stagedVideo || e != nil {
		t.Fatal(route, e)
	}
	info.size++
	if route, e := up.uploadRoute("restricted", info); route != noUpload || e == nil || e.Status != 413 {
		t.Fatal(route, e)
	}
	for _, name := range []string{"files", "both"} {
		if route, e := up.uploadRoute(name, info); route != fullFiles || e != nil {
			t.Fatal(name, route, e)
		}
	}
}
