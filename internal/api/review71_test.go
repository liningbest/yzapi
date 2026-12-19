package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"
	"yzapi/internal/model"
)

func TestReview71KeyPool(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "poolreview")
	w := auditCall(s.createAccount, admin, 0, map[string]any{"name": "pool", "provider": "custom", "type": "text", "protocols": []string{model.ProtoOpenAIResponses}, "base_url": "http://127.0.0.1:1", "skip_test": true, "api_key": "first", "extra_api_keys": []string{"second", "third"}, "mappings": []mappingIn{{RequestModel: "m", UpstreamModel: "actual"}}})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var a model.Account
	s.db.Preload("Mappings").First(&a)
	if a.APIKeysEnc == "" {
		t.Fatal("missing fixture")
	}
	target := capabilityTarget{MappingID: a.Mappings[0].ID}
	_, _, rev, err := target.load(s.db, a.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	target.Revision = rev
	s.db.Model(&a).UpdateColumn("enabled", !a.Enabled)
	if _, _, _, err := target.load(s.db, a.ID, false); err == nil {
		t.Error("revision accepted after enabled toggled without timestamp change")
	}
	s.db.Model(&a).UpdateColumn("enabled", true)
	if err := s.snapshotConfig(admin.Username, "pool"); err != nil {
		t.Fatal(err)
	}
	var snap model.ConfigSnapshot
	s.db.Last(&snap)
	if w := auditCall(s.getConfigSnapshot, admin, snap.ID, nil); strings.Contains(w.Body.String(), a.APIKeysEnc) {
		t.Fatal("credential in summary")
	}
	s.db.Model(&model.Account{}).Where("id=?", a.ID).Update("api_keys_enc", "")
	if w := auditCall(s.restoreConfigSnapshot, admin, snap.ID, nil); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if n := len(s.gw.Snapshot().Accounts[a.ID].APIKeys); n != 3 {
		t.Fatalf("restored %d keys", n)
	}

	// A v2 snapshot has no extra-key field. Never transfer current
	// credentials to a different upstream when restoring such snapshots.
	payload, err := openPayload([]byte(snap.Data))
	if err != nil {
		t.Fatal(err)
	}
	payload.Version = 2
	payload.Accounts[0].APIKeysEnc = ""
	old, err := sealPayload(payload)
	if err != nil {
		t.Fatal(err)
	}
	legacy := model.ConfigSnapshot{Data: model.JSON(old)}
	if err = s.db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{3, 1} {
		if n == 1 {
			if err = s.db.Model(&model.Account{}).Where("id=?", a.ID).UpdateColumn("base_url", "http://127.0.0.1:2").Error; err != nil {
				t.Fatal(err)
			}
		}
		w := auditCall(s.restoreConfigSnapshot, admin, legacy.ID, nil)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"legacy_key_pools":["pool"]`) || len(s.gw.Snapshot().Accounts[a.ID].APIKeys) != n {
			t.Fatalf("want %d keys, restore %d %s", n, w.Code, w.Body.String())
		}
	}
}

func TestReview71Evidence(t *testing.T) {
	s := auditServer(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}`))
	}))
	defer srv.Close()
	p := capabilityProbe{s: s, ctx: context.Background(), base: srv.URL, kind: "codex_persistent"}
	if v := p.checkEffort(model.ProtoOpenAIResponses, "high"); v.Status != "unknown" || !v.OutputLimit {
		t.Errorf("truncation: %+v", v)
	}
	if v := p.failure(400, []byte(`{"error":{"code":"unsupported_value","param":"reasoning.effort","message":"Unsupported value: 'disabled'"}}`)); v.Status != "unsupported" {
		t.Errorf("explicit rejection: %+v", v)
	}
	if v := p.failure(400, []byte(`{"error":{"code":"unsupported_value","param":"reasoning.effort","message":"Use 'disabled' instead"}}`)); v.Status != "unknown" {
		t.Errorf("ambiguous: %+v", v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.ctx = ctx
	k := probeScope{kind: "effort/openai-responses/high"}
	s.checks.record(k, 0, 1, verified())
	stamp := s.checks.results[k][0]
	s.checks.record(k, 0, 1, unconfirmed("timeout"))
	if !s.checks.verified(k, 1) || s.checks.results[k][0] != stamp {
		t.Fatal("effort timeout changed original verification")
	}
	v := p.checkEffort(model.ProtoOpenAIResponses, "high")
	s.checks.record(k, 0, 1, v)
	if !s.checks.verified(k, 1) || v.Reason != "cancelled" {
		t.Errorf("cancelled: %+v", v)
	}
	for _, tc := range []struct {
		msg, level string
		want       bool
	}{
		{"Input should be 'low', 'medium', 'high' or 'max'", "probe_123", true},
		{"Input should be 'low' or 'max' for this request", "medium", false},
		{"Input should be 'low' or 'medium'", "medium", false},
		{"Input should be 'low' or 'medium'", "high", true},
	} {
		if effortRejected(400, []byte(`{"error":{"type":"invalid_request_error","message":"output_config.effort: `+tc.msg+`"}}`), "output_config.effort", tc.level) != tc.want {
			t.Errorf("enumeration: %s (%s)", tc.msg, tc.level)
		}
	}
}

func TestReview71LocalProtocol(t *testing.T) {
	for _, proto := range []string{model.ProtoCustomJSON, model.ProtoOpenAIChat, model.ProtoOpenAIResponses} {
		m := mappingIn{RequestModel: "demo", ResponsesFeatures: []string{"+local_history", "+local_frames"}}
		if (m.validateMapping(nil, model.TypeText, []string{proto}) == "") != (proto == model.ProtoOpenAIResponses) {
			t.Errorf("local mode on %s", proto)
		}
	}
}

// A concurrent writer must not invalidate the live credential read between
// SELECT and the first write of a SQLite WAL restore transaction.
func TestRestoreSnapshotConcurrentWriter(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "restorewriter")
	if err := s.snapshotConfig(admin.Username, "concurrent"); err != nil {
		t.Fatal(err)
	}
	var snap model.ConfigSnapshot
	if err := s.db.Last(&snap).Error; err != nil {
		t.Fatal(err)
	}
	raw, err := s.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = raw.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	if _, err = raw.Exec("CREATE TABLE writer_marker (n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(3)
	ctx := context.Background()
	writer, err := raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err = writer.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	var ran atomic.Bool
	if err = s.db.Callback().Query().After("gorm:query").Register("test:concurrent_write", func(tx *gorm.DB) {
		if _, ok := tx.Statement.ConnPool.(*sql.Tx); !ok || tx.Statement.Table != "accounts" || ran.Swap(true) {
			return
		}
		_, e := writer.ExecContext(ctx, "INSERT INTO writer_marker VALUES (1)")
		if e != nil && !strings.Contains(e.Error(), "locked") && !strings.Contains(e.Error(), "busy") {
			t.Error(e)
		}
	}); err != nil {
		t.Fatal(err)
	}
	w := auditCall(s.restoreConfigSnapshot, admin, snap.ID, nil)
	if !ran.Load() || w.Code != 200 {
		t.Fatalf("concurrent writer ran=%v, restore=%d %s", ran.Load(), w.Code, w.Body.String())
	}
	if _, err = writer.ExecContext(ctx, "INSERT INTO writer_marker VALUES (2)"); err != nil {
		t.Fatal(err)
	}
}
