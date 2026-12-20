// Package gateway implements the data plane: authentication, authorization,
// concurrency control, routing, upstream forwarding and accounting.
package gateway

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"yzapi/internal/config"
	"yzapi/internal/crypto"
	"yzapi/internal/logstore"
	"yzapi/internal/metrics"
	"yzapi/internal/model"
	"yzapi/internal/settings"
)

// RouteResult is produced by a Router for a virtual-model request.
type RouteResult struct {
	Label      string // simple | complex
	Source     string // rule | context | vector | fallback
	Confidence float64
	GroupID    uint
	TopK       model.JSON
	Normalized string
	LatencyMs  int64
}

// Router decides which model group serves a virtual-model request.
type Router interface {
	Decide(ctx context.Context, requestID, text string, msgCount int) RouteResult
}

// GenerationRouter decides with the smart-route configuration of the request's
// snapshot generation instead of reading live settings; the gateway prefers it.
type GenerationRouter interface {
	DecideWith(ctx context.Context, requestID, text string, msgCount int, cfg settings.SmartRoute) RouteResult
}

// ComplianceVerdict is produced by a Checker.
type ComplianceVerdict struct {
	Hit          bool
	Block        bool
	Action       string
	RiskLevel    string
	DetectMethod string
	PolicyGroup  string
	PolicyID     uint
	Evidence     string
	Confidence   float64
	Hits         model.JSON
	// Degraded: the semantic pass could not run (vector service failure).
	Degraded       bool
	DegradedReason string
}

// Checker inspects request text before it is forwarded.
type Checker interface {
	Check(ctx context.Context, text string) ComplianceVerdict
}

type Gateway struct {
	bindings responseBindings
	cfg      *config.Config
	db       *gorm.DB
	cipher   *crypto.Cipher
	settings *settings.Store
	logs     *logstore.Store

	snap          snapshotHolder
	keys          *keyCache
	health        *healthTracker
	sticky        *stickyStore
	quota         *quotaTracker
	balance       *balanceTracker
	windows       *windowTracker
	gate          *gate
	groups        *counterMap
	rates         *rateLimiter
	wsConnections wsConnections
	apikeys       *counterMap
	accounts      *counterMap

	transport    atomic.Pointer[config.SafeTransport]
	client       atomic.Pointer[http.Client]
	probeClient  atomic.Pointer[http.Client]
	probeProxies sync.Map
	proxyClients sync.Map // proxyURL -> *proxyClientEntry

	router  atomic.Pointer[Router]
	checker atomic.Pointer[Checker]
	pricer  atomic.Pointer[Pricer]

	activeUsers    activeSet
	streamCount    atomic.Int64
	AuditLogger    func(*model.AuditLog)
	DecisionLogger func(*model.RouteDecision)
	BodySink       BodySink

	images         imageStore
	continuations  localConversations
	bodyBudget     *budget
	trustedProxies *config.TrustedProxyMatcher
	Metrics        Metrics

	// Background loops (quota refresh, async task reconciliation), stopped by Close.
	stop           chan struct{}
	stopOnce       sync.Once
	stopCtx        context.Context // cancelled by Close: aborts background upstream calls
	stopCancel     context.CancelFunc
	wg             sync.WaitGroup
	reconcileEvery time.Duration
}

// Metrics holds request-level counters exported at /metrics.
type Metrics struct {
	Binding            *metrics.Histogram
	BindingFailed      metrics.Counter
	Dispatch           *metrics.Histogram
	Requests           *metrics.LabeledCounter // result, api_type
	Tokens             *metrics.LabeledCounter // kind
	Latency            *metrics.Histogram
	UpstreamAttempts   *metrics.LabeledCounter // outcome
	ComplianceDegraded metrics.Counter
	ComplianceBlocked  metrics.Counter
	lastDegraded       atomic.Int64 // unix seconds
	lastDegradedLog    atomic.Int64
}

func newMetrics() Metrics {
	return Metrics{
		Binding:          metrics.NewHistogram([]float64{.0001, .0005, .001, .002, .005, .01, .025, .05, .1, .25, .5, 1, 5}),
		Dispatch:         metrics.NewHistogram([]float64{.0001, .0005, .001, .002, .005, .01, .025, .05, .1, .25, .5, 1, 5}),
		Requests:         metrics.NewLabeledCounter(),
		Tokens:           metrics.NewLabeledCounter(),
		Latency:          metrics.NewHistogram([]float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120}),
		UpstreamAttempts: metrics.NewLabeledCounter(),
	}
}

// Pricer estimates the cost of an attempt in the base currency (micro-units).
// Pricer estimates the cost of one attempt in ledger micro-units (USD). cached and
// cacheWrite are the parts of prompt read from / written to a prompt cache.
type Pricer interface {
	Cost(provider, model string, prompt, completion, cached, cacheWrite int64) (micros int64, known bool)
}

// DetailedPricer is an optional extension of Pricer that supports long-TTL cache
// write pricing, long-context tiered surcharges, and service_tier multipliers.
type WindowPricer interface {
	CostWindow(provider, name string, prompt, completion, cached, cacheWrite, cacheWriteLong int64, serviceTier, window string) (int64, bool)
}
type DetailedPricer interface {
	Pricer
	CostDetailed(provider, model string, prompt, completion, cached, cacheWrite, cacheWriteLong int64, serviceTier string) (micros int64, known bool)
}

// BodySink receives request/response bodies for external audit storage.
type BodySink interface {
	Enabled() bool
	Limits() (reqBytes, respBytes int)
	Record(l *model.CallLog, reqBody, respBody []byte, reqTruncated, respTruncated bool)
}

func New(cfg *config.Config, db *gorm.DB, cipher *crypto.Cipher, st *settings.Store, logs *logstore.Store) (*Gateway, error) {
	g := &Gateway{
		cfg: cfg, db: db, cipher: cipher, settings: st, logs: logs,
		keys:     newKeyCache(db),
		health:   newHealthTracker(db),
		sticky:   newStickyStore(),
		quota:    newQuotaTracker(db),
		balance:  newBalanceTracker(db),
		windows:  newWindowTracker(db),
		groups:   newCounterMap(),
		rates:    newRateLimiter(),
		apikeys:  newCounterMap(),
		accounts: newCounterMap(),
		Metrics:  newMetrics(),
		stop:     make(chan struct{}),

		reconcileEvery: time.Minute,
	}
	g.balance.writer = logs.SQLiteWriter()
	g.stopCtx, g.stopCancel = context.WithCancel(context.Background())
	g.snap = snapshotHolder{db: db, cipher: cipher}
	if len(cfg.TrustedProxies) > 0 {
		m, err := config.NewTrustedProxyMatcher(cfg.TrustedProxies)
		if err != nil {
			slog.Error("invalid YZAPI_TRUSTED_PROXIES; data-plane client IP ignores forwarded headers", "err", err)
		} else {
			g.trustedProxies = m
		}
	}
	perf := st.Get().Performance
	g.gate = newGate(perf.MaxConcurrency, perf.QueueSize)
	g.bodyBudget = newBudget(effectiveBodyMemoryBytes(perf.MaxBodyMemoryMB))
	g.images.init(cfg.DataDir, perf, g.bodyBudget)
	g.buildTransport(perf)
	if err := g.Reload(); err != nil {
		return nil, err
	}
	st.OnApply(func(all settings.All) {
		g.gate.configure(all.Performance.MaxConcurrency, all.Performance.QueueSize)
		g.bodyBudget.configure(effectiveBodyMemoryBytes(all.Performance.MaxBodyMemoryMB))
		g.images.configure(all.Performance)
		g.buildTransport(all.Performance)
		// API-driven settings changes verify this refresh themselves (503 on failure);
		// the background refresh is logged so a stale snapshot is never silent.
		if err := g.Reload(); err != nil {
			slog.Error("gateway snapshot reload after settings change failed; previous snapshot stays live", "err", err)
		}
	})
	g.wg.Add(3)
	go g.quotaRefresher()
	go g.reconcileTasks()
	go g.balanceFlusher()
	return g, nil
}

func (g *Gateway) balanceFlusher() {
	defer g.wg.Done()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-g.stop:
			g.balance.flushAll()
			return
		case <-t.C:
			g.balance.flushAll()
		}
	}
}

func (g *Gateway) buildTransport(perf settings.Performance) {
	connTimeout := time.Duration(perf.UpstreamConnTimeout) * time.Second
	if connTimeout <= 0 {
		connTimeout = 10 * time.Second
	}
	tr := &http.Transport{
		MaxIdleConns:          2000,
		MaxIdleConnsPerHost:   256,
		MaxConnsPerHost:       0,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: time.Duration(max(perf.RequestTimeoutSec, 30)) * time.Second,
		ForceAttemptHTTP2:     g.cfg.UpstreamHTTP2,
		ReadBufferSize:        64 * 1024,
		WriteBufferSize:       64 * 1024,
	}
	if !g.cfg.UpstreamHTTP2 {
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{} // HTTP/1.1 only
	}
	// An explicit YZAPI_HTTP_PROXY is unconditional; otherwise follow the environment,
	// which honours NO_PROXY and never proxies loopback (a local mock or a same-host
	// relay must not take a detour through the machine's HTTP_PROXY).
	tr.Proxy = http.ProxyFromEnvironment
	if g.cfg.HTTPProxy != "" {
		if pu, err := url.Parse(g.cfg.HTTPProxy); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	// Management probes and automatic discovery have their own idle
	// pools. A slow provider must not displace inference connections.
	probe := tr.Clone()
	probe.MaxIdleConns = 32
	probe.MaxIdleConnsPerHost = 4
	probe.MaxConnsPerHost = 8
	if old := g.probeClient.Swap(&http.Client{
		Transport:     config.NewSafeTransport(probe, connTimeout, 30*time.Second, g.cfg.BlockPrivateUpstream),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}); old != nil {
		old.CloseIdleConnections()
	}
	safeTr := config.NewSafeTransport(tr, connTimeout, 30*time.Second, g.cfg.BlockPrivateUpstream)
	g.client.Store(&http.Client{
		Transport:     safeTr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
	if old := g.transport.Swap(safeTr); old != nil {
		// In-flight requests keep their own reference; only idle connections are dropped.
		old.CloseIdleConnections()
	}
	// Reset cached per-account proxy transports so updated timeout settings take effect.
	clearProxyPool(&g.proxyClients)
	clearProxyPool(&g.probeProxies)
}

func clearProxyPool(pool *sync.Map) {
	pool.Range(func(k, v any) bool {
		if entry, ok := v.(*proxyClientEntry); ok && entry.tr != nil {
			entry.tr.CloseIdleConnections()
		}
		pool.Delete(k)
		return true
	})
}

type proxyClientEntry struct {
	tr     *config.SafeTransport
	client *http.Client
}

// clientForProxy returns a cached *http.Client configured with proxyURL (or the
// default gateway client when proxyURL is empty). Fast path: zero allocations when empty.
func (g *Gateway) clientForProxy(proxyURL string) *http.Client {
	if proxyURL == "" {
		return g.client.Load()
	}
	return g.proxyClient(proxyURL, &g.proxyClients, g.client.Load(), false)
}

func (g *Gateway) proxyClient(proxyURL string, pool *sync.Map, fallback *http.Client, probe bool) *http.Client {
	if proxyURL == "" {
		return fallback
	}
	if v, ok := pool.Load(proxyURL); ok {
		return v.(*proxyClientEntry).client
	}
	pu, err := url.Parse(proxyURL)
	if err != nil || pu.Scheme == "" || pu.Host == "" {
		return fallback
	}
	perf := g.settings.Get().Performance
	connTimeout := time.Duration(perf.UpstreamConnTimeout) * time.Second
	if connTimeout <= 0 {
		connTimeout = 10 * time.Second
	}
	maxIdle, maxIdleHost, maxConns := 512, 64, 0
	if probe {
		maxIdle, maxIdleHost, maxConns = 32, 4, 8
	}
	tr := &http.Transport{
		MaxIdleConns:          maxIdle,
		MaxIdleConnsPerHost:   maxIdleHost,
		MaxConnsPerHost:       maxConns,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: time.Duration(max(perf.RequestTimeoutSec, 30)) * time.Second,
		ForceAttemptHTTP2:     g.cfg.UpstreamHTTP2,
		ReadBufferSize:        64 * 1024,
		WriteBufferSize:       64 * 1024,
		Proxy:                 http.ProxyURL(pu),
	}
	if !g.cfg.UpstreamHTTP2 {
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	safeTr := config.NewSafeTransport(tr, connTimeout, 30*time.Second, g.cfg.BlockPrivateUpstream)
	entry := &proxyClientEntry{
		tr: safeTr,
		client: &http.Client{
			Transport:     safeTr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	actual, loaded := pool.LoadOrStore(proxyURL, entry)
	if loaded {
		safeTr.CloseIdleConnections()
		return actual.(*proxyClientEntry).client
	}
	return entry.client
}

// Reload rebuilds the routing snapshot and invalidates caches.
func (g *Gateway) Reload() error {
	sr := g.settings.Get().SmartRoute
	if err := g.snap.rebuild(sr); err != nil {
		slog.Error("rebuild snapshot", "err", err)
		return err
	}
	g.keys.invalidate()
	snap := g.snap.get()
	g.groups.prune(func(id uint) bool { _, ok := snap.Groups[id]; return ok })
	g.accounts.prune(func(id uint) bool { _, ok := snap.Accounts[id]; return ok })
	return nil
}

func (g *Gateway) InvalidateKeys()                                  { g.keys.invalidate() }
func (g *Gateway) ResetHealth(id uint)                              { g.health.reset(id) }
func (g *Gateway) RecoverAccountKey(id uint, key string)            { g.health.okKey(id, crypto.HashAPIKey(key)) }
func (g *Gateway) AccountErrorHistory(id uint) []UpstreamErrorEntry { return g.health.ErrorHistory(id) }
func (g *Gateway) UserBalanceMicros(userID uint) int64              { return g.balance.balanceOf(userID) }
func (g *Gateway) LookupUserBalanceMicros(userID uint) (int64, bool) {
	return g.balance.lookupBalance(userID)
}
func (g *Gateway) CreditUserBalance(userID uint, deltaMicros int64) {
	g.balance.credit(userID, deltaMicros)
}
func (g *Gateway) InvalidateUserBalance(userID uint) { g.balance.invalidate(userID) }
func (g *Gateway) SetRouter(r Router)                { g.router.Store(&r) }
func (g *Gateway) SetChecker(c Checker)              { g.checker.Store(&c) }
func (g *Gateway) SetPricer(p Pricer)                { g.pricer.Store(&p) }
func (g *Gateway) Snapshot() *Snapshot               { return g.snap.get() }
func (g *Gateway) HTTPClient() *http.Client          { return g.client.Load() }
func (g *Gateway) HTTPClientForProxy(proxyURL string) *http.Client {
	return g.proxyClient(proxyURL, &g.probeProxies, g.probeClient.Load(), true)
}

// Busy reports foreground queue pressure without traversing accounts.
func (g *Gateway) Busy() bool {
	_, _, waiting, _ := g.gate.stats()
	return waiting > 0
}
func (g *Gateway) Cipher() *crypto.Cipher   { return g.cipher }
func (g *Gateway) GroupUsage(id uint) int64 { return g.quota.usage(id) }

// MonthUsage is a group's or a user's consumption this month: tokens and billed micros.
type MonthUsage struct{ Tokens, BillMicros int64 }

// GroupMonth returns a user group's consumption this month.
func (g *Gateway) GroupMonth(id uint) MonthUsage {
	u := g.quota.group(id)
	return MonthUsage{u.Tokens, u.Bill}
}

// UserMonth returns a user's consumption this month (all groups the user was in).
func (g *Gateway) UserMonth(id uint) MonthUsage {
	u := g.quota.user(id)
	return MonthUsage{u.Tokens, u.Bill}
}

func (g *Gateway) quotaRefresher() {
	defer g.wg.Done()
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-t.C:
			g.quota.refresh()
			g.rates.prune(10 * time.Minute)
			g.sticky.prune()
			g.images.prune(time.Now())
			g.balance.pruneSettled()
		}
	}
}

// ---- Live metrics for the overview page ----

type AccountLoad struct {
	ID       uint       `json:"id"`
	Name     string     `json:"name"`
	Provider string     `json:"provider"`
	Priority int        `json:"priority"`
	Current  int64      `json:"current"`
	Limit    int64      `json:"limit"`
	Util     float64    `json:"util"`
	Health   string     `json:"health"`
	Until    *time.Time `json:"cooldown_until,omitempty"`
	LastErr  string     `json:"last_error,omitempty"`
}

type GroupLoad struct {
	ID      uint    `json:"id"`
	Name    string  `json:"name"`
	Current int64   `json:"current"`
	Limit   int64   `json:"limit"`
	Util    float64 `json:"util"`
	Used    int64   `json:"tokens_used"`
	Quota   int64   `json:"token_quota"`
	// Billed amount this month and its cap, in the display currency (filled by the API
	// from the micros below).
	MoneyUsed        float64 `json:"money_used"`
	MoneyQuota       float64 `json:"money_quota"`
	MoneyUsedMicros  int64   `json:"-"`
	MoneyQuotaMicros int64   `json:"-"`
}

type LiveStats struct {
	Images      ImageStats    `json:"images"`
	ActiveUsers int           `json:"active_users"`
	Streams     int64         `json:"streams"`
	Inflight    int           `json:"inflight"`
	Limit       int           `json:"limit"`
	Waiting     int           `json:"waiting"`
	QueueSize   int           `json:"queue_size"`
	Accounts    []AccountLoad `json:"accounts"`
	Groups      []GroupLoad   `json:"groups"`
}

func (g *Gateway) Live() LiveStats {
	inflight, limit, waiting, queue := g.gate.stats()
	ls := LiveStats{Images: g.images.stats(), ActiveUsers: g.activeUsers.count(), Streams: g.streamCount.Load(),
		Inflight: inflight, Limit: limit, Waiting: waiting, QueueSize: queue}
	snap := g.snap.get()
	accSnap := g.accounts.snapshot()
	for _, u := range snap.Accounts {
		st, until, lastErr := g.health.state(u.ID)
		al := AccountLoad{ID: u.ID, Name: u.Name, Provider: u.Provider, Priority: u.Priority, Current: accSnap[u.ID], Limit: int64(u.MaxConcurrency), Health: st, LastErr: lastErr}
		if !until.IsZero() {
			al.Until = &until
		}
		if al.Limit > 0 {
			al.Util = float64(al.Current) / float64(al.Limit)
		}
		ls.Accounts = append(ls.Accounts, al)
	}
	grpSnap := g.groups.snapshot()
	for _, gv := range snap.Groups {
		gl := GroupLoad{ID: gv.ID, Name: gv.Name, Current: grpSnap[gv.ID], Limit: int64(gv.MaxConcurrency), Used: g.quota.usage(gv.ID), Quota: gv.TokenQuota,
			MoneyUsedMicros: g.quota.group(gv.ID).Bill, MoneyQuotaMicros: gv.MoneyQuota}
		if gl.Limit > 0 {
			gl.Util = float64(gl.Current) / float64(gl.Limit)
		}
		ls.Groups = append(ls.Groups, gl)
	}
	if ls.Accounts == nil {
		ls.Accounts = []AccountLoad{}
	}
	if ls.Groups == nil {
		ls.Groups = []GroupLoad{}
	}
	return ls
}

// activeSet tracks users seen in the last 5 minutes.
type activeSet struct {
	m atomicMap
}

func (a *activeSet) touch(id uint) { a.m.store(id, time.Now()) }

func (a *activeSet) count() int {
	cut := time.Now().Add(-5 * time.Minute)
	n := 0
	a.m.rangeFn(func(k uint, t time.Time) {
		if t.After(cut) {
			n++
		} else {
			a.m.delete(k)
		}
	})
	return n
}
