package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

func TestReasoningCatalog(t *testing.T) {
	rows := parseReasoningCatalog([]byte(`{"data":[
 {"id":"codex/gpt-6.3-astra","supported_reasoning_levels":[{"effort":"high"},{"effort":"medium"},{"effort":"max"},{"effort":"low"},{"effort":"xhigh"}],"default_reasoning_level":"medium"},
 {"id":"flat","thinking":true,"reasoning_levels":["high","ignored","low","low"]},
 {"id":"plain","reasoning":true},
 {"id":"bad","reasoning_levels":["not-a-level","ultra"]}],
 "models":[{"slug":"model","thinking":{"levels":["low","max","high"],"modes":["ultra","persistent"]},"multi_agent_reasoning_effort":"high"}]}`))
	if r := rows["codex/gpt-6.3-astra"]; strings.Join(r.Levels, ",") != "low,medium,high,xhigh,max" || r.Default != "medium" {
		t.Fatal(rows)
	}
	if strings.Join(rows["flat"].Levels, ",") != "low,high" || rows["model"].Ultra != "high" || !rows["model"].Persistent || len(rows) != 3 {
		t.Fatal(rows)
	}
}

func TestReasoningDiscoveryAndOverride(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	var queries atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries.Add(1)
		if r.Method != "GET" || r.URL.Path != "/models" {
			t.Error(r.URL)
			return
		}
		if r.URL.Query().Get("client_version") == "" {
			fmt.Fprint(w, `{"data":[{"id":"secret"}]}`)
			return
		}
		extra := ""
		if r.Header.Get("Authorization") == "Bearer primary" {
			extra = `,{"effort":"max"},{"effort":"persistent"}`
		}
		fmt.Fprintf(w, `{"models":[{"slug":"secret","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"},{"effort":"ultra"}%s],"multi_agent_reasoning_effort":"high","default_reasoning_level":"low","description":"private"}]}`, extra)
	}))
	defer up.Close()
	in := map[string]any{"name": "demo", "provider": "custom", "type": "text", "protocols": []string{model.ProtoOpenAIResponses}, "base_url": up.URL, "api_key": "primary", "extra_api_keys": []string{"extra"}, "skip_test": true, "mappings": []mappingIn{{RequestModel: "m", UpstreamModel: "secret", ReasoningLevels: []string{"low"}}, {RequestModel: "other", UpstreamModel: "secret"}}}
	if w := auditCall(s.createAccount, admin, 0, in); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if err := s.gw.Reload(); err != nil {
		t.Fatal(err)
	}
	u := s.gw.Snapshot().UpstreamsFor("m")[0]
	s.refreshReasoning(context.Background(), u)
	r := u.DiscoveredReasoning()["secret"]
	if queries.Load() != 4 || r.Ultra != "high" || r.Persistent || !slices.Equal(r.Levels, []string{"low", "high"}) {
		t.Fatal(queries.Load(), r)
	}
	grp := &gateway.GroupView{}
	if a := u.AllowedReasoning("m", grp); len(a.Levels) != 1 || a.Ultra != "" {
		t.Fatal(a)
	}
	item := gin.H{}
	s.addCatalogInfo(item, s.gw.Snapshot(), grp, admin, gateway.ModelInfo{Name: "other", Kind: "model", Type: model.TypeText})
	b, _ := json.Marshal(item)
	if !strings.Contains(string(b), `"ultra_effort":"high"`) || strings.Contains(string(b), "secret") || strings.Contains(string(b), "private") {
		t.Fatal(string(b))
	}
	patch := func(levels []string, status int) {
		t.Helper()
		body := gin.H{"mappings": []mappingIn{{RequestModel: "m", UpstreamModel: "secret", ReasoningLevels: levels}, {RequestModel: "other", UpstreamModel: "secret"}}}
		if w := auditCall(s.updateAccountMappings, admin, u.ID, body); w.Code != status {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	patch([]string{"persistent"}, 400)
	patch([]string{"ultra"}, 400)
	patch([]string{"off", "high"}, 400)
	patch(nil, 200)
	if err := s.gw.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := s.gw.Snapshot().UpstreamsFor("m")[0].MappingLevels["m"]; !slices.Equal(got, []string{"low"}) {
		t.Fatal(got)
	}
	patch([]string{}, 200)
	if err := s.gw.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := s.gw.Snapshot().UpstreamsFor("m")[0].AllowedReasoning("m", grp); got.Ultra != "high" {
		t.Fatal(got)
	}
}

func TestReasoningLegacyMigration(t *testing.T) {
	s := auditServer(t)
	if err := s.db.Exec("ALTER TABLE model_mappings DROP COLUMN reasoning_levels").Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Exec(`INSERT INTO model_mappings(account_id,request_model,upstream_model,responses_features) VALUES (42,'old','original','["+audio"]')`).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.AutoMigrate(&model.ModelMapping{}); err != nil {
		t.Fatal(err)
	}
	var m model.ModelMapping
	if err := s.db.First(&m, "account_id=?", 42).Error; err != nil {
		t.Fatal(err)
	}
	if m.UpstreamModel != "original" || len(m.ReasoningLevels) != 0 || !slices.Equal(m.ResponsesFeatures, []string{"+audio"}) {
		t.Fatal(m)
	}
}

func TestReasoningReviewCatalogSources(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	var missing atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer demo" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			return
		}
		switch r.URL.RequestURI() {
		case "/models":
			if missing.Load() {
				w.WriteHeader(404)
				return
			}
			fmt.Fprint(w, `{"data":[{"id":"ordinary","reasoning_levels":["medium"]},{"id":"codex/m","reasoning_levels":["low","high","max","ultra"]},{"id":"cpa"}]}`)
		case codexCatalogQuery:
			fmt.Fprint(w, `{"models":[{"slug":"cpa","supported_reasoning_levels":[{"effort":"low"},{"effort":"max"}]}]}`)
		case "/codex/models":
			fmt.Fprint(w, `{"models":[{"slug":"m","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"},{"effort":"max"},{"effort":"ultra"}],"multi_agent_reasoning_effort":" HIGH ","default_reasoning_level":" HIGH ","multi_agent_version":"v2","base_instructions":"untrusted text"}]}`)
		default:
			t.Errorf("unexpected URL %s", r.URL)
		}
	}))
	defer server.Close()
	for _, protocols := range [][]string{{model.ProtoOpenAIChat}, {model.ProtoOpenAIResponses, model.ProtoGemini}} {
		w := auditCall(s.discoverModels, admin, 0, gin.H{"provider": "custom", "type": "text", "protocols": protocols, "api_key": "demo", "base_url": server.URL, "responses_mode": "magpie"})
		var out struct{ Reasoning map[string]gateway.Reasoning }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || strings.Contains(w.Body.String(), "untrusted text") {
			t.Fatal(w.Body.String())
		}
		m := out.Reasoning["codex/m"]
		if m.Ultra != "high" || m.Default != "high" || m.MultiVersion != "v2" || len(out.Reasoning["cpa"].Levels) != 2 || len(out.Reasoning["ordinary"].Levels) != 1 {
			t.Fatal(w.Body.String())
		}
	}
	missing.Store(true)
	if got := s.readLevels(t.Context(), server.URL, "demo", "", false, nil, false); len(got["cpa"].Levels) != 2 {
		t.Fatal(got)
	}
}

func TestReasoningReviewSwitchProtocol(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	in := gin.H{"name": "switch", "type": "text", "provider": "custom", "protocols": []string{model.ProtoOpenAIChat}, "base_url": "http://127.0.0.1:1", "api_key": "mock", "skip_test": true, "mappings": []mappingIn{{RequestModel: "a", UpstreamModel: "b", ReasoningLevels: []string{"low"}}}}
	if w := auditCall(s.createAccount, admin, 0, in); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var account model.Account
	if err := s.db.First(&account, "name=?", "switch").Error; err != nil {
		t.Fatal(err)
	}
	in["protocols"] = []string{model.ProtoAnthropicMessages}
	in["mappings"] = []mappingIn{{RequestModel: "a", UpstreamModel: "b"}}
	if w := auditCall(s.updateAccount, admin, account.ID, in); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var m model.ModelMapping
	if err := s.db.First(&m, "account_id=?", account.ID).Error; err != nil || len(m.ReasoningLevels) != 0 {
		t.Fatal(err, m)
	}
	if w := auditCall(s.updateAccountMappings, admin, account.ID, gin.H{"mappings": []mappingIn{{RequestModel: "a", UpstreamModel: "c", ReasoningLevels: []string{"low"}}}}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}

func TestReasoningMagpieBareIDs(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	const name = "gpt-6.3-astra"
	const mapped = "codex/" + name
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/models":
			fmt.Fprint(w, `{"data":[{"id":"codex/gpt-6.3-astra"},{"id":"gpt-6.3-astra","reasoning_levels":["low"]},{"id":"codex/unlisted"}]}`)
		case codexCatalogQuery:
			w.WriteHeader(404)
		case "/codex/models":
			fmt.Fprint(w, `{"models":[{"slug":"gpt-6.3-astra","supported_reasoning_levels":[{"effort":"high"},{"effort":"max"},{"effort":"ultra"}],"multi_agent_reasoning_effort":"high","default_reasoning_level":"max"}]}`)
		default:
			t.Error(r.URL)
		}
	}))
	defer server.Close()
	for _, mode := range []string{"magpie", "custom"} {
		t.Run(mode, func(t *testing.T) {
			input := gin.H{"provider": "custom", "name": mode, "type": "text", "base_url": server.URL, "api_key": "mock", "protocols": []string{model.ProtoOpenAIResponses}, "skip_test": true, "responses_mode": mode, "mappings": []mappingIn{{RequestModel: mode, UpstreamModel: mapped}}}
			if w := auditCall(s.createAccount, admin, 0, input); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			up := s.gw.Snapshot().UpstreamsFor(mode)[0]
			check := func(source string, rows map[string]gateway.Reasoning) {
				got := rows[mapped]
				if !slices.Equal(got.Levels, []string{"high", "max"}) || got.Default != "max" || got.Ultra != "high" {
					t.Errorf("%s: %v", source, rows)
				}
				if _, exists := rows["codex/unlisted"]; exists {
					t.Errorf("%s: bare IDs must not become capability declarations", source)
				}
			}
			s.refreshReasoning(t.Context(), up)
			check("worker", up.DiscoveredReasoning())
			w := auditCall(s.discoverModels, admin, 0, gin.H{"account_id": up.ID})
			var out struct {
				Models    []string
				Reasoning map[string]gateway.Reasoning
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || !slices.Contains(out.Models, mapped) {
				t.Fatal(w.Body.String())
			}
			check("manual", out.Reasoning)
			check("saved", up.DiscoveredReasoning())
			if !slices.Equal(out.Reasoning[name].Levels, []string{"low"}) {
				t.Error("bare sibling overwritten", out.Reasoning)
			}
		})
	}
}

func TestReasoningPersistentPoolIntersection(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		level := "low"
		if r.Header.Get("Authorization") == "Bearer primary" {
			level = "high"
		}
		fmt.Fprintf(w, `{"data":[
			{"id":"disjoint","reasoning_levels":["persistent","%s"]},
			{"id":"unknown","reasoning_levels":["persistent"]}
		]}`, level)
	}))
	defer server.Close()
	input := gin.H{
		"name": "pool", "provider": "custom", "type": "text", "base_url": server.URL,
		"api_key": "primary", "extra_api_keys": []string{"extra"}, "skip_test": true,
		"protocols": []string{model.ProtoOpenAIResponses},
		"mappings":  []mappingIn{{RequestModel: "a", UpstreamModel: "disjoint"}, {RequestModel: "b", UpstreamModel: "unknown"}},
	}
	if w := auditCall(s.createAccount, admin, 0, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	up := s.gw.Snapshot().UpstreamsFor("a")[0]
	s.refreshReasoning(t.Context(), up)
	rows := up.DiscoveredReasoning()
	for name, disjoint := range map[string]bool{"disjoint": true, "unknown": false} {
		if r := rows[name]; !r.Persistent || len(r.Levels) != 0 || r.NoCommonLevels != disjoint {
			t.Errorf("%s: %+v", name, r)
		}
	}
}
