package gateway

import (
	"sync"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"

	"yzapi/internal/model"
)

const (
	// probeTimeout bounds how long a probe may stay outstanding (a request that never
	// reports back, e.g. failed before sending) before another probe is allowed.
	probeTimeout      = 30 * time.Second
	errorHistoryLimit = 30
)

// UpstreamErrorEntry records one recent upstream error for an account (ring buffer).
type UpstreamErrorEntry struct {
	At         time.Time `json:"at"`
	Model      string    `json:"model,omitempty"`
	StatusCode int       `json:"status_code,omitempty"`
	Scope      string    `json:"scope"` // account | model | key
	Message    string    `json:"message"`
}

type modelCooldownKey struct {
	accountID uint
	model     string
}

type cooldownSlot struct {
	failures      int
	cooldownUntil time.Time
	lastError     string
	probing       bool
	probeSince    time.Time
}

// healthTracker keeps per-account, per-(account, model), and per-(account, key)
// cooldown state in memory and mirrors account-level state to the DB.
// All reads copy the state under the lock; DB writes carry a per-account sequence so an
// older write that completes late can never overwrite a newer state.
type healthTracker struct {
	db          *gorm.DB
	mu          sync.Mutex
	m           map[uint]*accountHealth
	models      map[modelCooldownKey]*cooldownSlot
	keys        map[keyCooldownKey]*cooldownSlot
	history     map[uint][]UpstreamErrorEntry
	persistMu   sync.Mutex // protects the coalescing queue below
	persistQ    map[uint]healthPersist
	persistWake chan struct{}
	persistStop chan struct{}
	persistWG   sync.WaitGroup
}

type healthPersist struct {
	seq uint64
	upd map[string]any
}

type keyCooldownKey struct {
	accountID uint
	keyHash   string
}

type accountHealth struct {
	failures      int
	cooldownUntil time.Time
	lastError     string
	unavailable   bool
	seq           uint64 // bumped on every state change
	persisted     uint64 // highest seq written to the DB
	// Half-open state: once a cooldown expires, exactly one request is let through as a
	// probe. Success closes the circuit, failure extends the cooldown; other callers keep
	// seeing the account as unavailable meanwhile so a still-broken upstream is not hit
	// by a burst the moment its cooldown ends.
	probing    bool
	probeSince time.Time
}

func newHealthTracker(db *gorm.DB) *healthTracker {
	h := &healthTracker{
		db:       db,
		m:        map[uint]*accountHealth{},
		models:   map[modelCooldownKey]*cooldownSlot{},
		keys:     map[keyCooldownKey]*cooldownSlot{},
		history:  map[uint][]UpstreamErrorEntry{},
		persistQ: map[uint]healthPersist{},
	}
	if db != nil {
		h.persistWake = make(chan struct{}, 1)
		h.persistStop = make(chan struct{})
		h.persistWG.Add(1)
		go h.persistLoop()
	}
	return h
}

func (h *healthTracker) recordErrLocked(id uint, mdl string, status int, scope, msg string) {
	list := h.history[id]
	entry := UpstreamErrorEntry{
		At:         time.Now(),
		Model:      mdl,
		StatusCode: status,
		Scope:      scope,
		Message:    truncate(msg, 500),
	}
	if len(list) >= errorHistoryLimit {
		copy(list, list[1:])
		list[len(list)-1] = entry
	} else {
		list = append(list, entry)
	}
	h.history[id] = list
}

// ErrorHistory returns recent upstream errors for an account, newest first.
func (h *healthTracker) ErrorHistory(id uint) []UpstreamErrorEntry {
	h.mu.Lock()
	list := h.history[id]
	out := make([]UpstreamErrorEntry, len(list))
	for i := range list {
		out[len(list)-1-i] = list[i]
	}
	h.mu.Unlock()
	return out
}

func slotAvailableLocked(s *cooldownSlot, now time.Time) bool {
	if s == nil {
		return true
	}
	if now.Before(s.cooldownUntil) {
		return false
	}
	if s.failures == 0 {
		return true
	}
	if s.probing && now.Sub(s.probeSince) < probeTimeout {
		return false
	}
	s.probing, s.probeSince = true, now
	return true
}

func (h *healthTracker) available(id uint) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.accountAvailableLocked(id, time.Now())
}

func (h *healthTracker) accountAvailableLocked(id uint, now time.Time) bool {
	s, ok := h.m[id]
	if !ok {
		return true
	}
	if s.unavailable {
		return false
	}
	if now.Before(s.cooldownUntil) {
		return false
	}
	if s.failures == 0 {
		return true
	}
	// Cooldown has expired but the account has not proven itself yet: admit one probe.
	if s.probing && now.Sub(s.probeSince) < probeTimeout {
		return false
	}
	s.probing, s.probeSince = true, now
	return true
}

// availableForModel checks both account-level health and model-specific cooldown
// atomically so a model-level cooldown never leaks an account-level half-open probe.
func (h *healthTracker) availableForModel(id uint, upstreamModel string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if upstreamModel != "" {
		if ms, ok := h.models[modelCooldownKey{accountID: id, model: upstreamModel}]; ok {
			if now.Before(ms.cooldownUntil) {
				return false
			}
			if ms.failures > 0 && ms.probing && now.Sub(ms.probeSince) < probeTimeout {
				return false
			}
		}
	}
	if !h.accountAvailableLocked(id, now) {
		return false
	}
	if upstreamModel != "" {
		if ms, ok := h.models[modelCooldownKey{accountID: id, model: upstreamModel}]; ok && ms.failures > 0 {
			ms.probing, ms.probeSince = true, now
		}
	}
	return true
}

func peekSlotAvailableLocked(s *cooldownSlot, now time.Time) bool {
	if s == nil {
		return true
	}
	if now.Before(s.cooldownUntil) {
		return false
	}
	if s.failures == 0 {
		return true
	}
	return !(s.probing && now.Sub(s.probeSince) < probeTimeout)
}

// availableKey reports whether a specific API key on an account is healthy and
// claims a half-open probe slot if its cooldown just expired.
func (h *healthTracker) availableKey(id uint, keyHash string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slotAvailableLocked(h.keys[keyCooldownKey{accountID: id, keyHash: keyHash}], time.Now())
}

func (h *healthTracker) failKeyFor(id uint, keyHash string, d time.Duration, status int, msg string) {
	h.mu.Lock()
	k := keyCooldownKey{accountID: id, keyHash: keyHash}
	s, ok := h.keys[k]
	if !ok {
		s = &cooldownSlot{}
		h.keys[k] = s
	}
	s.failures++
	s.probing = false
	s.cooldownUntil = time.Now().Add(d)
	s.lastError = msg
	h.recordErrLocked(id, "", status, "key", msg)
	h.mu.Unlock()
}

// An incompatible WS upgrade provides no evidence about key health.
func (h *healthTracker) abortProbeKey(id uint, keyHash string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.keys[keyCooldownKey{accountID: id, keyHash: keyHash}]; s != nil {
		s.probing = false
	}
}

func (h *healthTracker) okKey(id uint, keyHash string) {
	h.mu.Lock()
	delete(h.keys, keyCooldownKey{accountID: id, keyHash: keyHash})
	h.mu.Unlock()
}

// probing reports whether the account (or model) is currently in its half-open probe window.
func (h *healthTracker) isProbing(id uint) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.m[id]
	return ok && s.probing && time.Since(s.probeSince) < probeTimeout
}

func (h *healthTracker) isProbingModel(id uint, upstreamModel string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if s, ok := h.m[id]; ok && s.probing && now.Sub(s.probeSince) < probeTimeout {
		return true
	}
	if upstreamModel != "" {
		if ms, ok := h.models[modelCooldownKey{accountID: id, model: upstreamModel}]; ok && ms.probing && now.Sub(ms.probeSince) < probeTimeout {
			return true
		}
	}
	return false
}

func (h *healthTracker) state(id uint) (status string, until time.Time, lastErr string) {
	h.mu.Lock()
	s, ok := h.m[id]
	if !ok {
		h.mu.Unlock()
		return model.HealthAvailable, time.Time{}, ""
	}
	cp := *s
	h.mu.Unlock()
	if cp.unavailable {
		return model.HealthUnavailable, cp.cooldownUntil, cp.lastError
	}
	if time.Now().Before(cp.cooldownUntil) {
		return model.HealthCooling, cp.cooldownUntil, cp.lastError
	}
	return model.HealthAvailable, time.Time{}, cp.lastError
}

// fail records an account-wide upstream failure and applies exponential cooldown.
func (h *healthTracker) fail(id uint, base time.Duration, msg string) {
	h.failWithStatus(id, 0, base, msg)
}

func (h *healthTracker) failWithStatus(id uint, status int, base time.Duration, msg string) {
	h.mu.Lock()
	s, ok := h.m[id]
	if !ok {
		s = &accountHealth{}
		h.m[id] = s
	}
	s.failures++
	s.probing = false                 // a failed probe re-opens the circuit with a longer cooldown
	mult := 1 << min(s.failures-1, 4) // 1,2,4,8,16
	d := base * time.Duration(mult)
	if d > 15*time.Minute {
		d = 15 * time.Minute
	}
	s.cooldownUntil = time.Now().Add(d)
	s.lastError = msg
	s.seq++
	seq, until := s.seq, s.cooldownUntil
	h.recordErrLocked(id, "", status, "account", msg)
	h.mu.Unlock()
	h.persist(id, seq, map[string]any{"health": model.HealthCooling, "cooldown_until": until, "last_error": truncate(msg, 500)})
}

// failFor puts the account into cooldown for exactly d (e.g. credential errors).
func (h *healthTracker) failFor(id uint, d time.Duration, msg string) {
	h.failForWithStatus(id, 0, d, msg)
}

func (h *healthTracker) failForWithStatus(id uint, status int, d time.Duration, msg string) {
	h.mu.Lock()
	s, ok := h.m[id]
	if !ok {
		s = &accountHealth{}
		h.m[id] = s
	}
	s.failures++
	s.probing = false
	s.cooldownUntil = time.Now().Add(d)
	s.lastError = msg
	s.seq++
	seq, until := s.seq, s.cooldownUntil
	h.recordErrLocked(id, "", status, "account", msg)
	h.mu.Unlock()
	h.persist(id, seq, map[string]any{"health": model.HealthCooling, "cooldown_until": until, "last_error": truncate(msg, 500)})
}

// failModel cools down only (id, upstreamModel) with exponential backoff so a
// rate-limited or overloaded model does not take down other models on the account.
func (h *healthTracker) failModel(id uint, upstreamModel string, status int, base time.Duration, msg string) {
	if upstreamModel == "" {
		h.failWithStatus(id, status, base, msg)
		return
	}
	h.mu.Lock()
	k := modelCooldownKey{accountID: id, model: upstreamModel}
	ms, ok := h.models[k]
	if !ok {
		ms = &cooldownSlot{}
		h.models[k] = ms
	}
	ms.failures++
	ms.probing = false
	mult := 1 << min(ms.failures-1, 4)
	d := base * time.Duration(mult)
	if d > 15*time.Minute {
		d = 15 * time.Minute
	}
	ms.cooldownUntil = time.Now().Add(d)
	ms.lastError = msg
	h.recordErrLocked(id, upstreamModel, status, "model", msg)
	h.mu.Unlock()
}

// failModelFor cools down only (id, upstreamModel) for an exact duration (e.g. Retry-After).
func (h *healthTracker) failModelFor(id uint, upstreamModel string, status int, d time.Duration, msg string) {
	if upstreamModel == "" {
		h.failForWithStatus(id, status, d, msg)
		return
	}
	h.mu.Lock()
	k := modelCooldownKey{accountID: id, model: upstreamModel}
	ms, ok := h.models[k]
	if !ok {
		ms = &cooldownSlot{}
		h.models[k] = ms
	}
	ms.failures++
	ms.probing = false
	ms.cooldownUntil = time.Now().Add(d)
	ms.lastError = msg
	h.recordErrLocked(id, upstreamModel, status, "model", msg)
	h.mu.Unlock()
}

func (h *healthTracker) ok(id uint) {
	h.okModel(id, "")
}

func (h *healthTracker) okModel(id uint, upstreamModel string) {
	h.mu.Lock()
	if upstreamModel != "" {
		delete(h.models, modelCooldownKey{accountID: id, model: upstreamModel})
	} else {
		for k := range h.models {
			if k.accountID == id {
				delete(h.models, k)
			}
		}
	}
	s, ok := h.m[id]
	if !ok || (s.failures == 0 && !s.unavailable) {
		h.mu.Unlock()
		return
	}
	s.failures = 0
	s.probing = false
	s.unavailable = false
	s.cooldownUntil = time.Time{}
	s.seq++
	seq := s.seq
	h.mu.Unlock()
	h.persist(id, seq, map[string]any{"health": model.HealthAvailable, "cooldown_until": nil, "last_error": ""})
}

// abortProbe releases a half-open probe slot when the request did not produce a
// conclusive upstream health outcome (e.g., skipped, cancelled, 404, or panic).
func (h *healthTracker) abortProbe(id uint) {
	h.abortProbeModel(id, "")
}

func (h *healthTracker) abortProbeModel(id uint, upstreamModel string) {
	h.mu.Lock()
	if s, ok := h.m[id]; ok {
		s.probing = false
	}
	if upstreamModel != "" {
		if ms, ok := h.models[modelCooldownKey{accountID: id, model: upstreamModel}]; ok {
			ms.probing = false
		}
	}
	h.mu.Unlock()
}

func (h *healthTracker) reset(id uint) {
	h.mu.Lock()
	if s, ok := h.m[id]; ok {
		s.failures = 0
		s.probing = false
		s.unavailable = false
		s.cooldownUntil = time.Time{}
		s.lastError = ""
		s.seq++
		s.persisted = s.seq // block any older queued persist goroutine from writing stale state
	}
	for k := range h.models {
		if k.accountID == id {
			delete(h.models, k)
		}
	}
	for k := range h.keys {
		if k.accountID == id {
			delete(h.keys, k)
		}
	}
	h.mu.Unlock()
}

// persist coalesces account health changes before writing. A provider outage can
// otherwise create one goroutine and one UPDATE per failed request, which is both
// wasteful and particularly noisy when several gateway instances share PostgreSQL.
func (h *healthTracker) persist(id uint, seq uint64, upd map[string]any) {
	if h.db == nil { // in-memory only (tests)
		return
	}
	h.persistMu.Lock()
	if old, ok := h.persistQ[id]; !ok || seq >= old.seq {
		cpy := make(map[string]any, len(upd))
		for k, v := range upd {
			cpy[k] = v
		}
		h.persistQ[id] = healthPersist{seq: seq, upd: cpy}
	}
	h.persistMu.Unlock()
	select {
	case h.persistWake <- struct{}{}:
	default:
	}
}

func (h *healthTracker) persistLoop() {
	defer h.persistWG.Done()
	for {
		select {
		case <-h.persistWake:
			h.flushPersistQueue()
		case <-h.persistStop:
			h.flushPersistQueue()
			return
		}
	}
}

func (h *healthTracker) flushPersistQueue() {
	h.persistMu.Lock()
	q := h.persistQ
	h.persistQ = make(map[uint]healthPersist, len(q))
	h.persistMu.Unlock()
	for id, p := range q {
		h.mu.Lock()
		s, ok := h.m[id]
		if !ok || p.seq < s.persisted {
			h.mu.Unlock()
			continue
		}
		s.persisted = p.seq
		h.mu.Unlock()
		_ = h.db.Model(&model.Account{}).Where("id = ?", id).Updates(p.upd).Error
	}
}

func (h *healthTracker) close() {
	if h.persistStop == nil {
		return
	}
	close(h.persistStop)
	h.persistWG.Wait()
}

// truncate keeps s within n bytes, ellipsis included, without splitting a multi-byte
// character (the result fits a size:n column on every database).
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const ellipsis = "…"
	cut := n - len(ellipsis)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}
