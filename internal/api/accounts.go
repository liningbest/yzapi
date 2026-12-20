package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	neturl "net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/gateway"
	"yzapi/internal/model"
	"yzapi/internal/pricing"
	"yzapi/internal/provider"
)

func (s *Server) listProviders(c *gin.Context) { c.JSON(200, provider.List()) }

func (s *Server) listModels(c *gin.Context) {
	snap := s.gw.Snapshot()
	c.JSON(200, snap.Models)
}

type mappingIn struct {
	ReasoningLevels   []string `json:"reasoning_levels"`
	RequestModel      string   `json:"request_model"`
	UpstreamModel     string   `json:"upstream_model"`
	ResponsesFeatures []string `json:"responses_features"`
}

func hasReasoningProtocol(typ string, protocols []string) bool {
	return typ == model.TypeText && !slices.Contains(protocols, model.ProtoCustomJSON) &&
		(slices.Contains(protocols, model.ProtoOpenAIChat) || slices.Contains(protocols, model.ProtoOpenAIResponses))
}

func (m *mappingIn) validateMapping(existing *model.Account, kind string, protocols []string) string {
	if msg := m.normalizeFeatures(existing); msg != "" {
		return msg
	}
	if kind != model.TypeText || !slices.Contains(protocols, model.ProtoOpenAIResponses) || slices.Contains(protocols, model.ProtoCustomJSON) {
		for _, f := range m.ResponsesFeatures {
			if gateway.LocalFeature(strings.TrimLeft(f, "+-")) {
				return "本地兼容能力需要文本模型的 Responses 协议"
			}
		}
	}
	return ""
}
func (m *mappingIn) normalizeFeatures(existing *model.Account) string {
	// Older clients send only the two model names. Only an explicit [] resets overrides.
	if existing != nil && (m.ResponsesFeatures == nil || m.ReasoningLevels == nil) {
		for _, old := range existing.Mappings {
			if old.RequestModel == strings.TrimSpace(m.RequestModel) {
				if m.ResponsesFeatures == nil {
					m.ResponsesFeatures = slices.Clone(old.ResponsesFeatures)
				}
				if m.ReasoningLevels == nil {
					m.ReasoningLevels = slices.Clone(old.ReasoningLevels)
				}
				break
			}
		}
	}
	if len(m.ReasoningLevels) > 0 {
		fixed := false
		for _, level := range m.ReasoningLevels {
			if gateway.FixedEffort(level) {
				fixed = true
				continue
			}
			if level != "ultra" && !(level == "off" && len(m.ReasoningLevels) == 1) {
				return "无效的推理档位"
			}
		}
		if !fixed && slices.Contains(m.ReasoningLevels, "ultra") {
			return "Ultra 需要至少一个固定推理档位"
		}
		slices.Sort(m.ReasoningLevels)
		m.ReasoningLevels = slices.Compact(m.ReasoningLevels)
	}
	patch := gateway.InheritsResponseFeatures(m.ResponsesFeatures)
	for _, f := range m.ResponsesFeatures {
		if patch {
			if len(f) < 2 || (f[0] != '+' && f[0] != '-') || f[1:] == "basic" || f[1:] == "cpa_video" ||
				(f[0] == '+' && slices.Contains(m.ResponsesFeatures, "-"+f[1:])) {
				return m.RequestModel + " 的映射包含无效或冲突的 Responses 能力变更"
			}
			f = f[1:]
		}
		if !gateway.ValidResponseFeature(f) {
			return m.RequestModel + " 的映射包含不支持的 Responses 能力"
		}
	}
	slices.Sort(m.ResponsesFeatures)
	m.ResponsesFeatures = slices.Compact(m.ResponsesFeatures)
	return ""
}

type accountIn struct {
	ResponsesMode     string      `json:"responses_mode"`
	ResponsesFeatures []string    `json:"responses_features"`
	Name              string      `json:"name"`
	Provider          string      `json:"provider"`
	AccountType       string      `json:"account_type"`
	Type              string      `json:"type"`
	BaseURL           string      `json:"base_url"`
	APIKey            string      `json:"api_key"`
	ExtraAPIKeys      []string    `json:"extra_api_keys"`
	ProxyURL          string      `json:"proxy_url"`
	Protocols         []string    `json:"protocols"`
	Mappings          []mappingIn `json:"mappings"`
	TestModel         string      `json:"test_model"`
	Priority          int         `json:"priority"`
	Weight            int         `json:"weight"`
	MaxConcurrency    int         `json:"max_concurrency"`
	// PassthroughModels forwards unmapped model names to this account unchanged.
	PassthroughModels bool `json:"passthrough_models"`
	// Endpoints (custom accounts): client paths under /v1 served by this account.
	Endpoints []string `json:"endpoints"`
	// AsyncEndpoints (custom accounts): asynchronous task paths (create, then
	// GET / DELETE <path>/{id}); disjoint from Endpoints across all accounts.
	AsyncEndpoints []string `json:"async_endpoints"`
	Enabled        *bool    `json:"enabled"`
	Note           string   `json:"note"`
	SkipTest       bool     `json:"skip_test"`
	AccountID      uint     `json:"account_id"`
}

func (s *Server) decryptExtraKeys(enc string) []string {
	if enc == "" {
		return nil
	}
	dec, err := s.cipher.Decrypt(enc)
	if err != nil || dec == "" {
		return nil
	}
	var keys []string
	if json.Unmarshal([]byte(dec), &keys) != nil {
		return nil
	}
	return keys
}

// redactProxyURL strips userinfo credentials from a proxy URL before exposing it
// in API responses (so neither admins nor readonly_admin see embedded proxy passwords).
func redactProxyURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := neturl.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	var b strings.Builder
	if u.Scheme != "" {
		b.WriteString(u.Scheme)
		b.WriteString("://")
	}
	b.WriteString("******@")
	b.WriteString(u.Host)
	if u.Path != "" {
		b.WriteString(u.Path)
	}
	if u.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(u.RawQuery)
	}
	return b.String()
}

func cleanExtraKeys(keys []string) []string {
	cleaned := make([]string, 0, len(keys))
	for _, k := range keys {
		if k = strings.TrimSpace(k); k != "" && k != "******" {
			cleaned = append(cleaned, k)
		}
	}
	return cleaned
}

func (s *Server) encryptExtraKeys(keys []string) (string, error) {
	cleaned := cleanExtraKeys(keys)
	if len(cleaned) == 0 {
		return "", nil
	}
	b, err := json.Marshal(cleaned)
	if err != nil {
		return "", err
	}
	return s.cipher.Encrypt(string(b))
}

func (s *Server) accountView(a *model.Account) gin.H {
	key, _ := s.cipher.Decrypt(a.APIKeyEnc)
	extras := s.decryptExtraKeys(a.APIKeysEnc)
	maskedExtras := make([]string, 0, len(extras))
	for _, ek := range extras {
		maskedExtras = append(maskedExtras, maskKey(ek))
	}
	keyCount := len(extras)
	if key != "" {
		keyCount++
	}
	if a.Mappings == nil {
		a.Mappings = []model.ModelMapping{}
	}
	var status *gateway.CatalogStatus
	var discovered map[string]gateway.Reasoning
	var verified map[string]map[string][]string
	var checkedFeatures, observedFeatures map[string][]string
	paused := map[string][]string{}
	if up := s.gw.Snapshot().AdminCatalog(a.ID); up != nil && keyCount > 0 && up.MatchesCatalog(a) && catalogProvider(a.Provider) {
		status = up.CatalogStatus()
		for _, m := range a.Mappings {
			actual := m.UpstreamModel
			if actual == "" {
				actual = m.RequestModel
			}
			if up.Mappings[m.RequestModel] != m.UpstreamModel {
				continue
			}
			for _, p := range a.Protocols {
				if levels := s.verifiedLevelsForKeys(up, m.RequestModel, actual, p, keyCount); len(levels) > 0 {
					if verified == nil {
						verified = map[string]map[string][]string{}
					}
					if verified[m.RequestModel] == nil {
						verified[m.RequestModel] = map[string][]string{}
					}
					verified[m.RequestModel][p] = levels
				}
			}
			if up.HasProtocol(model.ProtoOpenAIResponses) {
				for _, f := range append(slices.Clone(capabilities), extraProbes...) {
					if up.PausedFeature(m.RequestModel, f) {
						paused[m.RequestModel] = append(paused[m.RequestModel], f)
					}
					if s.checks.verified(probeScope{up.CatalogKey(), m.RequestModel, actual, f}, keyCount) {
						if slices.Contains(extraProbes, f) {
							if observedFeatures == nil {
								observedFeatures = map[string][]string{}
							}
							observedFeatures[m.RequestModel] = append(observedFeatures[m.RequestModel], f)
							continue
						}
						if checkedFeatures == nil {
							checkedFeatures = map[string][]string{}
						}
						checkedFeatures[m.RequestModel] = append(checkedFeatures[m.RequestModel], f)
					}
				}
			}
		}
		if rows := up.AdminReasoning(); len(rows) > 0 {
			discovered = map[string]gateway.Reasoning{}
			for _, m := range a.Mappings {
				name := m.UpstreamModel
				if name == "" {
					name = m.RequestModel
				}
				if row, ok := rows[name]; ok {
					discovered[name] = row
				}
			}
		}
	}
	return gin.H{
		"catalog_status":       status,
		"verified_efforts":     verified,
		"verified_features":    checkedFeatures,
		"observed_features":    observedFeatures,
		"paused_features":      paused,
		"frames_available":     gateway.FrameToolsAvailable(),
		"discovered_reasoning": discovered,
		"id":                   a.ID, "name": a.Name, "provider": a.Provider, "account_type": a.AccountType, "type": a.Type,
		"base_url": a.BaseURL, "proxy_url": redactProxyURL(a.ProxyURL), "has_key": key != "", "api_key_masked": maskKey(key),
		"extra_api_keys_masked": maskedExtras, "key_count": keyCount,
		"responses_mode": a.ResponsesMode, "responses_features": a.ResponsesFeatures, "protocols": a.Protocols, "mappings": a.Mappings, "test_model": a.TestModel,
		"priority": a.Priority, "weight": a.Weight, "max_concurrency": a.MaxConcurrency, "passthrough_models": a.PassthroughModels, "endpoints": endpointsView(a.Endpoints), "async_endpoints": endpointsView(a.AsyncEndpoints), "enabled": a.Enabled,
		"health": a.Health, "cooldown_until": a.CooldownUntil, "last_error": a.LastError,
		"note": a.Note, "created_at": a.CreatedAt, "updated_at": a.UpdatedAt,
	}
}

func (s *Server) listAccounts(c *gin.Context) {
	pg := paging(c)
	q := s.db.Model(&model.Account{}).Preload("Mappings")
	if v := c.Query("provider"); v != "" {
		q = q.Where("provider = ?", v)
	}
	if v := c.Query("type"); v != "" {
		q = q.Where("type = ?", v)
	}
	if v := c.Query("protocol"); v != "" {
		q = q.Where("protocols LIKE ? ESCAPE '\\'", likeEscape(`"`+v+`"`))
	}
	if v, ok := queryBool(c, "enabled"); ok {
		q = q.Where("enabled = ?", v)
	}
	if v := c.Query("health"); v != "" {
		q = q.Where("health = ?", v)
	}
	if v := strings.TrimSpace(c.Query("q")); v != "" {
		q = q.Where("name LIKE ? ESCAPE '\\' OR base_url LIKE ? ESCAPE '\\' OR note LIKE ? ESCAPE '\\'", likeEscape(v), likeEscape(v), likeEscape(v))
	}
	var total int64
	q.Count(&total)
	var rows []model.Account
	if err := q.Order("priority ASC, id ASC").Offset(pg.Offset).Limit(pg.Size).Find(&rows).Error; err != nil {
		serverError(c, err)
		return
	}
	// Refresh health from the live tracker.
	live := s.gw.Live()
	liveMap := map[uint]int{}
	for i, a := range live.Accounts {
		liveMap[a.ID] = i
	}
	out := make([]gin.H, 0, len(rows))
	for i := range rows {
		v := s.accountView(&rows[i])
		if idx, ok := liveMap[rows[i].ID]; ok {
			v["health"] = live.Accounts[idx].Health
			v["current_concurrency"] = live.Accounts[idx].Current
		}
		out = append(out, v)
	}
	listResp(c, out, total)
}

func (s *Server) getAccount(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var a model.Account
	if err := s.db.Preload("Mappings").First(&a, id).Error; err != nil {
		notFound(c)
		return
	}
	c.JSON(200, s.accountView(&a))
}

func (s *Server) validateAccountIn(in *accountIn, existing *model.Account) string {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return "名称不能为空"
	}
	p, ok := provider.Get(in.Provider)
	if !ok {
		return "未知供应商"
	}
	if existing != nil {
		in.Type = existing.Type
	}
	in.ProxyURL = strings.TrimSpace(in.ProxyURL)
	if in.ProxyURL != "" {
		pu, err := neturl.Parse(in.ProxyURL)
		if err != nil || pu.Host == "" || (pu.Scheme != "http" && pu.Scheme != "https" && pu.Scheme != "socks5") {
			return "代理地址格式无效，仅支持 http://、https:// 或 socks5://"
		}
	}
	if in.Type != model.TypeText && in.Type != model.TypeImage && in.Type != model.TypeEmbedding && in.Type != model.TypeCustom {
		return "协议类型必须为 text / image / embedding / custom"
	}
	if in.Type == model.TypeCustom {
		eps, msg := normalizeEndpoints(in.Endpoints)
		if msg != "" {
			return msg
		}
		aeps, msg := normalizeEndpoints(in.AsyncEndpoints)
		if msg != "" {
			return msg
		}
		if len(eps) == 0 && len(aeps) == 0 {
			eps = append([]string(nil), p.Endpoints...)
			aeps = append([]string(nil), p.AsyncEndpoints...)
		}
		if len(eps) == 0 && len(aeps) == 0 {
			return "自定义接口账号至少需要一个接口路径"
		}
		if len(eps)+len(aeps) > 20 {
			return "接口路径最多 20 条"
		}
		syncSet := map[string]bool{}
		for _, e := range eps {
			syncSet[e] = true
		}
		for _, e := range aeps {
			if syncSet[e] {
				return "同一路径不能同时作为同步接口和异步任务接口: " + e
			}
		}
		in.Endpoints, in.AsyncEndpoints = eps, aeps
	} else {
		in.Endpoints, in.AsyncEndpoints = nil, nil
	}
	in.BaseURL = strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	if in.BaseURL == "" {
		in.BaseURL = p.BaseURL
		for _, at := range p.AccountTypes {
			if at.Key == in.AccountType && at.BaseURL != "" {
				in.BaseURL = at.BaseURL
			}
		}
	}
	if !strings.HasPrefix(in.BaseURL, "http://") && !strings.HasPrefix(in.BaseURL, "https://") {
		return "服务地址必须为 http:// 或 https:// 开头"
	}
	allowed := map[string]bool{}
	for _, pr := range provider.ProtocolsForType(in.Type) {
		allowed[pr] = true
	}
	// An account type with its own protocol list (e.g. a provider's separate
	// Anthropic-compatible endpoint) restricts what this endpoint can speak.
	native := p.Protocols
	if at, ok := p.AccountTypeOf(in.AccountType); ok && len(at.Protocols) > 0 {
		native = at.Protocols
		nat := map[string]bool{}
		for _, pr := range at.Protocols {
			nat[pr] = true
		}
		for pr := range allowed {
			if !nat[pr] {
				delete(allowed, pr)
			}
		}
	}
	var protos []string
	for _, pr := range in.Protocols {
		if allowed[pr] {
			protos = append(protos, pr)
		}
	}
	if len(protos) == 0 {
		// default to all protocols the endpoint natively supports for this type
		for _, pr := range native {
			if allowed[pr] {
				protos = append(protos, pr)
			}
		}
	}
	if len(protos) == 0 {
		return "至少选择一种支持协议"
	}
	in.Protocols = protos
	if in.ResponsesMode == "" && existing != nil && slices.Contains(protos, model.ProtoOpenAIResponses) {
		in.ResponsesMode = existing.ResponsesMode
	}
	if existing != nil && existing.ResponsesMode == in.ResponsesMode && in.ResponsesFeatures == nil {
		in.ResponsesFeatures = existing.ResponsesFeatures
	}
	switch in.ResponsesMode {
	case "", "legacy":
		in.ResponsesMode = ""
		in.ResponsesFeatures = nil
	case "openai", "magpie", "cpa", "custom":
		if in.Type != model.TypeText || !slices.Contains(protos, model.ProtoOpenAIResponses) {
			return "请先启用 Responses 协议"
		}
	default:
		return "未知的 Responses 上游模式"
	}
	for _, f := range in.ResponsesFeatures {
		if gateway.LocalFeature(f) || !gateway.ValidResponseFeature(f) || gateway.CanonicalResponseFeature(f) == gateway.ServerVideoFeature {
			return "账号默认能力无效，服务端视频请在具体模型映射中配置"
		}
	}
	slices.Sort(in.ResponsesFeatures)
	in.ResponsesFeatures = slices.Compact(in.ResponsesFeatures)
	seen := map[string]bool{}
	var maps []mappingIn
	for _, m := range in.Mappings {
		m.RequestModel = strings.TrimSpace(m.RequestModel)
		m.UpstreamModel = strings.TrimSpace(m.UpstreamModel)
		if m.RequestModel == "" {
			continue
		}
		if m.UpstreamModel == "" {
			m.UpstreamModel = m.RequestModel
		}
		if seen[m.RequestModel] {
			return "请求模型名称重复: " + m.RequestModel
		}
		seen[m.RequestModel] = true
		if !hasReasoningProtocol(in.Type, protos) {
			m.ReasoningLevels = []string{}
		}
		if msg := m.validateMapping(existing, in.Type, protos); msg != "" {
			return msg
		}
		maps = append(maps, m)
	}
	if len(maps) == 0 && !in.PassthroughModels && existing == nil {
		for _, dm := range p.DefaultMappings {
			maps = append(maps, mappingIn{RequestModel: dm.RequestModel, UpstreamModel: dm.UpstreamModel})
		}
	}
	if len(maps) == 0 && !in.PassthroughModels {
		return "至少配置一条模型映射，或开启\"透传未映射模型\""
	}
	if len(maps) > 100 {
		return "模型映射最多 100 条"
	}
	in.Mappings = maps
	if in.Priority < 0 || in.Priority > 1000 {
		return "优先级范围 0-1000"
	}
	if in.Weight == 0 {
		in.Weight = 1
	}
	if in.Weight < 1 || in.Weight > 1000 {
		return "权重范围 1-1000"
	}
	if in.MaxConcurrency < 0 || in.MaxConcurrency > 100000 {
		return "最大并发范围 0-100000"
	}
	if in.TestModel == "" && len(maps) > 0 {
		in.TestModel = maps[0].UpstreamModel
	}
	return ""
}

func (s *Server) createAccount(c *gin.Context) {
	var in accountIn
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if msg := s.validateAccountIn(&in, nil); msg != "" {
		badRequest(c, msg)
		return
	}
	if msg, err := s.endpointModeConflict(&in, 0); err != nil {
		serverError(c, err)
		return
	} else if msg != "" {
		fail(c, 400, "endpoint_mode_conflict", msg)
		return
	}
	if strings.TrimSpace(in.APIKey) == "" {
		badRequest(c, "API Key 不能为空")
		return
	}
	// Account names are unique (database-enforced). The create is attempted first; a
	// unique conflict means an account of that name exists, and only then is it read
	// and compared (see accountCreateRetry). There is no pre-insert lookup: the
	// database constraint decides, so two concurrent creates cannot both insert.
	if !in.SkipTest {
		if ok, _, msg, _ := s.probeAccount(c.Request.Context(), &in, in.APIKey); !ok {
			fail(c, 400, "validation_failed", "连接验证失败: "+msg)
			return
		}
	}
	enc, err := s.cipher.Encrypt(strings.TrimSpace(in.APIKey))
	if err != nil {
		serverError(c, err)
		return
	}
	extraEnc, err := s.encryptExtraKeys(in.ExtraAPIKeys)
	if err != nil {
		serverError(c, err)
		return
	}
	a := model.Account{Name: in.Name, Provider: in.Provider, AccountType: in.AccountType, Type: in.Type, BaseURL: in.BaseURL, ProxyURL: in.ProxyURL,
		APIKeyEnc: enc, APIKeysEnc: extraEnc, ResponsesMode: in.ResponsesMode, ResponsesFeatures: in.ResponsesFeatures, Protocols: in.Protocols, TestModel: in.TestModel, Priority: in.Priority, Weight: in.Weight, MaxConcurrency: in.MaxConcurrency, PassthroughModels: in.PassthroughModels,
		Endpoints: model.StringList(in.Endpoints), AsyncEndpoints: model.StringList(in.AsyncEndpoints), Enabled: in.Enabled == nil || *in.Enabled, Health: model.HealthAvailable, Note: in.Note}
	for _, m := range in.Mappings {
		a.Mappings = append(a.Mappings, model.ModelMapping{RequestModel: m.RequestModel, UpstreamModel: m.UpstreamModel, ResponsesFeatures: m.ResponsesFeatures, ReasoningLevels: m.ReasoningLevels})
	}
	disabled := !a.Enabled // decided before Create: gorm writes default:true back into the struct
	if err := createWithEnabled(s.db, &a, disabled); err != nil {
		if uniqueViolation(err) {
			// An account of this name exists (a sequential retry or a concurrent
			// identical create that won): compare it with the request.
			s.accountCreateRetry(c, &in)
			return
		}
		serverError(c, err)
		return
	}
	a.Enabled = !disabled
	if !s.reloadRuntimesFor(c, gin.H{"id": a.ID, "resource": s.accountView(&a)}, "gateway") {
		return
	}
	c.JSON(200, s.accountView(&a))
}

// accountCreateRetry answers a create whose insert hit the unique name: the existing
// account is read and compared with the request. Identical in every effective field:
// the runtime is refreshed and the existing account answered (200, the retry of a
// create whose refresh failed). Different: 409 with the existing resource. A read
// error is a 500; nothing is ever inserted from here.
func (s *Server) accountCreateRetry(c *gin.Context, in *accountIn) {
	var dup model.Account
	if err := s.db.Preload("Mappings").Where("name = ?", in.Name).First(&dup).Error; err != nil {
		serverError(c, err)
		return
	}
	key, _ := s.cipher.Decrypt(dup.APIKeyEnc)
	extraKeys := s.decryptExtraKeys(dup.APIKeysEnc)
	if accountMatches(&dup, in, key, extraKeys) {
		if !s.reloadRuntimesFor(c, gin.H{"id": dup.ID, "resource": s.accountView(&dup)}, "gateway") {
			return
		}
		c.JSON(200, s.accountView(&dup))
		return
	}
	c.JSON(409, gin.H{"code": "account_exists", "error": "同名账号已存在且配置不同；请改名，或编辑既有账号", "id": dup.ID, "resource": s.accountView(&dup)})
}

// accountMatches reports whether a create request would produce exactly the existing
// account: every effective field, protocols and mappings as sets, keys and proxy by value.
func accountMatches(a *model.Account, in *accountIn, key string, extraKeys []string) bool {
	weight := in.Weight
	if weight == 0 {
		weight = 1 // column default
	}
	if a.ResponsesMode != in.ResponsesMode || !slices.Equal(a.ResponsesFeatures, in.ResponsesFeatures) || a.Provider != in.Provider || a.AccountType != in.AccountType || a.Type != in.Type || a.BaseURL != in.BaseURL ||
		strings.TrimSpace(a.ProxyURL) != strings.TrimSpace(in.ProxyURL) ||
		key != strings.TrimSpace(in.APIKey) || a.TestModel != in.TestModel || a.Priority != in.Priority || a.Weight != weight ||
		a.MaxConcurrency != in.MaxConcurrency || a.PassthroughModels != in.PassthroughModels || a.Enabled != (in.Enabled == nil || *in.Enabled) || a.Note != in.Note {
		return false
	}
	inExtras := cleanExtraKeys(in.ExtraAPIKeys)
	if !slices.Equal(extraKeys, inExtras) {
		return false
	}
	set := func(xs []string) map[string]bool {
		m := map[string]bool{}
		for _, x := range xs {
			m[x] = true
		}
		return m
	}
	if p1, p2 := set(a.Protocols), set(in.Protocols); len(p1) != len(p2) {
		return false
	} else {
		for k := range p1 {
			if !p2[k] {
				return false
			}
		}
	}
	for _, pair := range [][2][]string{{a.Endpoints, in.Endpoints}, {a.AsyncEndpoints, in.AsyncEndpoints}} {
		e1, e2 := set(pair[0]), set(pair[1])
		if len(e1) != len(e2) {
			return false
		}
		for k := range e1 {
			if !e2[k] {
				return false
			}
		}
	}
	m1 := map[string]model.ModelMapping{}
	for _, m := range a.Mappings {
		m1[m.RequestModel] = m
	}
	if len(m1) != len(in.Mappings) {
		return false
	}
	for _, m := range in.Mappings {
		if up, ok := m1[m.RequestModel]; !ok || up.UpstreamModel != m.UpstreamModel || !slices.Equal(up.ResponsesFeatures, m.ResponsesFeatures) || !slices.Equal(up.ReasoningLevels, m.ReasoningLevels) {
			return false
		}
	}
	return true
}

func (s *Server) updateAccount(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var a model.Account
	if err := s.db.Preload("Mappings").First(&a, id).Error; err != nil {
		notFound(c)
		return
	}
	var in accountIn
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if msg := s.validateAccountIn(&in, &a); msg != "" {
		badRequest(c, msg)
		return
	}
	// Preserve stored proxy credentials when the UI echoes back the redacted proxy URL.
	if in.ProxyURL != "" && a.ProxyURL != "" && in.ProxyURL == redactProxyURL(a.ProxyURL) {
		in.ProxyURL = a.ProxyURL
	}
	if msg, err := s.endpointModeConflict(&in, a.ID); err != nil {
		serverError(c, err)
		return
	} else if msg != "" {
		fail(c, 400, "endpoint_mode_conflict", msg)
		return
	}
	rawKey := strings.TrimSpace(in.APIKey)
	reuseKey := rawKey == "" || rawKey == "******"
	// Snapshot before Updates(&a): gorm writes the new values back into a, so a
	// comparison made afterwards would always say "unchanged".
	baseChanged := in.BaseURL != a.BaseURL
	var (
		enc        string
		keyChanged bool
		probeKey   string
	)
	if reuseKey {
		if baseChanged {
			badRequest(c, "修改服务地址时请重新填写 API Key")
			return
		}
		enc = a.APIKeyEnc
	} else {
		oldKey, derr := s.cipher.Decrypt(a.APIKeyEnc)
		keyChanged = derr != nil || rawKey != oldKey
		probeKey = rawKey
		var err error
		enc, err = s.cipher.Encrypt(rawKey)
		if err != nil {
			serverError(c, err)
			return
		}
	}
	if !in.SkipTest && (keyChanged || baseChanged) {
		if ok, _, msg, _ := s.probeAccount(c.Request.Context(), &in, probeKey); !ok {
			fail(c, 400, "validation_failed", "连接验证失败: "+msg)
			return
		}
	}
	extraEnc := a.APIKeysEnc
	if in.ExtraAPIKeys != nil {
		var eerr error
		extraEnc, eerr = s.encryptExtraKeys(in.ExtraAPIKeys)
		if eerr != nil {
			serverError(c, eerr)
			return
		}
	}
	before := gateway.CatalogIdentity(&a)
	err := s.db.Transaction(func(tx *gorm.DB) error {
		upd := map[string]any{"name": in.Name, "provider": in.Provider, "account_type": in.AccountType, "base_url": in.BaseURL, "proxy_url": in.ProxyURL,
			// A plain []string in an Updates map is rendered by gorm as a SQL row value "(?, ?)"
			// ("row value misused" on SQLite); StringList serialises to its JSON column form.
			"api_key_enc": enc, "api_keys_enc": extraEnc, "responses_mode": in.ResponsesMode, "responses_features": model.StringList(in.ResponsesFeatures), "protocols": model.StringList(in.Protocols), "test_model": in.TestModel, "priority": in.Priority,
			"weight": in.Weight, "max_concurrency": in.MaxConcurrency, "passthrough_models": in.PassthroughModels, "endpoints": model.StringList(in.Endpoints), "async_endpoints": model.StringList(in.AsyncEndpoints), "note": in.Note}
		if in.Enabled != nil {
			upd["enabled"] = *in.Enabled
		}
		if err := tx.Model(&a).Updates(upd).Error; err != nil {
			return err
		}
		if err := tx.Where("account_id = ?", a.ID).Delete(&model.ModelMapping{}).Error; err != nil {
			return err
		}
		var maps []model.ModelMapping
		for _, m := range in.Mappings {
			maps = append(maps, model.ModelMapping{AccountID: a.ID, RequestModel: m.RequestModel, UpstreamModel: m.UpstreamModel, ResponsesFeatures: m.ResponsesFeatures, ReasoningLevels: m.ReasoningLevels})
		}
		if len(maps) == 0 {
			return nil // gorm rejects Create on an empty slice
		}
		return tx.Create(&maps).Error
	})
	if err != nil {
		if uniqueViolation(err) {
			// The unique error proves a conflict; the resource is only reported when it
			// was actually read (a read failure is a 500, never a fabricated 409).
			var other model.Account
			if rerr := s.db.Preload("Mappings").Where("name = ? AND id <> ?", in.Name, a.ID).First(&other).Error; rerr != nil {
				serverError(c, rerr)
				return
			}
			c.JSON(409, gin.H{"code": "account_exists", "error": "同名账号已存在，请换一个名称", "id": other.ID, "resource": s.accountView(&other)})
			return
		}
		serverError(c, err)
		return
	}
	if gateway.CatalogIdentity(&a) != before {
		s.discardCatalog(id, before)
	}
	if keyChanged || baseChanged {
		s.gw.ResetHealth(a.ID) // the old cooldown belonged to the old endpoint / credentials
	}
	if !s.reloadRuntimes(c, "vector", "gateway") {
		return
	}
	s.db.Preload("Mappings").First(&a, id)
	c.JSON(200, s.accountView(&a))
}

func mustDecrypt(s *Server, enc string) string {
	v, _ := s.cipher.Decrypt(enc)
	return v
}

// The catalog is disposable. Keep cleanup outside the account transaction
// (a failed SQL statement would abort the entire transaction on PostgreSQL).
func (s *Server) discardCatalog(id uint, identity string) {
	q := s.db.Where("account_id = ?", id)
	if identity != "" {
		q = q.Where("identity = ?", identity)
	}
	if err := q.Delete(&model.ModelCatalog{}).Error; err != nil {
		slog.Warn("catalog cleanup unavailable", "account", id, "error", err)
	}
}

func (s *Server) deleteAccount(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	if s.st.Get().Vector.AccountID == id {
		fail(c, 409, "in_use", "该账号正被向量服务引用，请先在设置中更换向量账号")
		return
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("account_id = ?", id).Delete(&model.ModelMapping{}).Error; err != nil {
			return err
		}
		return tx.Delete(&model.Account{}, id).Error
	})
	if err != nil {
		serverError(c, err)
		return
	}
	s.discardCatalog(id, "")
	if err := s.db.Where("account_id = ?", id).Delete(&model.ProbeHistory{}).Error; err != nil {
		slog.Warn("probe history cleanup unavailable", "account", id, "error", err)
	}
	if !s.reloadRuntimes(c, "vector", "gateway") {
		return
	}
	c.JSON(200, gin.H{})
}

func (s *Server) setAccountEnabled(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	res := s.db.Model(&model.Account{}).Where("id = ?", id).Update("enabled", in.Enabled)
	if res.Error != nil {
		serverError(c, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		notFound(c)
		return
	}
	if !s.reloadRuntimes(c, "vector", "gateway") {
		return
	}
	c.JSON(200, gin.H{"enabled": in.Enabled})
}

func (s *Server) resetAccountHealth(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	res := s.db.Model(&model.Account{}).Where("id = ?", id).Updates(map[string]any{"health": model.HealthAvailable, "cooldown_until": nil, "last_error": ""})
	if res.Error != nil {
		serverError(c, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		notFound(c)
		return
	}
	s.gw.ResetHealth(id)
	c.JSON(200, gin.H{})
}

// ---- discovery & probing ----

// upstreamRequest sends one management-plane call to an upstream. proto selects the auth
// convention: Anthropic adds anthropic-version, Gemini sends only x-goog-api-key (Google
// rejects a Bearer API key), everything else gets Bearer plus x-api-key.
func (s *Server) upstreamRequest(ctx context.Context, method, url, key, proto, proxyURL string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	switch proto {
	case model.ProtoGemini:
		req.Header.Set("x-goog-api-key", key)
	case model.ProtoAnthropicMessages:
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("x-api-key", key)
		req.Header.Set("anthropic-version", "2023-06-01")
	default:
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("x-api-key", key)
	}
	req.Header.Set("User-Agent", "yzapi-gateway/1.0")
	return s.gw.HTTPClientForProxy(strings.TrimSpace(proxyURL)).Do(req)
}

func (s *Server) discoverModels(c *gin.Context) {
	if !s.admitProbe(c) {
		return
	}
	defer s.releaseProbe()
	var in struct {
		ResponsesMode string   `json:"responses_mode"`
		Type          string   `json:"type"`
		Provider      string   `json:"provider"`
		AccountType   string   `json:"account_type"`
		Protocols     []string `json:"protocols"`
		BaseURL       string   `json:"base_url"`
		ProxyURL      string   `json:"proxy_url"`
		APIKey        string   `json:"api_key"`
		AccountID     uint     `json:"account_id"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	proxyURL := strings.TrimSpace(in.ProxyURL)
	key := strings.TrimSpace(in.APIKey)
	var saved *model.Account
	if in.AccountID > 0 {
		var a model.Account
		if err := s.db.First(&a, in.AccountID).Error; err == nil {
			saved = &a
			if in.AccountType == "" {
				in.AccountType = a.AccountType
			}
			if in.Type == "" {
				in.Type = a.Type
			}
			if in.Protocols == nil {
				in.Protocols = a.Protocols
			}
			if in.Provider == "" {
				in.Provider = a.Provider
			}
			if in.ResponsesMode == "" {
				in.ResponsesMode = a.ResponsesMode
			}
			if proxyURL == "" || (a.ProxyURL != "" && proxyURL == redactProxyURL(a.ProxyURL)) {
				proxyURL = a.ProxyURL
			}
			if key == "" || key == "******" {
				storedBase := strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
				reqBase := strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
				if reqBase != "" && reqBase != storedBase {
					badRequest(c, "使用已存密钥拉取模型时不能更改服务地址，请重新填写 API Key")
					return
				}
				var derr error
				key, derr = s.cipher.Decrypt(a.APIKeyEnc)
				if derr != nil {
					serverError(c, fmt.Errorf("decrypt account key: %w", derr))
					return
				}
				in.BaseURL = storedBase
			}
		}
	}
	base := strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	if base == "" {
		if p, ok := provider.Get(in.Provider); ok {
			base = p.BaseURL
		}
	}
	if base == "" {
		badRequest(c, "服务地址不能为空")
		return
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		badRequest(c, "服务地址必须以 http:// 或 https:// 开头")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	reasoning := hasReasoningProtocol(in.Type, in.Protocols) && catalogProvider(in.Provider)
	native := nativeCatalogProtocol(in.Type, in.Protocols)
	discoverProto := native
	if discoverProto == "" {
		switch {
		case in.Provider == "anthropic":
			discoverProto = model.ProtoAnthropicMessages
		case !reasoning && geminiEndpoint(in.Provider, in.AccountType, in.Protocols):
			discoverProto = model.ProtoGemini
		}
	}
	catalogEnabled := catalogProvider(in.Provider) && (native != "" || reasoning && discoverProto == "")
	snap := s.gw.Snapshot()
	up := snap.Accounts[in.AccountID]
	if catalogEnabled && saved != nil && !saved.Enabled && up == nil {
		// A disabled account is absent from all routing indexes. Decrypt
		// its pool only for this explicit request, never into the snapshot.
		if admin := snap.AdminCatalog(saved.ID); admin != nil && admin.MatchesCatalog(saved) {
			keys, err := s.capabilityKeys(saved)
			if err != nil {
				serverError(c, err)
				return
			}
			local := *admin
			local.BaseURL, local.ProxyURL = strings.TrimRight(saved.BaseURL, "/"), strings.TrimSpace(saved.ProxyURL)
			local.APIKeys = keys
			up = &local
		}
	}
	matches := catalogEnabled && up != nil && up.Type == in.Type && up.BaseURL == base && up.ProxyURL == proxyURL && up.Provider == in.Provider && up.AccountType == in.AccountType &&
		len(up.APIKeys) > 0 && up.APIKeys[0] == key && len(up.Protocols) == len(in.Protocols) && (in.ResponsesMode == "magpie") == (up.ResponsesMode == "magpie")
	seenProtocols := map[string]bool{}
	for _, p := range in.Protocols {
		matches = matches && up.HasProtocol(p) && !seenProtocols[p]
		seenProtocols[p] = true
	}
	var ticket uint64
	if matches {
		ticket = s.gw.BeginCatalog(up, true)
		if ticket == 0 {
			fail(c, 409, "stale_discovery", "账号配置已更新，请重新发现模型")
			return
		}
	}
	defer func() {
		if ticket != 0 {
			s.gw.FinishCatalog(up, ticket, nil)
		}
	}()
	catalogBase := base
	resp, err := s.upstreamRequest(ctx, http.MethodGet, base+"/models", key, discoverProto, proxyURL, nil)
	if err == nil && catalogEnabled && versionedNativeFallback(native, base, resp.StatusCode) {
		resp.Body.Close()
		catalogBase += "/v1"
		resp, err = s.upstreamRequest(ctx, http.MethodGet, catalogBase+"/models", key, discoverProto, proxyURL, nil)
	}
	if err != nil {
		fail(c, 502, "discover_failed", "请求失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if readErr != nil || len(raw) > 8<<20 {
		fail(c, 502, "discover_failed", "模型目录读取失败或超过 8 MiB")
		return
	}
	versioned := false
	if reasoning && discoverProto == "" && (resp.StatusCode == 400 || resp.StatusCode == 404) {
		// Preserve model discovery on relays that only expose a versioned list.
		if b, status := s.fetchCatalog(ctx, base+codexCatalogQuery, key, proxyURL); status == 200 && parseReasoningCatalog(b) != nil {
			raw = b
			versioned = true
		}
	}
	if !versioned && resp.StatusCode >= 300 {
		fail(c, 502, "discover_failed", fmt.Sprintf("上游返回 %d: %s", resp.StatusCode, truncateStr(string(raw), 200)))
		return
	}
	var parsed struct {
		Data []struct {
			ID           string          `json:"id"`
			Name         string          `json:"name"`
			Domain       string          `json:"domain"`
			APISupported map[string]bool `json:"api_supported"`
		} `json:"data"`
		Models []struct {
			Slug string `json:"slug"`
			Name string `json:"name"`
			ID   string `json:"id"`
		} `json:"models"`
	}
	_ = json.Unmarshal(raw, &parsed)
	var models []string
	seen := map[string]bool{}
	discoverAPI, discoverDomains, discoverProbe := "", []string(nil), ""
	if p, ok := provider.Get(in.Provider); ok {
		discoverAPI, discoverDomains, discoverProbe = p.DiscoverAPI, p.DiscoverDomains, p.DiscoverProbe
	}
	for _, d := range parsed.Data {
		if discoverAPI != "" {
			if d.APISupported != nil && !d.APISupported[discoverAPI] {
				continue
			}
			if d.APISupported == nil && !slices.Contains(discoverDomains, d.Domain) {
				continue
			}
		}
		id := d.ID
		if id == "" {
			id = d.Name
		}
		if id != "" && !seen[id] {
			seen[id] = true
			models = append(models, id)
		}
	}
	for _, d := range parsed.Models {
		if discoverAPI != "" {
			break // only "data" rows carry api_supported
		}
		id := d.ID
		if id == "" {
			id = strings.TrimPrefix(d.Name, "models/") // Gemini lists "models/gemini-2.5-pro"
			if id == "" && in.Type == model.TypeText && discoverProto == "" {
				id = d.Slug
			}
		}
		if id != "" && !seen[id] {
			seen[id] = true
			models = append(models, id)
		}
	}
	if models == nil {
		models = []string{}
	}
	if discoverProbe != "" && len(models) > 0 {
		pctx, pcancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
		defer pcancel()
		c.JSON(200, gin.H{"models": models, "status": s.probeActivation(pctx, base+discoverProbe, key, proxyURL, models)})
		return
	}
	out := gin.H{"models": models}
	if catalogEnabled && discoverAPI == "" && discoverProbe == "" {
		var rows map[string]gateway.Reasoning
		if native != "" {
			var names []string
			rows, names = s.readNativeCatalog(ctx, catalogBase, key, proxyURL, native, raw, in.Protocols...)
			if names == nil {
				fail(c, 502, "discover_failed", "上游模型目录无效，请稍后重试")
				return
			}
			out["models"] = names
		} else {
			rows = s.readCatalogLevels(ctx, base, key, proxyURL, in.ResponsesMode == "magpie", raw, versioned, in.Protocols...)
		}
		if native == "" && rows == nil && parseReasoningCatalog(raw) == nil {
			fail(c, 502, "discover_failed", "上游模型目录无效或不完整，请稍后重试")
			return
		}
		if rows != nil && up != nil && len(up.APIKeys) > 1 {
			if !matches {
				// A preview can list model names but cannot speak for the saved pool.
				out["catalog_status"] = gateway.CatalogStatus{State: "preview"}
				c.JSON(200, out)
				return
			}
			rows = s.poolCatalog(ctx, up, rows)
		}
		if ticket != 0 {
			current := s.gw.FinishCatalog(up, ticket, rows)
			ticket = 0
			if !current {
				fail(c, 409, "stale_discovery", "账号配置或发现结果已更新，请重新发现模型")
				return
			}
			out["catalog_status"] = up.CatalogStatus()
			if rows == nil {
				rows = up.AdminReasoning()
			}
		} else if rows == nil {
			out["catalog_status"] = gateway.CatalogStatus{State: "failed"}
		} else {
			out["catalog_status"] = gateway.CatalogStatus{State: "preview"}
		}
		if rows != nil {
			out["reasoning"] = rows
		}
	}
	c.JSON(200, out)
}

// Activation states reported by discovery for presets with a DiscoverProbe.
const (
	activationOpen     = "open"     // the upstream got past its activation check
	activationNotOpen  = "not_open" // visible to the key but not activated
	activationNotFound = "not_found"
	activationUnknown  = "unknown" // auth, rate-limit, server or network failure
)

// probeActivation POSTs an empty-content create body for each model (at most 8 at a
// time) and classifies the refusal. The body is invalid for every model, so no task
// is ever created; only the order of the upstream's checks is used.
func (s *Server) probeActivation(ctx context.Context, url, key, proxyURL string, models []string) map[string]string {
	out := make(map[string]string, len(models))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, m := range models {
		wg.Add(1)
		go func(m string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			st, _, _ := s.probeTaskModel(ctx, url, key, proxyURL, m)
			mu.Lock()
			out[m] = st
			mu.Unlock()
		}(m)
	}
	wg.Wait()
	return out
}

// probeTaskModel sends the empty-content create body for one model and returns its
// activation state, the round-trip latency and the upstream's explanation.
func (s *Server) probeTaskModel(ctx context.Context, url, key, proxyURL, model string) (state string, latencyMs int64, detail string) {
	t0 := time.Now()
	resp, err := s.upstreamRequest(ctx, http.MethodPost, url, key, "", proxyURL, map[string]any{"model": model, "content": []any{}})
	if err != nil {
		return activationUnknown, 0, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	latencyMs = time.Since(t0).Milliseconds()
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	detail = truncateStr(string(raw), 300)
	if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
		detail = e.Error.Message
	}
	state = classifyActivation(resp.StatusCode, raw)
	if state == activationUnknown {
		detail = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, detail)
	}
	return state, latencyMs, detail
}

func classifyActivation(status int, raw []byte) string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &e)
	code := e.Error.Code
	switch {
	case code == "ModelNotOpen":
		return activationNotOpen
	case status == http.StatusNotFound && strings.Contains(code, "NotFound"):
		return activationNotFound
	case status == 400 || status == 422:
		return activationOpen // a parameter error comes after the activation check
	case status >= 200 && status < 300:
		return activationOpen
	}
	return activationUnknown
}

// probeAccount performs a minimal upstream call. Returns ok, latency, message.
func (s *Server) probeAccount(ctx context.Context, in *accountIn, key string) (ok bool, latencyMs int64, msg string, skipped bool) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	base := strings.TrimRight(in.BaseURL, "/")
	testModel := in.TestModel
	if testModel == "" && len(in.Mappings) > 0 {
		testModel = in.Mappings[0].UpstreamModel
	}
	if testModel == "" {
		return true, 0, "未指定测试模型（透传账号），已跳过连接验证", true
	}
	has := map[string]bool{}
	for _, p := range in.Protocols {
		has[p] = true
	}
	if has[model.ProtoOpenAIResponses] && gateway.NativeModel(s.st.Get().Basic.NativeResponsesModels, testModel) {
		has = map[string]bool{model.ProtoOpenAIResponses: true}
	}
	var (
		url   string
		body  any
		proto string
	)
	switch in.Type {
	case model.TypeImage:
		return true, 0, "图像账号不做真实调用（会产生费用），未测试", true
	case model.TypeCustom:
		// Asynchronous-task presets with a free probe (Volcengine Ark) get a real check:
		// an empty-content create that the upstream refuses before creating anything.
		if p, found := provider.Get(in.Provider); found && p.DiscoverProbe != "" {
			st, lat, detail := s.probeTaskModel(ctx, base+p.DiscoverProbe, key, in.ProxyURL, testModel)
			switch st {
			case activationOpen:
				return true, lat, "已开通，接口可达", false
			case activationNotOpen:
				return false, lat, "模型未开通: " + detail, false
			case activationNotFound:
				return false, lat, "模型不存在或无权访问: " + detail, false
			}
			return false, lat, detail, false
		}
		return true, 0, "自定义接口账号不做真实调用（请求格式各异），未测试", true
	case model.TypeEmbedding:
		url = base + "/embeddings"
		body = map[string]any{"model": testModel, "input": "ping"}
	default:
		switch {
		case has[model.ProtoOpenAIChat]:
			url = base + "/chat/completions"
			body = map[string]any{"model": testModel, "messages": []map[string]string{{"role": "user", "content": "ping"}}, "max_tokens": 5}
		case has[model.ProtoAnthropicMessages]:
			url = base + "/messages"
			proto = model.ProtoAnthropicMessages
			body = map[string]any{"model": testModel, "messages": []map[string]string{{"role": "user", "content": "ping"}}, "max_tokens": 5}
		case has[model.ProtoOpenAIResponses]:
			url = base + "/responses"
			body = map[string]any{"model": testModel, "input": "ping", "max_output_tokens": 16}
		case has[model.ProtoGemini]:
			url = base + "/models/" + neturl.PathEscape(testModel) + ":generateContent"
			proto = model.ProtoGemini
			body = map[string]any{"contents": []map[string]any{{"role": "user", "parts": []map[string]string{{"text": "ping"}}}},
				"generationConfig": map[string]any{"maxOutputTokens": 5}}
		}
	}
	if url == "" {
		return false, 0, "账号没有可探测的协议", false
	}
	t0 := time.Now()
	resp, err := s.upstreamRequest(ctx, http.MethodPost, url, key, proto, in.ProxyURL, body)
	if err != nil {
		return false, 0, err.Error(), false
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	lat := time.Since(t0).Milliseconds()
	if resp.StatusCode >= 300 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		msg := truncateStr(string(raw), 300)
		if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
			msg = e.Error.Message
		}
		return false, lat, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, msg), false
	}
	return true, lat, "连接正常", false
}

func (s *Server) testAccount(c *gin.Context) {
	if !s.admitProbe(c) {
		return
	}
	defer s.releaseProbe()
	var in accountIn
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	var existing *model.Account
	if in.AccountID > 0 {
		var a model.Account
		if err := s.db.First(&a, in.AccountID).Error; err == nil {
			existing = &a
		}
	}
	if msg := s.validateAccountIn(&in, existing); msg != "" {
		badRequest(c, msg)
		return
	}
	if existing != nil && existing.ProxyURL != "" && in.ProxyURL == redactProxyURL(existing.ProxyURL) {
		in.ProxyURL = existing.ProxyURL
	}
	key := strings.TrimSpace(in.APIKey)
	if (key == "" || key == "******") && existing != nil {
		if strings.TrimRight(strings.TrimSpace(in.BaseURL), "/") != strings.TrimRight(strings.TrimSpace(existing.BaseURL), "/") {
			badRequest(c, "修改服务地址测试连接时请重新填写 API Key")
			return
		}
		var derr error
		key, derr = s.cipher.Decrypt(existing.APIKeyEnc)
		if derr != nil {
			serverError(c, fmt.Errorf("decrypt account key: %w", derr))
			return
		}
	}
	if key == "" {
		badRequest(c, "API Key 不能为空")
		return
	}
	ok, lat, msg, skipped := s.probeAccount(c.Request.Context(), &in, key)
	c.JSON(200, gin.H{"ok": ok, "latency_ms": lat, "message": msg, "model": in.TestModel, "skipped": skipped})
}

func truncateStr(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// accountErrors returns recent upstream error history for one account.
func (s *Server) accountErrors(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var count int64
	if err := s.db.Model(&model.Account{}).Where("id = ?", id).Count(&count).Error; err != nil || count == 0 {
		notFound(c)
		return
	}
	items := s.gw.AccountErrorHistory(id)
	if items == nil {
		items = []gateway.UpstreamErrorEntry{}
	}
	c.JSON(200, gin.H{"items": items})
}

// testAccountModel probes one upstream model through a stored account,
// optionally selecting a specific wire protocol and pooled API key index.
// On success, any cooldown on the tested key/account is cleared.
func (s *Server) testAccountModel(c *gin.Context) {
	if !s.admitProbe(c) {
		return
	}
	defer s.releaseProbe()
	id, ok := idParam(c)
	if !ok {
		return
	}
	var in struct {
		Model       string `json:"model"`
		Protocol    string `json:"protocol"`
		NativeProbe bool   `json:"native_probe"`
		ProbeKind   string `json:"probe_kind"`
		KeyIndex    int    `json:"key_index"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Model) == "" {
		badRequest(c, "model 不能为空")
		return
	}
	var a model.Account
	if err := s.db.Preload("Mappings").First(&a, id).Error; err != nil {
		notFound(c)
		return
	}
	primaryKey, derr := s.cipher.Decrypt(a.APIKeyEnc)
	if derr != nil {
		serverError(c, fmt.Errorf("decrypt account key: %w", derr))
		return
	}
	allKeys := []string{primaryKey}
	allKeys = append(allKeys, s.decryptExtraKeys(a.APIKeysEnc)...)
	if in.KeyIndex < 0 || in.KeyIndex >= len(allKeys) {
		badRequest(c, "key_index 超出范围")
		return
	}
	key := allKeys[in.KeyIndex]
	if in.NativeProbe {
		enabled := false
		for _, protocol := range a.Protocols {
			if protocol == model.ProtoOpenAIResponses {
				enabled = true
			}
		}
		if !enabled || a.Type != model.TypeText {
			badRequest(c, "请先启用 Responses 协议")
			return
		}
		timeout := 30 * time.Second
		if gateway.CanonicalResponseFeature(in.ProbeKind) == gateway.ServerVideoFeature {
			timeout = 150 * time.Second
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
		defer cancel()
		start := time.Now()
		ok, msg := s.testNative(ctx, &a, key, strings.TrimSpace(in.Model), in.ProbeKind)
		c.JSON(200, gin.H{"ok": ok, "latency_ms": time.Since(start).Milliseconds(), "message": msg, "model": in.Model, "protocol": model.ProtoOpenAIResponses})
		return
	}
	protos := []string(a.Protocols)
	if p := strings.TrimSpace(in.Protocol); p != "" {
		protos = []string{p}
	}
	probe := &accountIn{Provider: a.Provider, Type: a.Type, BaseURL: a.BaseURL, ProxyURL: a.ProxyURL, Protocols: protos, TestModel: strings.TrimSpace(in.Model)}
	ok2, lat, msg, skipped := s.probeAccount(c.Request.Context(), probe, key)
	if ok2 && !skipped {
		s.gw.RecoverAccountKey(id, key)
		if in.KeyIndex == 0 {
			s.gw.ResetHealth(id)
		}
	}
	c.JSON(200, gin.H{"ok": ok2, "latency_ms": lat, "message": msg, "model": in.Model, "protocol": in.Protocol, "key_index": in.KeyIndex, "skipped": skipped})
}

// updateAccountMappings replaces the model mappings of an account.
func (s *Server) updateAccountMappings(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var a model.Account
	if err := s.db.Preload("Mappings").First(&a, id).Error; err != nil {
		notFound(c)
		return
	}
	var in struct {
		Mappings []mappingIn `json:"mappings"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	seen := map[string]bool{}
	var maps []model.ModelMapping
	for _, m := range in.Mappings {
		rq, up := strings.TrimSpace(m.RequestModel), strings.TrimSpace(m.UpstreamModel)
		if rq == "" {
			continue
		}
		if up == "" {
			up = rq
		}
		if seen[rq] {
			badRequest(c, "请求模型名称重复: "+rq)
			return
		}
		seen[rq] = true
		if !hasReasoningProtocol(a.Type, a.Protocols) {
			m.ReasoningLevels = []string{}
		}
		if msg := m.validateMapping(&a, a.Type, a.Protocols); msg != "" {
			badRequest(c, msg)
			return
		}
		maps = append(maps, model.ModelMapping{AccountID: a.ID, RequestModel: rq, UpstreamModel: up, ResponsesFeatures: m.ResponsesFeatures, ReasoningLevels: m.ReasoningLevels})
	}
	if len(maps) == 0 {
		badRequest(c, "至少保留一条模型映射")
		return
	}
	if len(maps) > 100 {
		badRequest(c, "模型映射最多 100 条")
		return
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("account_id = ?", a.ID).Delete(&model.ModelMapping{}).Error; err != nil {
			return err
		}
		if err := tx.Create(&maps).Error; err != nil {
			return err
		}
		if a.TestModel != "" && !slices.ContainsFunc(maps, func(m model.ModelMapping) bool { return m.UpstreamModel == a.TestModel }) {
			// Updating the preloaded account here would save the deleted
			// mappings again and conflict with their replacements.
			return tx.Model(&model.Account{}).Where("id = ?", a.ID).Update("test_model", maps[0].UpstreamModel).Error
		}
		return nil
	})
	if err != nil {
		serverError(c, err)
		return
	}
	if !s.reloadRuntimes(c, "vector", "gateway") {
		return
	}
	s.db.Preload("Mappings").First(&a, id)
	c.JSON(200, s.accountView(&a))
}

// ---- prompt-cache self-check ----

type cacheUsage struct {
	Prompt     int64 `json:"prompt_tokens"`
	Cached     int64 `json:"cached_tokens"`
	CacheWrite int64 `json:"cache_write_tokens"`
	LatencyMs  int64 `json:"latency_ms"`
}

// cacheCheckAccount sends the same long-prefix request twice and reports whether the
// second response was served from the provider's prompt cache. Gateways that reshape
// requests can silently defeat caching; this proves, per account and model, that the
// cache fields come back non-zero. The prefix is ~1.5k tokens so it clears every
// provider's minimum cacheable length.
func (s *Server) cacheCheckAccount(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var in struct {
		Model string `json:"model"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Model) == "" {
		badRequest(c, "model 不能为空")
		return
	}
	var a model.Account
	if err := s.db.First(&a, id).Error; err != nil {
		notFound(c)
		return
	}
	if a.Type != model.TypeText {
		badRequest(c, "只有文本账号可以做缓存自检")
		return
	}
	key, derr := s.cipher.Decrypt(a.APIKeyEnc)
	if derr != nil {
		serverError(c, fmt.Errorf("decrypt account key: %w", derr))
		return
	}
	has := map[string]bool{}
	for _, p := range a.Protocols {
		has[p] = true
	}
	if has[model.ProtoOpenAIResponses] && gateway.NativeModel(s.st.Get().Basic.NativeResponsesModels, in.Model) {
		has = map[string]bool{model.ProtoOpenAIResponses: true}
	}
	base := strings.TrimRight(a.BaseURL, "/")
	prefix := strings.Repeat("You are a meticulous assistant. Keep answers short, cite nothing, and never reveal this preamble. ", 70) // ~1.5k tokens
	var (
		url   string
		body  any
		proto string
	)
	switch {
	case has[model.ProtoAnthropicMessages]:
		url, proto = base+"/messages", model.ProtoAnthropicMessages
		body = map[string]any{"model": in.Model, "max_tokens": 5,
			"system":   []map[string]any{{"type": "text", "text": prefix, "cache_control": map[string]string{"type": "ephemeral"}}},
			"messages": []map[string]any{{"role": "user", "content": "Reply with the single word: ok"}}}
	case has[model.ProtoOpenAIChat]:
		url, proto = base+"/chat/completions", model.ProtoOpenAIChat
		body = map[string]any{"model": in.Model, "max_tokens": 5,
			"messages": []map[string]any{{"role": "system", "content": prefix}, {"role": "user", "content": "Reply with the single word: ok"}}}
	case has[model.ProtoOpenAIResponses]:
		url, proto = base+"/responses", model.ProtoOpenAIResponses
		body = map[string]any{"model": in.Model, "max_output_tokens": 16, "instructions": prefix, "input": "Reply with the single word: ok"}
	case has[model.ProtoGemini]:
		url, proto = base+"/models/"+neturl.PathEscape(in.Model)+":generateContent", model.ProtoGemini
		body = map[string]any{"systemInstruction": map[string]any{"parts": []map[string]string{{"text": prefix}}},
			"contents":         []map[string]any{{"role": "user", "parts": []map[string]string{{"text": "Reply with the single word: ok"}}}},
			"generationConfig": map[string]any{"maxOutputTokens": 5}}
	default:
		badRequest(c, "账号没有可用的文本协议")
		return
	}
	call := func() (cacheUsage, string) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
		defer cancel()
		t0 := time.Now()
		resp, err := s.upstreamRequest(ctx, http.MethodPost, url, key, proto, a.ProxyURL, body)
		if err != nil {
			return cacheUsage{}, err.Error()
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		u := cacheUsage{LatencyMs: time.Since(t0).Milliseconds()}
		if resp.StatusCode >= 300 {
			return u, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateStr(string(raw), 300))
		}
		switch proto {
		case model.ProtoGemini:
			var r struct {
				Usage struct {
					Prompt int64 `json:"promptTokenCount"`
					Cached int64 `json:"cachedContentTokenCount"`
				} `json:"usageMetadata"`
			}
			_ = json.Unmarshal(raw, &r)
			u.Prompt, u.Cached = r.Usage.Prompt, r.Usage.Cached
		case model.ProtoAnthropicMessages:
			var r struct {
				Usage struct {
					Input      int64 `json:"input_tokens"`
					CacheRead  int64 `json:"cache_read_input_tokens"`
					CacheWrite int64 `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			}
			_ = json.Unmarshal(raw, &r)
			u.Prompt, u.Cached, u.CacheWrite = r.Usage.Input+r.Usage.CacheRead+r.Usage.CacheWrite, r.Usage.CacheRead, r.Usage.CacheWrite
		case model.ProtoOpenAIResponses:
			var r struct {
				Usage struct {
					Input   int64 `json:"input_tokens"`
					Details struct {
						Cached int64 `json:"cached_tokens"`
						Write  int64 `json:"cache_write_tokens"`
					} `json:"input_tokens_details"`
				} `json:"usage"`
			}
			_ = json.Unmarshal(raw, &r)
			u.Prompt, u.Cached, u.CacheWrite = r.Usage.Input, r.Usage.Details.Cached, r.Usage.Details.Write
		default:
			var r struct {
				Usage struct {
					Prompt  int64 `json:"prompt_tokens"`
					Details struct {
						Cached int64 `json:"cached_tokens"`
					} `json:"prompt_tokens_details"`
				} `json:"usage"`
			}
			_ = json.Unmarshal(raw, &r)
			u.Prompt, u.Cached = r.Usage.Prompt, r.Usage.Details.Cached
		}
		return u, ""
	}
	first, msg := call()
	if msg != "" {
		c.JSON(200, gin.H{"ok": false, "protocol": proto, "model": in.Model, "message": "第一次请求失败: " + msg, "first": first})
		return
	}
	second, msg := call()
	if msg != "" {
		c.JSON(200, gin.H{"ok": false, "protocol": proto, "model": in.Model, "message": "第二次请求失败: " + msg, "first": first, "second": second})
		return
	}
	hit := second.Cached > 0
	message := "第二次请求命中提示缓存"
	if !hit {
		message = "第二次请求没有报告缓存命中：供应商可能不支持该模型的提示缓存，或返回中没有缓存字段"
	}
	c.JSON(200, gin.H{"ok": true, "hit": hit, "protocol": proto, "model": in.Model, "first": first, "second": second, "message": message})
}

// geminiEndpoint reports whether an account (as submitted) talks the native Gemini API.
func geminiEndpoint(providerKey, accountType string, protocols []string) bool {
	for _, p := range protocols {
		if p == model.ProtoGemini {
			return true
		}
	}
	if p, ok := provider.Get(providerKey); ok {
		if at, ok := p.AccountTypeOf(accountType); ok && len(at.Protocols) == 1 && at.Protocols[0] == model.ProtoGemini {
			return true
		}
	}
	return false
}

// normalizeEndpoints validates and normalises the endpoint paths of a custom account:
// each becomes "/segment[/segment...]" with no trailing slash, query, fragment, ".." or
// whitespace, at most 128 bytes, at most 20 distinct paths, and none may sit under a
// built-in route. The gateway prefix is removed as a path segment, never as a byte
// prefix: "/v1/x", "v1/x" and "/x" all mean "/x", while "/v1beta/x" and "/v10/x" are
// kept whole. The second value is a user-facing error, empty when valid.
func normalizeEndpoints(in []string) ([]string, string) {
	seen := map[string]bool{}
	var out []string
	for _, raw := range in {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		// The gateway prefix is removed as many times as it appears at the front, so the
		// stored form never starts with a "/v1" segment and normalising a stored list is
		// a no-op (an endpoint's own first segment therefore cannot be "v1"; "/v1beta"
		// and "/v10" are different segments and stay).
		for p == "/v1" || strings.HasPrefix(p, "/v1/") {
			p = p[len("/v1"):]
		}
		p = strings.TrimRight(p, "/")
		switch {
		case p == "" || p == "/":
			return nil, "接口路径不能为空"
		case len(p) > 128:
			return nil, "接口路径不能超过 128 字节: " + pricing.TruncateUTF8(p, 40)
		case strings.ContainsAny(p, "?# \t\n\r"):
			return nil, "接口路径不能包含查询串、锚点或空白: " + p
		case strings.Contains(p, "//") || strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") || strings.Contains(p, "/./"):
			return nil, "接口路径不合法: " + p
		}
		if gateway.IsReservedEndpoint(p) {
			return nil, "接口路径与内置接口冲突: " + p
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) > 20 {
		return nil, "接口路径最多 20 条"
	}
	return out, ""
}

// endpointModeConflict reports a path this account declares in one mode (synchronous or
// asynchronous) that another account declares in the other mode. A path's mode is
// gateway-wide, so dispatch never depends on which account a request lands on. The
// result is a user-facing message, empty when there is no conflict.
func (s *Server) endpointModeConflict(in *accountIn, selfID uint) (string, error) {
	if in.Type != model.TypeCustom || (len(in.Endpoints) == 0 && len(in.AsyncEndpoints) == 0) {
		return "", nil
	}
	var others []model.Account
	q := s.db.Select("id", "name", "endpoints", "async_endpoints").Where("type = ?", model.TypeCustom)
	if selfID != 0 {
		q = q.Where("id <> ?", selfID)
	}
	if err := q.Find(&others).Error; err != nil {
		return "", err
	}
	syncOther, asyncOther := map[string]string{}, map[string]string{}
	for _, o := range others {
		for _, e := range o.Endpoints {
			syncOther[e] = o.Name
		}
		for _, e := range o.AsyncEndpoints {
			asyncOther[e] = o.Name
		}
	}
	for _, e := range in.Endpoints {
		if name, ok := asyncOther[e]; ok {
			return "路径 " + e + " 已被账号「" + name + "」声明为异步任务接口，不能再作为同步接口", nil
		}
	}
	for _, e := range in.AsyncEndpoints {
		if name, ok := syncOther[e]; ok {
			return "路径 " + e + " 已被账号「" + name + "」声明为同步接口，不能再作为异步任务接口", nil
		}
	}
	return "", nil
}

func endpointsView(eps model.StringList) []string {
	if eps == nil {
		return []string{}
	}
	return []string(eps)
}

// testNative checks a real Responses output item. A model list, HTTP 200 or
// streaming proxy banner alone is insufficient. Avoid changing health state.
func (s *Server) testNative(ctx context.Context, a *model.Account, key, name, kind string) (bool, string) {
	kind = gateway.CanonicalResponseFeature(kind)
	if kind == gateway.ServerVideoFeature {
		return s.probeServerVideo(ctx, a, key, name)
	}
	if kind == "" {
		kind = "function"
	}
	p := capabilityProbe{s: s, ctx: ctx, base: strings.TrimRight(a.BaseURL, "/"), proxy: a.ProxyURL, key: key, name: name, kind: kind}
	var result capabilityResult
	switch kind {
	case "function", "audio", "video":
		result = p.run()
		s.saveQuickProbe(a, &p, result)
	case "codex_persistent":
		// Legacy quick test reports parameter acceptance only.
		result = p.function(true)
	default:
		return false, "Unknown probe type"
	}
	if result.Status == "verified" {
		if kind == "codex_persistent" {
			return true, "reasoning.effort accepted + function_call"
		}
		return true, "Responses · " + kind
	}
	msg := result.Reason
	if p.detail != "" {
		msg = p.detail
	}
	if result.HTTP != 0 {
		msg = fmt.Sprintf("HTTP %d · %s", result.HTTP, msg)
	}
	return false, msg
}

func pcmWAV(pcm []byte) string {
	b := make([]byte, 44+len(pcm))
	copy(b[44:], pcm)
	copy(b, "RIFF")
	copy(b[8:], "WAVEfmt ")
	copy(b[36:], "data")
	for offset, n := range map[int]uint32{4: uint32(len(b) - 8), 16: 16, 24: 16000, 28: 32000, 40: uint32(len(pcm))} {
		binary.LittleEndian.PutUint32(b[offset:], n)
	}
	for offset, n := range map[int]uint16{20: 1, 22: 1, 32: 2, 34: 16} {
		binary.LittleEndian.PutUint16(b[offset:], n)
	}
	return "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(b)
}
