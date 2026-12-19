package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"yzapi/internal/model"
)

func TestReview71BridgeIsolation(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.WriteHeader(405)
			return
		}
		posts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", reviewCompleted)
	}))
	defer srv.Close()
	e := newE2EAccounts(t, nativeSpec(srv.URL))
	e.profile(t, 0, "openai")
	u := e.g.Snapshot().UpstreamsFor(astra)[0]
	var key model.APIKey
	e.db.First(&key)
	file := model.CustomTask{UserID: key.UserID, APIKeyID: key.ID, Endpoint: filesPath, TaskID: "file_xyz", AccountID: u.ID, APIKeyHash: u.APIKeyHashes[0], Native: true, RequestModel: astra, UpstreamModel: astra}
	if err := e.db.Create(&file).Error; err != nil {
		t.Fatal(err)
	}
	c := wsTestDial(t, wsTestURL(t, e), e.key, 101)
	wsReviewSend(t, c)
	wsReviewRead(t, c, "response.completed")
	if err := writeWS(t.Context(), c, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":[{"role":"user","content":[{"type":"input_file","file_id":"file_xyz"}]}]}`)); err != nil {
		t.Fatal(err)
	}
	_, b, err := c.Read(t.Context())
	if err != nil || posts.Load() != 1 || !strings.Contains(string(b), "ws_native_required") {
		t.Fatalf("posts=%d err=%v reply=%s", posts.Load(), err, b)
	}
}
func TestReview71Partial(t *testing.T) {
	for _, tc := range []struct{ usage, status string }{
		{`{"output_tokens":20}`, model.UsagePartial},
		{`{"input_tokens":0,"output_tokens":20}`, model.UsageConfirmed},
		{`{"input_tokens":20}`, model.UsagePartial},
	} {
		raw := []byte(`{"usage":` + tc.usage + `}`)
		u, ok := usageFromJSON(model.ProtoOpenAIResponses, raw)
		r := &request{attempts: []attemptRecord{{}}}
		setUsage(r, u, ok, true)
		if r.attempts[0].UsageStatus != tc.status {
			t.Errorf("%s status=%s", tc.usage, r.attempts[0].UsageStatus)
		}
	}
}

func TestReview71ChunkedBridgeLimit(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.WriteHeader(405)
			return
		}
		posts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.(http.Flusher).Flush()
		fmt.Fprintf(w, `{"status":"completed","padding":"%s"}`, strings.Repeat("a", 9<<20))
	}))
	defer srv.Close()
	e := newE2EAccounts(t, nativeSpec(srv.URL))
	e.profile(t, 0, "openai")
	c := wsTestDial(t, wsTestURL(t, e), e.key, 101)
	defer c.CloseNow()
	wsReviewSend(t, c)
	wsReviewRead(t, c, "ws_fallback_failed")
	if posts.Load() != 1 {
		t.Fatal("unexpected replay")
	}
}

func TestReview71TurnLimit(t *testing.T) {
	g := &Gateway{}
	w := httptest.NewRecorder()
	raw := []byte(`{"id":"resp_orig","status":"completed"}`)
	r := &request{w: w, localInput: make([]localMessage, 31)}
	if string(g.cacheConversation(r, raw)) != string(raw) || w.Header().Get("X-YZ-Continuation") != "limit" || len(g.continuations.rows) != 0 {
		t.Error("turn 16 must complete without retaining history")
	}
}
