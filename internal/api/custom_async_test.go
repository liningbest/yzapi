package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yzapi/internal/model"
)

func rAsyncAccount(name string, endpoints, async []string) map[string]any {
	return map[string]any{"name": name, "provider": "custom-json", "type": model.TypeCustom, "base_url": "https://up.example/api",
		"api_key": "sk-test", "protocols": []string{model.ProtoCustomJSON}, "skip_test": true,
		"mappings":  []map[string]string{{"request_model": "m-" + name, "upstream_model": "m-" + name}},
		"endpoints": endpoints, "async_endpoints": async}
}

// async_endpoints round-trips; one path cannot be both modes on one account or across
// accounts (endpoint_mode_conflict); the volcengine-tasks preset pre-fills its path.
func TestRAsyncEndpointsAdminRules(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "admin")

	w := auditCall(s.createAccount, admin, 0, rAsyncAccount("a", []string{"/sync"}, []string{"/v1/tasks/"}))
	if w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if ae, _ := json.Marshal(got["async_endpoints"]); string(ae) != `["/tasks"]` {
		t.Fatalf("async_endpoints %s", ae)
	}

	if w := auditCall(s.createAccount, admin, 0, rAsyncAccount("b", []string{"/x"}, []string{"/x"})); w.Code != 400 {
		t.Fatalf("same path both modes on one account: %d %s", w.Code, w.Body.String())
	}
	w = auditCall(s.createAccount, admin, 0, rAsyncAccount("c", []string{"/tasks"}, nil))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "endpoint_mode_conflict") {
		t.Fatalf("cross-account sync on an async path: %d %s", w.Code, w.Body.String())
	}
	w = auditCall(s.createAccount, admin, 0, rAsyncAccount("d", nil, []string{"/sync"}))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "endpoint_mode_conflict") {
		t.Fatalf("cross-account async on a sync path: %d %s", w.Code, w.Body.String())
	}
	// The same mode on two accounts is a pool, not a conflict.
	if w := auditCall(s.createAccount, admin, 0, rAsyncAccount("e", nil, []string{"/tasks"})); w.Code != 200 {
		t.Fatalf("second async account: %d %s", w.Code, w.Body.String())
	}
	// Updating an account never conflicts with itself.
	var a model.Account
	s.db.Where("name = ?", "a").First(&a)
	upd := rAsyncAccount("a", []string{"/sync"}, []string{"/tasks", "/more"})
	upd["api_key"] = ""
	if w := auditCall(s.updateAccount, admin, a.ID, upd); w.Code != 200 {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	s.db.First(&a, a.ID)
	if len(a.AsyncEndpoints) != 2 {
		t.Fatalf("stored %v", a.AsyncEndpoints)
	}

	in := map[string]any{"name": "ark", "provider": "volcengine-tasks", "type": model.TypeCustom, "api_key": "sk", "skip_test": true,
		"protocols": []string{model.ProtoCustomJSON}}
	if w := auditCall(s.createAccount, admin, 0, in); w.Code != 200 {
		t.Fatalf("preset: %d %s", w.Code, w.Body.String())
	}
	var ark model.Account
	s.db.Where("name = ?", "ark").First(&ark)
	if len(ark.AsyncEndpoints) != 1 || ark.AsyncEndpoints[0] != "/contents/generations/tasks" || len(ark.Endpoints) != 0 {
		t.Fatalf("preset paths sync=%v async=%v", ark.Endpoints, ark.AsyncEndpoints)
	}
}

// max_inflight_async_tasks_per_user: negative refused, 0 restores the default 20.
func TestRAsyncInflightSetting(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "admin")
	perf := s.st.Get().Performance
	perf.MaxInflightAsyncTasksPerUser = -1
	if w := auditCall(s.putPerformance, admin, 0, perf); w.Code != 400 {
		t.Fatalf("negative: %d", w.Code)
	}
	perf.MaxInflightAsyncTasksPerUser = 0
	if w := auditCall(s.putPerformance, admin, 0, perf); w.Code != 200 {
		t.Fatalf("zero: %d %s", w.Code, w.Body.String())
	}
	if n := s.st.Get().Performance.MaxInflightAsyncTasksPerUser; n != 20 {
		t.Fatalf("stored %d, want 20", n)
	}
}

// The volcengine-tasks preset discovers models from Ark's GET /models but keeps only
// those served by contents/generations (3D / video), not the chat or embedding rows; a
// row without api_supported (Seed3D 3.0 as Ark lists it) is kept by its domain.
func TestRAsyncPresetDiscoverFiltersByAPI(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/models" || r.Header.Get("Authorization") != "Bearer ark-k" {
			http.Error(w, "unexpected", 400)
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"doubao-seed-2-0-pro-260215","domain":"LLM"},
			{"id":"doubao-seedream-x","domain":"ImageGeneration"},
			{"id":"doubao-seed3d-3-0-261128","domain":"3DGeneration"},
			{"id":"doubao-seedance-2-0-mini-260615","domain":"VideoGeneration","api_supported":{"contents/generations":true}},
			{"id":"doubao-seed3d-2-0-260328","domain":"3DGeneration","api_supported":{"contents/generations":true}},
			{"id":"doubao-embedding-x","api_supported":{"embeddings":true,"contents/generations":false}}]}`))
	}))
	defer up.Close()
	s := auditServer(t)
	admin := auditUser(s, "admin")
	discover := func(provider string) []string {
		w := auditCall(s.discoverModels, admin, 0, map[string]any{"provider": provider, "base_url": up.URL + "/api/v3", "api_key": "ark-k"})
		if w.Code != 200 {
			t.Fatalf("%s discover: %d %s", provider, w.Code, w.Body.String())
		}
		var out struct {
			Models []string `json:"models"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out.Models
	}
	if got := strings.Join(discover("volcengine-tasks"), ","); got != "doubao-seed3d-3-0-261128,doubao-seedance-2-0-mini-260615,doubao-seed3d-2-0-260328" {
		t.Fatalf("filtered: %s", got)
	}
	// Other presets are unfiltered.
	if got := discover("custom-json"); len(got) != 6 {
		t.Fatalf("unfiltered: %v", got)
	}
}

// Discovery for volcengine-tasks probes each kept model with an empty-content create
// body and reports activation from the refusal; other presets report no status.
func TestRAsyncPresetDiscoverProbesActivation(t *testing.T) {
	var probes atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"m-open","domain":"VideoGeneration"},{"id":"m-closed","domain":"VideoGeneration"},
				{"id":"m-gone","domain":"3DGeneration"},{"id":"m-flaky","domain":"3DGeneration"},{"id":"chat","domain":"LLM"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/contents/generations/tasks":
			probes.Add(1)
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			if c, ok := b["content"].([]any); !ok || len(c) != 0 {
				t.Errorf("probe must send empty content, got %v", b)
			}
			w.Header().Set("Content-Type", "application/json")
			switch b["model"] {
			case "m-open":
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":{"code":"InvalidParameter"}}`))
			case "m-closed":
				w.WriteHeader(404)
				_, _ = w.Write([]byte(`{"error":{"code":"ModelNotOpen"}}`))
			case "m-gone":
				w.WriteHeader(404)
				_, _ = w.Write([]byte(`{"error":{"code":"InvalidEndpointOrModel.NotFound"}}`))
			default:
				w.WriteHeader(500)
			}
		default:
			http.Error(w, "unexpected", 400)
		}
	}))
	defer up.Close()
	s := auditServer(t)
	admin := auditUser(s, "admin")
	call := func(provider string) (models []string, status map[string]string) {
		w := auditCall(s.discoverModels, admin, 0, map[string]any{"provider": provider, "base_url": up.URL + "/api/v3", "api_key": "k"})
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", provider, w.Code, w.Body.String())
		}
		var out struct {
			Models []string          `json:"models"`
			Status map[string]string `json:"status"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out.Models, out.Status
	}
	models, st := call("volcengine-tasks")
	if len(models) != 4 || probes.Load() != 4 {
		t.Fatalf("models %v probes %d", models, probes.Load())
	}
	want := map[string]string{"m-open": "open", "m-closed": "not_open", "m-gone": "not_found", "m-flaky": "unknown"}
	for m, w := range want {
		if st[m] != w {
			t.Fatalf("%s: %q want %q (all %v)", m, st[m], w, st)
		}
	}
	probes.Store(0)
	if _, st := call("custom-json"); st != nil || probes.Load() != 0 {
		t.Fatalf("unprobed preset: status %v probes %d", st, probes.Load())
	}
}

// Testing a mapping of a volcengine-tasks account makes the free empty-content probe:
// an activated model is ok with a real latency, a model that is not activated fails
// with the reason. Other custom accounts report skipped instead of a fake success.
func TestRAsyncAccountModelTestProbes(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		if r.URL.Path != "/api/v3/contents/generations/tasks" || len(b["content"].([]any)) != 0 {
			t.Errorf("unexpected probe %s %v", r.URL.Path, b)
		}
		time.Sleep(5 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		if b["model"] == "m-open" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"code":"MissingParameter","message":"missing content"}}`))
			return
		}
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"error":{"code":"ModelNotOpen","message":"Your account has not activated the model"}}`))
	}))
	defer up.Close()
	s := auditServer(t)
	admin := auditUser(s, "admin")
	create := func(name, provider, base string) uint {
		in := map[string]any{"name": name, "provider": provider, "type": model.TypeCustom, "base_url": base, "api_key": "k",
			"protocols": []string{model.ProtoCustomJSON}, "skip_test": true,
			"mappings": []map[string]string{{"request_model": "x-" + name, "upstream_model": "m-open"}}}
		if provider == "custom-json" {
			in["endpoints"] = []string{"/classify"}
		}
		if w := auditCall(s.createAccount, admin, 0, in); w.Code != 200 {
			t.Fatalf("create %s: %d %s", name, w.Code, w.Body.String())
		}
		var a model.Account
		s.db.Where("name = ?", name).First(&a)
		return a.ID
	}
	type res struct {
		OK        bool   `json:"ok"`
		LatencyMs int64  `json:"latency_ms"`
		Message   string `json:"message"`
		Skipped   bool   `json:"skipped"`
	}
	test := func(id uint, m string) res {
		w := auditCall(s.testAccountModel, admin, id, map[string]any{"model": m})
		var r res
		_ = json.Unmarshal(w.Body.Bytes(), &r)
		return r
	}
	ark := create("ark", "volcengine-tasks", up.URL+"/api/v3")
	if r := test(ark, "m-open"); !r.OK || r.Skipped || r.LatencyMs < 1 {
		t.Fatalf("activated: %+v", r)
	}
	if r := test(ark, "m-closed"); r.OK || r.Skipped || !strings.Contains(r.Message, "未开通") {
		t.Fatalf("not activated: %+v", r)
	}
	plain := create("plain", "custom-json", up.URL)
	if r := test(plain, "m-open"); !r.Skipped || r.LatencyMs != 0 {
		t.Fatalf("plain custom must be skipped: %+v", r)
	}
}
