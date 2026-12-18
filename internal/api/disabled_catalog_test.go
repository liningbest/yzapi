package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

func TestDisabledCatalogLifecycle(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" {
			t.Error("unexpected inference")
			w.WriteHeader(500)
			return
		}
		levels := `["low","high"]`
		if r.Header.Get("Authorization") == "Bearer second" {
			levels = `["medium","high"]`
		}
		fmt.Fprintf(w, `{"data":[{"id":"source","reasoning_levels":%s,"responses_features":["websocket"]},{"id":"second-model","reasoning_levels":["low"]}]}`, levels)
	}))
	defer upstream.Close()
	body := gin.H{"name": "paused", "type": "text", "provider": "custom", "enabled": false, "skip_test": true, "passthrough_models": true,
		"api_key": "first", "extra_api_keys": []string{"second"}, "base_url": upstream.URL, "protocols": []string{model.ProtoOpenAIResponses}, "mappings": []mappingIn{{RequestModel: "alias", UpstreamModel: "source"}}}
	call := func(fn gin.HandlerFunc, id uint, input any) string {
		t.Helper()
		w := auditCall(fn, admin, id, input)
		if w.Code != 200 {
			t.Fatalf("%d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	call(s.createAccount, 0, body)
	var a model.Account
	if err := s.db.Preload("Mappings").First(&a).Error; err != nil {
		t.Fatal(err)
	}
	id := a.ID
	checkPaused := func(snap *gateway.Snapshot) *gateway.Upstream {
		t.Helper()
		up := snap.AdminCatalog(id)
		if up == nil || up.APIKey != "" || len(up.APIKeys) != 0 || up.ProxyURL != "" || up.BaseURL != "" || snap.Accounts[id] != nil || len(snap.UpstreamsFor("alias")) != 0 || len(snap.PassthroughFor("text")) != 0 || len(snap.Models) != 0 || up.NeedsReasoningRefresh() {
			t.Fatal("disabled account leaked into routing, credentials or automatic refresh")
		}
		return up
	}
	up := checkPaused(s.gw.Snapshot())
	s.refreshReasoning(t.Context(), up)
	if calls.Load() != 0 || up.CatalogStatus().State != "manual" {
		t.Fatal("unexpected background read", calls.Load(), up.CatalogStatus())
	}
	discover := gin.H{"account_id": id}
	checkReady := func(up *gateway.Upstream) {
		t.Helper()
		if st := up.CatalogStatus(); st.State != "ready" || st.FetchedAt == nil || !slices.Equal(up.AdminReasoning()["source"].Levels, []string{"high"}) {
			t.Fatal(st, up.AdminReasoning())
		}
	}
	if got := call(s.discoverModels, 0, discover); !strings.Contains(got, `"state":"ready"`) {
		t.Fatal(got)
	}
	checkReady(up)
	for _, got := range []string{call(s.getAccount, id, nil), call(s.listAccounts, 0, nil)} {
		if !strings.Contains(got, `"levels":["high"]`) || strings.Contains(got, "second-model") {
			t.Fatal(got)
		}
	}
	if got := call(s.discoverModels, 0, gin.H{"account_id": id, "base_url": upstream.URL, "api_key": "preview"}); !strings.Contains(got, `"state":"preview"`) || strings.Contains(got, `"reasoning"`) {
		t.Fatal(got)
	}
	checkReady(up)
	restart := func() *gateway.Upstream {
		t.Helper()
		g, err := gateway.New(s.cfg, s.db, s.cipher, s.st, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(g.Close)
		return checkPaused(g.Snapshot())
	}
	checkReady(restart())
	delete(body, "api_key")
	delete(body, "extra_api_keys")
	body["mappings"] = []mappingIn{{RequestModel: "alias", UpstreamModel: "source"}, {RequestModel: "alias2", UpstreamModel: "second-model"}}
	call(s.updateAccount, id, body)
	up = checkPaused(s.gw.Snapshot())
	checkReady(up)
	if len(up.AdminReasoning()["second-model"].Levels) == 0 {
		t.Fatal("lost new mapping")
	}
	before := s.gw.BeginCatalog(up, true)
	call(s.setAccountEnabled, id, gin.H{"enabled": true})
	live := s.gw.Snapshot().Accounts[id]
	if live == nil || !live.NeedsReasoningRefresh() || len(live.DiscoveredReasoning()) != 2 || s.gw.FinishCatalog(up, before, nil) {
		t.Fatal("enable transition or stale publication")
	}
	s.refreshReasoning(t.Context(), live)
	checkReady(live)
	if live.NeedsReasoningRefresh() {
		t.Fatal("refresh not acknowledged")
	}
	ticket := s.gw.BeginCatalog(live, false)
	call(s.setAccountEnabled, id, gin.H{"enabled": false})
	if s.gw.FinishCatalog(live, ticket, map[string]gateway.Reasoning{}) {
		t.Fatal("old automatic result committed")
	}
	checkReady(checkPaused(s.gw.Snapshot()))
	if err := s.db.Model(&model.ModelCatalog{}).Where("account_id = ?", id).Update("fetched_at", time.Now().Add(-7*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	expired := restart()
	if st := expired.CatalogStatus(); st.State != "expired" || st.FetchedAt == nil || len(expired.AdminReasoning()) != 2 || expired.DiscoveredReasoning() != nil || len(expired.ResponseCatalog("alias").Features) != 0 {
		t.Fatal(st, expired.AdminReasoning())
	}
	for _, edit := range []gin.H{{"api_key": "replaced"}, {"base_url": upstream.URL + "/new", "api_key": "replaced"}, {"protocols": []string{model.ProtoOpenAIChat}}} {
		call(s.discoverModels, 0, discover)
		for k, v := range edit {
			body[k] = v
		}
		call(s.updateAccount, id, body)
		delete(body, "api_key")
		if checkPaused(s.gw.Snapshot()).AdminReasoning() != nil || restart().AdminReasoning() != nil {
			t.Fatal("old results retained", edit)
		}
	}
	call(s.deleteAccount, id, nil)
	if s.gw.Snapshot().AdminCatalog(id) != nil {
		t.Fatal("deleted account retained")
	}
}

func TestDisabledCatalogEffortChecks(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Input     string
			Reasoning struct{ Effort string }
		}
		if r.URL.Path != "/responses" || json.NewDecoder(r.Body).Decode(&b) != nil || len(strings.Fields(b.Input)) < 4 {
			w.WriteHeader(500)
			return
		}
		level := b.Reasoning.Effort
		if strings.HasPrefix(level, "probe_") {
			w.WriteHeader(400)
			fmt.Fprintf(w, `{"error":{"code":"unsupported_value","param":"reasoning.effort","message":"invalid '%s'"}}`, level)
			return
		}
		fmt.Fprintf(w, `{"status":"completed","reasoning":{"effort":"%s"},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"%s"}]}]}`, level, strings.Fields(b.Input)[3])
	}))
	defer srv.Close()
	body := gin.H{"name": "disabled", "type": "text", "provider": "custom", "enabled": false, "skip_test": true, "api_key": "first", "extra_api_keys": []string{"second"}, "base_url": srv.URL, "protocols": []string{model.ProtoOpenAIResponses}, "mappings": []mappingIn{{RequestModel: "alias", UpstreamModel: "source"}}}
	if w := auditCall(s.createAccount, admin, 0, body); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var m model.ModelMapping
	if err := s.db.First(&m).Error; err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		w := auditCall(s.testEffort, admin, m.AccountID, gin.H{"mapping_id": m.ID, "protocol": model.ProtoOpenAIResponses, "level": "high", "key_index": i})
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"reason":"verified"`) {
			t.Fatal(w.Body.String())
		}
		view := auditCall(s.getAccount, admin, m.AccountID, nil).Body.String()
		if strings.Contains(view, `"openai-responses":["high"]`) != (i == 1) || s.gw.Snapshot().Accounts[m.AccountID] != nil {
			t.Fatal(view)
		}
	}
}
