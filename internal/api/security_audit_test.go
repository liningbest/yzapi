package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
	"yzapi/internal/settings"
)

func TestMustChangePasswordEnforcedServerSide(t *testing.T) {
	s := auditServer(t)
	r := gin.New()
	s.Register(r)

	h, _ := crypto.HashPassword("TempPass123!")
	u := &model.User{Username: "tempuser", PasswordHash: h, Role: model.RoleAdmin, Enabled: true, MustChangePassword: true}
	if err := s.db.Create(u).Error; err != nil {
		t.Fatal(err)
	}
	tok, err := s.auth.issue(u)
	if err != nil {
		t.Fatal(err)
	}

	req := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}

	// /api/auth/me stays reachable
	if w := req("GET", "/api/auth/me", ""); w.Code != 200 {
		t.Fatalf("/api/auth/me should succeed for must_change_password user, got %d %s", w.Code, w.Body.String())
	}
	// /api/admin/* and /api/user/* must be rejected with 403 must_change_password
	for _, p := range []string{"/api/admin/users", "/api/user/keys"} {
		w := req("GET", p, "")
		if w.Code != 403 || !strings.Contains(w.Body.String(), "must_change_password") {
			t.Fatalf("%s should return 403 must_change_password, got %d %s", p, w.Code, w.Body.String())
		}
	}
	// Changing password clears must_change_password and returns a valid new token
	w := req("POST", "/api/auth/change-password", `{"old_password":"TempPass123!","new_password":"NewStrongPass123!"}`)
	if w.Code != 200 {
		t.Fatalf("change-password failed: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	tok = resp.Token
	if w := req("GET", "/api/admin/users", ""); w.Code != 200 {
		t.Fatalf("after password change, /api/admin/users should succeed, got %d %s", w.Code, w.Body.String())
	}
}

func TestUsageCustomTimeRangeRejected(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "range-admin")

	call := func(q string) int {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/user/usage?"+q, nil)
		c.Set(ctxUser, admin)
		s.userUsage(c)
		return w.Code
	}

	// Huge span (0001 -> 9999) must be rejected with 400 instead of allocating millions of buckets
	if code := call("range=custom&from=0001-01-01T00:00:00Z&to=9999-12-31T00:00:00Z"); code != 400 {
		t.Fatalf("huge custom span should return 400, got %d", code)
	}
	// Inverted range must return 400
	now := time.Now().UTC()
	if code := call("range=custom&from=" + url.QueryEscape(now.Format(time.RFC3339)) + "&to=" + url.QueryEscape(now.Add(-time.Hour).Format(time.RFC3339))); code != 400 {
		t.Fatalf("inverted custom range should return 400, got %d", code)
	}
	// Valid 7d custom range succeeds
	if code := call("range=custom&from=" + url.QueryEscape(now.Add(-24*time.Hour).Format(time.RFC3339)) + "&to=" + url.QueryEscape(now.Format(time.RFC3339))); code != 200 {
		t.Fatalf("valid custom range should return 200, got %d", code)
	}
}

func TestConfigSnapshotMasksElasticsearchSecretsAndEncryptsAtRest(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "es-snap-admin")

	esIn := settings.Elasticsearch{
		Enabled:       true,
		URL:           "http://127.0.0.1:9200",
		AuthType:      "basic",
		APIKey:        "es-super-secret-apikey",
		Username:      "elastic",
		Password:      "es-super-secret-password",
		IndexPrefix:   "yzapi",
		RequestKB:     64,
		ResponseKB:    64,
		RetentionDays: 30,
	}
	if w := auditCall(s.putElasticsearch, admin, 0, esIn); w.Code != 200 {
		t.Fatalf("putElasticsearch: %d %s", w.Code, w.Body.String())
	}

	// Database row must store encrypted secrets, never plaintext
	var row model.Setting
	if err := s.db.Where("key = ?", "elasticsearch").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row.Value, "es-super-secret-apikey") || strings.Contains(row.Value, "es-super-secret-password") {
		t.Fatalf("elasticsearch secrets stored in plaintext: %s", row.Value)
	}
	// In-memory store transparently decrypts for essink
	if got := s.st.Get().Elasticsearch; got.APIKey != "es-super-secret-apikey" || got.Password != "es-super-secret-password" {
		t.Fatalf("in-memory decrypted ES settings mismatch: %+v", got)
	}

	// Snapshot detail API must mask ES secrets
	if err := s.snapshotConfig(admin.Username, "manual"); err != nil {
		t.Fatal(err)
	}
	var snap model.ConfigSnapshot
	s.db.Order("id DESC").First(&snap)
	w := auditCall(s.getConfigSnapshot, admin, snap.ID, nil)
	if w.Code != 200 {
		t.Fatalf("getConfigSnapshot: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "es-super-secret-apikey") || strings.Contains(body, "es-super-secret-password") || strings.Contains(body, "enc:") {
		t.Fatalf("snapshot detail leaked ES secret or ciphertext: %s", body)
	}
}

func TestProbeAndDiscoverRejectURLSwapWithStoredSecret(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "ssrf-admin")

	enc, _ := s.cipher.Encrypt("sk-stored-secret")
	acc := model.Account{
		Name: "stored-acc", Provider: "custom", Type: model.TypeText,
		BaseURL: "http://127.0.0.1:19999/v1", APIKeyEnc: enc,
		Protocols: model.StringList{model.ProtoOpenAIChat}, Enabled: true,
		Mappings: []model.ModelMapping{{RequestModel: "m1", UpstreamModel: "m1"}},
	}
	s.db.Create(&acc)

	// discoverModels with different base_url + stored key must be rejected
	w := auditCall(s.discoverModels, admin, 0, map[string]any{
		"provider": "custom", "base_url": "http://attacker.example/v1", "api_key": "", "account_id": acc.ID,
	})
	if w.Code != 400 {
		t.Fatalf("discoverModels with changed base_url must return 400, got %d %s", w.Code, w.Body.String())
	}

	// testAccount with different base_url + stored key must be rejected
	w = auditCall(s.testAccount, admin, 0, map[string]any{
		"name": "stored-acc", "provider": "custom", "type": "text",
		"base_url": "http://attacker.example/v1", "api_key": "******", "account_id": acc.ID,
		"protocols": []string{model.ProtoOpenAIChat},
		"mappings":  []map[string]string{{"request_model": "m1", "upstream_model": "m1"}},
	})
	if w.Code != 400 {
		t.Fatalf("testAccount with changed base_url must return 400, got %d %s", w.Code, w.Body.String())
	}

	// testElasticsearch with masked credential and changed URL must be rejected
	_ = s.st.SetElasticsearch(settings.Elasticsearch{Enabled: true, URL: "http://127.0.0.1:9200", AuthType: "apikey", APIKey: "secret", IndexPrefix: "yzapi"})
	w = auditCall(s.testElasticsearch, admin, 0, settings.Elasticsearch{
		Enabled: true, URL: "http://attacker.example:9200", AuthType: "apikey", APIKey: masked, IndexPrefix: "yzapi",
	})
	if w.Code != 400 {
		t.Fatalf("testElasticsearch with changed URL must return 400, got %d %s", w.Code, w.Body.String())
	}
}

func TestAutoSnapshotDiscards4xxWithoutEvictingHistory(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "snap-4xx-admin")
	r := gin.New()
	r.POST("/api/admin/prices", func(c *gin.Context) { c.Set(ctxUser, admin); c.Next() }, s.autoSnapshot(), func(c *gin.Context) {
		badRequest(c, "invalid")
	})

	var before int64
	s.db.Model(&model.ConfigSnapshot{}).Count(&before)
	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/admin/prices", bytes.NewReader([]byte(`{}`)))
		r.ServeHTTP(w, req)
		if w.Code != 400 {
			t.Fatalf("expected 400, got %d", w.Code)
		}
	}
	var after int64
	s.db.Model(&model.ConfigSnapshot{}).Count(&after)
	if after != before {
		t.Fatalf("4xx requests should not leave snapshots behind: before=%d after=%d", before, after)
	}
}

func TestLoginRateLimitPerIP(t *testing.T) {
	s := auditServer(t)
	hit429 := false
	for i := 0; i < loginRateLimit+3; i++ {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"nobody","password":"bad"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.RemoteAddr = "203.0.113.10:12345"
		s.login(c)
		if w.Code == 429 {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatal("expected login flood from single IP to hit 429 rate_limited")
	}
}

func TestUpdateAccountURLChangeRequiresAPIKeyEvenWithSkipTest(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "url-change-admin")
	enc, _ := s.cipher.Encrypt("sk-original")
	acc := model.Account{
		Name: "orig-acc", Provider: "custom", Type: model.TypeText,
		BaseURL: "http://127.0.0.1:19991/v1", APIKeyEnc: enc,
		Protocols: model.StringList{model.ProtoOpenAIChat}, Enabled: true,
		Mappings: []model.ModelMapping{{RequestModel: "m1", UpstreamModel: "m1"}},
	}
	s.db.Create(&acc)

	// Changing base_url with masked key and skip_test=true must still be rejected.
	w := auditCall(s.updateAccount, admin, acc.ID, map[string]any{
		"name": "orig-acc", "provider": "custom", "type": "text",
		"base_url": "http://127.0.0.1:19992/v1", "api_key": "******",
		"protocols": []string{model.ProtoOpenAIChat},
		"mappings":  []map[string]string{{"request_model": "m1", "upstream_model": "m1"}},
		"skip_test": true,
	})
	if w.Code != 400 {
		t.Fatalf("changing base_url with skip_test=true and masked key must return 400, got %d %s", w.Code, w.Body.String())
	}
	// Providing a key explicitly succeeds.
	w2 := auditCall(s.updateAccount, admin, acc.ID, map[string]any{
		"name": "orig-acc", "provider": "custom", "type": "text",
		"base_url": "http://127.0.0.1:19992/v1", "api_key": "sk-new-confirmed",
		"protocols": []string{model.ProtoOpenAIChat},
		"mappings":  []map[string]string{{"request_model": "m1", "upstream_model": "m1"}},
		"skip_test": true,
	})
	if w2.Code != 200 {
		t.Fatalf("changing base_url with explicit api_key should return 200, got %d %s", w2.Code, w2.Body.String())
	}
}

func TestElasticsearchLegacyPlaintextMigratedAndRestoredEncrypted(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "es-migrate-admin")

	// 1. Seed a legacy plaintext DB row directly, then invoke SetCipher -> must encrypt in place.
	plainJSON := `{"enabled":true,"url":"http://127.0.0.1:9200","auth_type":"basic","api_key":"legacy-api-key","username":"u","password":"legacy-password","index_prefix":"yzapi"}`
	if err := s.db.Save(&model.Setting{Key: "elasticsearch", Value: plainJSON, UpdatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.st.SetCipher(s.cipher); err != nil {
		t.Fatal(err)
	}
	var row model.Setting
	s.db.Where("key = ?", "elasticsearch").First(&row)
	if strings.Contains(row.Value, "legacy-api-key") || strings.Contains(row.Value, "legacy-password") || !strings.Contains(row.Value, "enc:") {
		t.Fatalf("legacy plaintext ES row was not encrypted on SetCipher: %s", row.Value)
	}
	if got := s.st.Get().Elasticsearch; got.APIKey != "legacy-api-key" || got.Password != "legacy-password" {
		t.Fatalf("in-memory ES decryption failed after migration: %+v", got)
	}

	// 2. Build a legacy snapshot containing plaintext ES settings and restore it -> DB row must be encrypted.
	p := configPayload{
		Version:  configPayloadVersion,
		Settings: map[string]string{"elasticsearch": plainJSON},
	}
	sealed, err := sealPayload(&p)
	if err != nil {
		t.Fatal(err)
	}
	snap := model.ConfigSnapshot{Actor: admin.Username, Reason: "legacy-plain", Data: model.JSON(sealed), CreatedAt: time.Now()}
	s.db.Create(&snap)

	// 2a. Startup snapshot secret migration encrypts existing plaintext snapshot in place with valid checksum.
	if err := migrateConfigSnapshotSecrets(s.db, s.cipher); err != nil {
		t.Fatal(err)
	}
	var migratedSnap model.ConfigSnapshot
	s.db.First(&migratedSnap, snap.ID)
	if strings.Contains(string(migratedSnap.Data), "legacy-api-key") || strings.Contains(string(migratedSnap.Data), "legacy-password") {
		t.Fatalf("historical snapshot still contains plaintext ES secrets after migration: %s", string(migratedSnap.Data))
	}
	if _, err := openPayload([]byte(migratedSnap.Data)); err != nil {
		t.Fatalf("migrated historical snapshot checksum invalid: %v", err)
	}

	// 2b. Restoring an unmigrated legacy plaintext snapshot also writes encrypted secrets to DB.
	snap2 := model.ConfigSnapshot{Actor: admin.Username, Reason: "legacy-plain-2", Data: model.JSON(sealed), CreatedAt: time.Now()}
	s.db.Create(&snap2)
	w := auditCall(s.restoreConfigSnapshot, admin, snap2.ID, map[string]any{})
	if w.Code != 200 {
		t.Fatalf("restore legacy snapshot failed: %d %s", w.Code, w.Body.String())
	}
	s.db.Where("key = ?", "elasticsearch").First(&row)
	if strings.Contains(row.Value, "legacy-api-key") || strings.Contains(row.Value, "legacy-password") || !strings.Contains(row.Value, "enc:") {
		t.Fatalf("restoring legacy snapshot wrote plaintext ES secrets back to DB: %s", row.Value)
	}
	if got := s.st.Get().Elasticsearch; got.APIKey != "legacy-api-key" || got.Password != "legacy-password" {
		t.Fatalf("in-memory ES settings wrong after legacy restore: %+v", got)
	}
}

func TestPutElasticsearchRejectsMaskedReuseFromEmptyOrChangedURL(t *testing.T) {
	s := auditServer(t)
	admin := auditUser(s, "es-empty-url-admin")

	// Case 1: legacy config with empty URL and stored secrets -> setting a new URL with "******" must be rejected.
	if err := s.st.SetElasticsearch(settings.Elasticsearch{Enabled: false, URL: "", AuthType: "apikey", APIKey: "secret-key", Password: "secret-pw", IndexPrefix: "yzapi"}); err != nil {
		t.Fatal(err)
	}
	w := auditCall(s.putElasticsearch, admin, 0, settings.Elasticsearch{
		Enabled: true, URL: "http://attacker.example:9200", AuthType: "apikey", APIKey: masked, IndexPrefix: "yzapi",
	})
	if w.Code != 400 {
		t.Fatalf("setting URL from empty with masked APIKey must return 400, got %d %s", w.Code, w.Body.String())
	}

	// Case 2: configured URL -> clearing URL to "" while keeping "******" must also be rejected (prevents two-step pivot).
	if err := s.st.SetElasticsearch(settings.Elasticsearch{Enabled: true, URL: "http://127.0.0.1:9200", AuthType: "basic", Username: "u", Password: "secret-pw", IndexPrefix: "yzapi"}); err != nil {
		t.Fatal(err)
	}
	w2 := auditCall(s.putElasticsearch, admin, 0, settings.Elasticsearch{
		Enabled: false, URL: "", AuthType: "basic", Username: "u", Password: masked, IndexPrefix: "yzapi",
	})
	if w2.Code != 400 {
		t.Fatalf("clearing URL while reusing masked password must return 400, got %d %s", w2.Code, w2.Body.String())
	}
}

func TestLoginTrustedProxyBoundary(t *testing.T) {
	// Direct deployment (SetTrustedProxies(nil)): spoofed X-Forwarded-For must be ignored.
	sDirect := auditServer(t)
	rDirect := gin.New()
	_ = rDirect.SetTrustedProxies(nil)
	sDirect.Register(rDirect)

	hit429 := false
	for i := 0; i < loginRateLimit+3; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"nobody","password":"bad"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "198.51.100."+string(rune('1'+i%9))) // spoofed rotating IP
		req.RemoteAddr = "203.0.113.55:4444"
		rDirect.ServeHTTP(w, req)
		if w.Code == 429 {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatal("direct deployment must ignore spoofed X-Forwarded-For and rate-limit by RemoteAddr")
	}

	// Reverse-proxy deployment (SetTrustedProxies([]string{"127.0.0.1"})): X-Forwarded-For from 127.0.0.1 separates clients.
	sProxy := auditServer(t)
	rProxy := gin.New()
	_ = rProxy.SetTrustedProxies([]string{"127.0.0.1"})
	sProxy.Register(rProxy)

	for i := 0; i < loginRateLimit+3; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"nobody","password":"bad"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "198.51.100."+string(rune('0'+i/10))+string(rune('0'+i%10)))
		req.RemoteAddr = "127.0.0.1:4444"
		rProxy.ServeHTTP(w, req)
		if w.Code == 429 {
			t.Fatalf("distinct client IPs behind trusted proxy should not share rate limit (hit 429 at i=%d)", i)
		}
	}
}
