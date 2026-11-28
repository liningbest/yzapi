package essink

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"yzapi/internal/model"
	"yzapi/internal/settings"
)

func newTestStore(t *testing.T, es settings.Elasticsearch) *settings.Store {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(model.All()...); err != nil {
		t.Fatal(err)
	}
	st, err := settings.New(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetElasticsearch(es); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestESSinkBulkItemErrorsCountedAndNoRedirect(t *testing.T) {
	// 1. HTTP 200 _bulk with item-level errors must increment Dropped and set FailingSince.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errors":true,"items":[{"index":{"status":400,"error":{"type":"mapper_parsing_exception"}}}]}`))
	}))
	defer srv.Close()

	st := newTestStore(t, settings.Elasticsearch{Enabled: true, URL: srv.URL, IndexPrefix: "yzapi"})
	s := New(st)
	s.bulk([]*Record{{RequestID: "r1", Timestamp: time.Now()}})
	stOut := s.Status()
	if stOut.Dropped != 1 || stOut.FailingSince == nil {
		t.Fatalf("expected Dropped=1 and FailingSince set on _bulk item error, got %+v", stOut)
	}
	s.Close(context.Background())

	// 2. Redirect must NOT be followed (preventing Authorization header exfiltration).
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(200)
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redir.Close()

	st2 := newTestStore(t, settings.Elasticsearch{Enabled: true, URL: redir.URL, AuthType: "apikey", APIKey: "secret", IndexPrefix: "yzapi"})
	s2 := New(st2)
	defer s2.Close(context.Background())
	if _, err := s2.Test(context.Background(), st2.Get().Elasticsearch); err == nil {
		t.Fatal("expected redirect response to fail Test")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("essink followed HTTP redirect (hits=%d)", targetHits.Load())
	}
}

func TestESSinkBulkMalformedJSONFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errors":true, truncated...`))
	}))
	defer srv.Close()

	st := newTestStore(t, settings.Elasticsearch{Enabled: true, URL: srv.URL, IndexPrefix: "yzapi"})
	s := New(st)
	defer s.Close(context.Background())
	s.bulk([]*Record{{RequestID: "r1", Timestamp: time.Now()}, {RequestID: "r2", Timestamp: time.Now()}})
	out := s.Status()
	if out.Dropped != 2 || out.FailingSince == nil || out.LastSuccess != nil {
		t.Fatalf("malformed _bulk response must count dropped=2 and mark failing, got %+v", out)
	}
}
