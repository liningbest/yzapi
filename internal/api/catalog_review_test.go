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

func TestCatalogAccountLifecycle(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		level := "max"
		if r.Header.Get("x-api-key") == "old" {
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			level = "low"
		}
		fmt.Fprintf(w, `{"data":[{"id":"m","capabilities":{"effort":{"%s":{"supported":true}}}}]}`, level)
	}))
	defer srv.Close()
	defer srv.CloseClientConnections()
	input := gin.H{"name": "pool", "provider": "custom-anthropic", "type": "text", "base_url": srv.URL, "api_key": "old", "skip_test": true, "protocols": []string{model.ProtoAnthropicMessages}, "mappings": []mappingIn{{RequestModel: "alias", UpstreamModel: "m"}}}
	if w := auditCall(s.createAccount, admin, 0, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := s.gw.Snapshot().UpstreamsFor("alias")[0].ID
	discover := gin.H{"account_id": id}
	old := make(chan *httptest.ResponseRecorder, 1)
	go func() { old <- auditCall(s.discoverModels, admin, 0, discover) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request not started")
	}
	input["api_key"] = "new"
	if w := auditCall(s.updateAccount, admin, id, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := auditCall(s.discoverModels, admin, 0, discover); w.Code != 200 || !strings.Contains(w.Body.String(), `"max"`) {
		t.Fatal(w.Body.String())
	}
	close(release)
	if w := <-old; w.Code != 409 || strings.Contains(w.Body.String(), `"low"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if n := reopenCatalog(t, s, id).DiscoveredReasoning()["m"].Native; n == nil || !slices.Equal(n.Levels, []string{"max"}) {
		t.Fatal(n)
	}
	input["extra_api_keys"] = []string{"another"}
	if w := auditCall(s.updateAccount, admin, id, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	w := auditCall(s.discoverModels, admin, 0, gin.H{"account_id": id, "api_key": "preview", "base_url": srv.URL})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"preview"`) || strings.Contains(w.Body.String(), `"reasoning"`) {
		t.Fatal(w.Body.String())
	}
	if err := s.db.Migrator().DropTable(&model.ModelCatalog{}); err != nil {
		t.Fatal(err)
	}
	input["api_key"] = "changed"
	if w := auditCall(s.updateAccount, admin, id, input); w.Code != 200 || s.gw.Snapshot().Accounts[id].APIKeys[0] != "changed" {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := auditCall(s.deleteAccount, admin, id, nil); w.Code != 200 || s.gw.Snapshot().Accounts[id] != nil {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestCatalogErrorsAndCyclicPages(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pages/models" {
			calls.Add(1)
			cursor := "A"
			if r.URL.Query().Get("pageToken") == "A" {
				cursor = "B"
			}
			fmt.Fprintf(w, `{"models":[{"name":"models/m","thinking":true}],"nextPageToken":"%s"}`, cursor)
			return
		}
		if r.URL.RawQuery != "" {
			if r.URL.Path == "/partial/models" {
				w.WriteHeader(500)
			} else {
				w.WriteHeader(404)
			}
			return
		}
		fmt.Fprint(w, map[string]string{"/broken/models": "{", "/error/models": `{"data":[],"error":{"message":"bad"}}`, "/empty/models": `{"data":[]}`, "/partial/models": `{"data":[{"id":"m","reasoning_levels":["high"]}]}`}[r.URL.Path])
	}))
	defer srv.Close()
	rows, _ := s.readNativeCatalog(t.Context(), srv.URL+"/pages", "mock", "", model.ProtoGemini, nil, model.ProtoGemini)
	if rows != nil || calls.Load() != 3 {
		t.Fatal(rows, calls.Load())
	}
	for path, want := range map[string]int{"broken": 502, "error": 502, "empty": 200, "partial": 200} {
		w := auditCall(s.discoverModels, admin, 0, gin.H{"base_url": srv.URL + "/" + path, "api_key": "mock", "type": "text", "provider": "custom", "protocols": []string{model.ProtoOpenAIChat}})
		if w.Code != want || path == "partial" && (!strings.Contains(w.Body.String(), `"failed"`) || strings.Contains(w.Body.String(), `"high"`)) {
			t.Fatal(path, w.Code, w.Body.String())
		}
	}
}

func TestCatalogSharedAndScopedLevels(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	protos := []string{model.ProtoOpenAIChat, model.ProtoOpenAIResponses}
	in := gin.H{"name": "dual", "provider": "custom", "type": "text", "base_url": "https://example.invalid/v1", "api_key": "mock", "skip_test": true, "protocols": protos, "mappings": []mappingIn{{RequestModel: "alias", UpstreamModel: "m"}}}
	if w := auditCall(s.createAccount, admin, 0, in); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	up := s.gw.Snapshot().UpstreamsFor("alias")[0]
	for _, chat := range []string{`{"levels":["low","medium"]}`, `{}`} {
		raw := []byte(fmt.Sprintf(`{"data":[{"id":"m","supported_reasoning_levels":["low","medium","high"],"protocol_capabilities":{"openai-completions":%s,"openai-responses":{"levels":["high"]}}}]}`, chat))
		rows := parseReasoningCatalog(raw)
		readInlineNative(raw, protos, rows)
		s.gw.FinishCatalog(up, s.gw.BeginCatalog(up, true), rows)
		item := gin.H{}
		s.addCatalogInfo(item, s.gw.Snapshot(), &gateway.GroupView{}, admin, gateway.ModelInfo{Name: "alias", Kind: "model", Type: "text"})
		b, _ := json.Marshal(item["profiles"])
		var profiles []consoleProfile
		if err := json.Unmarshal(b, &profiles); err != nil {
			t.Fatal(err)
		}
		var c, r []string
		for _, p := range profiles {
			if p.Chat {
				c = append(c, p.Levels...)
			}
			if !p.ChatOnly {
				r = append(r, p.Levels...)
			}
		}
		if !slices.Equal(r, []string{"high"}) || (chat == "{}" && len(c) != 0) || (chat != "{}" && !slices.Equal(c, []string{"low", "medium"})) {
			t.Fatal(string(b))
		}
		saved := reopenCatalog(t, s, up.ID).DiscoveredReasoning()["m"]
		if !slices.Equal(saved.DisplayFor(protos[0], false).Levels, c) || len(saved.Levels) != 3 {
			t.Fatal(saved)
		}
	}
	for _, tc := range []struct{ second, reason string }{{`{"id":"m"}`, "incomplete"}, {`{"id":"m","reasoning_levels":["high"]}`, "disjoint"}} {
		row := parseReasoningCatalog([]byte(`{"data":[{"id":"m","reasoning_levels":["low"]}]}`))
		intersectCatalog(row, parseReasoningCatalog([]byte(`{"data":[`+tc.second+`]}`)))
		s.gw.FinishCatalog(up, s.gw.BeginCatalog(up, true), row)
		if r := reopenCatalog(t, s, up.ID).DiscoveredReasoning()["m"]; !r.NoCommonLevels || r.PoolLevels != tc.reason {
			t.Fatal(r)
		}
	}
}

func TestNativePartialDiscoveryNames(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ops")
	for _, proto := range []string{model.ProtoAnthropicMessages, model.ProtoGemini} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery != "" {
				w.WriteHeader(500)
				return
			}
			if proto == model.ProtoAnthropicMessages {
				fmt.Fprint(w, `{"data":[{"id":"one","capabilities":{"thinking":{"supported":true}}}],"has_more":true,"last_id":"one"}`)
			} else {
				fmt.Fprint(w, `{"models":[{"name":"models/one","thinking":true}],"nextPageToken":"next"}`)
			}
		}))
		w := auditCall(s.discoverModels, admin, 0, gin.H{"provider": "custom", "type": "text", "protocols": []string{proto}, "api_key": "mock", "base_url": srv.URL})
		srv.Close()
		var got struct {
			Models    []string
			Reasoning map[string]gateway.Reasoning
			Status    gateway.CatalogStatus `json:"catalog_status"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Status.State != "failed" || !slices.Equal(got.Models, []string{"one"}) || got.Reasoning != nil {
			t.Fatal(proto, w.Code, w.Body.String())
		}
	}
}

func TestNativeMessageFlagPresence(t *testing.T) {
	f := func(v bool) gin.H { return gin.H{"supported": v} }
	caps := gin.H{"effort": gin.H{"supported": true, "low": f(true), "medium": f(false), "high": f(true), "max": f(false)},
		"thinking":     gin.H{"supported": true, "types": gin.H{"adaptive": f(true), "disabled": f(false), "enabled": f(true), "between_tools": f(false)}},
		"server_tools": gin.H{"supported": false, "web_search": f(false), "code_execution": f(false)}}
	for _, name := range []string{"image_input", "pdf_input", "structured_outputs", "async_tools", "batch", "citations", "code_execution", "context_management"} {
		caps[name] = f(false)
	}
	parse := func() *gateway.NativeCapabilities {
		b, _ := json.Marshal(gin.H{"id": "m", "capabilities": caps})
		_, n := parseNativeEntry(b, model.ProtoAnthropicMessages)
		if n == nil || !slices.Equal(n.Levels, []string{"low", "high"}) {
			t.Fatal(n)
		}
		return n
	}
	no := parse()
	caps["image_input"] = f(true)
	yes := parse()
	delete(caps, "image_input")
	unknown := parse()
	if !no.MessagesComplete || !yes.MessagesComplete || !slices.Contains(yes.Features, "image_input") || slices.Contains(no.Features, "image_input") || unknown.MessagesComplete || gateway.CommonNative(yes, unknown).MessagesComplete {
		t.Fatal(no, yes, unknown)
	}
}
