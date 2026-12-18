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
	identity             [32]byte
	name, upstream, kind string
}
type recentChecks struct {
	sync.RWMutex
	results map[probeScope][]time.Time
}

func (c *recentChecks) record(k probeScope, index, count int, r capabilityResult) {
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
	Chat      bool     `json:"chat,omitempty"`
	ChatOnly  bool     `json:"chat_only,omitempty"`
	Features  []string `json:"features"`
	Automatic []string `json:"automatic,omitempty"`
	Verified  []string `json:"verified"`
	Context   int      `json:"context,omitempty"`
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
			effortKey := strings.Join(info.Levels, "/") + "|" + info.Ultra + "|" + info.Default
			if !up.HasProtocol(model.ProtoOpenAIResponses) {
				if up.HasProtocol(model.ProtoOpenAIChat) && len(info.Levels) > 0 {
					profiles["chat:"+effortKey] = consoleProfile{Reasoning: info, Chat: true, ChatOnly: true, Features: []string{}, Verified: []string{}}
				}
				continue
			}
			chat := up.HasProtocol(model.ProtoOpenAIChat) || cfg.Basic.ProtocolConversion
			if chat {
				effortKey += "|chat"
			}
			profile := consoleProfile{Reasoning: info, Chat: chat, Features: []string{}, Verified: []string{}}
			if gateway.NativeModel("gpt-6.3-astra", actual) {
				profile.Context = 272000
			}
			catalog := up.ResponseCatalog(name)
			for _, feature := range capabilities {
				if (feature == "files" || feature == "server_video") && (snap.HasEndpoint("/files") || snap.HasAsyncEndpoint("/files")) {
					continue // native file endpoints are shadowed by a custom route
				}
				state := gateway.ResolveResponseFeature(up.ResponsesMode, up.ResponsesFeatures, up.MappingFeatures[name], feature, catalog)
				if !state.Listed || feature == "codex_persistent" && !info.Persistent {
					continue
				}
				if state.Automatic {
					profile.Automatic = append(profile.Automatic, feature)
				}
				profile.Features = append(profile.Features, feature)
				if s.checks.verified(probeScope{up.ProbeIdentity, name, actual, feature}, len(up.APIKeys)) {
					profile.Verified = append(profile.Verified, feature)
				}
			}
			if grp.AllowPersistent && slices.Contains(profile.Features, "background") {
				item["persistent"] = true
				item["persistent_max_tokens"] = grp.PersistentMaxTokens
			}
			key := strings.Join(profile.Features, ",") + "|" + effortKey
			if prev, exists := profiles[key]; exists {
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
