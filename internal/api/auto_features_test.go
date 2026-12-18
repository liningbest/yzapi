package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

func TestAutomaticFeatureCatalog(t *testing.T) {
	raw := []byte(`{"data":[
	{"id":"all","prefer_websockets":true,"supports_video_read":true,"input_modalities":["audio"],"supports_persistent":true,"responses_features":["files","background","compact","server_video","cache","storage","fake","-video"]},
	{"id":"bare","supports_persistent":"true","input_modalities":["video","image"],"description":"persistent","reasoning_levels":["disabled"],"supports_video_read":false,"responses_features":["+files","unknown"]},
	{"id":"client","supports_video_read":true},
	{"id":"client","reasoning_levels":["medium"]}]}`)
	rows := parseReasoningCatalog(raw)
	if len(rows) != 2 || !rows["all"].Persistent || len(rows["all"].Features) != 9 || !slices.Equal(rows["client"].Features, []string{"video"}) || len(rows["client"].Levels) != 1 {
		t.Fatal(rows)
	}
	for _, f := range rows["all"].Features {
		if !slices.Contains(capabilities, f) {
			t.Fatal(f)
		}
	}
}

func TestAutomaticFeaturesUserAndProbe(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error(r.Method)
		}
		if r.URL.Path == "/models" {
			fmt.Fprint(w, `{"data":[{"id":"codex/m","slug":"m","supports_compact":true}]}`)
			return
		}
		if r.URL.Path != "/codex/models" {
			t.Error(r.URL)
		}
		extra := ""
		if r.Header.Get("Authorization") == "Bearer primary" {
			extra = `,"supports_video_read":true`
		}
		fmt.Fprintf(w, `{"models":[{"slug":"m","input_modalities":["audio"],"supported_reasoning_levels":[{"effort":"persistent"}]%s}]}`, extra)
	}))
	defer server.Close()
	body := gin.H{"name": "test", "provider": "custom", "type": "text", "protocols": []string{model.ProtoOpenAIResponses}, "api_key": "primary", "extra_api_keys": []string{"other"}, "base_url": server.URL, "skip_test": true, "mappings": []mappingIn{{RequestModel: "visible", UpstreamModel: "codex/m"}}}
	if w := auditCall(s.createAccount, admin, 0, body); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	up := s.gw.Snapshot().UpstreamsFor("visible")[0]
	s.refreshReasoning(t.Context(), up)
	var a model.Account
	if err := s.db.Preload("Mappings").First(&a, up.ID).Error; err != nil {
		t.Fatal(err)
	}
	if len(a.Mappings[0].ResponsesFeatures) != 0 {
		t.Fatal("discovery persisted")
	}
	enabled, listed := s.capabilityState(&a, &a.Mappings[0])
	if !slices.Contains(enabled, "codex_persistent") || !slices.Equal(listed, []string{"compact", "audio", "codex_persistent"}) {
		t.Fatal(enabled, listed)
	}
	check := func(allow bool, cap int, want bool) {
		t.Helper()
		item := gin.H{}
		s.addCatalogInfo(item, s.gw.Snapshot(), &gateway.GroupView{AllowCodexPersistent: allow, PersistentMaxTokens: cap}, admin, gateway.ModelInfo{Name: "visible", Kind: "model", Type: model.TypeText})
		b, _ := json.Marshal(item)
		if strings.Contains(string(b), "codex/m") || strings.Contains(string(b), "responses_features") || strings.Contains(string(b), "video") || strings.Contains(string(b), "persistent") != want || !strings.Contains(string(b), `"automatic":["compact","audio"`) {
			t.Fatal(string(b))
		}
	}
	check(false, 0, false)
	check(true, 800, false)
	check(true, 0, true)
	target := capabilityTarget{MappingID: a.Mappings[0].ID}
	_, _, rev, err := target.load(s.db, a.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	proofs := []string{}
	for i := range 2 {
		proofs = append(proofs, s.capabilityProof(rev, "codex_persistent", i, false, time.Now().Unix()))
	}
	req := gin.H{"revision": rev, "mapping_id": target.MappingID, "changes": map[string]bool{"codex_persistent": false}, "proofs": map[string][]string{"codex_persistent": proofs}}
	if w := auditCall(s.applyCapabilities, admin, a.ID, req); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	s.refreshReasoning(t.Context(), s.gw.Snapshot().Accounts[a.ID])
	check(true, 0, false)
	_, m, _, err := target.load(s.db, a.ID, false)
	if err != nil || !slices.Equal(m.ResponsesFeatures, []string{"-codex_persistent"}) {
		t.Fatal(m, err)
	}
}
