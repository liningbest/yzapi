package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
)

const totpStepSec = 30

func generateTOTPSecret() (string, error) {
	var raw [20]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:]), nil
}

func totpCodeAt(secret string, t time.Time) (string, bool) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil || len(key) == 0 {
		return "", false
	}
	counter := uint64(t.Unix() / totpStepSec)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := (uint32(sum[off]&0x7f) << 24) |
		(uint32(sum[off+1]) << 16) |
		(uint32(sum[off+2]) << 8) |
		uint32(sum[off+3])
	return fmt.Sprintf("%06d", bin%1000000), true
}

// verifyTOTPStep validates a 6-digit RFC 6238 TOTP code with +-1 step clock-skew
// tolerance and returns the matched 30s time step for replay prevention.
func verifyTOTPStep(secret, code string, now time.Time) (int64, bool) {
	code = strings.TrimSpace(code)
	if len(code) != 6 {
		return 0, false
	}
	baseStep := now.Unix() / totpStepSec
	for _, off := range []int64{-1, 0, 1} {
		step := baseStep + off
		expected, ok := totpCodeAt(secret, time.Unix(step*totpStepSec, 0))
		if ok && subtle.ConstantTimeCompare([]byte(expected), []byte(code)) == 1 {
			return step, true
		}
	}
	return 0, false
}

// verifyTOTP validates a 6-digit RFC 6238 TOTP code with +-1 step clock-skew tolerance.
func verifyTOTP(secret, code string, now time.Time) bool {
	_, ok := verifyTOTPStep(secret, code, now)
	return ok
}

func (s *Server) setupTOTP(c *gin.Context) {
	var u model.User
	if err := s.db.First(&u, cur(c).ID).Error; err != nil {
		notFound(c)
		return
	}
	if u.TOTPEnabled {
		fail(c, 400, "totp_already_enabled", "已开启双因素认证，请先关闭后再重新绑定")
		return
	}
	secret, err := generateTOTPSecret()
	if err != nil {
		serverError(c, err)
		return
	}
	enc, err := s.cipher.Encrypt(secret)
	if err != nil {
		serverError(c, err)
		return
	}
	// Store pending secret in totp_pending_secret_enc; totp_secret_enc is only
	// promoted once enableTOTP verifies a valid 6-digit code.
	if err := s.db.Model(&model.User{}).Where("id = ?", u.ID).Update("totp_pending_secret_enc", enc).Error; err != nil {
		serverError(c, err)
		return
	}
	s.auth.invalidate(u.ID)
	issuer := s.st.Get().Basic.SiteName
	if issuer == "" {
		issuer = "YZ AI Gateway"
	}
	uri := fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s&digits=6&period=30",
		url.PathEscape(issuer), url.PathEscape(u.Username), secret, url.QueryEscape(issuer))
	c.JSON(200, gin.H{"secret": secret, "otpauth_uri": uri})
}

func (s *Server) enableTOTP(c *gin.Context) {
	var in struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Code) == "" {
		badRequest(c, "请输入 6 位动态验证码")
		return
	}
	var u model.User
	if err := s.db.First(&u, cur(c).ID).Error; err != nil {
		notFound(c)
		return
	}
	if u.TOTPEnabled {
		fail(c, 400, "totp_already_enabled", "已开启双因素认证")
		return
	}
	if u.TOTPPendingSecretEnc == "" {
		badRequest(c, "请先生成 MFA 密钥")
		return
	}
	secret, err := s.cipher.Decrypt(u.TOTPPendingSecretEnc)
	if err != nil {
		serverError(c, err)
		return
	}
	if !verifyTOTP(secret, in.Code, time.Now()) {
		fail(c, 400, "invalid_totp", "动态验证码无效或已过期")
		return
	}
	if err := s.db.Model(&model.User{}).Where("id = ?", u.ID).Updates(map[string]any{
		"totp_secret_enc":         u.TOTPPendingSecretEnc,
		"totp_pending_secret_enc": "",
		"totp_enabled":            true,
	}).Error; err != nil {
		serverError(c, err)
		return
	}
	s.auth.invalidate(u.ID)
	c.JSON(200, gin.H{"totp_enabled": true})
}

func (s *Server) disableTOTP(c *gin.Context) {
	var in struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	var u model.User
	if err := s.db.First(&u, cur(c).ID).Error; err != nil {
		notFound(c)
		return
	}
	if !u.TOTPEnabled {
		c.JSON(200, gin.H{"totp_enabled": false})
		return
	}
	verified := false
	if in.Code != "" && u.TOTPSecretEnc != "" {
		if secret, err := s.cipher.Decrypt(u.TOTPSecretEnc); err == nil {
			if step, ok := verifyTOTPStep(secret, in.Code, time.Now()); ok && s.auth.consumeTOTPStep(u.ID, step) {
				verified = true
			}
		}
	}
	if !verified && in.Password != "" && crypto.VerifyPassword(in.Password, u.PasswordHash) {
		verified = true
	}
	if !verified {
		fail(c, 400, "verification_failed", "请提供正确的动态验证码或当前密码")
		return
	}
	if err := s.db.Model(&model.User{}).Where("id = ?", u.ID).Updates(map[string]any{
		"totp_enabled":            false,
		"totp_secret_enc":         "",
		"totp_pending_secret_enc": "",
		"session_version":         gorm.Expr("session_version + 1"),
	}).Error; err != nil {
		serverError(c, err)
		return
	}
	s.auth.invalidate(u.ID)
	var updated model.User
	s.db.First(&updated, u.ID)
	tok, _ := s.auth.issue(&updated)
	c.JSON(200, gin.H{"totp_enabled": false, "token": tok})
}
