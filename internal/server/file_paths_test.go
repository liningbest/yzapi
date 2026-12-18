package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFilesAliases(t *testing.T) {
	for path, want := range map[string]string{"/files": "/v1/files", "/v1/files/": "/v1/files", "/v1/v1/files/name/content": "/v1/files/name/content", "/files/file-1/": "/v1/files/file-1", "/files/../../x": "/files/../../x", "/v1/files/custom/add": "/v1/files/custom/add", "/v1/files2": "/v1/files2", "/api/admin/files": "/api/admin/files"} {
		h := dataPlaneCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path != want || r.URL.RawQuery != "limit=2" || string(body) != "multipart" || r.Method != "POST" {
				t.Errorf("%s mapped to %v", path, r.URL)
			}
		}))
		r := httptest.NewRequest("POST", path+"?limit=2", strings.NewReader("multipart"))
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
}
