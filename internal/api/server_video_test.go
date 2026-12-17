package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"yzapi/internal/model"
)

func TestMappingRoundTrip(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "admin")
	row := map[string]any{"request_model": "m", "upstream_model": "x", "responses_features": []string{"cpa_video"}}
	in := map[string]any{"name": "video", "provider": "custom", "type": "text", "base_url": "https://example.com/v1", "api_key": "k", "protocols": []string{model.ProtoOpenAIResponses}, "skip_test": true, "responses_mode": "cpa", "responses_features": []string{"audio"}, "mappings": []any{row}}
	if w := auditCall(s.createAccount, admin, 0, in); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var a model.Account
	s.db.First(&a, "name=?", "video")
	delete(in, "responses_features")
	delete(row, "responses_features")
	delete(in, "responses_mode")
	if w := auditCall(s.updateAccount, admin, a.ID, in); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	quick := func(want int) {
		t.Helper()
		w := auditCall(s.updateAccountMappings, admin, a.ID, map[string]any{"mappings": in["mappings"]})
		if w.Code != want {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	quick(200)
	check := func(want []string) {
		t.Helper()
		var got model.Account
		if err := s.db.Preload("Mappings").First(&got, a.ID).Error; err != nil {
			t.Fatal(err)
		}
		if got.ResponsesMode != "cpa" || !slices.Equal(got.ResponsesFeatures, []string{"audio"}) || len(got.Mappings) != 1 || !slices.Equal(got.Mappings[0].ResponsesFeatures, want) {
			t.Fatal("lost settings", got.Mappings, got.ResponsesMode, got.ResponsesFeatures)
		}
	}
	check([]string{"cpa_video"})
	// Renaming the account's test model and editing capabilities in one
	// operation must not resurrect mappings from the preloaded account.
	row["upstream_model"] = "renamed"
	row["responses_features"] = []string{"video", "server_video", "files", "storage", "background", "cache"}
	quick(200)
	check([]string{"background", "cache", "files", "server_video", "storage", "video"})
	var renamed model.Account
	if err := s.db.Preload("Mappings").First(&renamed, a.ID).Error; err != nil {
		t.Fatal(err)
	}
	if renamed.TestModel != "renamed" || renamed.Mappings[0].UpstreamModel != "renamed" {
		t.Fatal("test model out of sync")
	}
	row["responses_features"] = []string{"unknown"}
	quick(400)
	row["responses_features"] = []string{}
	quick(200)
	check(nil)
}

func TestServerVideoProbe(t *testing.T) {
	var calls, deletes atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Error("credential")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /files":
			if r.FormValue("purpose") != "user_data" {
				t.Error("purpose")
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			b, _ := io.ReadAll(f)
			if len(b) < 1000 || string(b[4:8]) != "ftyp" {
				t.Error("missing MP4")
			}
			fmt.Fprint(w, `{"id":"clip_1"}`)
		case "DELETE /files/clip_1":
			deletes.Add(1)
		case "POST /responses":
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			if strings.Contains(body, "tool_choice") || strings.Contains(body, "blue") || !strings.Contains(body, "clip_1") || strings.Count(body, `"execution":"server"`) != 2 {
				t.Error(body)
			}
			n := calls.Add(1)
			if n == 3 {
				w.WriteHeader(400)
				return
			}
			if n == 4 {
				fmt.Fprint(w, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"blue, yellow, magenta"}]}]}`)
				return
			}
			answer := "blue, yellow, magenta"
			if n == 2 {
				answer = "red"
			}
			fmt.Fprintf(w, `{"status":"completed","output":[{"type":"video_read_call","execution":"server","status":"completed"},{"type":"message","content":[{"type":"output_text","text":%q}]}]}`, answer)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer up.Close()
	s := auditServer(t)
	for i, mode := range []string{"magpie", "custom", "openai", "", "cpa", "custom", "openai", ""} {
		kind := "server_video"
		if mode == "cpa" {
			kind = "cpa_video"
		}
		ok, msg := s.testNative(context.Background(), &model.Account{ResponsesMode: mode, BaseURL: up.URL}, "k", "m", kind)
		if ok != (i == 0 || i >= 4) {
			t.Fatal(i, mode, msg)
		}
	}
	if deletes.Load() != 8 {
		t.Fatal("probe cleanup", deletes.Load())
	}
}

func TestMappingSnapshotCompatibility(t *testing.T) {
	// v1.0.62 lacked the two account fields. v1.0.63 had no mapping overrides.
	for _, accountFields := range []string{"", `"responses_mode":"cpa","responses_features":["audio"],`} {
		payload := `{"version":2,"accounts":[{` + accountFields + `"id":1,"mappings":[{"id":2,"account_id":1,"request_model":"m","upstream_model":"actual"}]}],"model_groups":null,"group_links":null,"settings":{},"prices":null,"meta":{}}`
		raw := fmt.Sprintf(`%s,"checksum":"%x"}`, strings.TrimSuffix(payload, "}"), sha256.Sum256([]byte(payload)))
		p, err := openPayload([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		a := p.Accounts[0]
		if len(a.Mappings[0].ResponsesFeatures) != 0 || (accountFields != "" && (a.ResponsesMode != "cpa" || !slices.Equal(a.ResponsesFeatures, []string{"audio"}))) {
			t.Fatal("inheritance lost")
		}
		if _, err = openPayload([]byte(strings.Replace(raw, "actual", "other", 1))); err != errSnapshotCorrupt {
			t.Fatal("corruption not detected")
		}
		p.Accounts[0].Mappings[0].ResponsesFeatures = model.StringList{"cpa_video"}
		next, err := sealPayload(p)
		if err != nil || !json.Valid(next) {
			t.Fatal(err)
		}
		reopened, err := openPayload(next)
		if err != nil || !slices.Equal(reopened.Accounts[0].Mappings[0].ResponsesFeatures, []string{"cpa_video"}) {
			t.Fatal("override missing", err)
		}
	}
}

func TestGenericProbesAndPresetChange(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"effort":"disabled"`) {
			t.Error("missing Codex Persistent parameter")
		}
		var req struct{ Input string }
		json.Unmarshal(b, &req)
		code := strings.TrimPrefix(req.Input, "Call yz_probe exactly once with this code: ")
		fmt.Fprintf(w, `{"status":"completed","output":[{"type":"function_call","name":"yz_probe","call_id":"call1","arguments":%q}]}`, fmt.Sprintf(`{"code":%q}`, code))
	}))
	defer up.Close()
	s := auditServer(t)
	admin := auditUser(s, "admin")
	row := map[string]any{"request_model": "m", "upstream_model": "actual", "responses_features": []string{"server_video", "websocket", "audio", "compact", "background", "cache", "storage", "files", "codex_persistent", "video"}}
	in := map[string]any{"name": "universal", "provider": "custom", "type": "text", "base_url": up.URL, "api_key": "key", "protocols": []string{model.ProtoOpenAIResponses}, "mappings": []any{row}, "skip_test": true, "responses_mode": "magpie"}
	if w := auditCall(s.createAccount, admin, 0, in); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var a model.Account
	if err := s.db.Preload("Mappings").First(&a, "name=?", "universal").Error; err != nil {
		t.Fatal(err)
	}
	delete(row, "responses_features")
	for _, mode := range []string{"openai", "custom", "cpa", "legacy"} {
		in["responses_mode"] = mode
		if w := auditCall(s.updateAccount, admin, a.ID, in); w.Code != 200 {
			t.Fatal(mode, w.Body.String())
		}
		w := auditCall(s.testAccountModel, admin, a.ID, map[string]any{"model": "actual", "native_probe": true, "probe_kind": "codex_persistent"})
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) {
			t.Fatal(mode, w.Body.String())
		}
		var got model.Account
		if err := s.db.Preload("Mappings").First(&got, a.ID).Error; err != nil {
			t.Fatal(err)
		}
		if len(got.Mappings) != 1 || !slices.Equal(got.Mappings[0].ResponsesFeatures, a.Mappings[0].ResponsesFeatures) {
			t.Fatal(mode, "preset change or probe modified mapping")
		}
	}
}
