package api

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

// Only short-lived affirmative observations are retained. No customer prompts,
// API keys, probe bodies, account names or secrets are sent to the console.
type probeScope struct {
	identity             string
	name, upstream, kind string
}
type recentChecks struct {
	sync.RWMutex
	results map[probeScope][]time.Time
}

func (c *recentChecks) record(k probeScope, index, count int, r capabilityResult) {
	// An interrupted effort challenge yields no new evidence. Do not
	// extend its original expiry. Completed capability checks, including
	// a resource that never finishes, still invalidate stale verification.
	if r.Reason == "cancelled" || (r.Reason == "timeout" && strings.HasPrefix(k.kind, "effort/")) {
		return
	}
	c.Lock()
	defer c.Unlock()
	if r.Status != "verified" || r.CleanupFailed || r.Reason == "downloadRestricted" {
		delete(c.results, k)
		return
	}
	if c.results == nil || len(c.results) >= 16384 {
		c.results = make(map[probeScope][]time.Time)
	}
	if len(c.results[k]) != count {
		c.results[k] = make([]time.Time, count)
	}
	c.results[k][index] = time.Now().Add(time.Hour)
}
func (c *recentChecks) verified(k probeScope, count int) bool {
	c.RLock()
	defer c.RUnlock()
	return c.verifiedLocked(k, count)
}

func (c *recentChecks) verifiedLocked(k probeScope, count int) bool {
	stamps := c.results[k]
	if len(stamps) != max(1, count) {
		return false
	}
	now := time.Now()
	for _, expiry := range stamps {
		if !now.Before(expiry) {
			return false
		}
	}
	return true
}

// Return anonymous distinct combinations. Never union the features of two
// different routes into one profile, or expose upstream order/account count.
type consoleProfile struct {
	gateway.Reasoning
	MixedLevels    bool     `json:"mixed_levels,omitempty"`
	ManualLevels   bool     `json:"manual_levels,omitempty"`
	ManualFeatures []string `json:"manual_features,omitempty"`
	Chat           bool     `json:"chat,omitempty"`
	ChatOnly       bool     `json:"chat_only,omitempty"`
	Features       []string `json:"features"`
	Automatic      []string `json:"automatic,omitempty"`
	Verified       []string `json:"verified"`
	Observed       []string `json:"observed,omitempty"`
	Paused         []string `json:"paused,omitempty"`
	Context        int      `json:"context,omitempty"`
}
type catalogRate struct {
	Low      [3]float64 `json:"low"`
	High     [3]float64 `json:"high"`
	Currency string     `json:"currency"`
}

func (s *Server) addCatalogInfo(item gin.H, snap *gateway.Snapshot, grp *gateway.GroupView, u *model.User, m gateway.ModelInfo) {
	cfg := s.st.Get()
	op := cfg.Operation
	requirePrice := u.MoneyQuotaMicros > 0 || grp.MoneyQuota > 0 || op.BalanceEnabled || op.Window5hMoneyMicros > 0 || op.Window24hMoneyMicros > 0
	factor := gateway.EffectiveFactor(u.BillingFactor, grp.BillingFactor)
	names := []string{m.Name}
	switch m.Kind {
	case "group":
		names = m.Models
	case "virtual":
		// The final model depends on the prompt. Do not quote a fixed price.
		names = nil
		for _, id := range []uint{snap.SmartRoute.SimpleGroupID, snap.SmartRoute.ComplexGroupID} {
			if group := snap.ModelGroups[id]; group != nil {
				names = append(names, group.Models...)
			}
		}
	}
	protocols := []string{}
	profiles := map[string]consoleProfile{}
	// Native requests keep their existing routing. Offer only declarations
	// shared by all eligible native routes for this model and protocol.
	native := map[string]*gateway.NativeCapabilities{}
	verified := map[string][]string{}
	var rate *catalogRate
	unknown := m.Kind == "virtual"
	for _, name := range names {
		ups := snap.UpstreamsFor(name)
		if len(ups) == 0 {
			ups = snap.PassthroughFor(m.Type)
		}
		if len(ups) == 0 {
			unknown = true
		}
		for _, up := range ups {
			if up.Type != m.Type {
				continue
			}
			actual := up.Mappings[name]
			if actual == "" {
				actual = name
			}
			prices, ok := s.pricer.StandardRates(up.Provider, actual, factor)
			if !ok && requirePrice {
				continue
			}
			if !ok {
				unknown = true
			} else if rate == nil {
				rate = &catalogRate{prices, prices, s.pricer.Currency()}
			} else {
				for i, v := range prices {
					rate.Low[i] = min(v, rate.Low[i])
					rate.High[i] = max(v, rate.High[i])
				}
			}
			for proto, on := range up.Protocols {
				if on && !slices.Contains(protocols, proto) {
					protocols = append(protocols, proto)
				}
			}
			if m.Type != model.TypeText {
				continue
			}
			if cfg.Basic.ProtocolConversion {
				for _, proto := range []string{model.ProtoOpenAIChat, model.ProtoAnthropicMessages, model.ProtoGemini, model.ProtoOpenAIResponses} {
					if proto == model.ProtoOpenAIResponses && gateway.NativeModel(cfg.Basic.NativeResponsesModels, m.Name, name, actual) {
						continue
					}
					if !slices.Contains(protocols, proto) {
						protocols = append(protocols, proto)
					}
				}
			}
			if m.Kind == "virtual" {
				continue
			}
			info := up.AllowedReasoning(name, grp)
			for _, p := range textProtocols {
				if !up.HasProtocol(p) {
					if cfg.Basic.ProtocolConversion && (p == model.ProtoAnthropicMessages || p == model.ProtoGemini) {
						// Converted fallbacks may not carry native controls.
						native[p], verified[p] = nil, nil
					}
					continue
				}
				n := info.Declaration(p)
				var levels []string
				if _, mapped := up.Mappings[name]; mapped {
					levels = up.AllowedLevels(name, p, s.verifiedLevels(up, name, actual, p), grp)
				}
				if prev, ok := verified[p]; ok {
					levels = slices.DeleteFunc(levels, func(v string) bool { return !slices.Contains(prev, v) })
				}
				verified[p] = levels
				if prev, ok := native[p]; ok {
					n = gateway.CommonNative(prev, n)
				}
				native[p] = n
			}
			manual := len(up.MappingLevels[name]) > 0
			hasResponses := up.HasProtocol(model.ProtoOpenAIResponses)
			chat := up.HasProtocol(model.ProtoOpenAIChat)
			chatInfo := info.DisplayFor(model.ProtoOpenAIChat, manual)
			info = info.DisplayFor(model.ProtoOpenAIResponses, manual)
			keyFor := func(r gateway.Reasoning) string {
				return strings.Join(r.Levels, "/") + "|" + r.Ultra + "|" + r.Default
			}
			effortKey := keyFor(info)
			if chat && (!hasResponses || keyFor(chatInfo) != effortKey) {
				if len(chatInfo.Levels) > 0 {
					key := "chat:" + keyFor(chatInfo)
					prev, exists := profiles[key]
					mixed := exists && (prev.MixedLevels || manual != prev.ManualLevels)
					profiles[key] = consoleProfile{Reasoning: chatInfo, ManualLevels: manual && (!exists || prev.ManualLevels), MixedLevels: mixed, Chat: true, ChatOnly: true, Features: []string{}, Verified: []string{}}
				}
				chat = false
			} else if !chat {
				chat = cfg.Basic.ProtocolConversion
			}
			if !hasResponses {
				continue
			}
			if chat {
				effortKey += "|chat"
			}
			profile := consoleProfile{Reasoning: info, ManualLevels: manual, Chat: chat, Features: []string{}, Verified: []string{}}
			if gateway.NativeModel("gpt-6.3-astra", actual) {
				profile.Context = 272000
			}
			for _, kind := range extraProbes {
				if s.checks.verified(probeScope{up.CatalogKey(), name, actual, kind}, len(up.APIKeys)) {
					profile.Observed = append(profile.Observed, kind)
				}
			}
			for _, feature := range append(slices.Clone(capabilities), "local_history", "local_frames") {
				if gateway.LocalFeature(feature) && (m.Kind == "virtual" || up.HasProtocol(model.ProtoCustomJSON)) {
					continue
				}
				if feature == "codex_persistent" && (!grp.AllowCodexPersistent || grp.PersistentMaxTokens > 0) {
					continue
				}
				if feature == "local_frames" && up.ResponseFeature(name, feature).Listed && !gateway.FrameToolsAvailable() {
					continue
				}
				if (feature == "files" || feature == "server_video") && (snap.HasEndpoint("/files") || snap.HasAsyncEndpoint("/files")) {
					continue // native file endpoints are shadowed by a custom route
				}
				if up.PausedFeature(name, feature) {
					profile.Paused = append(profile.Paused, feature)
					continue
				}
				state := up.ResponseFeature(name, feature)
				if !state.Listed || feature == "codex_persistent" && !info.Persistent {
					continue
				}
				if state.Automatic {
					profile.Automatic = append(profile.Automatic, feature)
				} else if !gateway.InheritsResponseFeatures(up.MappingFeatures[name]) || slices.Contains(up.MappingFeatures[name], "+"+feature) || (up.ResponsesMode != "" && len(up.ResponsesFeatures) > 0) {
					profile.ManualFeatures = append(profile.ManualFeatures, feature)
				}
				profile.Features = append(profile.Features, feature)
				if s.checks.verified(probeScope{up.CatalogKey(), name, actual, feature}, len(up.APIKeys)) {
					profile.Verified = append(profile.Verified, feature)
				}
			}
			if grp.AllowPersistent && slices.Contains(profile.Features, "background") {
				item["persistent"] = true
				item["persistent_max_tokens"] = grp.PersistentMaxTokens
			}
			key := strings.Join(profile.Features, ",") + "|" + effortKey
			if prev, exists := profiles[key]; exists {
				profile.Observed = slices.DeleteFunc(profile.Observed, func(f string) bool { return !slices.Contains(prev.Observed, f) })
				profile.Paused = slices.DeleteFunc(profile.Paused, func(f string) bool { return !slices.Contains(prev.Paused, f) })
				profile.MixedLevels = prev.MixedLevels || prev.ManualLevels != profile.ManualLevels
				profile.ManualLevels = prev.ManualLevels && profile.ManualLevels
				profile.ManualFeatures = slices.DeleteFunc(profile.ManualFeatures, func(f string) bool { return !slices.Contains(prev.ManualFeatures, f) })
				profile.Automatic = slices.DeleteFunc(profile.Automatic, func(f string) bool { return !slices.Contains(prev.Automatic, f) })
				// Only advertise a check when every indistinguishable route passed it.
				profile.Verified = slices.DeleteFunc(profile.Verified, func(f string) bool { return !slices.Contains(prev.Verified, f) })
				if prev.Context != profile.Context {
					profile.Context = 0
				}
			}
			profiles[key] = profile
		}
	}
	slices.Sort(protocols)
	item["protocols"] = protocols
	if rate != nil && !unknown {
		item["rates"] = rate
	}
	var declarations, compat []gateway.NativeCapabilities
	for p, v := range verified {
		if len(v) == 0 {
			delete(verified, p)
		}
	}
	if len(verified) > 0 {
		item["verified_efforts"] = verified
	}
	for _, p := range protocols {
		if n := native[p]; n != nil {
			if p == model.ProtoOpenAIChat || p == model.ProtoOpenAIResponses {
				compat = append(compat, *n)
			} else {
				declarations = append(declarations, *n)
			}
		}
	}
	if len(compat) > 0 {
		item["protocol_declarations"] = compat
	}
	if len(declarations) > 0 {
		item["native_profiles"] = declarations
	}
	if len(profiles) > 0 {
		keys := make([]string, 0, len(profiles))
		for k := range profiles {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		list := make([]consoleProfile, 0, len(keys))
		for _, k := range keys {
			list = append(list, profiles[k])
		}
		item["profiles"] = list
	}
}
