package api

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"gorm.io/gorm"

	"yzapi/internal/config"
	"yzapi/internal/crypto"
	"yzapi/internal/model"
)

const (
	ctxUser         = "user"
	maxFailedLogin  = 5
	tokenTTL        = 7 * 24 * time.Hour
	loginRateLimit  = 20
	loginRateWindow = time.Minute
)

type authService struct {
	db     *gorm.DB
	secret []byte
	cache  sync.Map // uid -> cachedUser
	// gen is bumped by every invalidation. A lookup records it before reading the
	// database and only fills the cache if nothing was invalidated meanwhile, so a
	// read that started before a logout / disable / password change cannot write a
	// stale session_version back after the invalidation ran.
	gen atomic.Uint64

	// Login flood protection: per-IP sliding window + bounded Argon2id semaphore so
	// concurrent logins cannot exhaust memory (64 MiB per Argon2id verify).
	loginMu  sync.Mutex
	loginHit map[string][]time.Time
	argonSem chan struct{}
}

type cachedUser struct {
	gen uint64 // invalidation generation the entry was read under
	u   model.User
	exp time.Time
}

type claims struct {
	UID  uint   `json:"uid"`
	Ver  int    `json:"ver"`
	Role string `json:"role"`
	jwt.RegisteredClaims
}

func newAuthService(cfg *config.Config, db *gorm.DB) (*authService, error) {
	secret := []byte(cfg.JWTSecret)
	if len(secret) == 0 {
		dir := filepath.Join(cfg.DataDir, "data", "security")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		path := filepath.Join(dir, "jwt.key")
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			b = []byte(crypto.RandomToken(48))
			f, oerr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if oerr == nil {
				_, werr := f.Write(b)
				cerr := f.Close()
				if werr != nil {
					return nil, werr
				}
				if cerr != nil {
					return nil, cerr
				}
			} else if errors.Is(oerr, os.ErrExist) {
				b, err = os.ReadFile(path)
				if err != nil {
					return nil, err
				}
			} else {
				return nil, oerr
			}
		} else if err != nil {
			return nil, err
		}
		secret = b
	}
	semSize := runtime.GOMAXPROCS(0)
	if semSize < 2 {
		semSize = 2
	}
	if semSize > 8 {
		semSize = 8
	}
	return &authService{db: db, secret: secret, loginHit: map[string][]time.Time{}, argonSem: make(chan struct{}, semSize)}, nil
}

func (a *authService) allowLoginIP(ip string) bool {
	now := time.Now()
	cutoff := now.Add(-loginRateWindow)
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	if len(a.loginHit) > 4096 {
		for k, ts := range a.loginHit {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(a.loginHit, k)
			}
		}
	}
	ts := a.loginHit[ip]
	i := 0
	for i < len(ts) && ts[i].Before(cutoff) {
		i++
	}
	ts = ts[i:]
	if len(ts) >= loginRateLimit {
		a.loginHit[ip] = ts
		return false
	}
	a.loginHit[ip] = append(ts, now)
	return true
}

func (a *authService) issue(u *model.User) (string, error) {
	now := time.Now()
	cl := claims{UID: u.ID, Ver: u.SessionVersion, Role: u.Role,
		RegisteredClaims: jwt.RegisteredClaims{IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(tokenTTL))}}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, cl).SignedString(a.secret)
}

func (a *authService) parse(tok string) (*claims, error) {
	cl := &claims{}
	t, err := jwt.ParseWithClaims(tok, cl, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, errors.New("bad alg")
		}
		return a.secret, nil
	})
	if err != nil || !t.Valid {
		return nil, errors.New("invalid token")
	}
	return cl, nil
}

// user loads the user (cached briefly) and validates the session version.
func (a *authService) user(cl *claims) (*model.User, error) {
	if v, ok := a.cache.Load(cl.UID); ok {
		cu := v.(cachedUser)
		// An entry written under an older generation may have been filled by a read that
		// overlapped an invalidation (the check-then-store window); never trust it.
		if cu.gen == a.gen.Load() && time.Now().Before(cu.exp) {
			if cu.u.SessionVersion != cl.Ver || !cu.u.Enabled {
				return nil, errors.New("session expired")
			}
			u := cu.u
			return &u, nil
		}
	}
	gen := a.gen.Load()
	var u model.User
	if err := a.db.Preload("Group").First(&u, cl.UID).Error; err != nil {
		return nil, err
	}
	if a.gen.Load() == gen {
		if authBeforeStoreHook != nil {
			authBeforeStoreHook() // test-only scheduling point; nil in production
		}
		// The entry carries the generation it was read under, so even a store that slips
		// in after an invalidation is rejected on the next lookup.
		a.cache.Store(cl.UID, cachedUser{u: u, exp: time.Now().Add(15 * time.Second), gen: gen})
	}
	if u.SessionVersion != cl.Ver || !u.Enabled {
		return nil, errors.New("session expired")
	}
	return &u, nil
}

// authBeforeStoreHook lets tests pause between the generation check and the cache
// store to exercise the invalidation race deterministically.
var authBeforeStoreHook func()

func (a *authService) invalidate(uid uint) {
	a.gen.Add(1)
	a.cache.Delete(uid)
}

func (s *Server) requireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.GetHeader("Authorization")
		if !strings.HasPrefix(h, "Bearer ") {
			fail(c, 401, "unauthorized", "login required")
			return
		}
		cl, err := s.auth.parse(strings.TrimSpace(h[7:]))
		if err != nil {
			fail(c, 401, "unauthorized", "invalid or expired token")
			return
		}
		u, err := s.auth.user(cl)
		if err != nil {
			fail(c, 401, "unauthorized", "session expired, please login again")
			return
		}
		c.Set(ctxUser, u)
		c.Next()
	}
}

func (s *Server) requireAdmin() gin.HandlerFunc {
	return func(c *gin.Context) {
		if cur(c).Role != model.RoleAdmin {
			fail(c, 403, "forbidden", "administrator privileges required")
			return
		}
		c.Next()
	}
}

func (s *Server) requirePasswordChanged() gin.HandlerFunc {
	return func(c *gin.Context) {
		if cur(c).MustChangePassword {
			fail(c, 403, "must_change_password", "请先修改初始密码后再继续操作")
			return
		}
		c.Next()
	}
}

func cur(c *gin.Context) *model.User {
	u, _ := c.Get(ctxUser)
	return u.(*model.User)
}

func userView(u *model.User) gin.H {
	gn := ""
	if u.Group != nil {
		gn = u.Group.Name
	}
	return gin.H{
		"id": u.ID, "username": u.Username, "role": u.Role, "group_id": u.GroupID, "group_name": gn,
		"enabled": u.Enabled, "locked": u.Locked, "must_change_password": u.MustChangePassword,
		"note": u.Note, "last_login_at": u.LastLoginAt, "created_at": u.CreatedAt,
	}
}

func (s *Server) login(c *gin.Context) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.Username == "" || in.Password == "" {
		badRequest(c, "username and password are required")
		return
	}
	if !s.auth.allowLoginIP(c.ClientIP()) {
		c.Header("Retry-After", "60")
		fail(c, 429, "rate_limited", "登录请求过于频繁，请稍后再试")
		return
	}
	verify := func(pw, hash string) (bool, bool) {
		select {
		case s.auth.argonSem <- struct{}{}:
			defer func() { <-s.auth.argonSem }()
			return crypto.VerifyPassword(pw, hash), true
		case <-c.Request.Context().Done():
			return false, false
		}
	}
	var u model.User
	if err := s.db.Preload("Group").Where("username = ?", in.Username).First(&u).Error; err != nil {
		// burn some time to equalise timing
		if _, ok := verify(in.Password, "$argon2id$v=19$m=65536,t=2,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); !ok {
			fail(c, 429, "rate_limited", "请求已取消")
			return
		}
		fail(c, 401, "invalid_credentials", "用户名或密码错误")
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
	ok, ran := verify(in.Password, u.PasswordHash)
	if !ran {
		fail(c, 429, "rate_limited", "请求已取消")
		return
	}
	if !ok {
		// Count in the database, not from the value read above: concurrent failures
		// would otherwise overwrite each other and never reach the lock threshold.
		err := s.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&model.User{}).Where("id = ?", u.ID).Update("failed_logins", gorm.Expr("failed_logins + 1")).Error; err != nil {
				return err
			}
			return tx.Model(&model.User{}).Where("id = ? AND failed_logins >= ?", u.ID, maxFailedLogin).Update("locked", true).Error
		})
		if err != nil {
			slog.Error("recording failed login", "user", u.Username, "err", err)
		}
		fail(c, 401, "invalid_credentials", "用户名或密码错误")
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
	c.JSON(200, gin.H{"token": tok, "user": userView(&u)})
}

// logout invalidates every token of the user (session_version bump) so a leaked or
// cached token cannot be used after the user has logged out.
func (s *Server) logout(c *gin.Context) {
	u := cur(c)
	if err := s.db.Model(&model.User{}).Where("id = ?", u.ID).Update("session_version", gorm.Expr("session_version + 1")).Error; err != nil {
		serverError(c, err)
		return
	}
	s.auth.invalidate(u.ID)
	c.JSON(200, gin.H{})
}

func (s *Server) me(c *gin.Context) {
	c.JSON(200, userView(cur(c)))
}

func validPassword(pw string) string {
	n := len(pw)
	if n < 6 {
		return "密码长度至少 6 位"
	}
	if n > 128 {
		return "密码长度不能超过 128 字节"
	}
	return ""
}

func (s *Server) changePassword(c *gin.Context) {
	var in struct {
		Old string `json:"old_password"`
		New string `json:"new_password"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	u := cur(c)
	if !crypto.VerifyPassword(in.Old, u.PasswordHash) {
		fail(c, 400, "wrong_password", "旧密码不正确")
		return
	}
	if msg := validPassword(in.New); msg != "" {
		badRequest(c, msg)
		return
	}
	if in.Old == in.New {
		badRequest(c, "新密码不能与旧密码相同")
		return
	}
	h, err := crypto.HashPassword(in.New)
	if err != nil {
		serverError(c, err)
		return
	}
	if err := s.db.Model(&model.User{}).Where("id = ?", u.ID).Updates(map[string]any{"password_hash": h, "must_change_password": false,
		"session_version": gorm.Expr("session_version + 1")}).Error; err != nil {
		serverError(c, err)
		return
	}
	s.auth.invalidate(u.ID)
	var updated model.User
	if err := s.db.First(&updated, u.ID).Error; err != nil {
		serverError(c, err)
		return
	}
	tok, err := s.auth.issue(&updated)
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(200, gin.H{"token": tok})
}

func goVersion() string { return runtime.Version() }
