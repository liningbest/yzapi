package gateway

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yzapi/internal/model"
)

func TestLocalResponseModes(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		obj := jsonObject(raw)
		if string(obj["store"]) != "false" || obj["previous_response_id"] != nil || obj["yz_video"] != nil {
			t.Errorf("wrong local wire fields")
		}
		switch hits.Add(1) {
		case 2:
			if !strings.Contains(string(raw), "first") || !strings.Contains(string(raw), "red") {
				t.Error("missing conversation")
			}
		case 3:
			if strings.Count(string(raw), "data:image/jpeg;base64,") != 6 {
				t.Error("missing frames")
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp_orig","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"red"}]}],`+nativeUsage+`}`)
	}))
	defer srv.Close()
	e := newE2EAccounts(t, nativeSpec(srv.URL))
	hdr := map[string]string{"X-YZ-Mode": "local_history"}
	first := `{"model":"gpt-6.3-astra","input":"first"}`
	call := func(body string, want int) string {
		w := e.call(t, "/v1/responses", body, hdr)
		if w.Code != want {
			t.Fatalf("got %d %s", w.Code, w.Body.String())
		}
		return jsonString(jsonObject(w.Body.Bytes()), "id")
	}
	call(first, 400)
	if err := e.db.Model(&model.ModelMapping{}).Where("request_model=?", astra).Update("responses_features", model.StringList{"+local_history", "+local_frames"}).Error; err != nil {
		t.Fatal(err)
	}
	e.profile(t, 0, "cpa")
	id := call(first, 200)
	if !strings.HasPrefix(id, localPrefix) {
		t.Fatal(id)
	}
	next := `{"model":"gpt-6.3-astra","input":"second","previous_response_id":"` + id + `"}`
	call(strings.TrimSuffix(first, "}")+`,"store":false}`, 400)
	call(strings.TrimSuffix(first, "}")+`,"store":true}`, 400)
	e.g.continuations.Lock()
	conv := e.g.continuations.rows[id]
	orig := conv.key
	conv.key = orig + 1
	e.g.continuations.Unlock()
	call(next, 400)
	e.g.continuations.Lock()
	conv.key = orig
	e.g.continuations.Unlock()
	id2 := call(next, 200)
	for _, ref := range []string{id, id2} {
		e.native(t, "DELETE", "/responses/"+ref, e.key, "", "", 200)
	}
	call(next, 400)
	if hits.Load() != 2 {
		t.Fatal(hits.Load())
	}
	if FrameToolsAvailable() {
		b, err := os.ReadFile("../api/testdata/video-probe.mp4")
		if err != nil {
			t.Fatal(err)
		}
		hdr["X-YZ-Mode"] = "local_frames"
		call(strings.TrimSuffix(first, "}")+`,"yz_video":"`+base64.StdEncoding.EncodeToString(b)+`"}`, 200)
		if hits.Load() != 3 {
			t.Fatal(hits.Load())
		}
	}
}
func TestWSBridgeCorrection(t *testing.T) {
	var dials, posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			dials.Add(1)
			w.WriteHeader(405)
			return
		}
		turn := posts.Add(1)
		b, _ := io.ReadAll(r.Body)
		obj := jsonObject(b)
		if string(obj["stream"]) != "true" || obj["type"] != nil {
			t.Error(string(b))
		}
		if turn == 3 {
			w.Header().Set("Content-Type", "application/json")
			w.Write(jsonObject([]byte(reviewCompleted))["response"])
			return
		}
		w.Header().Set("Content-Type", "Text/Event-Stream")
		fmt.Fprintf(w, ": heartbeat\n\nevent: ping\n\ndata: %s\n\n", reviewCompleted)
	}))
	defer srv.Close()
	e := newE2EAccounts(t, nativeSpec(srv.URL))
	e.profile(t, 0, "cpa")
	e.nativePricing(t)
	u := e.g.Snapshot().UpstreamsFor(astra)[0]
	url := wsTestURL(t, e)
	for range 3 {
		c := wsTestDial(t, url, e.key, 101)
		wsReviewSend(t, c)
		wsReviewRead(t, c, "response.completed")
		c.CloseNow()
	}
	for _, l := range e.waitLogs(t, 3) {
		if l.CostMicros != 1164 || l.UsageStatus != model.UsageConfirmed {
			t.Fatal(l.CostMicros, l.UsageStatus)
		}
	}
	if posts.Load() != 3 || dials.Load() != 2 || u.feature(astra, "websocket") {
		t.Fatalf("posts=%d dials=%d paused=%v", posts.Load(), dials.Load(), u.paused(astra, "websocket"))
	}
	u.ObserveCapability(astra, "websocket", 0, "verified", 101)
	if !u.feature(astra, "websocket") {
		t.Fatal("not restored")
	}
	e.profile(t, 0, "cpa", "websocket")
	u = e.g.Snapshot().UpstreamsFor(astra)[0]
	for range 2 {
		if u.ObserveCapability(astra, "websocket", 0, "unknown", 405) != "manual" || !u.feature(astra, "websocket") {
			t.Fatal("manual override changed")
		}
	}
}

func TestCorrectionIsolationAndExpiry(t *testing.T) {
	u := &Upstream{Type: model.TypeText, ResponsesMode: "custom", APIKeys: []string{"one", "two"}, Mappings: map[string]string{"a": "m", "b": "m"}, Protocols: map[string]bool{model.ProtoOpenAIResponses: true}, reasoning: &reasoningCache{}}
	u.PublishReasoning(map[string]Reasoning{"m": {Features: []string{"audio", "local_history", "local_frames"}}})
	for _, f := range []string{"local_history", "local_frames"} {
		if u.feature("a", f) || u.localEnabled("a", f) {
			t.Fatal("remote declaration granted local processing")
		}
	}
	for _, code := range []int{401, 403, 404, 429, 502} {
		if u.ObserveCapability("a", "audio", 0, "unknown", code) != "" {
			t.Fatal(code)
		}
	}
	for key := range 2 {
		if u.ObserveCapability("a", "audio", key, "unsupported", 400) != "conflict" || !u.feature("a", "audio") {
			t.Fatal("cross-key suppression")
		}
	}
	if u.ObserveCapability("a", "audio", 1, "unsupported", 400) != "paused" || u.feature("a", "audio") || !u.feature("b", "audio") {
		t.Fatal("incorrect scope")
	}
	u.ObserveCapability("a", "audio", 0, "verified", 200)
	if u.feature("a", "audio") {
		t.Fatal("other key restored paused key")
	}
	u.reasoning.corrections.Load().rows.Store(observationKey{"a", "audio", 1}, observation{time.Now().Add(-16 * time.Minute), true})
	if !u.feature("a", "audio") {
		t.Fatal("expired pause persisted")
	}
}
