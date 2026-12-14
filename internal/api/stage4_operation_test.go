package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"yzapi/internal/config"
	"yzapi/internal/crypto"
	"yzapi/internal/gateway"
	"yzapi/internal/logstore"
	"yzapi/internal/model"
	"yzapi/internal/settings"
)

type stage4Env struct {
	r          *gin.Engine
	srv        *Server
	gw         *gateway.Gateway
	db         *gorm.DB
	adminToken string
}

func newStage4Env(t *testing.T) *stage4Env {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open("file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Discard})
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
	cipher, err := crypto.NewCipher([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	logs, err := logstore.New(db, t.TempDir(), func() int { return 30 })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logs.Close(t.Context()) })

	grp := model.UserGroup{Name: "default", IsDefault: true, Enabled: true}
	db.Create(&grp)
	pwHash, _ := crypto.HashPassword("AdminPass123!")
	admin := model.User{Username: "admin", PasswordHash: pwHash, Role: model.RoleAdmin, GroupID: grp.ID, Enabled: true}
	db.Create(&admin)

	cfg := &config.Config{DataDir: t.TempDir()}
	gw, err := gateway.New(cfg, db, cipher, st, logs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gw.Close)

	srv, err := New(cfg, db, gw, st, cipher, Engines{Logs: logs}, "test")
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	srv.Register(r)
	tok, err := srv.auth.issue(&admin)
	if err != nil {
		t.Fatal(err)
	}
	return &stage4Env{r: r, srv: srv, gw: gw, db: db, adminToken: tok}
}

func (e *stage4Env) req(method, path, token string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	r := httptest.NewRequest(method, path, &buf)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, r)
	return w
}

func TestStage4_RegistrationBlacklistInviteAndRedeem(t *testing.T) {
	e := newStage4Env(t)

	// Enable public mode, registration, invite codes, balance, and Gmail blacklist.
	w := e.req("PUT", "/api/admin/settings/operation", e.adminToken, map[string]any{
		"public_mode":            true,
		"allow_registration":     true,
		"require_invite_code":    true,
		"balance_enabled":        true,
		"initial_balance_micros": 0,
		"email_blacklist":        "abuser@gmail.com\n@tempmail.org",
	})
	if w.Code != 200 {
		t.Fatalf("put operation failed: %d %s", w.Code, w.Body.String())
	}

	// Create invite code with max_uses=1.
	wInv := e.req("POST", "/api/admin/invite-codes", e.adminToken, map[string]any{"code": "VIP2026", "max_uses": 1})
	if wInv.Code != 200 {
		t.Fatalf("create invite failed: %d %s", wInv.Code, wInv.Body.String())
	}

	// Gmail dot + plus alias must be blocked by email_blacklist!
	wBlock := e.req("POST", "/api/auth/register", "", map[string]any{
		"username": "spammer1", "email": "a.b.u.s.e.r+tag@gmail.com", "password": "Password123", "invite_code": "VIP2026",
	})
	if wBlock.Code != 403 || !strings.Contains(wBlock.Body.String(), "email_blocked") {
		t.Fatalf("expected Gmail alias blocked, got %d %s", wBlock.Code, wBlock.Body.String())
	}

	// Valid registration with invite code succeeds.
	wReg := e.req("POST", "/api/auth/register", "", map[string]any{
		"username": "alice", "email": "alice@example.com", "password": "Password123", "invite_code": "VIP2026",
	})
	if wReg.Code != 200 {
		t.Fatalf("register failed: %d %s", wReg.Code, wReg.Body.String())
	}
	var regResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(wReg.Body.Bytes(), &regResp)

	// Reusing exhausted invite code fails.
	wReg2 := e.req("POST", "/api/auth/register", "", map[string]any{
		"username": "bob", "email": "bob@example.com", "password": "Password123", "invite_code": "VIP2026",
	})
	if wReg2.Code != 400 {
		t.Fatalf("expected exhausted invite code rejected, got %d %s", wReg2.Code, wReg2.Body.String())
	}

	// Admin creates redemption code for 10.0 CNY; Alice redeems it once, second attempt rejected.
	wRC := e.req("POST", "/api/admin/redemption-codes", e.adminToken, map[string]any{"count": 1, "amount": 10.0, "max_uses": 2})
	if wRC.Code != 200 {
		t.Fatalf("create redemption code failed: %d %s", wRC.Code, wRC.Body.String())
	}
	var rcResp struct {
		Codes []string `json:"codes"`
	}
	_ = json.Unmarshal(wRC.Body.Bytes(), &rcResp)
	code := rcResp.Codes[0]

	wRedeem := e.req("POST", "/api/user/redeem", regResp.Token, map[string]any{"code": code})
	if wRedeem.Code != 200 {
		t.Fatalf("redeem failed: %d %s", wRedeem.Code, wRedeem.Body.String())
	}
	wRedeemDup := e.req("POST", "/api/user/redeem", regResp.Token, map[string]any{"code": code})
	if wRedeemDup.Code != 400 {
		t.Fatalf("expected duplicate user redemption rejected, got %d %s", wRedeemDup.Code, wRedeemDup.Body.String())
	}

	// Verify Alice's live balance is > 0.
	wBal := e.req("GET", "/api/user/balance", regResp.Token, nil)
	if wBal.Code != 200 || !strings.Contains(wBal.Body.String(), `"balance":10`) {
		t.Fatalf("expected balance 10, got %d %s", wBal.Code, wBal.Body.String())
	}
}

func TestStage4_ReadOnlyAdminAndTOTPAndOAuth(t *testing.T) {
	e := newStage4Env(t)

	// 1. Read-only admin can GET admin routes, blocked on POST/PUT/DELETE.
	wCreateRO := e.req("POST", "/api/admin/users", e.adminToken, map[string]any{
		"username": "auditor", "password": "Password123", "role": model.RoleReadOnlyAdmin,
	})
	if wCreateRO.Code != 200 {
		t.Fatalf("create readonly_admin failed: %d %s", wCreateRO.Code, wCreateRO.Body.String())
	}
	var roUser model.User
	e.db.Where("username = ?", "auditor").First(&roUser)
	e.db.Model(&roUser).Update("must_change_password", false)
	roTok, _ := e.srv.auth.issue(&roUser)

	if w := e.req("GET", "/api/admin/users", roTok, nil); w.Code != 200 {
		t.Fatalf("readonly_admin GET should succeed, got %d %s", w.Code, w.Body.String())
	}
	if w := e.req("POST", "/api/admin/invite-codes", roTok, map[string]any{"code": "NOPE"}); w.Code != 403 || !strings.Contains(w.Body.String(), "read_only_admin") {
		t.Fatalf("readonly_admin POST should be 403 read_only_admin, got %d %s", w.Code, w.Body.String())
	}

	// 2. TOTP MFA flow on admin.
	wSetup := e.req("POST", "/api/auth/totp/setup", e.adminToken, nil)
	if wSetup.Code != 200 {
		t.Fatalf("totp setup failed: %d %s", wSetup.Code, wSetup.Body.String())
	}
	var setupResp struct {
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(wSetup.Body.Bytes(), &setupResp)
	code, ok := totpCodeAt(setupResp.Secret, time.Now())
	if !ok {
		t.Fatal("totpCodeAt failed")
	}
	if w := e.req("POST", "/api/auth/totp/enable", e.adminToken, map[string]any{"code": code}); w.Code != 200 {
		t.Fatalf("totp enable failed: %d %s", w.Code, w.Body.String())
	}
	// Login without totp_code -> 401 totp_required.
	if w := e.req("POST", "/api/auth/login", "", map[string]any{"username": "admin", "password": "AdminPass123!"}); w.Code != 401 || !strings.Contains(w.Body.String(), "totp_required") {
		t.Fatalf("expected 401 totp_required, got %d %s", w.Code, w.Body.String())
	}
	// Login with valid totp_code -> 200.
	if w := e.req("POST", "/api/auth/login", "", map[string]any{"username": "admin", "password": "AdminPass123!", "totp_code": code}); w.Code != 200 {
		t.Fatalf("expected 200 login with totp, got %d %s", w.Code, w.Body.String())
	}

	// 3. Generic OAuth2 / OIDC flow.
	oauthMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"mock-access-token"}`))
		case "/userinfo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sub":"gh-999","login":"octocat","email":"octo@example.com"}`))
		}
	}))
	defer oauthMock.Close()

	wOp := e.req("PUT", "/api/admin/settings/operation", e.adminToken, map[string]any{
		"public_mode":         true,
		"allow_registration":  true,
		"oauth_enabled":       true,
		"oauth_provider_name": "GitHub",
		"oauth_client_id":     "cid",
		"oauth_client_secret": "csec",
		"oauth_auth_url":      oauthMock.URL + "/authorize",
		"oauth_token_url":     oauthMock.URL + "/token",
		"oauth_userinfo_url":  oauthMock.URL + "/userinfo",
	})
	if wOp.Code != 200 {
		t.Fatalf("enable oauth failed: %d %s", wOp.Code, wOp.Body.String())
	}
	wStart := e.req("GET", "/api/auth/oauth/start", "", nil)
	if wStart.Code != http.StatusFound {
		t.Fatalf("expected 302 from oauth start, got %d", wStart.Code)
	}
	loc, _ := url.Parse(wStart.Header().Get("Location"))
	state := loc.Query().Get("state")
	cbReq := httptest.NewRequest("GET", "/api/auth/oauth/callback?code=abc&state="+url.QueryEscape(state), nil)
	for _, ck := range wStart.Result().Cookies() {
		cbReq.AddCookie(ck)
	}
	wCB := httptest.NewRecorder()
	e.r.ServeHTTP(wCB, cbReq)
	if wCB.Code != http.StatusFound || !strings.HasPrefix(wCB.Header().Get("Location"), "/login#oauth_token=") {
		t.Fatalf("expected redirect with #oauth_token, got %d loc=%q body=%s", wCB.Code, wCB.Header().Get("Location"), wCB.Body.String())
	}

	// 4. Announcements.
	wAnn := e.req("POST", "/api/admin/announcements", e.adminToken, map[string]any{
		"title": "Welcome", "content": "Gateway upgraded!", "level": "info", "pinned": true,
	})
	if wAnn.Code != 200 {
		t.Fatalf("create announcement failed: %d %s", wAnn.Code, wAnn.Body.String())
	}
	wUserAnn := e.req("GET", "/api/user/announcements", roTok, nil)
	if wUserAnn.Code != 200 || !strings.Contains(wUserAnn.Body.String(), "Gateway upgraded!") {
		t.Fatalf("expected announcement visible to user, got %d %s", wUserAnn.Code, wUserAnn.Body.String())
	}
}

func TestStage4_SecurityAndLogicRegressions(t *testing.T) {
	e := newStage4Env(t)

	// 1. Read-only admin blocked on backups, backup download, and raw log body; proxy credentials redacted.
	wRO := e.req("POST", "/api/admin/users", e.adminToken, map[string]any{
		"username": "ro_sec", "password": "Password123", "role": model.RoleReadOnlyAdmin,
	})
	if wRO.Code != 200 {
		t.Fatalf("create readonly_admin: %d %s", wRO.Code, wRO.Body.String())
	}
	var ro model.User
	e.db.Where("username = ?", "ro_sec").First(&ro)
	e.db.Model(&ro).Update("must_change_password", false)
	roTok, _ := e.srv.auth.issue(&ro)

	if w := e.req("GET", "/api/admin/backups", roTok, nil); w.Code != 403 {
		t.Fatalf("readonly_admin GET /backups expected 403, got %d %s", w.Code, w.Body.String())
	}
	if w := e.req("GET", "/api/admin/backups/test.tar.gz/download", roTok, nil); w.Code != 403 {
		t.Fatalf("readonly_admin download backup expected 403, got %d %s", w.Code, w.Body.String())
	}
	if w := e.req("GET", "/api/admin/logs/1/body", roTok, nil); w.Code != 403 {
		t.Fatalf("readonly_admin GET /logs/1/body expected 403, got %d %s", w.Code, w.Body.String())
	}

	wAcc := e.req("POST", "/api/admin/accounts", e.adminToken, map[string]any{
		"name": "proxy-cred-acc", "provider": "openai", "type": "text", "base_url": "https://api.openai.com/v1",
		"api_key": "sk-test-1234567890", "proxy_url": "http://proxyuser:supersecret@127.0.0.1:8080",
		"protocols": []string{model.ProtoOpenAIChat},
		"mappings":  []map[string]string{{"request_model": "gpt-4o", "upstream_model": "gpt-4o"}},
		"skip_test": true,
	})
	if wAcc.Code != 200 {
		t.Fatalf("create account: %d %s", wAcc.Code, wAcc.Body.String())
	}
	if strings.Contains(wAcc.Body.String(), "supersecret") || strings.Contains(wAcc.Body.String(), "proxyuser") {
		t.Fatalf("proxy credentials leaked in account response: %s", wAcc.Body.String())
	}
	wListRO := e.req("GET", "/api/admin/accounts", roTok, nil)
	if wListRO.Code != 200 || strings.Contains(wListRO.Body.String(), "supersecret") {
		t.Fatalf("proxy credentials leaked to readonly_admin: %d %s", wListRO.Code, wListRO.Body.String())
	}

	// 2. Announcement created with enabled: false must stay false.
	wAnnOff := e.req("POST", "/api/admin/announcements", e.adminToken, map[string]any{
		"title": "Draft", "content": "Hidden draft", "level": "info", "enabled": false,
	})
	if wAnnOff.Code != 200 {
		t.Fatalf("create disabled announcement: %d %s", wAnnOff.Code, wAnnOff.Body.String())
	}
	var ann model.Announcement
	if err := json.Unmarshal(wAnnOff.Body.Bytes(), &ann); err != nil || ann.Enabled {
		t.Fatalf("expected enabled=false in response, got %+v (%s)", ann, wAnnOff.Body.String())
	}
	var annDB model.Announcement
	e.db.First(&annDB, ann.ID)
	if annDB.Enabled {
		t.Fatalf("expected enabled=false in DB, got true")
	}

	// 3. OAuth in internal mode (public_mode=false, allow_registration=false) must NOT auto-register unknown users.
	oauthMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"tok"}`))
		case "/userinfo":
			_, _ = w.Write([]byte(`{"sub":"stranger-1","login":"stranger","email":"stranger@example.com"}`))
		}
	}))
	defer oauthMock.Close()
	wOp := e.req("PUT", "/api/admin/settings/operation", e.adminToken, map[string]any{
		"public_mode":         false,
		"allow_registration":  false,
		"oauth_enabled":       true,
		"oauth_provider_name": "GitHub",
		"oauth_client_id":     "cid",
		"oauth_client_secret": "csec",
		"oauth_auth_url":      oauthMock.URL + "/auth",
		"oauth_token_url":     oauthMock.URL + "/token",
		"oauth_userinfo_url":  oauthMock.URL + "/userinfo",
	})
	if wOp.Code != 200 {
		t.Fatalf("put operation: %d %s", wOp.Code, wOp.Body.String())
	}
	doOAuth := func() *httptest.ResponseRecorder {
		wS := e.req("GET", "/api/auth/oauth/start", "", nil)
		loc, _ := url.Parse(wS.Header().Get("Location"))
		cb := httptest.NewRequest("GET", "/api/auth/oauth/callback?code=c&state="+url.QueryEscape(loc.Query().Get("state")), nil)
		for _, ck := range wS.Result().Cookies() {
			cb.AddCookie(ck)
		}
		wC := httptest.NewRecorder()
		e.r.ServeHTTP(wC, cb)
		return wC
	}
	if wCB := doOAuth(); wCB.Code != 403 || !strings.Contains(wCB.Body.String(), "registration_disabled") {
		t.Fatalf("expected 403 registration_disabled in internal mode, got %d %s", wCB.Code, wCB.Body.String())
	}

	// 4. TOTP overwrite protection, replay protection, brute-force lockout, and OAuth MFA enforcement.
	wSetup1 := e.req("POST", "/api/auth/totp/setup", e.adminToken, nil)
	var s1 struct {
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(wSetup1.Body.Bytes(), &s1)
	code1, _ := totpCodeAt(s1.Secret, time.Now())
	if w := e.req("POST", "/api/auth/totp/enable", e.adminToken, map[string]any{"code": code1}); w.Code != 200 {
		t.Fatalf("enable TOTP: %d %s", w.Code, w.Body.String())
	}
	// Attempting /totp/setup while already enabled must be refused (400 totp_already_enabled).
	if w := e.req("POST", "/api/auth/totp/setup", e.adminToken, nil); w.Code != 400 || !strings.Contains(w.Body.String(), "totp_already_enabled") {
		t.Fatalf("expected 400 totp_already_enabled, got %d %s", w.Code, w.Body.String())
	}
	// First login with valid code succeeds; immediate replay of same code must fail!
	if w := e.req("POST", "/api/auth/login", "", map[string]any{"username": "admin", "password": "AdminPass123!", "totp_code": code1}); w.Code != 200 {
		t.Fatalf("first TOTP login failed: %d %s", w.Code, w.Body.String())
	}
	if w := e.req("POST", "/api/auth/login", "", map[string]any{"username": "admin", "password": "AdminPass123!", "totp_code": code1}); w.Code != 401 {
		t.Fatalf("replayed TOTP code expected 401, got %d %s", w.Code, w.Body.String())
	}
	// OAuth login for MFA-enabled user must redirect to #mfa_token= (not #oauth_token=).
	e.db.Model(&model.User{}).Where("username = ?", "admin").Updates(map[string]any{
		"oauth_provider": "GitHub", "oauth_subject": "stranger-1", "failed_logins": 0, "locked": false,
	})
	wOAuthMFA := doOAuth()
	if wOAuthMFA.Code != http.StatusFound || !strings.HasPrefix(wOAuthMFA.Header().Get("Location"), "/login#mfa_token=") {
		t.Fatalf("expected OAuth MFA redirect #mfa_token=, got %d loc=%q body=%s", wOAuthMFA.Code, wOAuthMFA.Header().Get("Location"), wOAuthMFA.Body.String())
	}
	mfaTok, _ := url.QueryUnescape(strings.TrimPrefix(wOAuthMFA.Header().Get("Location"), "/login#mfa_token="))
	// Next step (+30s) code completes OAuth MFA cleanly.
	nextCode, _ := totpCodeAt(s1.Secret, time.Now().Add(30*time.Second))
	if w := e.req("POST", "/api/auth/oauth/mfa", "", map[string]any{"mfa_token": mfaTok, "totp_code": nextCode}); w.Code != 200 || !strings.Contains(w.Body.String(), `"token"`) {
		t.Fatalf("oauth/mfa verify failed: %d %s", w.Code, w.Body.String())
	}
	// Brute-forcing wrong TOTP codes locks the user after maxFailedLogin attempts.
	for i := 0; i < maxFailedLogin; i++ {
		_ = e.req("POST", "/api/auth/login", "", map[string]any{"username": "admin", "password": "AdminPass123!", "totp_code": "000000"})
	}
	if w := e.req("POST", "/api/auth/login", "", map[string]any{"username": "admin", "password": "AdminPass123!", "totp_code": nextCode}); w.Code != 423 {
		t.Fatalf("expected 423 locked after repeated invalid TOTP, got %d %s", w.Code, w.Body.String())
	}

	// 5. Registration preserves raw email and blocks duplicate canonical email (Gmail dot/+ abuse).
	e.db.Model(&model.User{}).Where("username = ?", "admin").Updates(map[string]any{"locked": false, "failed_logins": 0})
	_ = e.req("PUT", "/api/admin/settings/operation", e.adminToken, map[string]any{
		"public_mode":            true,
		"allow_registration":     true,
		"balance_enabled":        true,
		"initial_balance_micros": 1000000,
	})
	wReg1 := e.req("POST", "/api/auth/register", "", map[string]any{
		"username": "farmer1", "email": "J.Doe+bonus1@gmail.com", "password": "Password123",
	})
	if wReg1.Code != 200 {
		t.Fatalf("first register failed: %d %s", wReg1.Code, wReg1.Body.String())
	}
	var farmer model.User
	e.db.Where("username = ?", "farmer1").First(&farmer)
	if farmer.Email != "J.Doe+bonus1@gmail.com" || farmer.CanonicalEmail != "jdoe@gmail.com" {
		t.Fatalf("expected raw email preserved and canonical stored, got email=%q canon=%q", farmer.Email, farmer.CanonicalEmail)
	}
	wReg2 := e.req("POST", "/api/auth/register", "", map[string]any{
		"username": "farmer2", "email": "jdoe+bonus2@gmail.com", "password": "Password123",
	})
	if wReg2.Code != 409 || !strings.Contains(wReg2.Body.String(), "email_exists") {
		t.Fatalf("expected 409 email_exists for canonical duplicate, got %d %s", wReg2.Code, wReg2.Body.String())
	}
	// Blank email must be rejected when initial_balance_micros > 0.
	wRegBlank := e.req("POST", "/api/auth/register", "", map[string]any{
		"username": "farmer_blank", "password": "Password123",
	})
	if wRegBlank.Code != 400 || !strings.Contains(wRegBlank.Body.String(), "email_required") {
		t.Fatalf("expected 400 email_required when initial balance > 0, got %d %s", wRegBlank.Code, wRegBlank.Body.String())
	}

	// 6. Admin createUser/updateUser duplicate email returns 409 email_exists (not username_exists),
	// and OAuth first login with a canonical-duplicate email returns 409 email_exists (not 500).
	wAdminEmail1 := e.req("POST", "/api/admin/users", e.adminToken, map[string]any{
		"username": "emailowner", "email": "foobar+x@gmail.com", "password": "Password123",
	})
	if wAdminEmail1.Code != 200 {
		t.Fatalf("create emailowner failed: %d %s", wAdminEmail1.Code, wAdminEmail1.Body.String())
	}
	wAdminEmailDup := e.req("POST", "/api/admin/users", e.adminToken, map[string]any{
		"username": "emaildup", "email": "Foo.Bar@gmail.com", "password": "Password123",
	})
	if wAdminEmailDup.Code != 409 || !strings.Contains(wAdminEmailDup.Body.String(), "email_exists") {
		t.Fatalf("expected 409 email_exists for admin duplicate email, got %d %s", wAdminEmailDup.Code, wAdminEmailDup.Body.String())
	}
	wAdminOther := e.req("POST", "/api/admin/users", e.adminToken, map[string]any{
		"username": "emailother", "email": "other@example.com", "password": "Password123",
	})
	if wAdminOther.Code != 200 {
		t.Fatalf("create emailother failed: %d %s", wAdminOther.Code, wAdminOther.Body.String())
	}
	var otherUser struct {
		ID uint `json:"id"`
	}
	_ = json.Unmarshal(wAdminOther.Body.Bytes(), &otherUser)
	wAdminUpdDup := e.req("PUT", fmt.Sprintf("/api/admin/users/%d", otherUser.ID), e.adminToken, map[string]any{
		"email": "foo.bar+alias@googlemail.com",
	})
	if wAdminUpdDup.Code != 409 || !strings.Contains(wAdminUpdDup.Body.String(), "email_exists") {
		t.Fatalf("expected 409 email_exists on updateUser duplicate email, got %d %s", wAdminUpdDup.Code, wAdminUpdDup.Body.String())
	}

	oauthDupMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"tok"}`))
		case "/userinfo":
			_, _ = w.Write([]byte(`{"sub":"oauth-dup-sub","login":"oauthdup","email":"Foo.Bar@gmail.com"}`))
		}
	}))
	defer oauthDupMock.Close()
	if w := e.req("PUT", "/api/admin/settings/operation", e.adminToken, map[string]any{
		"public_mode":         true,
		"allow_registration":  true,
		"oauth_enabled":       true,
		"oauth_provider_name": "GitHub",
		"oauth_client_id":     "cid",
		"oauth_client_secret": "csec",
		"oauth_auth_url":      oauthDupMock.URL + "/auth",
		"oauth_token_url":     oauthDupMock.URL + "/token",
		"oauth_userinfo_url":  oauthDupMock.URL + "/userinfo",
	}); w.Code != 200 {
		t.Fatalf("configure oauth dup mock: %d %s", w.Code, w.Body.String())
	}
	wS2 := e.req("GET", "/api/auth/oauth/start", "", nil)
	loc2, _ := url.Parse(wS2.Header().Get("Location"))
	cb2 := httptest.NewRequest("GET", "/api/auth/oauth/callback?code=c&state="+url.QueryEscape(loc2.Query().Get("state")), nil)
	for _, ck := range wS2.Result().Cookies() {
		cb2.AddCookie(ck)
	}
	wCB2 := httptest.NewRecorder()
	e.r.ServeHTTP(wCB2, cb2)
	if wCB2.Code != 409 || !strings.Contains(wCB2.Body.String(), "email_exists") || strings.Contains(wCB2.Body.String(), "UNIQUE") {
		t.Fatalf("expected 409 email_exists for OAuth duplicate email, got %d %s", wCB2.Code, wCB2.Body.String())
	}
}
