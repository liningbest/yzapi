package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCodexCatalogCORS(t *testing.T) {
	h := dataPlaneCORS(http.NotFoundHandler())
	for _, path := range []string{"/v1/codex/models", "/backend-api/codex/models", "/backend-api/other", "/api/admin/accounts"} {
		r := httptest.NewRequest("OPTIONS", path, nil)
		r.Header.Set("Origin", "https://client.example")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		allowed := path == "/v1/codex/models" || path == "/backend-api/codex/models"
		if (w.Code == 204 && w.Header().Get("Access-Control-Allow-Origin") == "*") != allowed {
			t.Errorf("%s got %d %v", path, w.Code, w.Header())
		}
	}
}
