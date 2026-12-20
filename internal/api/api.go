// Package api implements the management REST API (admin + user console).
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"yzapi/internal/gateway/convert"
	"yzapi/internal/pricing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/config"
	"yzapi/internal/crypto"
	"yzapi/internal/essink"
	"yzapi/internal/gateway"
	"yzapi/internal/logstore"
	"yzapi/internal/model"
	"yzapi/internal/settings"
)

// Engines groups optional subsystems wired in by main.
type Engines struct {
	Route      RouteEngine
	Compliance ComplianceEngine
	ES         ESSink
	Logs       *logstore.Store
}

type RouteEngine interface {
	Reload() error
	BuildVectors(ctx context.Context, ids []uint) (built, failed int, err error)
	Preview(ctx context.Context, text string, msgCount int) (PreviewResult, error)
}

type PreviewResult struct {
	Label      string
	Source     string
	Confidence float64
	GroupID    uint
	TopK       model.JSON
	Normalized string
	LatencyMs  int64
}

type ComplianceEngine interface {
	Reload() error
	BuildVectors(ctx context.Context, ids []uint) (built, failed int, err error)
	Test(ctx context.Context, text string) gateway.ComplianceVerdict
}

type ESSink interface {
	Status() essink.Status
	Test(ctx context.Context, cfg settings.Elasticsearch) (version string, err error)
}

type Server struct {
	probeOnce     sync.Once
	probeSlots    chan struct{}
	reasoningWake chan struct{}
	// adminMu serialises every operation that can reduce the number of enabled
	// administrators (disable / demote / delete), so the count check and the write
	// form one critical section instead of two racing requests both seeing "2 admins".
	adminMu sync.Mutex
	checks  recentChecks
	cfg     *config.Config
	db      *gorm.DB
	gw      *gateway.Gateway
	st      *settings.Store
	cipher  *crypto.Cipher
	eng     Engines
	pricer  *pricing.Service
	imports *importPlans // previewed price catalogs waiting for apply
	auth    *authService
	version string
	started time.Time
	vec     vectorRuntime
}

func New(cfg *config.Config, db *gorm.DB, gw *gateway.Gateway, st *settings.Store, cipher *crypto.Cipher, eng Engines, version string) (*Server, error) {
	if cipher != nil {
		if err := st.SetCipher(cipher); err != nil {
			return nil, fmt.Errorf("init settings cipher: %w", err)
		}
		if err := migrateConfigSnapshotSecrets(db, cipher); err != nil {
			return nil, fmt.Errorf("migrate snapshot secrets: %w", err)
		}
	}
	a, err := newAuthService(cfg, db)
	if err != nil {
		return nil, err
	}
	if err := pricing.Seed(db); err != nil {
		return nil, fmt.Errorf("seed price table: %w", err)
	}
	pr, err := pricing.New(db, st)
	if err != nil {
		return nil, fmt.Errorf("load price table: %w", err)
	}
	if err := pricing.MigrateLedger(db, st); err != nil {
		return nil, fmt.Errorf("migrate cost ledger: %w", err)
	}
	gw.SetPricer(pr)
	convert.SetReasoningToContent(st.Get().Basic.ReasoningToContent)
	st.OnApply(func(all settings.All) {
		// Settings changes only affect the display currency and rate; the price rows
		// themselves are reloaded by every write path with reloadPrices. A failure here
		// is still logged rather than dropped.
		if err := pr.Reload(); err != nil {
			slog.Error("price table reload after settings change failed; runtime keeps the previous copy", "err", err)
		}
		convert.SetReasoningToContent(all.Basic.ReasoningToContent)
	})
	return &Server{reasoningWake: make(chan struct{}, 1), cfg: cfg, db: db, gw: gw, st: st, cipher: cipher, eng: eng, auth: a, version: version, started: time.Now(), pricer: pr, imports: newImportPlans()}, nil
}

// SetEngines installs subsystems after construction (they need the server's embed func).
func (s *Server) SetEngines(e Engines) { s.eng = e }

// Register mounts all routes on the engine.
func (s *Server) Register(r *gin.Engine) {
	pub := r.Group("/api/public")
	pub.GET("/info", s.publicInfo)

	privateView := func(c *gin.Context) {
		c.Header("Cache-Control", "private, no-store")
		c.Set("consolePublic", s.st.Get().Operation.PublicMode)
	}
	auth := r.Group("/api/auth", privateView)
	auth.POST("/login", s.login)
	auth.POST("/register", s.register)
	auth.GET("/oauth/start", s.oauthStart)
	auth.GET("/oauth/callback", s.oauthCallback)
	auth.POST("/oauth/mfa", s.oauthVerifyMFA)
	auth.POST("/logout", s.requireAuth(), s.logout)
	auth.GET("/me", s.requireAuth(), s.me)
	auth.POST("/change-password", s.requireAuth(), s.changePassword)
	auth.POST("/totp/setup", s.requireAuth(), s.requirePasswordChanged(), s.setupTOTP)
	auth.POST("/totp/enable", s.requireAuth(), s.requirePasswordChanged(), s.enableTOTP)
	auth.POST("/totp/disable", s.requireAuth(), s.requirePasswordChanged(), s.disableTOTP)

	admin := r.Group("/api/admin", s.requireAuth(), s.requirePasswordChanged(), s.requireAdmin())
	{
		cs := admin.Group("/config/snapshots")
		cs.GET("", s.listConfigSnapshots)
		cs.POST("", s.createConfigSnapshot)
		cs.GET("/:id", s.getConfigSnapshot)
		cs.POST("/:id/restore", s.restoreConfigSnapshot)
		admin.GET("/overview/live", s.overviewLive)
		admin.GET("/overview/usage", s.overviewUsage)
		admin.GET("/providers", s.listProviders)
		admin.GET("/models", s.listModels)
		admin.GET("/system/info", s.systemInfo)
		bk := admin.Group("/backups", s.requireWriteAdmin())
		bk.GET("", s.listBackups)
		bk.POST("", s.createBackup)
		bk.GET("/:name/download", s.downloadBackup)
		bk.DELETE("/:name", s.deleteBackup)
		bk.POST("/restore", s.restoreBackup)

		acc := admin.Group("/accounts", s.autoSnapshot())
		acc.GET("", s.listAccounts)
		acc.POST("", s.createAccount)
		acc.POST("/discover", s.discoverModels)
		acc.POST("/test", s.testAccount)
		acc.GET("/:id", s.getAccount)
		acc.PUT("/:id", s.updateAccount)
		acc.DELETE("/:id", s.deleteAccount)
		acc.PATCH("/:id/enabled", s.setAccountEnabled)
		acc.POST("/:id/reset-health", s.resetAccountHealth)
		acc.GET("/:id/errors", s.accountErrors)
		acc.POST("/:id/test-model", s.testAccountModel)
		acc.GET("/:id/probe-history", s.probeHistory)
		acc.POST("/:id/probe-history/:probe/retry", s.requireWriteAdmin(), s.retryCleanup)
		acc.POST("/:id/test-capability", s.testCapability)
		acc.POST("/:id/test-effort", s.testEffort)
		acc.PATCH("/:id/mapping-capabilities", s.applyCapabilities)
		acc.POST("/:id/cache-check", s.cacheCheckAccount)
		acc.PUT("/:id/mappings", s.updateAccountMappings)

		mg := admin.Group("/model-groups", s.autoSnapshot())
		mg.GET("", s.listModelGroups)
		mg.POST("", s.createModelGroup)
		mg.GET("/:id", s.getModelGroup)
		mg.PUT("/:id", s.updateModelGroup)
		mg.DELETE("/:id", s.deleteModelGroup)

		us := admin.Group("/users")
		us.GET("", s.listUsers)
		us.POST("", s.createUser)
		us.GET("/:id", s.getUser)
		us.PUT("/:id", s.updateUser)
		us.DELETE("/:id", s.deleteUser)
		us.PATCH("/:id/enabled", s.setUserEnabled)
		us.POST("/:id/reset-password", s.resetUserPassword)
		us.POST("/:id/unlock", s.unlockUser)
		us.POST("/:id/balance", s.adjustUserBalance)

		rc := admin.Group("/redemption-codes")
		rc.GET("", s.listRedemptionCodes)
		rc.POST("", s.createRedemptionCodes)
		rc.DELETE("/:id", s.deleteRedemptionCode)

		ic := admin.Group("/invite-codes")
		ic.GET("", s.listInviteCodes)
		ic.POST("", s.createInviteCode)
		ic.DELETE("/:id", s.deleteInviteCode)

		an := admin.Group("/announcements")
		an.GET("", s.listAdminAnnouncements)
		an.POST("", s.createAnnouncement)
		an.PUT("/:id", s.updateAnnouncement)
		an.DELETE("/:id", s.deleteAnnouncement)

		ug := admin.Group("/user-groups")
		ug.GET("", s.listUserGroups)
		ug.POST("", s.createUserGroup)
		ug.GET("/:id", s.getUserGroup)
		ug.PUT("/:id", s.updateUserGroup)
		ug.DELETE("/:id", s.deleteUserGroup)
		ug.PATCH("/:id/enabled", s.setUserGroupEnabled)

		lg := admin.Group("/logs")
		lg.GET("", s.listLogs)
		lg.GET("/filters", s.logFilters)
		lg.GET("/diagnostics", s.logDiagnostics)
		lg.GET("/:id", s.getLog)
		lg.GET("/:id/body", s.requireWriteAdmin(), s.getLogBody)

		admin.GET("/usage", s.adminUsage)
		pr := admin.Group("/prices", s.autoSnapshot())
		pr.GET("", s.listPrices)
		pr.POST("", s.createPrice)
		pr.PUT("/:id", s.updatePrice)
		pr.DELETE("/:id", s.deletePrice)
		pr.POST("/reset-builtin", s.resetBuiltinPrices)
		// Preview endpoints are read-only (autoSnapshot skips /prices/import); apply
		// snapshots itself right before the write.
		pr.POST("/import", s.importPrices)
		pr.POST("/import-file", s.importPricesFile)
		pr.POST("/import/apply", s.importApply)
		pr.GET("/lookup", s.lookupPrice)
		admin.POST("/usage/rebuild", s.rebuildUsage)
		admin.POST("/runtime/reload", s.reloadRuntime) // recovery after a committed write whose refresh failed
		admin.GET("/usage/reconcile", s.reconcileUsage)
		admin.GET("/usage/metering", s.meteringStatus)

		se := admin.Group("/settings", s.autoSnapshot())
		se.GET("", s.getSettings)
		se.PUT("/basic", s.putBasic)
		se.PUT("/pricing", s.putPricing)
		se.PUT("/performance", s.putPerformance)
		se.PUT("/vector", s.putVector)
		se.POST("/vector/test", s.testVector)
		se.PUT("/smart_route", s.putSmartRoute)
		se.PUT("/compliance", s.putCompliance)
		se.PUT("/elasticsearch", s.putElasticsearch)
		se.PUT("/backup", s.putBackup)
		se.PUT("/operation", s.putOperation)
		se.POST("/elasticsearch/test", s.testElasticsearch)
		se.GET("/elasticsearch/status", s.esStatus)

		s.registerRouteAPI(admin.Group("/route"))
		s.registerComplianceAPI(admin.Group("/compliance"))
	}

	user := r.Group("/api/user", privateView, s.requireAuth(), s.requirePasswordChanged())
	{
		user.GET("/models", s.userModels)
		user.GET("/keys", s.listMyKeys)
		user.POST("/keys", s.createMyKey)
		user.PUT("/keys/:id", s.renameMyKey)
		user.PATCH("/keys/:id/enabled", s.setMyKeyEnabled)
		user.DELETE("/keys/:id", s.deleteMyKey)
		user.GET("/usage", s.userUsage)
		user.GET("/logs", s.userLogs)
		user.GET("/group", s.userGroup)
		user.GET("/balance", s.userBalance)
		user.GET("/balance/history", s.balanceHistory)
		user.POST("/redeem", s.redeemCode)
		user.GET("/announcements", s.userAnnouncements)
	}
}

// ---------- helpers ----------

func fail(c *gin.Context, status int, code, msg string) {
	c.AbortWithStatusJSON(status, gin.H{"error": msg, "code": code})
}

func badRequest(c *gin.Context, msg string) { fail(c, 400, "bad_request", msg) }
func notFound(c *gin.Context)               { fail(c, 404, "not_found", "resource not found") }
func serverError(c *gin.Context, err error) {
	if c.GetBool("consolePublic") {
		slog.Error("public console request failed", "path", c.FullPath(), "error", err)
		fail(c, 500, "internal_error", "Service temporarily unavailable")
		return
	}
	fail(c, 500, "internal_error", err.Error())
}

func idParam(c *gin.Context) (uint, bool) {
	n, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || n == 0 {
		badRequest(c, "invalid id")
		return 0, false
	}
	return uint(n), true
}

type pageParams struct {
	Page, Size int
	Offset     int
}

func paging(c *gin.Context) pageParams {
	p, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	sz, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if p < 1 {
		p = 1
	}
	if sz < 1 {
		sz = 20
	}
	if sz > 200 {
		sz = 200
	}
	return pageParams{Page: p, Size: sz, Offset: (p - 1) * sz}
}

func listResp(c *gin.Context, items any, total int64) {
	c.JSON(200, gin.H{"items": items, "total": total})
}

const maxCustomTimeSpan = 366 * 24 * time.Hour

// parseTimeRange parses range/from/to query params and rejects inverted or excessive custom spans.
func parseTimeRange(c *gin.Context) (from, to time.Time, msg string) {
	to = time.Now()
	switch c.DefaultQuery("range", "7d") {
	case "1h":
		from = to.Add(-time.Hour)
	case "24h":
		from = to.Add(-24 * time.Hour)
	case "7d":
		from = to.AddDate(0, 0, -7)
	case "30d":
		from = to.AddDate(0, 0, -30)
	case "90d":
		from = to.AddDate(0, 0, -90)
	case "custom":
		if q := c.Query("from"); q != "" {
			f, err := time.Parse(time.RFC3339, q)
			if err != nil {
				return time.Time{}, time.Time{}, "起始时间格式无效（需 RFC3339）"
			}
			from = f
		} else {
			from = to.AddDate(0, 0, -7)
		}
		if q := c.Query("to"); q != "" {
			t, err := time.Parse(time.RFC3339, q)
			if err != nil {
				return time.Time{}, time.Time{}, "结束时间格式无效（需 RFC3339）"
			}
			to = t
		}
		if to.Before(from) {
			return time.Time{}, time.Time{}, "结束时间不能早于起始时间"
		}
		if to.Sub(from) > maxCustomTimeSpan {
			return time.Time{}, time.Time{}, "自定义时间跨度不能超过 366 天"
		}
	default:
		from = to.AddDate(0, 0, -7)
	}
	return from, to, ""
}

// timeRange parses range/from/to query params, clamping invalid custom spans safely.
func timeRange(c *gin.Context) (from, to time.Time) {
	from, to, msg := parseTimeRange(c)
	if msg != "" {
		to = time.Now()
		from = to.AddDate(0, 0, -7)
	}
	return from, to
}

func queryUint(c *gin.Context, key string) uint {
	n, _ := strconv.ParseUint(c.Query(key), 10, 64)
	return uint(n)
}

func queryBool(c *gin.Context, key string) (val bool, set bool) {
	v := c.Query(key)
	if v == "" {
		return false, false
	}
	return v == "true" || v == "1", true
}

func isNotFound(err error) bool { return errors.Is(err, gorm.ErrRecordNotFound) }

// conflictOrServerError answers a write error: a unique-constraint violation becomes a
// friendly 409 with msg, anything else (locked database, disk full, ...) stays a 500 so
// the operator sees the real cause instead of a misleading "already exists".
func conflictOrServerError(c *gin.Context, err error, msg string) {
	if uniqueViolation(err) { // driver error code via gorm.ErrDuplicatedKey, see uniqueViolation
		fail(c, 409, "duplicate", msg)
		return
	}
	serverError(c, err)
}

// likeEscape builds a contains-pattern for `col LIKE ? ESCAPE '\\'`. The ESCAPE clause is
// mandatory: SQLite has no default escape character, so without it a search for "gpt_4"
// silently matches nothing (backslash taken literally). PostgreSQL defaults to backslash,
// where the clause is a no-op.
func likeEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "%", `\%`)
	s = strings.ReplaceAll(s, "_", `\_`)
	return "%" + s + "%"
}

func (s *Server) publicInfo(c *gin.Context) {
	all := s.st.Get()
	b := all.Basic
	op := all.Operation
	c.JSON(200, gin.H{
		"site_name":           b.SiteName,
		"version":             s.version,
		"base_url":            b.BaseURL,
		"currency":            s.pricer.Currency(),
		"public_mode":         op.PublicMode,
		"allow_registration":  op.PublicMode && op.AllowRegistration,
		"require_invite_code": op.PublicMode && op.RequireInviteCode,
		"oauth_enabled":       op.OAuthEnabled,
		"oauth_provider_name": op.OAuthProviderName,
		"balance_enabled":     op.BalanceEnabled,
	})
}

func (s *Server) systemInfo(c *gin.Context) {
	c.JSON(200, gin.H{
		"version":    s.version,
		"go_version": goVersion(),
		"db_driver":  s.cfg.DBDriver,
		"uptime_sec": int64(time.Since(s.started).Seconds()),
		"started_at": s.started,
		"data_dir":   s.cfg.DataDir,
	})
}

func maskKey(k string) string {
	if len(k) <= 10 {
		return "******"
	}
	return k[:6] + "…" + k[len(k)-4:]
}

var _ = http.StatusOK
