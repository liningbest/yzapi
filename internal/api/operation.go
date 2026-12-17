package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
	"yzapi/internal/settings"
)

// canonicalEmail delegates to model.CanonicalEmail so DB migration and API handlers share one rule.
func canonicalEmail(raw string) string { return model.CanonicalEmail(raw) }

// isCanonicalEmailTaken reports whether any user (other than excludeID) already owns canon,
// covering both indexed canonical_email and any unbackfilled legacy rows.
func (s *Server) isCanonicalEmailTaken(tx *gorm.DB, canon string, excludeID uint) (bool, error) {
	if canon == "" {
		return false, nil
	}
	q := tx.Model(&model.User{}).Where("canonical_email = ? OR (canonical_email = '' AND LOWER(email) = ?)", canon, canon)
	if excludeID > 0 {
		q = q.Where("id <> ?", excludeID)
	}
	var n int64
	if err := q.Count(&n).Error; err != nil {
		return false, err
	}
	return n > 0, nil
}

// respondUserUniqueConflict disambiguates username vs canonical_email unique violations even
// when GORM TranslateError replaces the driver error with gorm.ErrDuplicatedKey.
func (s *Server) respondUserUniqueConflict(c *gin.Context, canon string, excludeID uint, emailMsg string) {
	if canon != "" {
		if taken, err := s.isCanonicalEmailTaken(s.db, canon, excludeID); err == nil && taken {
			fail(c, 409, "email_exists", emailMsg)
			return
		}
	}
	fail(c, 409, "username_exists", "用户名已存在")
}

func isEmailBlacklisted(email, blacklist string) bool {
	if strings.TrimSpace(email) == "" || strings.TrimSpace(blacklist) == "" {
		return false
	}
	canon := canonicalEmail(email)
	at := strings.LastIndexByte(canon, '@')
	domain := ""
	if at >= 0 && at < len(canon)-1 {
		domain = canon[at+1:]
	}
	for _, tok := range strings.FieldsFunc(blacklist, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';'
	}) {
		entry := strings.ToLower(strings.TrimSpace(tok))
		if entry == "" {
			continue
		}
		if strings.HasPrefix(entry, "@") && domain != "" && domain == entry[1:] {
			return true
		}
		if !strings.Contains(entry, "@") && domain != "" && domain == entry {
			return true
		}
		if canonicalEmail(entry) == canon {
			return true
		}
	}
	return false
}

// ---- Operation settings ----

func (s *Server) putOperation(c *gin.Context) {
	var in settings.Operation
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if in.InitialBalanceMicros < 0 || in.Window5hMoneyMicros < 0 || in.Window24hMoneyMicros < 0 {
		badRequest(c, "额度与初始余额不能为负数")
		return
	}
	curOp := s.st.Get().Operation
	if in.OAuthClientSecret == "" || in.OAuthClientSecret == masked {
		in.OAuthClientSecret = curOp.OAuthClientSecret
	}
	if in.OAuthEnabled {
		if strings.TrimSpace(in.OAuthClientID) == "" || strings.TrimSpace(in.OAuthAuthURL) == "" || strings.TrimSpace(in.OAuthTokenURL) == "" || strings.TrimSpace(in.OAuthUserInfoURL) == "" {
			badRequest(c, "启用 OAuth/OIDC 登录时必须填写 Client ID 及 Auth / Token / UserInfo 地址")
			return
		}
		if strings.TrimSpace(in.OAuthScopes) == "" {
			in.OAuthScopes = "openid email profile"
		}
	}
	if err := s.st.SetOperation(in); err != nil {
		serverError(c, err)
		return
	}
	resp := in
	if resp.OAuthClientSecret != "" {
		resp.OAuthClientSecret = masked
	}
	c.JSON(200, resp)
}

// ---- Self-service registration ----

func (s *Server) register(c *gin.Context) {
	op := s.st.Get().Operation
	if !op.PublicMode || !op.AllowRegistration {
		fail(c, 403, "registration_disabled", "当前未开放自助注册")
		return
	}
	if !s.auth.allowLoginIP(c.ClientIP()) {
		c.Header("Retry-After", "60")
		fail(c, 429, "rate_limited", "请求过于频繁，请稍后再试")
		return
	}
	var in struct {
		Username   string `json:"username"`
		Email      string `json:"email"`
		Password   string `json:"password"`
		InviteCode string `json:"invite_code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	in.Username = strings.TrimSpace(in.Username)
	in.Email = strings.TrimSpace(in.Email)
	if !usernameRe.MatchString(in.Username) {
		badRequest(c, "用户名需为 3-64 位 ASCII 字符，以字母或数字开头")
		return
	}
	if msg := validPassword(in.Password); msg != "" {
		badRequest(c, msg)
		return
	}
	if in.Email == "" && op.InitialBalanceMicros > 0 {
		fail(c, 400, "email_required", "开启初始余额赠送时必须填写有效邮箱")
		return
	}
	if in.Email != "" {
		if !strings.Contains(in.Email, "@") || len(in.Email) > 128 {
			badRequest(c, "邮箱格式无效")
			return
		}
		if isEmailBlacklisted(in.Email, op.EmailBlacklist) {
			fail(c, 403, "email_blocked", "该邮箱不允许注册")
			return
		}
	}
	gid, msg := s.resolveGroup(op.DefaultGroupID)
	if msg != "" {
		serverError(c, errors.New(msg))
		return
	}
	hash, err := crypto.HashPassword(in.Password)
	if err != nil {
		serverError(c, err)
		return
	}
	var created model.User
	canon := canonicalEmail(in.Email)
	errEmailExists := errors.New("email_exists")
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if canon != "" {
			var n int64
			if err := tx.Model(&model.User{}).Where("canonical_email = ? OR (canonical_email = '' AND LOWER(email) = ?)", canon, canon).Count(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				return errEmailExists
			}
		}
		if op.RequireInviteCode {
			code := strings.TrimSpace(in.InviteCode)
			if code == "" {
				return errors.New("需要有效的邀请码")
			}
			var inv model.InviteCode
			if err := tx.Where("code = ? AND enabled = ?", code, true).First(&inv).Error; err != nil {
				return errors.New("邀请码无效或已禁用")
			}
			if inv.ExpiresAt != nil && time.Now().After(*inv.ExpiresAt) {
				return errors.New("邀请码已过期")
			}
			res := tx.Model(&model.InviteCode{}).
				Where("id = ? AND (max_uses = 0 OR used_count < max_uses)", inv.ID).
				Update("used_count", gorm.Expr("used_count + 1"))
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return errors.New("邀请码使用次数已耗尽")
			}
		}
		created = model.User{
			Username:           in.Username,
			Email:              in.Email,
			CanonicalEmail:     canon,
			PasswordHash:       hash,
			Role:               model.RoleUser,
			GroupID:            gid,
			Enabled:            true,
			MustChangePassword: false,
			BalanceMicros:      op.InitialBalanceMicros,
		}
		return createFundedUser(tx, &created)
	})
	if err != nil {
		if errors.Is(err, errEmailExists) {
			fail(c, 409, "email_exists", "该邮箱已被注册")
			return
		}
		if uniqueViolation(err) {
			s.respondUserUniqueConflict(c, canon, 0, "该邮箱已被注册")
			return
		}
		badRequest(c, err.Error())
		return
	}
	s.db.Preload("Group").First(&created, created.ID)
	tok, err := s.auth.issue(&created)
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(200, gin.H{"token": tok, "user": s.sessionUser(&created)})
}

// ---- Generic OAuth2 / OIDC SSO (GitHub, Google, Enterprise OIDC) ----

func (s *Server) signOAuthState(nonce string) string {
	mac := hmac.New(sha256.New, s.auth.secret)
	mac.Write([]byte("oauth-state:" + nonce))
	return nonce + "." + hex.EncodeToString(mac.Sum(nil))[:24]
}

func (s *Server) verifyOAuthState(state string) bool {
	parts := strings.SplitN(state, ".", 2)
	if len(parts) != 2 || parts[0] == "" {
		return false
	}
	expected := s.signOAuthState(parts[0])
	return hmac.Equal([]byte(state), []byte(expected))
}

func (s *Server) oauthStart(c *gin.Context) {
	op := s.st.Get().Operation
	if !op.OAuthEnabled || op.OAuthAuthURL == "" || op.OAuthClientID == "" {
		fail(c, 404, "oauth_disabled", "OAuth/OIDC 登录未启用")
		return
	}
	state := s.signOAuthState(crypto.RandomToken(16))
	c.SetCookie("yz_oauth_state", state, 300, "/api/auth/oauth", "", c.Request.TLS != nil, true)
	redirectURI := strings.TrimSpace(op.OAuthRedirectURL)
	if redirectURI == "" {
		scheme := "http"
		if c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		redirectURI = fmt.Sprintf("%s://%s/api/auth/oauth/callback", scheme, c.Request.Host)
	}
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", op.OAuthClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", op.OAuthScopes)
	q.Set("state", state)
	sep := "?"
	if strings.Contains(op.OAuthAuthURL, "?") {
		sep = "&"
	}
	c.Redirect(http.StatusFound, op.OAuthAuthURL+sep+q.Encode())
}

func (s *Server) oauthCallback(c *gin.Context) {
	op := s.st.Get().Operation
	if !op.OAuthEnabled {
		fail(c, 404, "oauth_disabled", "OAuth/OIDC 登录未启用")
		return
	}
	state := c.Query("state")
	cookieState, _ := c.Cookie("yz_oauth_state")
	c.SetCookie("yz_oauth_state", "", -1, "/api/auth/oauth", "", c.Request.TLS != nil, true)
	if state == "" || state != cookieState || !s.verifyOAuthState(state) {
		fail(c, 400, "invalid_state", "OAuth state 校验失败")
		return
	}
	code := strings.TrimSpace(c.Query("code"))
	if code == "" {
		fail(c, 400, "missing_code", "缺少 OAuth authorization code")
		return
	}
	redirectURI := strings.TrimSpace(op.OAuthRedirectURL)
	if redirectURI == "" {
		scheme := "http"
		if c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		redirectURI = fmt.Sprintf("%s://%s/api/auth/oauth/callback", scheme, c.Request.Host)
	}

	// 1. Exchange code for access_token.
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("client_id", op.OAuthClientID)
	form.Set("client_secret", op.OAuthClientSecret)
	form.Set("redirect_uri", redirectURI)
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, op.OAuthTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		serverError(c, err)
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	hc := &http.Client{Timeout: 15 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		fail(c, 502, "oauth_token_failed", "OAuth 令牌交换失败")
		return
	}
	defer resp.Body.Close()
	tokBody, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if resp.StatusCode >= 300 || json.Unmarshal(tokBody, &tokResp) != nil || tokResp.AccessToken == "" {
		fail(c, 502, "oauth_token_failed", "OAuth 令牌交换失败")
		return
	}

	// 2. Fetch user profile from OAuthUserInfoURL.
	uReq, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, op.OAuthUserInfoURL, nil)
	if err != nil {
		serverError(c, err)
		return
	}
	uReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	uReq.Header.Set("Accept", "application/json")
	uResp, err := hc.Do(uReq)
	if err != nil {
		fail(c, 502, "oauth_userinfo_failed", "获取 OAuth 用户信息失败")
		return
	}
	defer uResp.Body.Close()
	infoBody, _ := io.ReadAll(io.LimitReader(uResp.Body, 256<<10))
	var info map[string]any
	if uResp.StatusCode >= 300 || json.Unmarshal(infoBody, &info) != nil {
		fail(c, 502, "oauth_userinfo_failed", "解析 OAuth 用户信息失败")
		return
	}
	strField := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := info[k]; ok && v != nil {
				switch t := v.(type) {
				case string:
					if strings.TrimSpace(t) != "" {
						return strings.TrimSpace(t)
					}
				case float64:
					return fmt.Sprintf("%.0f", t)
				}
			}
		}
		return ""
	}
	sub := strField("sub", "id")
	email := strField("email")
	nameHint := strField("preferred_username", "login", "username", "name")
	if sub == "" {
		fail(c, 400, "oauth_no_subject", "OAuth 提供商未返回用户标识")
		return
	}
	if email != "" && isEmailBlacklisted(email, op.EmailBlacklist) {
		fail(c, 403, "email_blocked", "该邮箱不允许登录")
		return
	}

	prov := strings.TrimSpace(op.OAuthProviderName)
	if prov == "" {
		prov = "oauth"
	}
	var u model.User
	err = s.db.Preload("Group").Where("oauth_provider = ? AND oauth_subject = ?", prov, sub).First(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if !op.AllowRegistration {
			fail(c, 403, "registration_disabled", "账号不存在且未开放自动注册")
			return
		}
		gid, msg := s.resolveGroup(op.DefaultGroupID)
		if msg != "" {
			serverError(c, errors.New(msg))
			return
		}
		canon := canonicalEmail(email)
		if canon != "" {
			taken, err := s.isCanonicalEmailTaken(s.db, canon, 0)
			if err != nil {
				slog.Error("oauth email uniqueness check failed", "err", err)
				fail(c, 500, "internal_error", "创建账号失败，请稍后重试")
				return
			}
			if taken {
				fail(c, 409, "email_exists", "该邮箱已绑定其他账号")
				return
			}
		}
		uname := sanitizeOAuthUsername(nameHint, sub)
		pwHash, _ := crypto.HashPassword(crypto.RandomToken(32))
		u = model.User{
			Username:       uname,
			Email:          email,
			CanonicalEmail: canon,
			PasswordHash:   pwHash,
			Role:           model.RoleUser,
			GroupID:        gid,
			Enabled:        true,
			BalanceMicros:  op.InitialBalanceMicros,
			OAuthProvider:  prov,
			OAuthSubject:   sub,
		}
		if err := s.db.Transaction(func(tx *gorm.DB) error { return createFundedUser(tx, &u) }); err != nil {
			if !uniqueViolation(err) {
				slog.Error("oauth create user failed", "provider", prov, "err", err)
				fail(c, 500, "internal_error", "创建账号失败，请稍后重试")
				return
			}
			if canon != "" {
				if taken, _ := s.isCanonicalEmailTaken(s.db, canon, 0); taken {
					fail(c, 409, "email_exists", "该邮箱已绑定其他账号")
					return
				}
			}
			// Username collision: append short random suffix and retry once.
			u.ID = 0
			u.Username = sanitizeOAuthUsername(uname+"_"+crypto.RandomToken(4), sub)
			if err2 := s.db.Create(&u).Error; err2 != nil {
				if uniqueViolation(err2) {
					if canon != "" {
						if taken, _ := s.isCanonicalEmailTaken(s.db, canon, 0); taken {
							fail(c, 409, "email_exists", "该邮箱已绑定其他账号")
							return
						}
					}
					fail(c, 409, "username_exists", "用户名冲突，请重试登录")
					return
				}
				slog.Error("oauth create user retry failed", "provider", prov, "err", err2)
				fail(c, 500, "internal_error", "创建账号失败，请稍后重试")
				return
			}
		}
		s.db.Preload("Group").First(&u, u.ID)
	} else if err != nil {
		serverError(c, err)
		return
	}
	if !u.Enabled || u.Locked {
		fail(c, 403, "disabled", "账号已禁用或锁定")
		return
	}
	if u.ExpiresAt != nil && time.Now().After(*u.ExpiresAt) {
		fail(c, 403, "user_expired", "账号已过期")
		return
	}
	if u.TOTPEnabled {
		mfaTok, err := s.auth.issueMFAPending(&u)
		if err != nil {
			serverError(c, err)
			return
		}
		c.Redirect(http.StatusFound, "/login#mfa_token="+url.QueryEscape(mfaTok))
		return
	}
	now := time.Now()
	s.db.Model(&u).Update("last_login_at", now)
	tok, err := s.auth.issue(&u)
	if err != nil {
		serverError(c, err)
		return
	}
	// Pass JWT in URL fragment so it never appears in server logs or Referer headers.
	c.Redirect(http.StatusFound, "/login#oauth_token="+url.QueryEscape(tok))
}

// oauthVerifyMFA completes an OAuth/OIDC login for a user with MFA enabled.
func (s *Server) oauthVerifyMFA(c *gin.Context) {
	if !s.auth.allowLoginIP(c.ClientIP()) {
		c.Header("Retry-After", "60")
		fail(c, 429, "rate_limited", "登录请求过于频繁，请稍后再试")
		return
	}
	var in struct {
		MFAToken string `json:"mfa_token"`
		TOTPCode string `json:"totp_code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.MFAToken) == "" || strings.TrimSpace(in.TOTPCode) == "" {
		badRequest(c, "mfa_token and totp_code are required")
		return
	}
	cl, err := s.auth.parseWithPurpose(strings.TrimSpace(in.MFAToken), "mfa_pending")
	if err != nil {
		fail(c, 401, "invalid_mfa_token", "MFA 验证会话已过期，请重新登录")
		return
	}
	var u model.User
	if err := s.db.Preload("Group").First(&u, cl.UID).Error; err != nil || u.SessionVersion != cl.Ver {
		fail(c, 401, "invalid_mfa_token", "MFA 验证会话已过期，请重新登录")
		return
	}
	if u.Locked {
		fail(c, 423, "locked", "账号已锁定，请联系管理员解锁")
		return
	}
	if !u.Enabled {
		fail(c, 403, "disabled", "账号已被禁用")
		return
	}
	if u.ExpiresAt != nil && time.Now().After(*u.ExpiresAt) {
		fail(c, 403, "user_expired", "账号已过期")
		return
	}
	if !u.TOTPEnabled {
		fail(c, 400, "totp_not_enabled", "该账号未启用 MFA")
		return
	}
	secret, derr := s.cipher.Decrypt(u.TOTPSecretEnc)
	step, vok := verifyTOTPStep(secret, in.TOTPCode, time.Now())
	if derr != nil || !vok || !s.auth.consumeTOTPStep(u.ID, step) {
		s.recordFailedLogin(&u)
		fail(c, 401, "invalid_totp", "动态验证码无效或已过期")
		return
	}
	now := time.Now()
	s.db.Model(&u).Updates(map[string]any{"failed_logins": 0, "last_login_at": now})
	tok, err := s.auth.issue(&u)
	if err != nil {
		serverError(c, err)
		return
	}
	u.LastLoginAt = &now
	c.JSON(200, gin.H{"token": tok, "user": s.sessionUser(&u)})
}

func sanitizeOAuthUsername(hint, fallback string) string {
	var b strings.Builder
	for _, r := range hint {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) < 3 || !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= '0' && s[0] <= '9')) {
		s = "u_" + strings.ReplaceAll(fallback, "-", "")
	}
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

// ---- Balance & Redemption Codes ----

func (s *Server) adjustUserBalance(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var in struct {
		Amount float64 `json:"amount"` // display currency delta (positive = top-up, negative = deduct)
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.Amount == 0 {
		badRequest(c, "金额不能为 0")
		return
	}
	deltaMicros := s.pricer.FromDisplay(in.Amount)
	if in.Amount < 0 {
		deltaMicros = -s.pricer.FromDisplay(-in.Amount)
	}
	if deltaMicros == 0 {
		badRequest(c, "金额过小")
		return
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&model.User{}).Where("id = ?", id).UpdateColumn("balance_micros", gorm.Expr("balance_micros + ?", deltaMicros))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return tx.Create(&model.BalanceAdjustment{UserID: id, AmountMicros: deltaMicros}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		notFound(c)
		return
	}
	if err != nil {
		serverError(c, err)
		return
	}
	s.gw.CreditUserBalance(id, deltaMicros)
	balMicros, ok := s.gw.LookupUserBalanceMicros(id)
	if !ok {
		c.JSON(200, gin.H{"user_id": id, "adjusted": true, "balance_unavailable": true})
		return
	}
	c.JSON(200, gin.H{"user_id": id, "balance": s.costOut(balMicros), "balance_micros": balMicros})
}

func (s *Server) userBalance(c *gin.Context) {
	u := cur(c)
	balMicros, ok := s.gw.LookupUserBalanceMicros(u.ID)
	if !ok {
		fail(c, 503, "balance_unavailable", "余额账本暂时不可用，请稍后重试")
		return
	}
	op := s.st.Get().Operation
	c.JSON(200, gin.H{
		"balance_enabled": op.BalanceEnabled,
		"balance":         s.costOut(balMicros),
		"balance_micros":  balMicros,
		"currency":        s.pricer.Currency(),
	})
}

func (s *Server) listRedemptionCodes(c *gin.Context) {
	var rows []model.RedemptionCode
	if err := s.db.Order("id DESC").Limit(500).Find(&rows).Error; err != nil {
		serverError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		out = append(out, gin.H{
			"id": r.ID, "prefix": r.Prefix, "amount": s.costOut(r.AmountMicros), "amount_micros": r.AmountMicros,
			"max_uses": r.MaxUses, "used_count": r.UsedCount, "expires_at": r.ExpiresAt,
			"enabled": r.Enabled, "note": r.Note, "created_by": r.CreatedBy, "created_at": r.CreatedAt,
		})
	}
	listResp(c, out, int64(len(out)))
}

func (s *Server) createRedemptionCodes(c *gin.Context) {
	var in struct {
		Count     int        `json:"count"`
		Amount    float64    `json:"amount"`
		MaxUses   int        `json:"max_uses"`
		ExpiresAt *time.Time `json:"expires_at"`
		Note      string     `json:"note"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if in.Count <= 0 {
		in.Count = 1
	}
	if in.Count > 100 {
		badRequest(c, "单次最多生成 100 个兑换码")
		return
	}
	if in.Amount <= 0 {
		badRequest(c, "兑换金额必须大于 0")
		return
	}
	if in.MaxUses <= 0 {
		in.MaxUses = 1
	}
	micros := s.pricer.FromDisplay(in.Amount)
	actor := cur(c).Username
	plainCodes := make([]string, 0, in.Count)
	err := s.db.Transaction(func(tx *gorm.DB) error {
		for i := 0; i < in.Count; i++ {
			raw := "yz-" + strings.ToUpper(crypto.RandomToken(12))
			rc := model.RedemptionCode{
				CodeHash:     crypto.HashAPIKey(raw),
				Prefix:       raw[:9],
				AmountMicros: micros,
				MaxUses:      in.MaxUses,
				ExpiresAt:    in.ExpiresAt,
				Enabled:      true,
				Note:         in.Note,
				CreatedBy:    actor,
			}
			if err := tx.Create(&rc).Error; err != nil {
				return err
			}
			plainCodes = append(plainCodes, raw)
		}
		return nil
	})
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(200, gin.H{"codes": plainCodes, "amount": s.costOut(micros), "count": len(plainCodes)})
}

func (s *Server) deleteRedemptionCode(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	res := s.db.Delete(&model.RedemptionCode{}, id)
	if res.Error != nil {
		serverError(c, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		notFound(c)
		return
	}
	c.JSON(200, gin.H{})
}

func (s *Server) redeemCode(c *gin.Context) {
	var in struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Code) == "" {
		badRequest(c, "请输入兑换码")
		return
	}
	u := cur(c)
	hash := crypto.HashAPIKey(strings.TrimSpace(in.Code))
	var amountMicros int64
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var rc model.RedemptionCode
		if err := tx.Where("code_hash = ? AND enabled = ?", hash, true).First(&rc).Error; err != nil {
			return errors.New("兑换码无效或已禁用")
		}
		if rc.ExpiresAt != nil && time.Now().After(*rc.ExpiresAt) {
			return errors.New("兑换码已过期")
		}
		res := tx.Model(&model.RedemptionCode{}).
			Where("id = ? AND (max_uses = 0 OR used_count < max_uses)", rc.ID).
			Update("used_count", gorm.Expr("used_count + 1"))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errors.New("兑换码已被领完")
		}
		use := model.RedemptionUse{CodeID: rc.ID, UserID: u.ID, AmountMicros: rc.AmountMicros}
		if err := tx.Create(&use).Error; err != nil {
			if uniqueViolation(err) {
				return errors.New("您已经使用过该兑换码")
			}
			return err
		}
		if err := tx.Model(&model.User{}).Where("id = ?", u.ID).
			UpdateColumn("balance_micros", gorm.Expr("balance_micros + ?", rc.AmountMicros)).Error; err != nil {
			return err
		}
		amountMicros = rc.AmountMicros
		return nil
	})
	if err != nil {
		fail(c, 400, "redeem_failed", err.Error())
		return
	}
	s.gw.CreditUserBalance(u.ID, amountMicros)
	balMicros, ok := s.gw.LookupUserBalanceMicros(u.ID)
	if !ok {
		c.JSON(200, gin.H{"credited": s.costOut(amountMicros), "currency": s.pricer.Currency(), "balance_unavailable": true})
		return
	}
	c.JSON(200, gin.H{"credited": s.costOut(amountMicros), "balance": s.costOut(balMicros), "currency": s.pricer.Currency()})
}

// ---- Invite Codes ----

func (s *Server) listInviteCodes(c *gin.Context) {
	var rows []model.InviteCode
	if err := s.db.Order("id DESC").Limit(500).Find(&rows).Error; err != nil {
		serverError(c, err)
		return
	}
	listResp(c, rows, int64(len(rows)))
}

func (s *Server) createInviteCode(c *gin.Context) {
	var in struct {
		Code      string     `json:"code"`
		MaxUses   int        `json:"max_uses"`
		ExpiresAt *time.Time `json:"expires_at"`
		Note      string     `json:"note"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	code := strings.TrimSpace(in.Code)
	if code == "" {
		code = "INV-" + strings.ToUpper(crypto.RandomToken(8))
	}
	if in.MaxUses < 0 {
		badRequest(c, "使用次数不能为负数")
		return
	}
	inv := model.InviteCode{Code: code, MaxUses: in.MaxUses, ExpiresAt: in.ExpiresAt, Enabled: true, Note: in.Note}
	if err := s.db.Create(&inv).Error; err != nil {
		conflictOrServerError(c, err, "邀请码已存在")
		return
	}
	c.JSON(200, inv)
}

func (s *Server) deleteInviteCode(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	res := s.db.Delete(&model.InviteCode{}, id)
	if res.Error != nil {
		serverError(c, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		notFound(c)
		return
	}
	c.JSON(200, gin.H{})
}

// ---- Announcements ----

func (s *Server) listAdminAnnouncements(c *gin.Context) {
	var rows []model.Announcement
	if err := s.db.Order("pinned DESC, id DESC").Find(&rows).Error; err != nil {
		serverError(c, err)
		return
	}
	listResp(c, rows, int64(len(rows)))
}

func (s *Server) createAnnouncement(c *gin.Context) {
	var in struct {
		Title   string `json:"title"`
		Content string `json:"content"`
		Level   string `json:"level"`
		GroupID uint   `json:"group_id"`
		Enabled *bool  `json:"enabled"`
		Pinned  bool   `json:"pinned"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	in.Title = strings.TrimSpace(in.Title)
	in.Content = strings.TrimSpace(in.Content)
	if in.Title == "" || in.Content == "" {
		badRequest(c, "标题和内容不能为空")
		return
	}
	if in.Level == "" {
		in.Level = "info"
	}
	if in.Level != "info" && in.Level != "success" && in.Level != "warning" {
		badRequest(c, "level 必须为 info / success / warning")
		return
	}
	disabled := in.Enabled != nil && !*in.Enabled
	a := model.Announcement{
		Title: in.Title, Content: in.Content, Level: in.Level, GroupID: in.GroupID,
		Enabled: !disabled, Pinned: in.Pinned,
	}
	if err := createWithEnabled(s.db, &a, disabled); err != nil {
		serverError(c, err)
		return
	}
	a.Enabled = !disabled
	c.JSON(200, a)
}

func (s *Server) updateAnnouncement(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var a model.Announcement
	if err := s.db.First(&a, id).Error; err != nil {
		notFound(c)
		return
	}
	var in struct {
		Title   *string `json:"title"`
		Content *string `json:"content"`
		Level   *string `json:"level"`
		GroupID *uint   `json:"group_id"`
		Enabled *bool   `json:"enabled"`
		Pinned  *bool   `json:"pinned"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	upd := map[string]any{}
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" {
			badRequest(c, "标题不能为空")
			return
		}
		upd["title"] = t
	}
	if in.Content != nil {
		ct := strings.TrimSpace(*in.Content)
		if ct == "" {
			badRequest(c, "内容不能为空")
			return
		}
		upd["content"] = ct
	}
	if in.Level != nil {
		if *in.Level != "info" && *in.Level != "success" && *in.Level != "warning" {
			badRequest(c, "level 必须为 info / success / warning")
			return
		}
		upd["level"] = *in.Level
	}
	if in.GroupID != nil {
		upd["group_id"] = *in.GroupID
	}
	if in.Enabled != nil {
		upd["enabled"] = *in.Enabled
	}
	if in.Pinned != nil {
		upd["pinned"] = *in.Pinned
	}
	if len(upd) > 0 {
		if err := s.db.Model(&a).Updates(upd).Error; err != nil {
			serverError(c, err)
			return
		}
	}
	s.db.First(&a, id)
	c.JSON(200, a)
}

func (s *Server) deleteAnnouncement(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	res := s.db.Delete(&model.Announcement{}, id)
	if res.Error != nil {
		serverError(c, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		notFound(c)
		return
	}
	c.JSON(200, gin.H{})
}

func (s *Server) userAnnouncements(c *gin.Context) {
	u := cur(c)
	var rows []model.Announcement
	if err := s.db.Where("enabled = ? AND (group_id = 0 OR group_id = ?)", true, u.GroupID).
		Order("pinned DESC, id DESC").Limit(50).Find(&rows).Error; err != nil {
		serverError(c, err)
		return
	}
	if rows == nil {
		rows = []model.Announcement{}
	}
	listResp(c, rows, int64(len(rows)))
}
