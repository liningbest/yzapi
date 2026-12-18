package gateway

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"yzapi/internal/model"
)

func TestAutomaticFeaturesPriority(t *testing.T) {
	catalog := Reasoning{Persistent: true, Features: []string{"audio", "video", "websocket", "compact", "storage", "files", "background", "server_video", "cache"}}
	for _, f := range append(catalog.Features, "codex_persistent") {
		for _, mode := range []string{"", "openai", "magpie", "cpa", "custom"} {
			for _, tc := range []struct {
				account, mapping   []string
				enabled, automatic bool
			}{
				{nil, nil, true, true},
				{nil, []string{"-unrelated"}, true, true},
				{nil, []string{"-" + f}, false, false},
				{nil, []string{"+" + f}, true, false},
				{nil, []string{"basic"}, false, false},
				{nil, []string{f}, true, false},
				{[]string{"basic"}, nil, mode == "", mode == ""},
				{[]string{f}, []string{"-" + f}, false, false},
			} {
				got := ResolveResponseFeature(mode, tc.account, tc.mapping, f, catalog)
				if got.Enabled != tc.enabled || got.Listed != tc.enabled || got.Automatic != tc.automatic {
					t.Errorf("%s %s %+v: %+v", mode, f, tc, got)
				}
			}
		}
	}
	u := &Upstream{Type: model.TypeText, ResponsesMode: "custom", Mappings: map[string]string{"m": "real"}, Protocols: map[string]bool{model.ProtoOpenAIResponses: true}, reasoning: &reasoningCache{}}
	u.PublishReasoning(map[string]Reasoning{"real": catalog})
	if !u.feature("m", "websocket") || u.feature("real", "websocket") {
		t.Fatal("alias leaked to passthrough")
	}
	u.Protocols[model.ProtoCustomJSON] = true
	if u.feature("m", "websocket") {
		t.Fatal("custom JSON")
	}
	delete(u.Protocols, model.ProtoCustomJSON)
	delete(u.Protocols, model.ProtoOpenAIResponses)
	u.Protocols[model.ProtoOpenAIChat] = true
	if u.feature("m", "codex_persistent") {
		t.Fatal("chat only")
	}
}

func TestAutomaticMediaOnlyCodex(t *testing.T) {
	e := newE2EAccounts(t, nativeSpec("http://localhost"))
	up := e.g.Snapshot().UpstreamsFor(astra)[0]
	up.PublishReasoning(map[string]Reasoning{astra: {Features: []string{"audio"}}})
	rows := func(v string) []map[string]any { return codexRows(e.g.Snapshot(), &GroupView{}, &Principal{}, v) }
	if len(rows("0.176.0")) != 0 || len(rows("0.178.0")) != 1 {
		t.Fatal("audio-only catalog must respect client compatibility")
	}
	up.PublishReasoning(map[string]Reasoning{})
	if len(rows("0.178.0")) != 0 {
		t.Fatal("compatibility passthrough was advertised")
	}
}

func TestAutomaticPersistentRouting(t *testing.T) {
	var calls atomic.Int32
	sub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"effort":"disabled"`) {
			t.Error(string(b))
		}
		calls.Add(1)
		fmt.Fprint(w, `{"id":"resp_x","status":"completed",`+nativeUsage+`}`)
	}))
	defer sub.Close()
	e := newE2EAccounts(t, nativeSpec(sub.URL))
	e.profile(t, 0, "custom")
	route := func() *Upstream { return e.g.Snapshot().UpstreamsFor(astra)[0] }
	send := func(effort string, code int) {
		t.Helper()
		e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","store":false,"reasoning":{"effort":"`+effort+`"}}`, "", code)
	}
	report := map[string]Reasoning{astra: {Persistent: true, Features: []string{"audio", "websocket", "video"}}}
	route().PublishReasoning(report)
	send("persistent", 403)
	send("disabled", 403)
	e.allowCodex(t, true, 10)
	send("persistent", 403)
	e.allowCodex(t, true, 0)
	send("persistent", 200)
	send("disabled", 200)
	grp := &GroupView{AllowCodexPersistent: true}
	rows := codexRows(e.g.Snapshot(), grp, &Principal{}, "0.178.0")
	if len(rows) != 1 || rows[0]["supports_persistent"] != true || rows[0]["prefer_websockets"] != true || rows[0]["supports_video_read"] != true {
		t.Fatal(rows)
	}
	set := func(features model.StringList) {
		t.Helper()
		if err := e.db.Model(&model.ModelMapping{}).Where("request_model=?", astra).Update("responses_features", features).Error; err != nil {
			t.Fatal(err)
		}
		if err := e.g.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	set(model.StringList{"-codex_persistent"})
	route().PublishReasoning(report)
	send("persistent", 503)
	send("disabled", 503)
	if route().AllowedReasoning(astra, grp).Persistent || !route().feature(astra, "audio") {
		t.Fatal("manual block affected siblings")
	}
	set(model.StringList{})
	send("persistent", 200)
	route().PublishReasoning(map[string]Reasoning{})
	send("persistent", 503)
	set(model.StringList{"+codex_persistent"})
	send("persistent", 200)
	if calls.Load() != 4 {
		t.Fatal(calls.Load())
	}
}

func TestAutomaticBoundResources(t *testing.T) {
	u := &Upstream{Type: model.TypeText, ResponsesMode: "custom", Mappings: map[string]string{"m": "real"},
		Protocols: map[string]bool{model.ProtoOpenAIResponses: true}, APIKeys: []string{"key"}, APIKeyHashes: []string{"hash"}, reasoning: &reasoningCache{}}
	for _, f := range []string{"files", "background", "storage"} {
		task := &model.CustomTask{Native: true, RequestModel: "m", UpstreamModel: "real", Endpoint: responsesPath, APIKeyHash: "hash"}
		switch f {
		case "files":
			task.Endpoint = filesPath
		case "background":
			task.BillingState = model.TaskBillingPending
		case "storage":
			task.BillingState = model.TaskBillingBilled
		}
		u.MappingFeatures = nil
		u.PublishReasoning(map[string]Reasoning{"real": {Features: []string{f}}})
		if !supportsTask(u, task) {
			t.Fatal(f)
		}
		u.PublishReasoning(map[string]Reasoning{})
		if u.feature("m", f) || !supportsTask(u, task) {
			t.Fatal("lost existing binding or allowed a new one", f)
		}
		task.APIKeyHash = "other"
		if supportsTask(u, task) {
			t.Fatal("rotated credential", f)
		}
		task.APIKeyHash = "hash"
		for _, features := range [][]string{{"-" + f}, {"basic"}} {
			u.MappingFeatures = map[string][]string{"m": features}
			if supportsTask(u, task) {
				t.Fatal("ignored explicit restriction", f)
			}
		}
	}
	u.MappingFeatures = nil
	u.ResponsesMode = ""
	clip := uploadInfo{mp4: true, ftyp: true, size: 1000}
	for _, tc := range []struct {
		features []string
		want     uploadRoute
	}{
		{nil, fullFiles}, {[]string{ServerVideoFeature}, stagedVideo}, {[]string{ServerVideoFeature, "files"}, fullFiles},
	} {
		u.PublishReasoning(map[string]Reasoning{"real": {Features: tc.features}})
		if route, err := u.uploadRoute("m", clip); route != tc.want || err != nil {
			t.Fatal(tc, route, err)
		}
	}
}

func TestAutomaticResponseBindingWithoutUsage(t *testing.T) {
	task := &model.CustomTask{BillingState: model.TaskBillingBilled, Status: "canceled"}
	if responseBindingBlocked(task, []string{"-storage"}) || responseBindingBlocked(task, []string{"-background"}) ||
		!responseBindingBlocked(task, []string{"-storage", "-background"}) {
		t.Fatal("ambiguous binding should only be blocked when both features are disabled")
	}
	task.PollAttempts = 1
	if responseBindingBlocked(task, []string{"-storage"}) || !responseBindingBlocked(task, []string{"-background"}) {
		t.Fatal("reconciler polls identify a background job")
	}
}

func TestAutomaticResponseResumeColdCatalog(t *testing.T) {
	for _, tc := range []struct {
		feature, disabled string
		background        bool
	}{
		{"background", "storage", true},
		{"storage", "background", false},
	} {
		t.Run(tc.feature, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Header.Get("Authorization") != "Bearer upstream-secret" {
					t.Error("credential changed")
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/cancel"):
					fmt.Fprint(w, `{"id":"resp_cold","status":"canceled",`+nativeUsage+`}`)
				case tc.background:
					fmt.Fprint(w, `{"id":"resp_cold","status":"in_progress"}`)
				default:
					fmt.Fprint(w, `{"id":"resp_cold","status":"completed",`+nativeUsage+`}`)
				}
			}))
			defer up.Close()
			e := newE2EAccounts(t, nativeSpec(up.URL))
			setDisabled := func(f string) {
				t.Helper()
				if err := e.db.Model(&model.ModelMapping{}).Where("request_model = ?", astra).Update("responses_features", model.StringList{"-" + f}).Error; err != nil {
					t.Fatal(err)
				}
			}
			setDisabled(tc.disabled)
			e.profile(t, 0, "custom")
			e.g.Snapshot().UpstreamsFor(astra)[0].PublishReasoning(map[string]Reasoning{astra: {Features: []string{tc.feature}}})
			body := fmt.Sprintf(`{"model":"gpt-6.3-astra","input":"hi","store":true,"background":%t}`, tc.background)
			e.native(t, "POST", responsesPath, e.key, body, "", 200)
			e.g.Close()
			g, err := New(e.g.cfg, e.db, e.g.cipher, e.g.settings, e.logs)
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			e.g = g
			if g.Snapshot().UpstreamsFor(astra)[0].feature(astra, tc.feature) {
				t.Fatal("expected a cold catalog")
			}
			const path = "/responses/resp_cold"
			e.native(t, "GET", path, e.key, "", "", 200)
			if tc.background {
				e.native(t, "POST", path+"/cancel", e.key, "", "", 200)
				e.native(t, "GET", path, e.key, "", "", 200)
			}
			setDisabled(tc.feature)
			if err := g.Reload(); err != nil {
				t.Fatal(err)
			}
			e.native(t, "GET", path, e.key, "", "", ErrNoUpstream.Status)
		})
	}
}
