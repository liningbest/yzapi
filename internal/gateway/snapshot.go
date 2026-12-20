package gateway

import (
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
	"yzapi/internal/provider"
	"yzapi/internal/settings"
)

// Upstream is a decrypted, ready-to-use view of an account.
// ProbeIdentity changes on endpoint, provider, proxy or credential changes.
// It deliberately excludes switches edited when applying verified capabilities.
func ProbeIdentity(a *model.Account) [32]byte {
	b, _ := json.Marshal([]any{a.ID, a.Provider, a.BaseURL, a.ProxyURL, a.APIKeyEnc, a.APIKeysEnc})
	return sha256.Sum256(b)
}

type Upstream struct {
	ProbeIdentity     [32]byte `json:"-"`
	ResponsesMode     string
	ResponsesFeatures []string
	MappingFeatures   map[string][]string
	MappingLevels     map[string][]string
	reasoning         *reasoningCache
	catalogOnly       bool // disabled account, never a routing target
	ID                uint
	Name              string
	AccountType       string
	Provider          string
	Type              string
	BaseURL           string
	APIKey            string
	APIKeys           []string // primary key followed by any extra pooled keys
	APIKeyHashes      []string // SHA-256 hex hashes matching APIKeys for index-independent cooldown & task binding
	keyCursor         *atomic.Uint64
	ProxyURL          string
	AuthHeader        string
	Protocols         map[string]bool
	Mappings          map[string]string // request model -> upstream model
	Priority          int
	Weight            int
	MaxConcurrency    int
	Passthrough       bool            // accepts unmapped model names as-is
	Endpoints         map[string]bool // custom accounts: client paths under /v1 this account serves
	AsyncEndpoints    map[string]bool // custom accounts: asynchronous task paths under /v1
	Extra             map[string]any
}

func (u *Upstream) HasProtocol(p string) bool { return u.Protocols[p] }

// pickKey selects the next healthy API key for u via round-robin.
// Fast path: single-key accounts return (u.APIKey, 0, hash, true) with zero locking.
// For multi-key pools, ok is false when every key is currently cooling down so callers
// skip the account instead of sending traffic to a rate-limited or revoked key.
func (u *Upstream) pickKey(h *healthTracker) (string, int, string, bool) {
	n := len(u.APIKeys)
	if n <= 1 {
		hash := ""
		if len(u.APIKeyHashes) > 0 {
			hash = u.APIKeyHashes[0]
		}
		return u.APIKey, 0, hash, true
	}
	start := int(u.keyCursor.Add(1)-1) % n
	if h != nil {
		h.mu.Lock()
		defer h.mu.Unlock()
		if len(h.keys) == 0 {
			return u.APIKeys[start], start, u.APIKeyHashes[start], true
		}
	}
	now := time.Now()
	for off := 0; off < n; off++ {
		idx := (start + off) % n
		if h == nil || slotAvailableLocked(h.keys[keyCooldownKey{accountID: u.ID, keyHash: u.APIKeyHashes[idx]}], now) {
			return u.APIKeys[idx], idx, u.APIKeyHashes[idx], true
		}
	}
	return "", 0, "", false
}

// resolveTaskKey finds the API key that originally created an async task: first by
// stable key hash (immune to key list edits), then by stored index, falling back to primary.
func (u *Upstream) resolveTaskKey(keyHash string, keyIdx int) string {
	if keyHash != "" {
		for i, h := range u.APIKeyHashes {
			if h == keyHash && i < len(u.APIKeys) {
				return u.APIKeys[i]
			}
		}
	}
	if keyIdx >= 0 && keyIdx < len(u.APIKeys) {
		return u.APIKeys[keyIdx]
	}
	return u.APIKey
}

// hasHealthyKey reports whether at least one key in u.APIKeys is not cooling down,
// without claiming any key's half-open probe slot.
func (u *Upstream) hasHealthyKey(h *healthTracker) bool {
	if len(u.APIKeys) <= 1 || h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.keys) == 0 {
		return true
	}
	now := time.Now()
	for _, hash := range u.APIKeyHashes {
		if peekSlotAvailableLocked(h.keys[keyCooldownKey{accountID: u.ID, keyHash: hash}], now) {
			return true
		}
	}
	return false
}

// ModelInfo is a client-visible model.
type ModelInfo struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Kind     string   `json:"kind"` // model | virtual | group
	Virtual  bool     `json:"virtual"`
	Provider string   `json:"provider,omitempty"`
	Accounts int      `json:"accounts"`
	Models   []string `json:"models,omitempty"` // for groups
}

type GroupView struct {
	ID                    uint
	Name                  string
	Enabled               bool
	MaxConcurrency        int
	KeyMaxConcurrency     int
	TokenQuota            int64
	TokensPerMinute       int64
	RequestsPerMinute     int
	BillingFactor         float64 // price coefficient (normalized: never 0)
	MoneyQuota            int64   // monthly billed-amount cap, ledger micros (0 = none)
	AllowCodexPersistent  bool
	AllowPersistent       bool
	PersistentMaxTokens   int
	MaxReasoningEffort    string          // "" = unlimited
	ReasoningEffortAction string          // "downgrade" (default) | "reject"
	Allowed               map[string]bool // nil = all models allowed
	ModelGroupNames       map[string]bool
}

type ModelGroupView struct {
	ID     uint
	Name   string
	Type   string
	Models []string
}

// Snapshot is an immutable view of routing configuration.
type Snapshot struct {
	Accounts         map[uint]*Upstream
	disabledCatalogs map[uint]*Upstream     // admin only, without credentials or routing endpoints
	byModel          map[string][]*Upstream // request model -> upstreams sorted by priority
	Models           []ModelInfo
	modelType        map[string]string
	lowerName        map[string]string      // lower-cased request model -> canonical name
	lowerDup         map[string]bool        // lower-cased names configured with more than one spelling
	passthrough      map[string][]*Upstream // model type -> accounts accepting unmapped names
	endpoints        map[string]bool        // client paths served by enabled custom accounts
	asyncEnds        map[string]bool        // asynchronous task paths served by enabled custom accounts
	Groups           map[uint]*GroupView
	DefaultGroup     *GroupView
	ModelGroups      map[uint]*ModelGroupView
	groupByName      map[string]*ModelGroupView
	VirtualModel     string
	// SmartRoute is the complete smart-route configuration this generation was built
	// from. The data plane reads group ids, thresholds and rules from here only, so a
	// generation is either wholly old or wholly new; a failed rebuild never mixes a
	// previous snapshot with newer settings.
	SmartRoute settings.SmartRoute
	BuiltAt    time.Time
}

func (s *Snapshot) UpstreamsFor(reqModel string) []*Upstream { return s.byModel[reqModel] }

// PassthroughFor lists accounts of the given type that accept unmapped model names.
func (s *Snapshot) PassthroughFor(typ string) []*Upstream { return s.passthrough[typ] }

// HasEndpoint reports whether any enabled custom account serves the client path
// synchronously.
func (s *Snapshot) HasEndpoint(path string) bool { return s.endpoints[path] }

// HasAsyncEndpoint reports whether any enabled custom account serves the client path as
// an asynchronous task endpoint.
func (s *Snapshot) HasAsyncEndpoint(path string) bool { return s.asyncEnds[path] }

// AsyncEndpointsFor lists, sorted, the asynchronous task paths under /v1 on which a
// custom model can be called.
func (s *Snapshot) AsyncEndpointsFor(reqModel string) []string {
	set := map[string]bool{}
	for _, u := range s.byModel[reqModel] {
		for ep := range u.AsyncEndpoints {
			set[ep] = true
		}
	}
	out := make([]string, 0, len(set))
	for ep := range set {
		out = append(out, ep)
	}
	sort.Strings(out)
	return out
}

// TaskKindFor names the request format of an asynchronous model, judged by the upstream
// model it maps to so the admin's request name does not matter: "3d" for Volcengine
// Seed3D (image in, geometry_quality required), "video" for Seedance (text prompt,
// optional image), "" when the family is not one the user guide has an example for.
// Only the kind is exposed, never the upstream model name.
func (s *Snapshot) TaskKindFor(reqModel string) string {
	for _, u := range s.byModel[reqModel] {
		if len(u.AsyncEndpoints) == 0 {
			continue
		}
		up := u.Mappings[reqModel]
		if up == "" {
			up = reqModel
		}
		if k := taskKind(up); k != "" {
			return k
		}
	}
	return ""
}

func taskKind(upstreamModel string) string {
	m := strings.ToLower(upstreamModel)
	switch {
	case strings.Contains(m, "seed3d"):
		return "3d"
	case strings.Contains(m, "seedance"):
		return "video"
	}
	return ""
}

// MatchAsyncTaskPath splits a normalised client path ("/contents/generations/tasks/cgt-1"
// or "/videos/v1/content") into the longest declared asynchronous endpoint, the task ID
// segment that follows it and an optional sub-path ("/content", "/cancel"). ok is false
// when no asynchronous endpoint prefixes the path or the ID / sub-path is not acceptable.
func (s *Snapshot) MatchAsyncTaskPath(p string) (endpoint, taskID, subpath string, ok bool) {
	for ep := range s.asyncEnds {
		if len(ep) > len(endpoint) && strings.HasPrefix(p, ep+"/") {
			endpoint = ep
		}
	}
	if endpoint == "" {
		return "", "", "", false
	}
	rest := p[len(endpoint)+1:]
	taskID, subpath = rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		taskID, subpath = rest[:i], rest[i:]
	}
	if !validTaskID(taskID) || !validTaskSubpath(subpath) {
		return "", "", "", false
	}
	return endpoint, taskID, subpath, true
}

// EndpointsFor lists, sorted, the client paths under /v1 on which a custom model can be
// called: the union of the endpoint paths of the enabled accounts that map it. Empty for
// models of any other type.
func (s *Snapshot) EndpointsFor(reqModel string) []string {
	set := map[string]bool{}
	for _, u := range s.byModel[reqModel] {
		for ep := range u.Endpoints {
			set[ep] = true
		}
	}
	out := make([]string, 0, len(set))
	for ep := range set {
		out = append(out, ep)
	}
	sort.Strings(out)
	return out
}

// vendorPrefixes are stripped when a client sends OpenRouter / AI-SDK style ids
// ("anthropic/claude-sonnet-4-5", "models/gemini-2.5-pro").
var vendorPrefixes = []string{"anthropic/", "openai/", "deepseek/", "google/", "models/", "x-ai/", "xai/", "moonshotai/", "moonshot/", "zhipu/", "z-ai/", "minimax/", "qwen/", "alibaba/", "meta-llama/", "mistralai/"}

// versionLike reports whether a name suffix is a date / version tag rather than a
// different model variant.
func versionLike(rest string) bool {
	if rest == "" {
		return false
	}
	if rest == "latest" {
		return true
	}
	for _, r := range rest {
		if (r < '0' || r > '9') && r != '-' && r != '.' {
			return false
		}
	}
	return rest[0] >= '0' && rest[0] <= '9'
}

// Resolution outcomes.
const (
	ResolveFound     = iota
	ResolveUnknown   // nothing configured matches and no pass-through account applies
	ResolveAmbiguous // several configured names match equally well; refused, never forwarded
)

// Resolve maps whatever model name a client sent to a configured request model.
// Order: exact -> case-insensitive -> vendor prefix stripped -> "-latest" stripped ->
// unique version-suffix match (client "claude-sonnet-4-5-20250929" vs configured
// "claude-sonnet-4-5", or the reverse) -> pass-through account of the wanted type
// (any type when wantType is empty, e.g. metadata lookups). Ambiguity is a distinct
// outcome so it is never papered over by pass-through.
func (s *Snapshot) Resolve(name, wantType string) (canonical string, typ string, ok bool) {
	c, t, st := s.ResolveDetail(name, wantType)
	return c, t, st == ResolveFound
}

func (s *Snapshot) ResolveDetail(name, wantType string) (canonical string, typ string, status int) {
	ambiguous := false
	try := func(n string) (string, string, bool) {
		if t, ok := s.modelType[n]; ok {
			return n, t, true
		}
		l := strings.ToLower(n)
		if s.lowerDup[l] {
			ambiguous = true // "GPT-5" and "gpt-5" both configured: refuse rather than guess
			return "", "", false
		}
		if c, ok := s.lowerName[l]; ok {
			return c, s.modelType[c], true
		}
		return "", "", false
	}
	if c, t, ok := try(name); ok {
		return c, t, ResolveFound
	}
	n := name
	lower := strings.ToLower(n)
	for _, p := range vendorPrefixes {
		if strings.HasPrefix(lower, p) {
			n = n[len(p):]
			break
		}
	}
	if i := strings.LastIndex(n, "/"); i >= 0 && i < len(n)-1 {
		n = n[i+1:]
	}
	if c, t, ok := try(n); ok {
		return c, t, ResolveFound
	}
	if strings.HasSuffix(strings.ToLower(n), "-latest") {
		if c, t, ok := try(n[:len(n)-len("-latest")]); ok {
			return c, t, ResolveFound
		}
	}
	// Version-suffix tolerance: among configured names that differ from the request only
	// by a dash-separated version / date segment, the longest wins. A tie, or a longest
	// candidate that stands for several case variants, is ambiguous and refused.
	ln := strings.ToLower(n)
	type cand struct {
		name string
		dup  bool
	}
	var matches []cand
	bestLen := -1
	for l, c := range s.lowerName {
		if wantType != "" && s.modelType[c] != wantType {
			continue
		}
		// The extra segment must look like a version or date ("20250929", "2025-08-07",
		// "latest"); "claude" must not match "claude-sonnet-4-5", nor "gpt-5-codex" "gpt-5",
		// and "demo-coder" is a different model, not a version of "demo".
		var rest string
		switch {
		case strings.HasPrefix(ln, l+"-"):
			rest = ln[len(l)+1:]
		case strings.HasPrefix(l, ln+"-"):
			rest = l[len(ln)+1:]
		default:
			continue
		}
		if !versionLike(rest) {
			continue
		}
		switch {
		case len(l) > bestLen:
			matches, bestLen = []cand{{c, s.lowerDup[l]}}, len(l)
		case len(l) == bestLen:
			matches = append(matches, cand{c, s.lowerDup[l]})
		}
	}
	if len(matches) == 1 && !matches[0].dup && !ambiguous {
		return matches[0].name, s.modelType[matches[0].name], ResolveFound
	}
	if len(matches) > 0 || ambiguous {
		return "", "", ResolveAmbiguous
	}
	types := []string{wantType}
	if wantType == "" {
		types = []string{model.TypeText, model.TypeEmbedding, model.TypeImage, model.TypeCustom}
	}
	for _, t := range types {
		if len(s.passthrough[t]) > 0 {
			return name, t, ResolveFound
		}
	}
	return "", "", ResolveUnknown
}
func (s *Snapshot) GroupByName(name string) *ModelGroupView { return s.groupByName[name] }
func (s *Snapshot) ModelType(m string) (string, bool) {
	t, ok := s.modelType[m]
	return t, ok
}

// ModelGroupFor returns the model group containing the model that the group is allowed to use.
func (s *Snapshot) ModelGroupNameFor(g *GroupView, m string) string {
	for _, mg := range s.ModelGroups {
		if g != nil && g.ModelGroupNames != nil && !g.ModelGroupNames[mg.Name] {
			continue
		}
		for _, x := range mg.Models {
			if x == m {
				return mg.Name
			}
		}
	}
	return ""
}

type snapshotHolder struct {
	mu     sync.Mutex
	db     *gorm.DB
	cipher *crypto.Cipher
	cur    atomic.Pointer[Snapshot]
}

func (h *snapshotHolder) get() *Snapshot { return h.cur.Load() }

func (h *snapshotHolder) rebuild(sr settings.SmartRoute) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	virtualModel, smartEnabled := sr.VirtualModel, sr.Enabled
	snap := &Snapshot{
		SmartRoute:       sr,
		Accounts:         map[uint]*Upstream{},
		disabledCatalogs: map[uint]*Upstream{},
		byModel:          map[string][]*Upstream{},
		modelType:        map[string]string{},
		lowerName:        map[string]string{},
		lowerDup:         map[string]bool{},
		passthrough:      map[string][]*Upstream{},
		endpoints:        map[string]bool{},
		asyncEnds:        map[string]bool{},
		Groups:           map[uint]*GroupView{},
		ModelGroups:      map[uint]*ModelGroupView{},
		groupByName:      map[string]*ModelGroupView{},
		BuiltAt:          time.Now(),
	}

	var accounts []model.Account
	if err := h.db.Preload("Mappings").Where("enabled = ? OR type = ?", true, model.TypeText).Find(&accounts).Error; err != nil {
		return err
	}
	modelProviders := map[string]map[string]bool{}
	for i := range accounts {
		a := &accounts[i]
		u := &Upstream{ProbeIdentity: ProbeIdentity(a), AccountType: a.AccountType,
			ID: a.ID, Name: a.Name, Provider: a.Provider, Type: a.Type, catalogOnly: !a.Enabled,
			ResponsesMode: a.ResponsesMode, ResponsesFeatures: a.ResponsesFeatures, Protocols: map[string]bool{}, Mappings: map[string]string{}}
		for _, pr := range a.Protocols {
			u.Protocols[pr] = true
		}
		if a.Type == model.TypeText && (len(a.Mappings) > 0 || !a.Enabled) && !u.HasProtocol(model.ProtoCustomJSON) &&
			(u.HasProtocol(model.ProtoOpenAIChat) || u.HasProtocol(model.ProtoOpenAIResponses) || u.HasProtocol(model.ProtoAnthropicMessages) || u.HasProtocol(model.ProtoGemini)) {
			u.reasoning = &reasoningCache{identity: CatalogIdentity(a)}
		}
		for _, m := range a.Mappings {
			u.Mappings[m.RequestModel] = m.UpstreamModel
			if len(m.ResponsesFeatures) > 0 {
				if u.MappingFeatures == nil {
					u.MappingFeatures = make(map[string][]string)
				}
				u.MappingFeatures[m.RequestModel] = m.ResponsesFeatures
			}
		}
		if prev := h.get(); prev != nil && u.reasoning != nil {
			if old := prev.AdminCatalog(a.ID); old != nil && old.reasoning != nil && old.reasoning.identity == u.reasoning.identity {
				sameDefaults := old.catalogOnly == u.catalogOnly && old.ResponsesMode == u.ResponsesMode && slices.Equal(old.ResponsesFeatures, u.ResponsesFeatures)
				if sameDefaults && maps.Equal(old.Mappings, u.Mappings) && maps.EqualFunc(old.MappingFeatures, u.MappingFeatures, slices.Equal[[]string]) {
					u.reasoning = old.reasoning
				} else {
					u.inheritCatalog(old.reasoning.current.Load())
					if sameDefaults {
						u.inheritCorrections(old)
					}
				}
			}
		}
		// Stop before decrypting keys or populating any routing index.
		if !a.Enabled {
			if u.reasoning != nil {
				snap.disabledCatalogs[a.ID] = u
			}
			continue
		}
		key, err := h.cipher.Decrypt(a.APIKeyEnc)
		if err != nil {
			key = ""
		}
		p, _ := provider.Get(a.Provider)
		auth := p.AuthHeader
		if auth == "" {
			auth = "bearer"
		}
		keys := []string{}
		if key != "" {
			keys = append(keys, key)
		}
		if a.APIKeysEnc != "" {
			if dec, derr := h.cipher.Decrypt(a.APIKeysEnc); derr == nil && dec != "" {
				var extras []string
				if json.Unmarshal([]byte(dec), &extras) == nil {
					for _, ek := range extras {
						if ek = strings.TrimSpace(ek); ek != "" {
							keys = append(keys, ek)
						}
					}
				}
			}
		}
		keyHashes := make([]string, len(keys))
		for ki, kv := range keys {
			keyHashes[ki] = crypto.HashAPIKey(kv)
		}
		u.BaseURL, u.ProxyURL = strings.TrimRight(a.BaseURL, "/"), strings.TrimSpace(a.ProxyURL)
		u.APIKey, u.APIKeys, u.APIKeyHashes, u.keyCursor = key, keys, keyHashes, &atomic.Uint64{}
		u.AuthHeader = auth
		u.Priority, u.Weight, u.MaxConcurrency = a.Priority, max(a.Weight, 1), a.MaxConcurrency
		u.Passthrough = a.PassthroughModels
		if a.PassthroughModels {
			snap.passthrough[a.Type] = append(snap.passthrough[a.Type], u)
		}
		if a.Type == model.TypeCustom {
			u.Endpoints = map[string]bool{}
			for _, ep := range a.Endpoints {
				u.Endpoints[ep] = true
				snap.endpoints[ep] = true
			}
			u.AsyncEndpoints = map[string]bool{}
			for _, ep := range a.AsyncEndpoints {
				u.AsyncEndpoints[ep] = true
				snap.asyncEnds[ep] = true
			}
		}
		for _, m := range a.Mappings {
			if len(m.ReasoningLevels) > 0 && u.reasoning != nil && (u.HasProtocol(model.ProtoOpenAIChat) || u.HasProtocol(model.ProtoOpenAIResponses)) {
				if u.MappingLevels == nil {
					u.MappingLevels = make(map[string][]string)
				}
				u.MappingLevels[m.RequestModel] = m.ReasoningLevels
			}
			snap.byModel[m.RequestModel] = append(snap.byModel[m.RequestModel], u)
			snap.modelType[m.RequestModel] = a.Type
			if modelProviders[m.RequestModel] == nil {
				modelProviders[m.RequestModel] = map[string]bool{}
			}
			modelProviders[m.RequestModel][a.Provider] = true
		}
		snap.Accounts[a.ID] = u
	}
	for m, list := range snap.byModel {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Priority < list[j].Priority })
		snap.byModel[m] = list
		if prev, ok := snap.lowerName[strings.ToLower(m)]; ok && prev != m {
			snap.lowerDup[strings.ToLower(m)] = true
		}
		snap.lowerName[strings.ToLower(m)] = m
	}
	for t, list := range snap.passthrough {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Priority < list[j].Priority })
		snap.passthrough[t] = list
	}
	names := make([]string, 0, len(snap.byModel))
	for m := range snap.byModel {
		names = append(names, m)
	}
	sort.Strings(names)
	for _, m := range names {
		prov := ""
		if ps := modelProviders[m]; len(ps) == 1 {
			for k := range ps {
				prov = k
			}
		}
		snap.Models = append(snap.Models, ModelInfo{Name: m, Type: snap.modelType[m], Kind: "model", Provider: prov, Accounts: len(snap.byModel[m])})
	}
	if smartEnabled && virtualModel != "" {
		snap.Models = append([]ModelInfo{{Name: virtualModel, Type: model.TypeText, Kind: "virtual", Virtual: true}}, snap.Models...)
		snap.modelType[virtualModel] = model.TypeText
		snap.VirtualModel = virtualModel
	}

	var mgs []model.ModelGroup
	if err := h.db.Find(&mgs).Error; err != nil {
		return err
	}
	for _, mg := range mgs {
		mgv := &ModelGroupView{ID: mg.ID, Name: mg.Name, Type: mg.Type, Models: []string(mg.Models)}
		snap.ModelGroups[mg.ID] = mgv
		// A model group can be addressed directly by name (ordered failover),
		// unless the name collides with a concrete model.
		if _, exists := snap.modelType[mg.Name]; !exists {
			snap.groupByName[mg.Name] = mgv
			snap.modelType[mg.Name] = mg.Type
			snap.Models = append(snap.Models, ModelInfo{Name: mg.Name, Type: mg.Type, Kind: "group", Models: mgv.Models})
		}
	}

	var groups []model.UserGroup
	if err := h.db.Preload("ModelGroups").Find(&groups).Error; err != nil {
		return err
	}
	for _, g := range groups {
		gv := &GroupView{ID: g.ID, Name: g.Name, Enabled: g.Enabled, MaxConcurrency: g.MaxConcurrency,
			KeyMaxConcurrency: g.KeyMaxConcurrency, TokenQuota: g.TokenQuota, TokensPerMinute: g.TokensPerMinute, RequestsPerMinute: g.RequestsPerMinute,
			BillingFactor: NormalizeFactor(g.BillingFactor), MoneyQuota: g.MoneyQuotaMicros,
			AllowCodexPersistent: g.AllowCodexPersistent, AllowPersistent: g.AllowPersistent, PersistentMaxTokens: g.PersistentMaxTokens, MaxReasoningEffort: g.MaxReasoningEffort, ReasoningEffortAction: g.ReasoningEffortAction}
		if len(g.ModelGroups) > 0 {
			gv.Allowed = map[string]bool{}
			gv.ModelGroupNames = map[string]bool{}
			for _, mg := range g.ModelGroups {
				gv.ModelGroupNames[mg.Name] = true
				for _, m := range mg.Models {
					gv.Allowed[m] = true
				}
			}
		}
		snap.Groups[g.ID] = gv
		if g.IsDefault {
			snap.DefaultGroup = gv
		}
	}
	// The admin API keeps a path's mode (sync / async) gateway-wide; a row edited behind
	// it could still declare one path both ways. Asynchronous wins so task IDs never
	// reach the synchronous pipeline.
	for ep := range snap.asyncEnds {
		if snap.endpoints[ep] {
			delete(snap.endpoints, ep)
			slog.Warn("custom endpoint declared both synchronous and asynchronous; serving it as asynchronous", "path", ep)
		}
	}
	h.restoreCatalogs(snap)
	h.cur.Store(snap)
	return nil
}
