package gateway

import (
	"encoding/json"
	"fmt"
	"github.com/coder/websocket"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"yzapi/internal/model"
)

func TestReasoningModesAndCaps(t *testing.T) {
	var bodies = make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- string(body)
		fmt.Fprint(w, `{"id":"resp_ok","status":"completed",`+nativeUsage+`}`)
	}))
	defer server.Close()
	spec := nativeSpec(server.URL)
	spec.Mappings = map[string]string{"alias": "secret-model"}
	spec.Protocols = append(spec.Protocols, model.ProtoOpenAIChat)
	e := newE2EAccounts(t, spec)
	up := e.g.Snapshot().UpstreamsFor("alias")[0]
	up.PublishReasoning(map[string]Reasoning{"secret-model": NormalizeReasoning([]string{"low", "medium", "xhigh", "max", "ultra", "persistent"}, "max", "xhigh")})
	catalog := func() string {
		r := httptest.NewRequest("GET", "/v1/models?client_version=0.177.1", nil)
		r.Header.Set("Authorization", "Bearer "+e.key)
		w := httptest.NewRecorder()
		e.g.HandleModels(w, r)
		return w.Body.String()
	}
	c := catalog()
	if !strings.Contains(c, `"multi_agent_reasoning_effort":"xhigh"`) || !strings.Contains(c, `"reasoning_levels":["low","medium","xhigh","max"]`) || strings.Contains(c, "persistent") || strings.Contains(c, "secret-model") || strings.Contains(c, "audio") {
		t.Fatal(c)
	}
	input := `{"reasoning":{"effort":"ultra","summary":"auto"},"model":"alias","input":"hello","store":false}`
	e.native(t, "POST", responsesPath, e.key, input, "", 200)
	if b := <-bodies; !strings.Contains(b, `"effort":"xhigh"`) || !strings.Contains(b, `"summary":"auto"`) || !strings.Contains(b, `"model":"secret-model"`) {
		t.Fatal(b)
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[],"reasoning_effort":"ultra"}`))
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	e.g.HandleChat(w, r)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if b := <-bodies; !strings.Contains(b, `"reasoning_effort":"xhigh"`) {
		t.Fatal(b)
	}
	if err := e.db.Model(&model.UserGroup{}).Where("is_default = ?", true).Updates(map[string]any{"max_reasoning_effort": "medium", "reasoning_effort_action": "reject"}).Error; err != nil {
		t.Fatal(err)
	}
	e.profile(t, 0, "cpa")
	e.allowCodex(t, true, 0)
	c = catalog()
	if strings.Contains(c, "xhigh") || strings.Contains(c, `"max"`) || strings.Contains(c, "ultra") || !strings.Contains(c, `"effort":"persistent"`) || !strings.Contains(c, `"default_reasoning_level":"medium"`) {
		t.Fatal(c)
	}
	e.native(t, "POST", responsesPath, e.key, input, "", 400)
	if err := e.db.Model(&model.UserGroup{}).Where("is_default = ?", true).Update("reasoning_effort_action", "downgrade").Error; err != nil {
		t.Fatal(err)
	}
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	e.native(t, "POST", responsesPath, e.key, input, "", 200)
	if b := <-bodies; !strings.Contains(b, `"effort":"medium"`) {
		t.Fatal(b)
	}
}

func TestReasoningRouting(t *testing.T) {
	a := jsonUpstream(200, `{"id":"first","status":"completed",`+nativeUsage+`}`)
	defer a.Close()
	b := jsonUpstream(200, `{"id":"second","status":"completed",`+nativeUsage+`}`)
	defer b.Close()
	e := newE2EAccounts(t, nativeSpec(a.URL), nativeSpec(b.URL))
	ups := e.g.Snapshot().UpstreamsFor(astra)
	ups[0].PublishReasoning(map[string]Reasoning{astra: {Levels: []string{"low"}}})
	ups[1].PublishReasoning(map[string]Reasoning{astra: {Levels: []string{"max"}}})
	run := func(level string, code int) string {
		req := map[string]any{"model": astra, "store": false}
		if level != "" {
			req["reasoning"] = map[string]string{"effort": level}
		}
		body, _ := json.Marshal(req)
		return e.native(t, "POST", responsesPath, e.key, string(body), "", code).Body.String()
	}
	if b := run("max", 200); !strings.Contains(b, "second") {
		t.Fatal(b)
	}
	run("future", 200)
	if err := e.db.Model(&model.ModelMapping{}).Where("request_model=?", astra).Update("reasoning_levels", model.StringList{"low"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	run("max", 400)
	run("ultra", 400)
	run("future", 400)
	run("low", 200)
	run("", 200)
	u := e.g.Snapshot().UpstreamsFor(astra)[0]
	if !slices.Equal(u.MappingLevels[astra], []string{"low"}) {
		t.Fatal(u.MappingLevels)
	}
}

func TestReasoningHistory(t *testing.T) {
	for _, tc := range []struct {
		level, action string
		reject        bool
	}{
		{"disabled", "downgrade", true}, {"ultra", "downgrade", true}, {"max", "reject", true}, {"max", "downgrade", false},
	} {
		body := []byte(fmt.Sprintf(`{"input":[{"type":"configuration_update","reasoning":{"effort":%q}},{"role":"user","content":"hello"}],"tools":[{"type":"function","parameters":{"examples":[{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}}]}`, tc.level))
		sc, err := scanRequestJSON(body)
		if err != nil || !sc.configUpdate {
			t.Fatal(err)
		}
		r := &request{body: body, scan: sc, proto: model.ProtoOpenAIResponses, group: &GroupView{MaxReasoningEffort: "medium", ReasoningEffortAction: tc.action}}
		if e := r.checkEffortUpdates(); (e != nil) != tc.reject {
			t.Fatal(tc, e)
		}
		if !tc.reject && (!slices.Equal(r.updatedEfforts, []string{"medium"}) || !strings.Contains(string(r.body), `"effort":"medium"`) || !strings.Contains(string(r.body), `"effort":"disabled"`)) {
			t.Fatal(string(r.body))
		}
	}
}

func TestReasoningCatalogVersions(t *testing.T) {
	up := &Upstream{ResponsesMode: "cpa", MappingFeatures: map[string][]string{"m": {"+codex_persistent"}}, Protocols: map[string]bool{model.ProtoOpenAIResponses: true}, MappingLevels: map[string][]string{"m": {"low", "max", "ultra"}}}
	snap := &Snapshot{Models: []ModelInfo{{Name: "m", Kind: "model", Type: model.TypeText}}, byModel: map[string][]*Upstream{"m": {up}}}
	for _, tc := range []struct {
		version         string
		max, persistent bool
	}{{"0.143.9", false, false}, {"0.144.1", true, false}, {"0.177.1", true, true}, {"", true, true}} {
		rows := codexRows(snap, &GroupView{AllowCodexPersistent: true}, &Principal{}, tc.version)
		b, _ := json.Marshal(rows)
		if len(rows) != 1 || strings.Contains(string(b), `"effort":"max"`) != tc.max || strings.Contains(string(b), `"effort":"ultra"`) != tc.max || strings.Contains(string(b), `"effort":"persistent"`) != tc.persistent {
			t.Fatal(tc, string(b))
		}
	}
}

func TestReasoningCustomIsolation(t *testing.T) {
	spec := acctSpec{URL: "http://127.0.0.1:1", Type: model.TypeCustom, Provider: "custom-json", Protocols: []string{model.ProtoCustomJSON}, Endpoints: []string{"/task"}, Mappings: map[string]string{"task": "m"}}
	e := newE2EAccounts(t, spec)
	up := e.g.Snapshot().UpstreamsFor("task")[0]
	if up.NeedsReasoningRefresh() {
		t.Fatal("custom route scheduled a catalog request")
	}
	body := []byte(`{"model":"task","reasoning_effort":"ultra","reasoning":{"effort":"persistent"}}`)
	sc, _ := scanRequestJSON(body)
	r := &request{body: body, scan: sc, proto: model.ProtoCustomJSON}
	if r.readEffort() != "" {
		t.Fatal("custom JSON interpreted as reasoning")
	}
}

func TestReasoningReviewControls(t *testing.T) {
	up := newRecorder(respondJSON(200, `{"id":"resp_test","status":"completed",`+nativeUsage+`}`))
	defer up.srv.Close()
	spec := nativeSpec(up.srv.URL)
	spec.Protocols = append(spec.Protocols, model.ProtoOpenAIChat)
	e := newE2EAccounts(t, spec, customSpec(up.srv.URL, "/ark/sync"))
	if err := e.db.Model(&model.UserGroup{}).Where("is_default = ?", true).Updates(map[string]any{"max_reasoning_effort": "medium", "reasoning_effort_action": "downgrade"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{`{"experimental":{"persistent":{"deadline":"24h"}}}`, `{"Experimental":{"Persistent":{}},"effort":"low"}`, `{"effort":"low","Effort":"max"}`} {
		e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","input":[{"type":"configuration_update","reasoning":`+reason+`}]}`, "", 400)
	}
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","store":false,"input":[{"type":"configuration_update","reasoning":{"Effort":"max"}}]}`, "", 200)
	body, _, _ := up.last()
	b, _ := json.Marshal(body)
	if strings.Contains(string(b), "Effort") || !strings.Contains(string(b), `"effort":"medium"`) {
		t.Fatal(string(b))
	}
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","store":false,"reasoning":{"effort":"disabled"}}`, "", 200)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.3-astra","messages":[],"reasoning_effort":"disabled"}`))
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	e.g.HandleChat(w, r)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	body, _, _ = up.last()
	if body["reasoning_effort"] != "disabled" {
		t.Fatal(body)
	}
	w = e.custom("/v1/ark/sync", e.key, `{"model":"jev","reasoning":{"effort":"high"},"reasoning_effort":"ultra"}`)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	body, _, _ = up.last()
	if body["reasoning_effort"] != "ultra" || body["reasoning"].(map[string]any)["effort"] != "high" {
		t.Fatal(body)
	}
	e.profile(t, 0, "cpa")
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`, "", 403)
}

func TestReasoningReviewVideoRoute(t *testing.T) {
	a := jsonUpstream(200, `{"id":"resp_wrong"}`)
	defer a.Close()
	b := jsonUpstream(200, `{"id":"resp_right","status":"completed",`+nativeUsage+`}`)
	defer b.Close()
	e := newE2EAccounts(t, nativeSpec(a.URL), nativeSpec(b.URL))
	if err := e.db.Model(&model.UserGroup{}).Where("is_default = ?", true).Updates(map[string]any{"max_reasoning_effort": "medium", "reasoning_effort_action": "downgrade"}).Error; err != nil {
		t.Fatal(err)
	}
	e.profile(t, 0, "cpa")
	e.profile(t, 1, "openai")
	w := e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","store":false,"tools":[{"type":"video_read"}],"reasoning":{"effort":"max"}}`, "", 200)
	if !strings.Contains(w.Body.String(), "resp_right") {
		t.Fatal(w.Body.String())
	}
	l, _ := e.callLog(t)
	if l.RequestedEffort != "max" || l.EffectiveEffort != "medium" {
		t.Fatal(l.RequestedEffort, l.EffectiveEffort)
	}
}

func TestReasoningReviewWSIdle(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		_, b, err := c.Read(r.Context())
		if err != nil || !strings.Contains(string(b), "disabled") {
			t.Error(err, string(b))
			return
		}
		time.Sleep(450 * time.Millisecond)
		if err = writeWS(r.Context(), c, []byte(reviewCompleted)); err != nil {
			t.Error(err)
		}
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.profile(t, 0, "cpa")
	e.allowCodex(t, true, 0)
	e.nativePricing(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { e.g.handleResponsesWS(w, r, 250*time.Millisecond) }))
	defer srv.Close()
	c := wsTestDial(t, srv.URL+"/v1/responses", e.key, 101)
	if err := writeWS(t.Context(), c, []byte(`{"type":"response.create","model":"gpt-6.3-astra","store":false,"reasoning":{"effort":"persistent"}}`)); err != nil {
		t.Fatal(err)
	}
	wsReviewRead(t, c, "response.completed")
	log := e.waitLogs(t, 1)[0]
	if log.UsageStatus != model.UsageConfirmed || log.CostMicros == 0 || log.EffectiveEffort != "disabled" {
		t.Fatal(log.UsageStatus, log.CostMicros, log.EffectiveEffort)
	}
}

func TestReasoningReviewPriorityCatalog(t *testing.T) {
	first := &Upstream{ID: 1, Priority: 1, ResponsesMode: "openai", Protocols: map[string]bool{model.ProtoOpenAIResponses: true}}
	next := &Upstream{ID: 2, Priority: 2, ResponsesMode: "cpa", Protocols: first.Protocols, MappingLevels: map[string][]string{"m": {"medium", "max", "ultra"}}}
	list := []*Upstream{first, next}
	preferEffort(list, "m", "max", 0)
	if list[0] != first {
		t.Fatal("lost priority")
	}
	next.Priority = 1
	preferEffort(list, "m", "max", first.ID)
	if list[0] != first {
		t.Fatal("lost sticky account")
	}
	preferEffort(list, "m", "max", 0)
	if list[0] != next {
		t.Fatal("did not prefer matching peer")
	}
	first.MappingLevels = map[string][]string{"m": {"low", "high"}}
	snap := &Snapshot{Models: []ModelInfo{{Name: "m", Kind: "model", Type: model.TypeText}}, byModel: map[string][]*Upstream{"m": {first, next}}}
	grp := &GroupView{AllowCodexPersistent: true}
	entry := map[string]any{}
	addReasoningFields(entry, snap.Models[0], snap, grp, "")
	if !slices.Equal(entry["reasoning_levels"].([]string), []string{"low", "medium", "high", "max"}) {
		t.Fatal(entry)
	}
	for _, version := range []string{"0.143.0", "0.178.0"} {
		rows := codexRows(snap, grp, &Principal{}, version)
		raw, _ := json.Marshal(rows)
		if len(rows) != 1 || rows[0]["base_instructions"] == nil || rows[0]["default_reasoning_level"] == nil || strings.Contains(string(raw), "persistent") {
			t.Fatal(string(raw))
		}
		if version == "0.143.0" && (strings.Contains(string(raw), "audio") || strings.Contains(string(raw), `"max"`)) {
			t.Fatal(string(raw))
		}
		if version == "0.178.0" && rows[0]["multi_agent_version"] != "v2" {
			t.Fatal(string(raw))
		}
	}
}

func TestReasoningReviewConversion(t *testing.T) {
	g := &Gateway{}
	for _, level := range []string{"minimal", "xhigh", "max"} {
		for _, proto := range []string{model.ProtoAnthropicMessages, model.ProtoGemini} {
			req := &request{proto: model.ProtoOpenAIChat, body: []byte(fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"hi"}],"reasoning_effort":%q}`, level))}
			b, _, err := g.buildBody(req, proto, "actual")
			if err != nil || !strings.Contains(string(b), fmt.Sprintf(":%d", effortBudgetCap(level))) {
				t.Fatalf("%s %s: %s %v", level, proto, b, err)
			}
		}
	}
	up := jsonUpstream(200, `{"id":"unexpected"}`)
	defer up.Close()
	e := newE2EAccounts(t, acctSpec{URL: up.URL, Type: "text", Provider: "openai", Protocols: []string{model.ProtoOpenAIChat}, Mappings: map[string]string{"m": "actual"}})
	if err := e.db.Model(&model.ModelMapping{}).Where("request_model=?", "m").Update("reasoning_levels", model.StringList{"off"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.g.Reload(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":32000,"thinking":{"type":"enabled","budget_tokens":16000}}`))
	r.Header.Set("Authorization", "Bearer "+e.key)
	w := httptest.NewRecorder()
	e.g.HandleMessages(w, r)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "Converted reasoning effort") {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestReasoningPersistentOnlyAllowsFixed(t *testing.T) {
	up := jsonUpstream(200, `{"id":"resp_ok","status":"completed",`+nativeUsage+`}`)
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	route := e.g.Snapshot().UpstreamsFor(astra)[0]
	route.PublishReasoning(map[string]Reasoning{astra: NormalizeReasoning([]string{"persistent"}, "", "")})
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","reasoning":{"effort":"medium"},"store":false}`, "", 200)
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","reasoning":{"effort":"persistent"}}`, "", 403)
	route.PublishReasoning(map[string]Reasoning{astra: {Persistent: true, NoCommonLevels: true}})
	e.native(t, "POST", responsesPath, e.key, `{"model":"gpt-6.3-astra","reasoning":{"effort":"medium"},"store":false}`, "", 400)
}
