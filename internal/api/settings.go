package api

import (
	"container/list"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"yzapi/internal/essink"
	"yzapi/internal/model"
	"yzapi/internal/settings"
	"yzapi/internal/vector"
)

const masked = "******"

func (s *Server) getSettings(c *gin.Context) {
	all := s.st.Get()
	es := all.Elasticsearch
	if es.APIKey != "" {
		es.APIKey = masked
	}
	if es.Password != "" {
		es.Password = masked
	}
	op := all.Operation
	if op.OAuthClientSecret != "" {
		op.OAuthClientSecret = masked
	}
	c.JSON(200, gin.H{"basic": all.Basic, "performance": all.Performance, "vector": all.Vector,
		"smart_route": all.SmartRoute, "compliance": all.Compliance, "elasticsearch": es, "pricing": all.Pricing, "backup": all.Backup, "operation": op})
}

func (s *Server) putBasic(c *gin.Context) {
	var in settings.Basic
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	in.BaseURL = strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	if in.BaseURL == "" || (!strings.HasPrefix(in.BaseURL, "http://") && !strings.HasPrefix(in.BaseURL, "https://")) {
		badRequest(c, "接入地址必须为 http(s):// 开头")
		return
	}
	if !strings.HasSuffix(in.BaseURL, "/v1") {
		badRequest(c, "接入地址需以 /v1 结尾")
		return
	}
	if in.LogRetentionDays < 1 || in.LogRetentionDays > 365 {
		badRequest(c, "日志保留天数范围 1-365")
		return
	}
	if strings.TrimSpace(in.SiteName) == "" {
		in.SiteName = "YZ AI Gateway"
	}
	if err := s.st.SetBasic(in); err != nil {
		serverError(c, err)
		return
	}
	c.JSON(200, in)
}

func (s *Server) putPerformance(c *gin.Context) {
	// Older clients omit the image settings. Preserve those fields while
	// keeping the existing replacement semantics for all other settings.
	old := s.st.Get().Performance
	in := settings.Performance{
		ImageStorage: old.ImageStorage, ImageCacheMB: old.ImageCacheMB, ImageDiskMB: old.ImageDiskMB,
		ImageInflightMB: old.ImageInflightMB, ImageTTLSeconds: old.ImageTTLSeconds,
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if (in.ImageStorage != "disk" && in.ImageStorage != "memory") ||
		in.ImageDiskMB < 1 || in.ImageDiskMB > 1048576 || in.ImageCacheMB < 0 || in.ImageCacheMB > 256 ||
		(in.ImageStorage == "memory" && in.ImageCacheMB == 0) ||
		in.ImageTTLSeconds < 1 || in.ImageTTLSeconds > 2592000 || in.ImageInflightMB < 0 || in.ImageInflightMB > 65536 {
		badRequest(c, "图片存储配置无效，请检查容量、过期时间和并发预算")
		return
	}
	if in.MaxConcurrency < 0 || in.QueueSize < 0 || in.QueueTimeoutSec < 0 || in.RequestTimeoutSec < 0 ||
		in.StreamIdleTimeout < 0 || in.NativeBodyKB < 0 || in.MaxBodyKB < 0 || in.CooldownSec < 0 || in.MaxRetries < 0 || in.UpstreamConnTimeout < 0 ||
		in.MaxBodyMemoryMB < 0 || in.VectorMaxConcurrency < 0 || in.VectorTimeoutSec < 0 || in.MaxInflightAsyncTasksPerUser < 0 ||
		in.SSEKeepaliveSec < 0 || in.RetryBackoffMs < 0 || in.UpstreamGzipMinKB < 0 {
		badRequest(c, "数值不能为负数")
		return
	}
	if in.MaxRetries == 0 {
		in.MaxRetries = 3
	}
	if in.MaxInflightAsyncTasksPerUser == 0 {
		in.MaxInflightAsyncTasksPerUser = 20
	}
	if in.NativeBodyKB > 131072 {
		badRequest(c, "Responses 请求上限不可超过 128 MiB")
		return
	}
	if in.MaxBodyKB == 0 {
		in.MaxBodyKB = 20480
	}
	if in.VectorMaxConcurrency == 0 {
		in.VectorMaxConcurrency = 16
	}
	if in.VectorTimeoutSec == 0 {
		in.VectorTimeoutSec = 10
	}
	if err := s.st.SetPerformance(in); err != nil {
		serverError(c, err)
		return
	}
	c.JSON(200, in)
}

// vectorClient builds the embedding client from ONE snapshot of the account and its
// mapping (vector.Identity reads them in a single statement): base URL, key and
// upstream model always belong to the same account generation, so a concurrent
// account update can never yield the old key against the new endpoint.
func (s *Server) vectorClient(accountID uint, mdl string) (*vector.Client, string) {
	r, err := vector.Identity(s.db, accountID, mdl)
	if err != nil {
		return nil, "向量账号读取失败: " + err.Error()
	}
	if !r.Exists {
		return nil, "向量账号不存在"
	}
	if r.Type != model.TypeEmbedding {
		return nil, "所选账号不是向量类型"
	}
	if !r.Enabled {
		return nil, "所选账号已禁用"
	}
	key, err := s.cipher.Decrypt(r.KeyEnc)
	if err != nil {
		return nil, "向量账号密钥无法解密"
	}
	return vector.New(r.BaseURL, key, r.Upstream, s.gw.HTTPClient()), ""
}

// vectorRuntime caches the embedding client and recent embeddings, and bounds the number
// of concurrent embedding calls. It is invalidated whenever vector settings or the
// underlying account change.
type vectorRuntime struct {
	mu      sync.Mutex
	key     string // resolved identity "<account>|<base url>|<upstream model>"
	client  *vector.Client
	gen     uint64 // bumped on every invalidation; stale calls must not fill the cache
	cache   *embedLRU
	limiter vecLimiter
}

// vecLimiter bounds concurrent embedding calls with a limit that can change at runtime
// without losing track of calls already in flight.
type vecLimiter struct {
	mu       sync.Mutex
	cond     *sync.Cond
	inflight int
	limit    int
}

func (l *vecLimiter) init() {
	if l.cond == nil {
		l.cond = sync.NewCond(&l.mu)
	}
}

func (l *vecLimiter) acquire(ctx context.Context, limit int) bool {
	l.mu.Lock()
	l.init()
	l.limit = limit
	stop := context.AfterFunc(ctx, func() {
		l.mu.Lock()
		l.cond.Broadcast()
		l.mu.Unlock()
	})
	defer stop()
	for l.limit > 0 && l.inflight >= l.limit {
		if ctx.Err() != nil {
			l.mu.Unlock()
			return false
		}
		l.cond.Wait()
	}
	l.inflight++
	l.mu.Unlock()
	return true
}

func (l *vecLimiter) release() {
	l.mu.Lock()
	l.init()
	l.inflight--
	l.mu.Unlock()
	l.cond.Broadcast()
}

func (l *vecLimiter) current() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inflight
}

// Whenever the vector account, its mappings or the vector settings change, handlers
// call reloadRuntimes(c, "vector"): it drops the cached client/embeddings and
// re-evaluates sample compatibility in both engines, reporting a failed refresh.

func (s *Server) InvalidateVector() {
	s.vec.mu.Lock()
	s.vec.gen++
	s.vec.key, s.vec.client = "", nil
	if s.vec.cache != nil {
		s.vec.cache.clear()
	}
	s.vec.mu.Unlock()
}

// VectorInflight reports concurrent embedding calls (for /metrics).
func (s *Server) VectorInflight() int64 { return int64(s.vec.limiter.current()) }

// VectorIdentity resolves the embedding identity actually in use: account id, base URL
// and the mapped upstream model. Changing any of them invalidates stored vectors.
func (s *Server) VectorIdentity() string {
	v := s.st.Get().Vector
	if v.AccountID == 0 {
		return ""
	}
	cl, _ := s.resolveVectorClient(v)
	if cl == nil {
		return fmt.Sprintf("%d:%s", v.AccountID, v.Model)
	}
	return fmt.Sprintf("%d|%s|%s", v.AccountID, cl.BaseURL, cl.Model)
}

// vectorSnapshot is a consistent view of the vector runtime taken in one critical
// section: the client, its identity key, the generation it belongs to and the cache
// object. A call that embeds with this client may only fill this cache if the
// generation is still current when it finishes.
type vectorSnapshot struct {
	client *vector.Client
	key    string
	gen    uint64
	cache  *embedLRU
}

// snapshotVector resolves (creating if needed) the client and returns it together with
// the generation and cache under a single lock, so a request can never pair an old
// client with a newer generation.
func (s *Server) snapshotVector(v settings.Vector) (vectorSnapshot, string) {
	s.vec.mu.Lock()
	defer s.vec.mu.Unlock()
	if s.vec.client == nil {
		cl, msg := s.vectorClient(v.AccountID, v.Model)
		if cl == nil {
			return vectorSnapshot{}, msg
		}
		s.vec.client = cl
		s.vec.key = fmt.Sprintf("%d|%s|%s", v.AccountID, cl.BaseURL, cl.Model)
	}
	if s.vec.cache == nil {
		s.vec.cache = newEmbedLRU(4096, 10*time.Minute)
	}
	return vectorSnapshot{client: s.vec.client, key: s.vec.key, gen: s.vec.gen, cache: s.vec.cache}, ""
}

// resolveVectorClient returns the cached client for the current vector settings.
func (s *Server) resolveVectorClient(v settings.Vector) (*vector.Client, string) {
	snap, msg := s.snapshotVector(v)
	if snap.client == nil {
		return nil, msg
	}
	return snap.client, snap.key
}

// VectorEmbedFunc returns an embedding function bound to the current vector settings.
func (s *Server) VectorEmbedFunc() func(ctx context.Context, inputs []string) ([][]float32, error) {
	return func(ctx context.Context, inputs []string) ([][]float32, error) {
		out, _, err := s.EmbedWithIdentity(ctx, inputs)
		return out, err
	}
}

// EmbedWithIdentity embeds and reports the identity of the client snapshot that did
// the work, taken before the upstream call: vectors are stored under the identity
// that produced them even if the configuration switches while the request is in
// flight (the engines then treat them as stale under the new identity).
func (s *Server) EmbedWithIdentity(ctx context.Context, inputs []string) ([][]float32, string, error) {
	{
		v := s.st.Get().Vector
		perf := s.st.Get().Performance
		snap, msg := s.snapshotVector(v)
		if snap.client == nil {
			return nil, "", errVector(msg)
		}
		cl, key, gen, cache := snap.client, snap.key, snap.gen, snap.cache

		// Serve from cache when every input is known.
		out := make([][]float32, len(inputs))
		var missing []int
		for i, in := range inputs {
			if vec, ok := cache.get(key, in); ok {
				out[i] = vec
			} else {
				missing = append(missing, i)
			}
		}
		if len(missing) == 0 {
			return out, key, nil
		}
		timeout := time.Duration(max(perf.VectorTimeoutSec, 1)) * time.Second
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if !s.vec.limiter.acquire(ctx, max(perf.VectorMaxConcurrency, 1)) {
			return nil, key, errVector("embedding concurrency limit reached (timeout waiting)")
		}
		defer s.vec.limiter.release()
		batch := make([]string, len(missing))
		for j, i := range missing {
			batch[j] = inputs[i]
		}
		vecs, err := cl.Embed(ctx, batch)
		if err != nil {
			return nil, key, err
		}
		if len(vecs) != len(batch) {
			return nil, key, errVector("embedding returned wrong number of vectors")
		}
		for j, i := range missing {
			out[i] = vecs[j]
		}
		// Fill the cache only if nothing was invalidated while the call was in flight;
		// the check and the writes happen under the same lock so an invalidation cannot
		// slip in between them.
		s.vec.mu.Lock()
		if s.vec.gen == gen && s.vec.cache == cache {
			for j, i := range missing {
				cache.put(key, inputs[i], vecs[j])
			}
		}
		s.vec.mu.Unlock()
		return out, key, nil
	}
}

// embedLRU is a small TTL + capacity bounded cache of embeddings keyed by model and text.
type embedLRU struct {
	mu   sync.Mutex
	cap  int
	ttl  time.Duration
	m    map[string]*embedEntry
	list *list.List
}

type embedEntry struct {
	key  string
	vec  []float32
	exp  time.Time
	elem *list.Element
}

func newEmbedLRU(capacity int, ttl time.Duration) *embedLRU {
	return &embedLRU{cap: capacity, ttl: ttl, m: map[string]*embedEntry{}, list: list.New()}
}

func (c *embedLRU) clear() {
	c.mu.Lock()
	c.m = map[string]*embedEntry{}
	c.list.Init()
	c.mu.Unlock()
}

func (c *embedLRU) get(model, text string) ([]float32, bool) {
	k := model + "\x00" + text
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok {
		return nil, false
	}
	if time.Now().After(e.exp) {
		c.list.Remove(e.elem)
		delete(c.m, k)
		return nil, false
	}
	c.list.MoveToFront(e.elem)
	return e.vec, true
}

func (c *embedLRU) put(model, text string, vec []float32) {
	if len(text) > 8192 {
		return // do not cache huge prompts
	}
	k := model + "\x00" + text
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[k]; ok {
		e.vec, e.exp = vec, time.Now().Add(c.ttl)
		c.list.MoveToFront(e.elem)
		return
	}
	e := &embedEntry{key: k, vec: vec, exp: time.Now().Add(c.ttl)}
	e.elem = c.list.PushFront(e)
	c.m[k] = e
	for c.list.Len() > c.cap {
		last := c.list.Back()
		c.list.Remove(last)
		delete(c.m, last.Value.(*embedEntry).key)
	}
}

type errVector string

func (e errVector) Error() string { return "向量服务不可用: " + string(e) }

func (s *Server) putVector(c *gin.Context) {
	var in settings.Vector
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if in.AccountID > 0 {
		if _, msg := s.vectorClient(in.AccountID, in.Model); msg != "" {
			badRequest(c, msg)
			return
		}
	}
	if err := s.st.SetVector(in); err != nil {
		serverError(c, err)
		return
	}
	if !s.reloadRuntimes(c, "vector") {
		return
	}
	c.JSON(200, in)
}

func (s *Server) testVector(c *gin.Context) {
	var in settings.Vector
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	cl, msg := s.vectorClient(in.AccountID, in.Model)
	if cl == nil {
		c.JSON(200, gin.H{"ok": false, "message": msg})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	t0 := time.Now()
	vs, err := cl.Embed(ctx, []string{"你好，世界"})
	if err != nil {
		c.JSON(200, gin.H{"ok": false, "message": err.Error(), "latency_ms": time.Since(t0).Milliseconds()})
		return
	}
	c.JSON(200, gin.H{"ok": true, "dim": len(vs[0]), "latency_ms": time.Since(t0).Milliseconds(), "message": "连接正常", "model": cl.Model})
}

func (s *Server) putSmartRoute(c *gin.Context) {
	var in settings.SmartRoute
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	in.VirtualModel = strings.TrimSpace(in.VirtualModel)
	if in.Enabled {
		if in.VirtualModel == "" {
			badRequest(c, "虚拟模型名称不能为空")
			return
		}
		if in.SimpleGroupID == 0 || in.ComplexGroupID == 0 {
			badRequest(c, "请选择简单与复杂请求模型组")
			return
		}
		var n int64
		s.db.Model(&model.ModelGroup{}).Where("id IN ? AND type = ?", []uint{in.SimpleGroupID, in.ComplexGroupID}, model.TypeText).Count(&n)
		if (in.SimpleGroupID == in.ComplexGroupID && n != 1) || (in.SimpleGroupID != in.ComplexGroupID && n != 2) {
			badRequest(c, "模型组不存在或不是文本类型")
			return
		}
		if s.st.Get().Vector.AccountID == 0 {
			badRequest(c, "请先在「向量服务」中配置向量账号")
			return
		}
	}
	if in.Threshold < 0 || in.Threshold > 1 || in.ConfidenceGap < 0 || in.ConfidenceGap > 1 {
		badRequest(c, "阈值范围 0-1")
		return
	}
	if in.TopK <= 0 {
		in.TopK = 5
	}
	if in.TopK > 50 {
		in.TopK = 50
	}
	if err := s.st.SetSmartRoute(in); err != nil {
		serverError(c, err)
		return
	}
	// The virtual model and the enabled flag live in the gateway's immutable routing
	// snapshot: a failed rebuild means requests keep routing by the old settings.
	if !s.reloadRuntimes(c, "gateway") {
		return
	}
	c.JSON(200, in)
}

func (s *Server) putCompliance(c *gin.Context) {
	var in settings.Compliance
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if in.SemanticThreshold < 0 || in.SemanticThreshold > 1 {
		badRequest(c, "语义阈值范围 0-1")
		return
	}
	if in.OnFailure != "block" {
		in.OnFailure = "allow"
	}
	if err := s.st.SetCompliance(in); err != nil {
		serverError(c, err)
		return
	}
	if !s.reloadRuntimes(c, "compliance") {
		return
	}
	c.JSON(200, in)
}

func validESIndexPrefix(p string) bool {
	if len(p) == 0 || len(p) > 64 {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 && !isAlphaNum {
			return false
		}
		if !isAlphaNum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return !strings.Contains(p, "..")
}

func (s *Server) putElasticsearch(c *gin.Context) {
	var in settings.Elasticsearch
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	in.URL = strings.TrimRight(strings.TrimSpace(in.URL), "/")
	curES := s.st.Get().Elasticsearch
	curURL := strings.TrimRight(strings.TrimSpace(curES.URL), "/")
	if in.APIKey == masked {
		if curES.APIKey != "" && in.URL != curURL {
			badRequest(c, "修改 Elasticsearch 地址时请重新填写 API Key")
			return
		}
		in.APIKey = curES.APIKey
	}
	if in.Password == masked {
		if curES.Password != "" && in.URL != curURL {
			badRequest(c, "修改 Elasticsearch 地址时请重新填写密码")
			return
		}
		in.Password = curES.Password
	}
	if in.Enabled && in.URL == "" {
		badRequest(c, "Elasticsearch 地址不能为空")
		return
	}
	if in.URL != "" && !strings.HasPrefix(in.URL, "http://") && !strings.HasPrefix(in.URL, "https://") {
		badRequest(c, "Elasticsearch 地址必须以 http:// 或 https:// 开头")
		return
	}
	if in.AuthType != "" && in.AuthType != "apikey" && in.AuthType != "basic" {
		badRequest(c, "Elasticsearch 认证方式仅支持 apikey 或 basic")
		return
	}
	in.IndexPrefix = strings.TrimSpace(in.IndexPrefix)
	if in.IndexPrefix == "" {
		in.IndexPrefix = "yzapi"
	}
	if !validESIndexPrefix(in.IndexPrefix) {
		badRequest(c, "索引前缀仅支持小写字母、数字、.、_、-，且需以字母或数字开头（≤64 字符）")
		return
	}
	if in.RequestKB < 0 || in.RequestKB > 4096 || in.ResponseKB < 0 || in.ResponseKB > 4096 {
		badRequest(c, "正文采集上限范围 0-4096 KB")
		return
	}
	if in.RetentionDays < 0 || in.RetentionDays > 3650 {
		badRequest(c, "保留天数范围 0-3650")
		return
	}
	if err := s.st.SetElasticsearch(in); err != nil {
		serverError(c, err)
		return
	}
	out := in
	if out.APIKey != "" {
		out.APIKey = masked
	}
	if out.Password != "" {
		out.Password = masked
	}
	c.JSON(200, out)
}

func (s *Server) testElasticsearch(c *gin.Context) {
	var in settings.Elasticsearch
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	in.URL = strings.TrimRight(strings.TrimSpace(in.URL), "/")
	if in.URL != "" && !strings.HasPrefix(in.URL, "http://") && !strings.HasPrefix(in.URL, "https://") {
		badRequest(c, "Elasticsearch 地址必须以 http:// 或 https:// 开头")
		return
	}
	curES := s.st.Get().Elasticsearch
	curURL := strings.TrimRight(strings.TrimSpace(curES.URL), "/")
	if in.APIKey == masked {
		if in.URL != curURL {
			badRequest(c, "修改 Elasticsearch 地址测试连接时请重新填写 API Key")
			return
		}
		in.APIKey = curES.APIKey
	}
	if in.Password == masked {
		if in.URL != curURL {
			badRequest(c, "修改 Elasticsearch 地址测试连接时请重新填写密码")
			return
		}
		in.Password = curES.Password
	}
	if s.eng.ES == nil {
		c.JSON(200, gin.H{"ok": false, "message": "Elasticsearch 模块未启用"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	ver, err := s.eng.ES.Test(ctx, in)
	if err != nil {
		c.JSON(200, gin.H{"ok": false, "message": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true, "version": ver, "message": "连接正常"})
}

func (s *Server) esStatus(c *gin.Context) {
	if s.eng.ES == nil {
		c.JSON(200, essink.Status{})
		return
	}
	c.JSON(200, s.eng.ES.Status())
}
