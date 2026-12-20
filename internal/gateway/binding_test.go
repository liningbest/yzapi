package gateway

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"yzapi/internal/model"
)

// Keep the terminal frame blocked until the client has used the first ID.
func TestResponseBindingVisibleOnCreated(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprint(w, `{"id":"resp_visible","status":"in_progress"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_visible\",\"status\":\"in_progress\"}}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-time.After(5 * time.Second):
			t.Error("created not delivered before completion")
		}
		fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"resp_visible","status":"completed",`+nativeUsage+"}}\n\n")
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.nativePricing(t)
	srv := httptest.NewServer(http.HandlerFunc(e.g.HandleResponses))
	defer srv.Close()
	defer close(release)
	req, _ := http.NewRequest("POST", srv.URL+"/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"hello","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.Contains(line, "resp_visible") {
		t.Fatal(line, err)
	}
	e.native(t, "GET", "/responses/resp_visible", e.key, "", "", 200)
}

func TestConcurrentBindingOwnership(t *testing.T) {
	e := newE2EAccounts(t, nativeSpec("http://127.0.0.1:1"))
	const n = 48
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			row := &model.CustomTask{UserID: 1, APIKeyID: uint(i + 1), Native: true, AccountID: 1, TaskID: fmt.Sprintf("resp_%d", i), Endpoint: responsesPath, BillingState: model.TaskBillingBilled}
			if !e.g.insertSyncBinding(row) {
				t.Errorf("lost binding %d", i)
				return
			}
			var got model.CustomTask
			if err := e.db.Where("task_id=?", row.TaskID).First(&got).Error; err != nil || got.APIKeyID != row.APIKeyID {
				t.Errorf("wrong owner %d: %v", i, err)
			}
		})
	}
	wg.Wait()
}

func TestResponsesWebSocketBindsCreatedBeforeTerminal(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		_ = writeWS(ctx, c, []byte(`{"type":"response.created","response":{"id":"resp_ws_bind","status":"in_progress"}}`))
		<-release
		_ = writeWS(ctx, c, []byte(`{"type":"response.completed","response":{"id":"resp_ws_bind","status":"completed",`+nativeUsage+`}}`))
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	e.profile(t, 0, "magpie", "websocket", "storage")
	e.nativePricing(t)
	srv := httptest.NewServer(http.HandlerFunc(e.g.HandleResponsesWS))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, srv.URL+"/v1/responses", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if err := writeWS(ctx, c, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":"hello"}`)); err != nil {
		t.Fatal(err)
	}
	if _, b, err := c.Read(ctx); err != nil || !strings.Contains(string(b), "response.created") {
		t.Fatalf("created: %s %v", b, err)
	}
	var row model.CustomTask
	if err := e.db.Where("task_id = ?", "resp_ws_bind").First(&row).Error; err != nil {
		t.Fatalf("created response was not bound before terminal: %v", err)
	}
	close(release)
}
