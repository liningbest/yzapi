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

func reopenCatalog(t *testing.T, s *Server, id uint) *gateway.Upstream {
	t.Helper()
	gw, err := gateway.New(s.cfg, s.db, s.cipher, s.st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gw.Close)
	return gw.Snapshot().Accounts[id]
}

func TestCatalogPersistMappingAndRestart(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	var offline atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(503)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"m","description":"secret instructions","reasoning_levels":["high","ultra","persistent"],"responses_features":["audio","files"]},{"id":"m2","reasoning_levels":["low"]}]}`)
	}))
	defer srv.Close()
	body := gin.H{"provider": "custom", "name": "pool", "type": "text", "base_url": srv.URL, "api_key": "mock-private", "skip_test": true, "protocols": []string{model.ProtoOpenAIResponses}, "mappings": []mappingIn{{RequestModel: "alias", UpstreamModel: "m", ResponsesFeatures: []string{"-files"}}}}
	if w := auditCall(s.createAccount, admin, 0, body); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	up := s.gw.Snapshot().UpstreamsFor("alias")[0]
	id := up.ID
	// Simulate an existing pre-cache installation.
	if err := s.db.Migrator().DropTable(&model.ModelCatalog{}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.AutoMigrate(model.All()...); err != nil {
		t.Fatal(err)
	}
	stale := s.gw.BeginCatalog(up, false)
	w := auditCall(s.discoverModels, admin, 0, gin.H{"account_id": id})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	s.gw.FinishCatalog(up, stale, map[string]gateway.Reasoning{})
	check := func(u *gateway.Upstream) {
		t.Helper()
		r := u.DiscoveredReasoning()["m"]
		if r.Ultra != "high" || !r.Persistent || len(r.Features) != 2 || u.ResponseFeature("alias", "files").Listed || !u.ResponseFeature("alias", "audio").Listed {
			t.Fatal(r, u.CatalogStatus())
		}
	}
	check(up)
	if len(up.DiscoveredReasoning()) != 1 {
		t.Fatal("unmapped entry exposed")
	}
	var rec model.ModelCatalog
	if err := s.db.First(&rec, id).Error; err != nil || strings.Contains(string(rec.Payload), "secret instructions") || strings.Contains(string(rec.Payload), "mock-private") {
		t.Fatal(err, rec)
	}
	offline.Store(true)
	restored := reopenCatalog(t, s, id)
	check(restored)
	if restored.NeedsReasoningRefresh() {
		t.Error("unexpected early refresh")
	}
	body["mappings"] = []mappingIn{{RequestModel: "alias", UpstreamModel: "m"}, {RequestModel: "another", UpstreamModel: "m2"}}
	delete(body, "api_key")
	if w := auditCall(s.updateAccount, admin, id, body); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	up = s.gw.Snapshot().Accounts[id]
	check(up)
	if !slices.Equal(up.DiscoveredReasoning()["m2"].Levels, []string{"low"}) || !up.NeedsReasoningRefresh() {
		t.Fatal(up.DiscoveredReasoning())
	}
	s.refreshReasoning(t.Context(), up)
	check(up)
	if st := up.CatalogStatus(); st.State != "failed" || st.FetchedAt == nil || !st.FetchedAt.Equal(rec.FetchedAt) {
		t.Fatal(st)
	}
	check(reopenCatalog(t, s, id))
	if err := s.db.Model(&rec).Update("fetched_at", time.Now().Add(-7*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if cold := reopenCatalog(t, s, id); cold.DiscoveredReasoning() != nil || !cold.NeedsReasoningRefresh() {
		t.Fatal("expired cache used")
	}
	ticket := s.gw.BeginCatalog(up, true)
	body["api_key"] = "new-private"
	if w := auditCall(s.updateAccount, admin, id, body); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	s.gw.FinishCatalog(up, ticket, up.DiscoveredReasoning())
	if s.gw.Snapshot().Accounts[id].DiscoveredReasoning() != nil || reopenCatalog(t, s, id).DiscoveredReasoning() != nil {
		t.Fatal("key changed")
	}
}

func TestCatalogPoolRestartAndWithdrawal(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	var empty atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if empty.Load() {
			fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
			return
		}
		if r.Header.Get("Authorization") == "Bearer first" {
			fmt.Fprint(w, `{"data":[{"id":"m","reasoning_levels":["low","persistent"],"supports_audio_input":true}]}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"m","reasoning_levels":["high"]}]}`)
	}))
	defer srv.Close()
	body := gin.H{"provider": "custom", "name": "pool", "type": "text", "base_url": srv.URL, "api_key": "first", "extra_api_keys": []string{"second"}, "skip_test": true, "protocols": []string{model.ProtoOpenAIResponses}, "mappings": []mappingIn{{RequestModel: "m", UpstreamModel: "m"}}}
	if w := auditCall(s.createAccount, admin, 0, body); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	up := s.gw.Snapshot().UpstreamsFor("m")[0]
	w := auditCall(s.discoverModels, admin, 0, gin.H{"account_id": up.ID})
	if w.Code != 200 || strings.Contains(w.Body.String(), "audio") {
		t.Fatal(w.Body.String())
	}
	if r := reopenCatalog(t, s, up.ID).DiscoveredReasoning()["m"]; !r.NoCommonLevels || r.Persistent || len(r.Features) != 0 {
		t.Fatal(r)
	}
	empty.Store(true)
	s.refreshReasoning(t.Context(), up)
	if restored := reopenCatalog(t, s, up.ID); restored.CatalogStatus().State != "undeclared" || len(restored.DiscoveredReasoning()) != 0 {
		t.Fatal(restored.CatalogStatus())
	}
}

func TestNativeCatalogDiscovery(t *testing.T) {
	for _, p := range []string{model.ProtoAnthropicMessages, model.ProtoGemini} {
		t.Run(p, func(t *testing.T) {
			s := auditServer(t)
			admin := auditUser(s, "ops")
			var fail atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/models" || r.URL.Query().Has("client_version") || r.Method != "GET" {
					t.Errorf("unexpected %v", r.URL)
				}
				if fail.Load() && r.URL.RawQuery != "" {
					w.WriteHeader(502)
					return
				}
				if p == model.ProtoGemini {
					if r.Header.Get("x-goog-api-key") != "mock" {
						t.Error("missing Gemini key")
					}
					if r.URL.Query().Get("pageToken") == "A/B+" {
						fmt.Fprint(w, `{"models":[{"name":"models/private","thinking":true,"supportedThinkingLevels":["LOW","HIGH","MAX","ULTRA"],"supportedGenerationMethods":["generateContent","other"]}]}`)
						return
					}
					fmt.Fprint(w, `{"models":[{"name":"models/bare","thinking":true}],"nextPageToken":"A/B+"}`)
					return
				}
				if r.Header.Get("x-api-key") != "mock" || r.Header.Get("anthropic-version") == "" {
					t.Error("missing Anthropic headers")
				}
				if r.URL.Query().Get("after_id") == "A/B+" {
					fmt.Fprint(w, `{"data":[{"id":"private","capabilities":{"thinking":{"supported":true,"types":{"adaptive":{"supported":true}}},"effort":{"supported":true,"high":{"supported":true},"max":{"supported":false},"low":{"supported":true}},"pdf_input":{"supported":true}}}]}`)
					return
				}
				fmt.Fprint(w, `{"data":[{"id":"bare","capabilities":{"thinking":{"supported":true}}}],"last_id":"A/B+","has_more":true}`)
			}))
			defer srv.Close()
			body := gin.H{"provider": "custom", "name": "native", "type": "text", "base_url": srv.URL, "api_key": "mock", "skip_test": true, "protocols": []string{p}, "mappings": []mappingIn{{RequestModel: "shown", UpstreamModel: "private"}, {RequestModel: "bare", UpstreamModel: "bare"}}}
			if w := auditCall(s.createAccount, admin, 0, body); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			up := s.gw.Snapshot().UpstreamsFor("shown")[0]
			w := auditCall(s.discoverModels, admin, 0, gin.H{"account_id": up.ID})
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"models":["bare","private"]`) {
				t.Fatal(w.Body.String())
			}
			rows := reopenCatalog(t, s, up.ID).DiscoveredReasoning()
			n := rows["private"].Native
			if n == nil || n.Protocol != p || !n.Thinking || !slices.Equal(n.Levels, []string{"low", "high"}) || len(n.Features) == 0 || rows["bare"].Native == nil || len(rows["bare"].Native.Levels) != 0 || len(rows["private"].Levels) > 0 {
				t.Fatal(n, rows)
			}
			item := gin.H{}
			s.addCatalogInfo(item, s.gw.Snapshot(), &gateway.GroupView{MaxReasoningEffort: "low"}, admin, gateway.ModelInfo{Name: "shown", Kind: "model", Type: model.TypeText})
			b, _ := json.Marshal(item)
			if !strings.Contains(string(b), `"levels":["low"]`) || strings.Contains(string(b), "private") || strings.Contains(string(b), "high") {
				t.Fatal(string(b))
			}
			fail.Store(true)
			s.refreshReasoning(t.Context(), up)
			if up.CatalogStatus().State != "failed" || len(up.DiscoveredReasoning()["private"].Native.Levels) != 2 {
				t.Fatal(up.CatalogStatus())
			}
		})
	}
}

func TestNativeCatalogMixedRelay(t *testing.T) {
	raw := []byte(`{"data":[{"id":"c","reasoning_levels":["medium"],"capabilities":{"effort":{"low":{"supported":true}}}},{"id":"g","thinking":true,"supportedThinkingLevels":["LOW","MEDIUM"]}]}`)
	rows := parseReasoningCatalog(raw)
	readInlineNative(raw, []string{model.ProtoOpenAIChat, model.ProtoAnthropicMessages, model.ProtoGemini}, rows)
	if !slices.Equal(rows["c"].Levels, []string{"medium"}) || !slices.Equal(rows["c"].Native.Levels, []string{"low"}) || !slices.Equal(rows["g"].Native.Levels, []string{"low", "medium"}) || len(rows["g"].Levels) != 0 {
		t.Fatal(rows)
	}
	if n := gateway.CommonNative(rows["c"].Native, rows["g"].Native); n != nil {
		t.Fatal(n)
	}
	if nativeCatalogProtocol(model.TypeCustom, []string{model.ProtoCustomJSON}) != "" || nativeCatalogProtocol(model.TypeEmbedding, []string{model.ProtoGemini}) != "" {
		t.Fatal("non-text discovery")
	}
}
