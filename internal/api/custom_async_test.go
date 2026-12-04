package api

import (
	"encoding/json"
	"strings"
	"testing"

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
