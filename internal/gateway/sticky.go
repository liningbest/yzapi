package gateway

import (
	"bytes"
	"encoding/json"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	stickyDefaultTTL  = 15 * time.Minute
	stickyMaxLifetime = 1 * time.Hour
	stickyMaxEntries  = 16384
)

type stickyEntry struct {
	accountID uint
	createdAt time.Time
	expiresAt time.Time
}

// stickyStore maps (key, model, session) -> preferred upstream account ID with
// bounded capacity, idle TTL, and a hard max lifetime so weighted balancing is
// preserved across long-lived clients while keeping active multi-turn prompt caches hot.
type stickyStore struct {
	mu          sync.RWMutex
	entries     map[string]stickyEntry
	ttl         time.Duration
	maxLifetime time.Duration
	maxSize     int
}

func newStickyStore() *stickyStore {
	return &stickyStore{
		entries:     make(map[string]stickyEntry, 256),
		ttl:         stickyDefaultTTL,
		maxLifetime: stickyMaxLifetime,
		maxSize:     stickyMaxEntries,
	}
}

func (s *stickyStore) get(k string) uint {
	if k == "" {
		return 0
	}
	now := time.Now()
	s.mu.RLock()
	e, ok := s.entries[k]
	s.mu.RUnlock()
	if !ok || now.After(e.expiresAt) {
		return 0
	}
	return e.accountID
}

func (s *stickyStore) set(k string, accountID uint) {
	if k == "" || accountID == 0 {
		return
	}
	now := time.Now()
	s.mu.Lock()
	created := now
	if prev, ok := s.entries[k]; ok && prev.accountID == accountID && !now.After(prev.expiresAt) {
		created = prev.createdAt
	}
	exp := now.Add(s.ttl)
	if maxExp := created.Add(s.maxLifetime); exp.After(maxExp) {
		exp = maxExp
	}
	if len(s.entries) >= s.maxSize {
		// Evict expired entries first; if still full, drop a small batch to stay bounded.
		for ek, ev := range s.entries {
			if now.After(ev.expiresAt) {
				delete(s.entries, ek)
			}
		}
		if len(s.entries) >= s.maxSize {
			dropped := 0
			for ek := range s.entries {
				delete(s.entries, ek)
				dropped++
				if dropped >= s.maxSize/8 {
					break
				}
			}
		}
	}
	s.entries[k] = stickyEntry{accountID: accountID, createdAt: created, expiresAt: exp}
	s.mu.Unlock()
}

func (s *stickyStore) prune() {
	now := time.Now()
	s.mu.Lock()
	for k, e := range s.entries {
		if now.After(e.expiresAt) {
			delete(s.entries, k)
		}
	}
	s.mu.Unlock()
}

// computeSessionKey derives a stable, low-allocation session affinity key scoped to
// the caller's API key and requested model. Explicit session headers/fields win;
// otherwise a stable prefix hash of system prompt + the opening messages (up to the
// first 2 array items so a shared system prompt in messages[0] + distinct user prompt
// in messages[1] spreads new conversations across weighted accounts) is computed
// directly from raw request bytes.
func computeSessionKey(req *request) string {
	if req == nil || req.principal == nil || req.form != nil {
		return ""
	}
	h := fnv.New64a()
	// Scope by API key + canonical model to prevent cross-tenant affinity coupling.
	var numBuf [20]byte
	h.Write(strconv.AppendUint(numBuf[:0], uint64(req.principal.KeyID), 10))
	h.Write([]byte{0})
	h.Write([]byte(req.model))
	h.Write([]byte{0})

	// 1. Explicit client session hints.
	for _, hdr := range []string{"X-Session-ID", "session_id", "X-Claude-Code-Session-Id", "X-Client-Session-Id"} {
		if v := strings.TrimSpace(req.r.Header.Get(hdr)); v != "" {
			h.Write([]byte("hdr:"))
			h.Write([]byte(v))
			return strconv.FormatUint(h.Sum64(), 36)
		}
	}
	if req.scan.promptCacheKey != "" {
		h.Write([]byte("pck:"))
		h.Write([]byte(req.scan.promptCacheKey))
		return strconv.FormatUint(h.Sum64(), 36)
	}
	if req.scan.sessionID != "" {
		h.Write([]byte("sid:"))
		h.Write([]byte(req.scan.sessionID))
		return strconv.FormatUint(h.Sum64(), 36)
	}
	if req.scan.metadataSpan.valid() {
		var meta struct {
			UserID string `json:"user_id"`
		}
		if json.Unmarshal(req.body[req.scan.metadataSpan.start:req.scan.metadataSpan.end], &meta) == nil && meta.UserID != "" {
			h.Write([]byte("muid:"))
			h.Write([]byte(meta.UserID))
			return strconv.FormatUint(h.Sum64(), 36)
		}
	}

	// 2. Stable conversation prefix hash directly on raw JSON slices (zero unmarshal).
	hashed := false
	hashSlice := func(sp byteSpan, maxBytes int) {
		if !sp.valid() {
			return
		}
		raw := req.body[sp.start:sp.end]
		if len(raw) > maxBytes {
			raw = raw[:maxBytes]
		}
		h.Write(raw)
		h.Write([]byte{0})
		hashed = true
	}
	hashSlice(req.scan.systemSpan, 2048)
	hashSlice(req.scan.instructionsSpan, 2048)

	// Hash the opening element(s) of messages / input / contents. When the first
	// message is a system/developer message, include the second message (first user
	// prompt) so distinct conversations sharing one system prompt still distribute
	// across accounts according to configured weights.
	for _, arrSpan := range []byteSpan{req.scan.messagesSpan, req.scan.inputSpan, req.scan.contentsSpan} {
		if !arrSpan.valid() {
			continue
		}
		elems := firstNJSONArrayElements(req.body[arrSpan.start:arrSpan.end], 2)
		if len(elems) > 0 {
			first := elems[0]
			if len(first) > 2048 {
				first = first[:2048]
			}
			h.Write(first)
			h.Write([]byte{0})
			hashed = true
			if len(elems) > 1 && isSystemRoleElement(elems[0]) {
				second := elems[1]
				if len(second) > 2048 {
					second = second[:2048]
				}
				h.Write(second)
				h.Write([]byte{0})
			}
		}
		break
	}
	if !hashed {
		return ""
	}
	return strconv.FormatUint(h.Sum64(), 36)
}

// isSystemRoleElement reports whether a raw JSON message object has role "system" or "developer".
func isSystemRoleElement(raw []byte) bool {
	return bytes.Contains(raw, []byte(`"system"`)) || bytes.Contains(raw, []byte(`"developer"`))
}

// firstNJSONArrayElements returns up to n raw JSON slices from the front of a JSON array
// (or a single-element slice if the value is a non-array such as Responses "input": "...").
func firstNJSONArrayElements(raw []byte, n int) [][]byte {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || n <= 0 {
		return nil
	}
	if b[0] != '[' {
		return [][]byte{b}
	}
	sc := jsonScanner{b: b, pos: 1}
	sc.skipWS()
	if sc.pos >= len(b) || b[sc.pos] == ']' {
		return nil
	}
	out := make([][]byte, 0, n)
	for len(out) < n {
		start := sc.pos
		if err := sc.scanValue(0); err != nil {
			break
		}
		out = append(out, b[start:sc.pos])
		sc.skipWS()
		if sc.pos >= len(b) || b[sc.pos] != ',' {
			break
		}
		sc.pos++
		sc.skipWS()
	}
	return out
}

// orderUpstreamsSticky behaves like orderUpstreams, except that within its own
// priority tier the sticky account is placed first so multi-turn sessions stay
// pinned to the same upstream account while still respecting priority failover.
func orderUpstreamsSticky(ups []*Upstream, stickyID uint) []*Upstream {
	if len(ups) < 2 {
		return ups
	}
	ordered := orderUpstreams(ups)
	if stickyID == 0 {
		return ordered
	}
	// Locate stickyID and promote it to the front of its own priority tier.
	idx := -1
	for i, u := range ordered {
		if u.ID == stickyID {
			idx = i
			break
		}
	}
	if idx <= 0 {
		return ordered
	}
	prio := ordered[idx].Priority
	tierStart := idx
	for tierStart > 0 && ordered[tierStart-1].Priority == prio {
		tierStart--
	}
	if tierStart == idx {
		return ordered
	}
	u := ordered[idx]
	copy(ordered[tierStart+1:idx+1], ordered[tierStart:idx])
	ordered[tierStart] = u
	return ordered
}
