package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"yzapi/internal/gateway"
	"yzapi/internal/model"
	"yzapi/internal/provider"
)

var extraProbes = []string{"image", "cache_read", "persistent_turns"}
var capabilities = []string{"websocket", "compact", "audio", "video", "server_video", "storage", "files", "cache", "background", "codex_persistent"}

type capabilityTarget struct {
	MappingID uint   `json:"mapping_id"`
	Revision  string `json:"revision"`
}

var staleProbe = errors.New("account or mapping changed; run the checks again")

// Include the credentials, proxy and inherited settings in the comparison without
// sending them to the browser. Mapping edits can leave Account.UpdatedAt unchanged.
func (t capabilityTarget) load(db *gorm.DB, id uint, lock bool) (*model.Account, *model.ModelMapping, string, error) {
	return t.loadProtocol(db, id, lock, model.ProtoOpenAIResponses)
}

func (t capabilityTarget) loadProtocol(db *gorm.DB, id uint, lock bool, proto string) (*model.Account, *model.ModelMapping, string, error) {
	var a model.Account
	var m model.ModelMapping
	if t.MappingID == 0 {
		return nil, nil, "", gorm.ErrRecordNotFound
	}
	if lock {
		db = db.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := db.Session(&gorm.Session{}).First(&a, id).Error; err != nil {
		return nil, nil, "", err
	}
	if a.Type != model.TypeText || slices.Contains(a.Protocols, model.ProtoCustomJSON) || !slices.Contains(a.Protocols, proto) {
		return nil, nil, "", gorm.ErrRecordNotFound
	}
	if err := db.Session(&gorm.Session{}).Where("account_id = ?", id).First(&m, t.MappingID).Error; err != nil {
		return nil, nil, "", err
	}
	raw, _ := json.Marshal([]any{a.ID, a.Enabled, a.UpdatedAt.UTC(), a.BaseURL, a.ProxyURL, a.Provider, a.Protocols, a.ResponsesMode, a.ResponsesFeatures, a.APIKeyEnc, a.APIKeysEnc, m})
	rev := fmt.Sprintf("%x", sha256.Sum256(raw))
	if (lock || t.Revision != "") && t.Revision != rev {
		return nil, nil, "", staleProbe
	}
	return &a, &m, rev, nil
}

func capabilityError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, staleProbe), errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, 409, "mapping_changed", staleProbe.Error())
	default:
		serverError(c, err)
	}
}

func (s *Server) capabilityState(a *model.Account, m *model.ModelMapping) (enabled, listed []string) {
	var catalog gateway.Reasoning
	if up := s.gw.Snapshot().AdminCatalog(a.ID); up != nil && up.MatchesCatalog(a) &&
		up.Mappings[m.RequestModel] == m.UpstreamModel && up.ResponsesMode == a.ResponsesMode {
		catalog = up.ResponseCatalog(m.RequestModel)
	}
	enabled, listed = []string{}, []string{}
	for _, f := range capabilities {
		state := gateway.ResolveResponseFeature(a.ResponsesMode, a.ResponsesFeatures, m.ResponsesFeatures, f, catalog)
		if state.Enabled {
			enabled = append(enabled, f)
		}
		if state.Listed {
			listed = append(listed, f)
		}
	}
	return
}

// Bind evidence to the exact credentials and mapping without persisting proof
// tokens. Every key must agree, even when a client sends only part of a run.
func (s *Server) capabilityProof(rev, kind string, key int, enabled bool, at int64) string {
	mac := hmac.New(sha256.New, s.auth.secret)
	fmt.Fprintf(mac, "mapping-probe-v1/%s/%s/%d/%t/%d", rev, kind, key, enabled, at)
	return fmt.Sprintf("%d.%x", at, mac.Sum(nil))
}

func (s *Server) capabilityKeys(a *model.Account) ([]string, error) {
	key, err := s.cipher.Decrypt(a.APIKeyEnc)
	if err != nil {
		return nil, err
	}
	keys := []string{}
	if key != "" {
		keys = append(keys, key)
	}
	if a.APIKeysEnc != "" {
		extra := s.decryptExtraKeys(a.APIKeysEnc)
		if len(extra) == 0 {
			return nil, errors.New("unable to load upstream key pool")
		}
		keys = append(keys, extra...)
	}
	if len(keys) == 0 {
		keys = append(keys, "")
	}
	return keys, nil
}

// Each call tests a single mapping, key and capability. The client can show
// progress, cancel, and use separate timeout budgets even behind a reverse proxy.
func (s *Server) testCapability(c *gin.Context) {
	if !s.admitProbe(c) {
		return
	}
	defer s.releaseProbe()
	id, ok := idParam(c)
	if !ok {
		return
	}
	var in struct {
		capabilityTarget
		Kind     string `json:"kind"`
		KeyIndex int    `json:"key_index"`
	}
	if c.ShouldBindJSON(&in) != nil || (in.Kind != "function" && !slices.Contains(extraProbes, in.Kind) && !slices.Contains(capabilities, in.Kind)) || in.KeyIndex < 0 {
		badRequest(c, "invalid probe")
		return
	}
	a, m, rev, err := in.load(s.db, id, false)
	if err != nil {
		capabilityError(c, err)
		return
	}
	keys, err := s.capabilityKeys(a)
	if err != nil {
		serverError(c, err)
		return
	}
	if in.KeyIndex >= len(keys) {
		badRequest(c, "invalid key index")
		return
	}
	timeout := 45 * time.Second
	if in.Kind == "server_video" {
		timeout = 150 * time.Second
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
	defer cancel()
	preset, _ := provider.Get(a.Provider)
	p := &capabilityProbe{authHeader: preset.AuthHeader, s: s, ctx: ctx, base: strings.TrimRight(a.BaseURL, "/"), proxy: a.ProxyURL, key: keys[in.KeyIndex], name: m.UpstreamModel, kind: in.Kind}
	if p.name == "" {
		p.name = m.RequestModel
	}
	result := p.run()
	defer func() { s.saveProbe(a, m, in.Kind, in.KeyIndex, result, p.pending) }()
	in.Revision = rev
	if _, _, _, err = in.load(s.db, id, false); err != nil {
		capabilityError(c, err)
		return
	}
	if up := s.gw.Snapshot().AdminCatalog(id); up != nil && up.MatchesCatalog(a) && up.Mappings[m.RequestModel] == m.UpstreamModel && slices.Contains(capabilities, in.Kind) {
		// A missing /responses generation endpoint alone says nothing about a
		// particular feature. Only count a missing feature-specific endpoint.
		code := result.HTTP
		if (code == 404 || code == 405) && p.stage == "POST /responses" {
			code = 0
		}
		if result.Reason == "timeout" || result.Reason == "cancelled" {
			code = 0
		}
		result.Correction = up.ObserveCapability(m.RequestModel, in.Kind, in.KeyIndex, result.Status, code)
	}
	s.checks.record(probeScope{gateway.CatalogIdentity(a), m.RequestModel, p.name, in.Kind}, in.KeyIndex, len(keys), result)
	if slices.Contains(capabilities, in.Kind) && (result.Status == "verified" || result.Status == "unsupported") {
		result.Proof = s.capabilityProof(rev, in.Kind, in.KeyIndex, result.Status == "verified", time.Now().Unix())
	}
	enabled, listed := s.capabilityState(a, m)
	c.JSON(200, gin.H{"revision": rev, "enabled": enabled, "listed": listed, "key_count": len(keys), "result": result, "latency_ms": time.Since(start).Milliseconds()})
}

// Apply only the explicitly selected differences to this row. Do not replace
// siblings or rewrite a preset just because a check ran.
func (s *Server) applyCapabilities(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var in struct {
		capabilityTarget
		Changes map[string]bool     `json:"changes"`
		Proofs  map[string][]string `json:"proofs"`
	}
	if c.ShouldBindJSON(&in) != nil || in.Revision == "" || len(in.Changes) == 0 {
		badRequest(c, "expected capability changes")
		return
	}
	for f := range in.Changes {
		if !slices.Contains(capabilities, f) {
			badRequest(c, "invalid capability")
			return
		}
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		a, m, _, err := in.load(tx, id, true)
		if err != nil {
			return err
		}
		keys, err := s.capabilityKeys(a)
		if err != nil {
			return err
		}
		now := time.Now().Unix()
		for f, on := range in.Changes {
			proofs := in.Proofs[f]
			if len(proofs) != len(keys) {
				return staleProbe
			}
			for i, proof := range proofs {
				raw, _, _ := strings.Cut(proof, ".")
				at, parseErr := strconv.ParseInt(raw, 10, 64)
				if parseErr != nil || at < now-3600 || at > now+60 || !hmac.Equal([]byte(proof), []byte(s.capabilityProof(in.Revision, f, i, on, at))) {
					return staleProbe
				}
			}
		}
		// An inherited legacy mapping must remain in compatibility mode.
		// Keep existing full overrides, including the old cpa_video spelling.
		current, _ := s.capabilityState(a, m)
		features := slices.Clone(m.ResponsesFeatures)
		patch := gateway.InheritsResponseFeatures(features) && (a.ResponsesMode == "" || len(a.ResponsesFeatures) == 0 || len(features) > 0)
		if !patch && len(features) == 0 {
			features = append(model.StringList{"basic"}, current...)
		}
		changed := false
		for f, next := range in.Changes {
			if !patch && slices.Contains(current, f) == next {
				continue
			}
			changed = true
			if patch {
				features = slices.DeleteFunc(features, func(old string) bool { return len(old) > 1 && old[1:] == f })
				// An explicit decision survives future catalog refreshes, even
				// when it currently agrees with the preset.
				sign := "-"
				if next {
					sign = "+"
				}
				features = append(features, sign+f)
			} else if next {
				features = append(features, f)
			} else {
				features = slices.DeleteFunc(features, func(old string) bool { return gateway.CanonicalResponseFeature(old) == f })
			}
		}
		if !changed {
			return nil
		}
		if !patch && len(features) == 0 {
			features = model.StringList{"basic"}
		}
		slices.Sort(features)
		return tx.Model(m).Update("responses_features", features).Error
	})
	if err != nil {
		capabilityError(c, err)
		return
	}
	if s.reloadRuntimes(c, "gateway") {
		c.JSON(200, gin.H{"ok": true})
	}
}

// Keep user-triggered probes out of the data-plane admission queue.
// Bound work across admins and keys, including the invalid-control request.
func (s *Server) admitProbe(c *gin.Context) bool {
	s.probeOnce.Do(func() { s.probeSlots = make(chan struct{}, 4) })
	select {
	case s.probeSlots <- struct{}{}:
		return true
	default:
		c.Header("Retry-After", "1")
		fail(c, 429, "probe_busy", "Too many concurrent checks. Retry shortly.")
		return false
	}
}
func (s *Server) releaseProbe() { <-s.probeSlots }
