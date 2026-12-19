package gateway

import (
	"slices"
	"sync"
	"time"
)

// Keep negative observations separate from operator settings and positive
// evidence. Identity and mapping changes invalidate these short-lived hints.
type correctionTable struct {
	updates sync.Mutex
	rows    sync.Map
}
type observationKey struct {
	name, feature string
	index         int
}
type observation struct {
	at     time.Time
	paused bool
}

func (u *Upstream) hasCorrections() bool {
	return u.reasoning != nil && u.reasoning.corrections.Load() != nil
}
func (u *Upstream) manualFeature(name, f string) bool {
	flags := u.MappingFeatures[name]
	return !InheritsResponseFeatures(flags) || slices.Contains(flags, "+"+f) || slices.Contains(flags, "-"+f) || (len(u.ResponsesFeatures) > 0 && u.ResponsesMode != "")
}
func (u *Upstream) paused(name, f string) bool {
	if !u.hasCorrections() || u.manualFeature(name, f) || !ResolveResponseFeature(u.ResponsesMode, u.ResponsesFeatures, u.MappingFeatures[name], f, u.ResponseCatalog(name)).Listed {
		return false
	}
	table := u.reasoning.corrections.Load()
	if u.catalogOnly {
		active := false
		table.rows.Range(func(k, v any) bool {
			key, obs := k.(observationKey), v.(observation)
			active = key.name == name && key.feature == f && obs.paused && time.Since(obs.at) < 15*time.Minute
			return !active
		})
		return active
	}
	for i := 0; i < max(len(u.APIKeys), 1); i++ {
		v, ok := table.rows.Load(observationKey{name, f, i})
		if ok && v.(observation).paused && time.Since(v.(observation).at) < 15*time.Minute {
			return true
		}
	}
	return false
}
func (u *Upstream) PausedFeature(name, f string) bool { return u.paused(name, f) }
func (u *Upstream) ObserveCapability(name, f string, idx int, status string, httpCode int) string {
	if u.reasoning == nil {
		return ""
	}
	if _, ok := u.Mappings[name]; !ok {
		return ""
	}
	key := observationKey{name, f, idx}
	if status == "verified" {
		if table := u.reasoning.corrections.Load(); table != nil {
			table.updates.Lock()
			table.rows.Delete(key)
			table.updates.Unlock()
		}
		return ""
	}
	if status != "unsupported" && !(f == "websocket" && (httpCode == 400 || httpCode == 404 || httpCode == 405 || httpCode == 426)) && !((f == "storage" || f == "files" || f == "compact") && (httpCode == 404 || httpCode == 405)) {
		return ""
	}
	if u.manualFeature(name, f) {
		return "manual"
	}
	state := ResolveResponseFeature(u.ResponsesMode, u.ResponsesFeatures, u.MappingFeatures[name], f, u.ResponseCatalog(name))
	if !state.Listed {
		return ""
	}
	if !u.hasCorrections() {
		u.reasoning.corrections.CompareAndSwap(nil, &correctionTable{})
	}
	table := u.reasoning.corrections.Load()
	table.updates.Lock()
	defer table.updates.Unlock()
	now := time.Now()
	previous, exists := table.rows.Load(key)
	block := exists && now.Sub(previous.(observation).at) < 15*time.Minute
	table.rows.Store(key, observation{now, block})
	if block {
		return "paused"
	}
	return "conflict"
}

// Carry over observations only for unchanged mappings on the same connection.
func (u *Upstream) inheritCorrections(old *Upstream) {
	table := old.reasoning.corrections.Load()
	if table == nil {
		return
	}
	next := &correctionTable{}
	table.rows.Range(func(k, v any) bool {
		name := k.(observationKey).name
		if target, ok := u.Mappings[name]; ok && old.Mappings[name] == target && slices.Equal(old.MappingFeatures[name], u.MappingFeatures[name]) && time.Since(v.(observation).at) < 15*time.Minute {
			next.rows.Store(k, v)
			u.reasoning.corrections.Store(next)
		}
		return true
	})
}
