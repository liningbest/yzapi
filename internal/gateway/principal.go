package gateway

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
)

// Principal is the authenticated caller of a data-plane request.
type Principal struct {
	imageOwner    string // independent fingerprint prevents reuse after a restore or ID recycling
	KeyID         uint
	KeyName       string
	UserID        uint
	Username      string
	UserRole      string
	UserEnabled   bool
	UserExpired   bool
	UserExpiresAt *time.Time
	KeyEnabled    bool
	KeyExpired    bool
	ExpiresAt     *time.Time
	KeyModels     map[string]bool // nil = inherit the group's models
	KeyTPM        int64
	KeyRPM        int
	GroupID       uint
	// Per-user billing: coefficient override (0 = the group's) and monthly caps (0 = none).
	UserFactor     float64
	UserTokenQuota int64
	UserMoneyQuota int64
}

const (
	keyCacheMax      = 20000
	keyCacheTTL      = 30 * time.Second
	keyCacheNegTTL   = 5 * time.Second
	keyTouchInterval = time.Minute
)

// keyCache caches API key lookups. Every invalidate() bumps a generation; a lookup that
// started before the bump must not write its (possibly stale) result back.
type keyCache struct {
	db   *gorm.DB
	mu   sync.RWMutex
	m    map[string]*keyEntry
	gen  uint64
	last sync.Map // keyID -> *atomic.Int64 (unix seconds of last persisted LastUsedAt)
}

type keyEntry struct {
	p       *Principal
	expires time.Time
}

func newKeyCache(db *gorm.DB) *keyCache { return &keyCache{db: db, m: map[string]*keyEntry{}} }

func (c *keyCache) size() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.m)
}

func (c *keyCache) invalidate() {
	c.mu.Lock()
	c.gen++
	c.m = map[string]*keyEntry{}
	c.mu.Unlock()
}

func (c *keyCache) lookup(raw string) *Principal {
	h := crypto.HashAPIKey(raw)
	c.mu.RLock()
	e, ok := c.m[h]
	gen := c.gen
	c.mu.RUnlock()
	if ok && time.Now().Before(e.expires) {
		if e.p == nil {
			return nil
		}
		p := *e.p
		if p.ExpiresAt != nil && time.Now().After(*p.ExpiresAt) {
			p.KeyExpired = true
		}
		if p.UserExpiresAt != nil && time.Now().After(*p.UserExpiresAt) {
			p.UserExpired = true
		}
		return &p
	}
	var k model.APIKey
	var p *Principal
	ttl := keyCacheNegTTL
	err := c.db.Preload("User").Where("key_hash = ?", h).First(&k).Error
	if err == nil {
		p = &Principal{imageOwner: crypto.HashAPIKey(k.KeyHash), KeyID: k.ID, KeyName: k.Name, KeyEnabled: k.Enabled, KeyTPM: k.TokensPerMinute, KeyRPM: k.RequestsPerMinute, ExpiresAt: k.ExpiresAt}
		if k.ExpiresAt != nil && time.Now().After(*k.ExpiresAt) {
			p.KeyExpired = true
		}
		if len(k.AllowedModels) > 0 {
			p.KeyModels = map[string]bool{}
			for _, m := range k.AllowedModels {
				p.KeyModels[m] = true
			}
		}
		if k.User != nil {
			p.UserID = k.User.ID
			p.Username = k.User.Username
			p.UserRole = k.User.Role
			// Web login lockout (k.User.Locked) does not disable live data-plane API keys;
			// explicit admin disable (k.User.Enabled = false) still revokes access immediately.
			p.UserEnabled = k.User.Enabled
			p.UserExpiresAt = k.User.ExpiresAt
			if k.User.ExpiresAt != nil && time.Now().After(*k.User.ExpiresAt) {
				p.UserExpired = true
			}
			p.GroupID = k.User.GroupID
			p.UserFactor, p.UserTokenQuota, p.UserMoneyQuota = k.User.BillingFactor, k.User.TokenQuota, k.User.MoneyQuotaMicros
		}
		ttl = keyCacheTTL
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		// Transient DB error: do not negatively cache valid keys as 401.
		return nil
	}
	c.mu.Lock()
	if c.gen == gen { // nobody invalidated while we were querying
		c.store(h, &keyEntry{p: p, expires: time.Now().Add(ttl)})
	}
	c.mu.Unlock()
	return p
}

// store inserts under the write lock, sweeping expired entries when the cache is full.
func (c *keyCache) store(h string, e *keyEntry) {
	if len(c.m) >= keyCacheMax {
		now := time.Now()
		for k, v := range c.m {
			if now.After(v.expires) {
				delete(c.m, k)
			}
		}
		if len(c.m) >= keyCacheMax {
			// Still full of live entries (an abusive scan): drop everything rather than grow.
			c.m = map[string]*keyEntry{}
		}
	}
	c.m[h] = e
}

// touch updates LastUsedAt at most once per interval per key; the claim is atomic so
// concurrent first-time callers do not all write.
func (c *keyCache) touch(keyID uint) {
	now := time.Now().Unix()
	v, _ := c.last.LoadOrStore(keyID, new(atomic.Int64))
	slot := v.(*atomic.Int64)
	prev := slot.Load()
	if now-prev < int64(keyTouchInterval/time.Second) || !slot.CompareAndSwap(prev, now) {
		return
	}
	go c.db.Model(&model.APIKey{}).Where("id = ?", keyID).Update("last_used_at", time.Unix(now, 0))
}
