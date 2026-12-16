package gateway

import (
	"strconv"
	"sync"
)

// Keep idle sockets off the generation semaphores. Otherwise a connection
// admitted at concurrency 1 would block its own first response.create.
type wsConnections struct {
	mu     sync.Mutex
	active map[string]int
}

const (
	wsMaxConnections = 512
	wsMaxPerKey      = 8
	wsMaxPerUser     = 16
	wsKeyRPM         = 60
	wsGroupRPM       = 600
)

func wsLimit(configured, ceiling int) int {
	if configured > 0 {
		return min(configured, ceiling)
	}
	return ceiling
}

// Atomically reserve all four slots. Only active identities remain in this map.
// The existing trailing-minute limiter uses distinct keys for upgrades so an
// accepted handshake doesn't consume the first turn's request budget.
func (g *Gateway) admitWS(p *Principal, group *GroupView) (func(), *GatewayError) {
	key := "ws:k:" + strconv.FormatUint(uint64(p.KeyID), 10)
	user := "ws:u:" + strconv.FormatUint(uint64(p.UserID), 10)
	grp := "ws:g:" + strconv.FormatUint(uint64(group.ID), 10)
	slots := &g.wsConnections
	slots.mu.Lock()
	defer slots.mu.Unlock()
	if slots.active == nil {
		slots.active = make(map[string]int)
	}
	counts := slots.active
	if counts["all"] >= wsLimit(g.settings.Get().Performance.MaxConcurrency, wsMaxConnections) ||
		counts[grp] >= wsLimit(group.MaxConcurrency, wsMaxConnections) ||
		counts[user] >= wsMaxPerUser ||
		counts[key] >= wsLimit(group.KeyMaxConcurrency, wsMaxPerKey) {
		return nil, newErr(429, "ws_connection_limit", "Too many open WebSocket connections")
	}
	if e := g.rates.admitPair(key, wsLimit(p.KeyRPM, wsKeyRPM), 0, grp, wsLimit(group.RequestsPerMinute, wsGroupRPM), 0); e != nil {
		return nil, newErr(429, "ws_upgrade_rate_limited", "WebSocket upgrades per minute limit reached")
	}
	ids := [...]string{"all", grp, user, key}
	for _, id := range ids {
		counts[id]++
	}
	return func() {
		slots.mu.Lock()
		defer slots.mu.Unlock()
		for _, id := range ids {
			counts[id]--
			if counts[id] == 0 {
				delete(counts, id)
			}
		}
	}, nil
}
