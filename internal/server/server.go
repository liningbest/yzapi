// Package server wires HTTP routing: data plane, management API and the embedded SPA.
package server

import (
	"crypto/subtle"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/api"
	"yzapi/internal/config"
	"yzapi/internal/gateway"
	"yzapi/web"
)

// MetricsExtra adds subsystem gauges to the /metrics output.
type MetricsExtra = gateway.ExtraMetrics

func New(cfg *config.Config, db *gorm.DB, gw *gateway.Gateway, mgmt *api.Server, extra ...MetricsExtra) *http.Server {
	if !cfg.Dev {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	if len(cfg.TrustedProxies) > 0 {
		if err := r.SetTrustedProxies(cfg.TrustedProxies); err != nil {
			slog.Error("invalid YZAPI_TRUSTED_PROXIES; falling back to trusting no proxies", "err", err)
			_ = r.SetTrustedProxies(nil)
		}
	} else {
		// Direct deployment default: never trust client-spoofable X-Forwarded-For headers.
		_ = r.SetTrustedProxies(nil)
	}
	r.Use(gin.Recovery(), requestLogger(cfg.Dev), securityHeaders())
	r.RedirectTrailingSlash = false

	// Health
	r.GET("/health/live", func(c *gin.Context) { c.JSON(200, gin.H{"status": "ok"}) })
	r.GET("/health/ready", func(c *gin.Context) {
		sqlDB, err := db.DB()
		if err != nil || sqlDB.Ping() != nil || gw.Snapshot() == nil {
			c.JSON(503, gin.H{"status": "not_ready"})
			return
		}
		c.JSON(200, gin.H{"status": "ok"})
	})

	// Prometheus metrics
	r.GET("/metrics", func(c *gin.Context) {
		if cfg.MetricsToken != "" {
			want := "Bearer " + cfg.MetricsToken
			got := c.GetHeader("Authorization")
			if len(got) != len(want) || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
				c.JSON(401, gin.H{"error": "unauthorized"})
				return
			}
		}
		c.Header("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		c.Status(200)
		gw.WriteMetrics(c.Writer, extra...)
	})

	// Data plane (plain net/http handlers for minimal overhead)
	v1 := r.Group("/v1")
	v1.GET("/models", gin.WrapF(gw.HandleModels))
	v1.POST("/chat/completions", gin.WrapF(gw.HandleChat))
	v1.POST("/responses", gin.WrapF(gw.HandleResponses))
	v1.GET("/responses", gin.WrapF(gw.HandleResponsesWS))
	v1.GET("/codex/models", gin.WrapF(gw.HandleCodexModels))
	r.GET("/backend-api/codex/models", gin.WrapF(gw.HandleCodexModels))
	v1.POST("/responses/compact", gin.WrapF(gw.HandleCompact))
	v1.GET("/responses/:id", gin.WrapF(gw.HandleResource))
	v1.DELETE("/responses/:id", gin.WrapF(gw.HandleResource))
	v1.POST("/responses/:id/cancel", gin.WrapF(gw.HandleResource))
	v1.GET("/responses/:id/input_items", gin.WrapF(gw.HandleResource))
	v1.POST("/files", gin.WrapF(gw.HandleFiles))
	v1.GET("/files", gin.WrapF(gw.HandleFiles))
	v1.GET("/files/:id", gin.WrapF(gw.HandleResource))
	v1.GET("/files/:id/content", gin.WrapF(gw.HandleResource))
	v1.DELETE("/files/:id", gin.WrapF(gw.HandleResource))
	v1.POST("/messages", gin.WrapF(gw.HandleMessages))
	v1.POST("/messages/count_tokens", gin.WrapF(gw.HandleCountTokens))
	v1.GET("/models/:id", gin.WrapF(gw.HandleModel))
	v1.POST("/embeddings", gin.WrapF(gw.HandleEmbeddings))
	v1.POST("/images/generations", gin.WrapF(gw.HandleImages))
	v1.POST("/images/edits", gin.WrapF(gw.HandleImageEdits))
	v1.POST("/images/variations", gin.WrapF(gw.HandleImageVariations))
	// Some clients omit /v1 or double it; be forgiving.
	r.POST("/chat/completions", gin.WrapF(gw.HandleChat))
	r.POST("/messages", gin.WrapF(gw.HandleMessages))
	r.POST("/messages/count_tokens", gin.WrapF(gw.HandleCountTokens))
	r.POST("/v1/v1/chat/completions", gin.WrapF(gw.HandleChat))
	r.GET("/models", gin.WrapF(gw.HandleModels))
	// Google Gemini native surface (Gemini CLI, google-genai SDKs): /v1beta/models/{m}:generateContent etc.
	r.Any("/v1beta/*rest", gin.WrapF(gw.HandleGemini))
	// /v1/models/{m}:generateContent collides with the OpenAI GET /v1/models/:id route only by
	// method, so the POST form is dispatched to the Gemini handler as well.
	v1.POST("/models/*rest", gin.WrapF(gw.HandleGemini))

	// Management API
	mgmt.Register(r)

	// SPA; unknown POST /v1/<path> goes to custom (non-chat JSON) endpoints first.
	mountSPA(r, gw.HandleCustom)

	return &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           dataPlaneCORS(r), // browser-based clients hit /v1 directly; /api and /metrics stay same-origin
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

func isDataPlanePath(p string) bool {
	return strings.HasPrefix(p, "/v1/") ||
		strings.HasPrefix(p, "/v1beta/") ||
		p == "/chat/completions" ||
		p == "/messages" ||
		p == "/messages/count_tokens" ||
		p == "/backend-api/codex/models" ||
		p == "/models"
}

// Some SDKs add /v1 automatically, others use the literal supplied base URL.
// Normalize only the Files collection and resource paths, before Gin dispatch,
// without redirecting multipart bodies or changing arbitrary custom routes.
func canonicalFilePath(p string) string {
	base := strings.TrimSuffix(p, "/")
	for _, prefix := range []string{"/files", "/v1/v1/files", "/v1/files"} {
		if base == prefix {
			return "/v1/files"
		}
		if tail, ok := strings.CutPrefix(base, prefix+"/"); ok && gateway.ValidFileID(strings.TrimSuffix(tail, "/content")) {
			return "/v1/files/" + tail
		}
	}
	return p
}

func dataPlaneCORS(next http.Handler) http.Handler {
	cors := gateway.CORS(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path := canonicalFilePath(r.URL.Path); path != r.URL.Path {
			r = r.Clone(r.Context())
			r.URL.Path, r.URL.RawPath = path, ""
		}
		if isDataPlanePath(r.URL.Path) {
			cors.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func mountSPA(r *gin.Engine, custom http.HandlerFunc) {
	// Unmatched /v1 calls go to the custom-endpoint handler: POST for synchronous calls,
	// asynchronous task creation and task sub-actions; GET / DELETE for task queries,
	// downloads and cancellation. It authenticates before revealing whether a path exists.
	isCustom := func(c *gin.Context) bool {
		if !strings.HasPrefix(c.Request.URL.Path, "/v1/") {
			return false
		}
		switch c.Request.Method {
		case http.MethodPost, http.MethodGet, http.MethodDelete:
			return true
		}
		return false
	}
	dist, err := fs.Sub(web.Dist, "dist")
	if err != nil {
		slog.Warn("embedded frontend not found; UI disabled")
		return
	}
	if _, err := fs.Stat(dist, "index.html"); err != nil {
		slog.Warn("embedded frontend missing index.html; build the web app first")
		r.NoRoute(func(c *gin.Context) {
			if isCustom(c) {
				custom(c.Writer, c.Request)
				return
			}
			if strings.HasPrefix(c.Request.URL.Path, "/api/") || strings.HasPrefix(c.Request.URL.Path, "/v1/") {
				c.JSON(404, gin.H{"error": "not found"})
				return
			}
			c.String(200, "YZ AI Gateway is running. Web UI is not bundled in this build.")
		})
		return
	}
	fileServer := http.FileServer(http.FS(dist))
	index, _ := fs.ReadFile(dist, "index.html")
	r.NoRoute(func(c *gin.Context) {
		if isCustom(c) {
			custom(c.Writer, c.Request)
			return
		}
		p := c.Request.URL.Path
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/v1/") {
			c.JSON(404, gin.H{"error": "not found", "code": "not_found"})
			return
		}
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
			c.Status(405)
			return
		}
		clean := path.Clean(p)
		if clean != "/" {
			if f, err := dist.Open(strings.TrimPrefix(clean, "/")); err == nil {
				if st, err := f.Stat(); err == nil && !st.IsDir() {
					f.Close()
					if strings.HasPrefix(clean, "/assets/") {
						c.Header("Cache-Control", "public, max-age=31536000, immutable")
					}
					fileServer.ServeHTTP(c.Writer, c.Request)
					return
				}
				f.Close()
			}
		}
		c.Header("Cache-Control", "no-cache")
		c.Data(200, "text/html; charset=utf-8", index)
	})
}

func requestLogger(dev bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		if !dev && c.Writer.Status() < 500 {
			return
		}
		slog.Info("http", "method", c.Request.Method, "path", c.Request.URL.Path, "status", c.Writer.Status(),
			"ms", time.Since(start).Milliseconds(), "ip", c.ClientIP())
	}
}

func securityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "SAMEORIGIN")
		c.Header("Referrer-Policy", "same-origin")
		c.Next()
	}
}
