package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"yzapi/internal/settings"
)

func TestConsolePublicMetadata(t *testing.T) {
	up := jsonUpstream(200, ok200)
	defer up.Close()
	e := newE2E(t, up.URL)
	for _, op := range []settings.Operation{{}, {PublicMode: true}, {PublicMode: true, ShowUpstreamInfo: true}} {
		if err := e.g.settings.SetOperation(op); err != nil {
			t.Fatal(err)
		}
		w := e.chat(t, context.Background(), false)
		if w.Code != 200 || (w.Header().Get("X-Upstream-Account") != "") == op.PublicMode || (w.Header().Get("X-Upstream-Model") != "") == op.HideUpstream() || (w.Header().Get("X-Upstream-Protocol") != "") == op.HideUpstream() {
			t.Fatal(w.Code, w.Header())
		}
		for _, path := range []string{"/v1/models", "/v1/models/m"} {
			r := httptest.NewRequest("GET", path, nil)
			r.Header.Set("Authorization", "Bearer "+e.key)
			w := httptest.NewRecorder()
			if path == "/v1/models" {
				e.g.HandleModels(w, r)
			} else {
				e.g.HandleModel(w, r)
			}
			if w.Code != 200 || strings.Contains(w.Body.String(), `"owned_by":"yzapi"`) != op.HideUpstream() {
				t.Fatal(path, w.Code, w.Body.String())
			}
		}
	}
}

func TestConsoleUpstreamRejection(t *testing.T) {
	const raw = `{"error":{"message":"internal-secret-model at vendor-xyz (org-SECRETORG)","code":"bad_param","type":"invalid_request_error","param":"input[0].content","details":"SECRETORG"},"debug":"SECRETORG","usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`
	up := jsonUpstream(400, raw)
	defer up.Close()
	for _, op := range []settings.Operation{{}, {PublicMode: true}, {PublicMode: true, ShowUpstreamInfo: true}} {
		e := newE2E(t, up.URL)
		if err := e.g.settings.SetOperation(op); err != nil {
			t.Fatal(err)
		}
		basic := e.g.settings.Get().Basic
		basic.ProtocolConversion = true
		if err := e.g.settings.SetBasic(basic); err != nil {
			t.Fatal(err)
		}
		check := func(w *httptest.ResponseRecorder) {
			t.Helper()
			body := w.Body.String()
			if w.Code != 400 || strings.Contains(body, "SECRETORG") || strings.Contains(body, "vendor-xyz") || !strings.Contains(body, `"param":"input[0].content"`) || !strings.Contains(body, `"code":"bad_param"`) || !strings.Contains(body, `"type":"invalid_request_error"`) {
				t.Errorf("public rejection %d %s", w.Code, body)
			}
		}
		w := e.chat(t, context.Background(), false)
		if !op.PublicMode {
			if w.Body.String() != raw {
				t.Fatal("team response was changed", w.Body)
			}
			continue
		}
		check(w)
		l, _ := e.callLog(t)
		if l.TotalTokens != 12 || !strings.Contains(l.Error, "SECRETORG") {
			t.Errorf("lost error accounting or diagnostics: %d %s", l.TotalTokens, l.Error)
		}
		check(e.call(t, "/v1/responses", `{"model":"m","input":"hello"}`, nil))
	}
}

func TestConsolePublicTransportFailure(t *testing.T) {
	up := jsonUpstream(200, ok200)
	up.Close()
	for _, show := range []bool{false, true} {
		e := newE2E(t, up.URL)
		if err := e.g.settings.SetOperation(settings.Operation{PublicMode: true, ShowUpstreamInfo: show}); err != nil {
			t.Fatal(err)
		}
		w := e.chat(t, context.Background(), false)
		if w.Code < 500 || strings.Contains(w.Body.String(), "dial tcp") || strings.Contains(w.Body.String(), "Post ") {
			t.Errorf("show=%v %s", show, w.Body)
		}
	}
}

func TestConsolePublicResourceErrors(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" {
			io.WriteString(w, `{"id":"file-123","purpose":"user_data","object":"file","filename":"example.txt"}`)
			return
		}
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"secret","code":"org-SECRET","type":"secret data","param":"https://secret.example"}}`)
	}))
	defer up.Close()
	e := newE2EAccounts(t, nativeSpec(up.URL))
	if err := e.g.settings.SetOperation(settings.Operation{PublicMode: true}); err != nil {
		t.Fatal(err)
	}
	form, ct := buildForm(t, map[string]string{"purpose": "user_data"}, map[string][]formFile{"file": {{"example.txt", "text/plain", []byte("example")}}})
	e.native(t, "POST", filesPath, e.key, form.String(), ct, 200)
	for _, path := range []string{"/files/file-123", "/files/file-123/content"} {
		w := e.native(t, "GET", path, e.key, "", "", 400)
		if strings.Contains(strings.ToLower(w.Body.String()), "secret") || !strings.Contains(w.Body.String(), "upstream_rejected") {
			t.Fatal(path, w.Body)
		}
	}
}
