package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"gorm.io/gorm/clause"
	"yzapi/internal/model"
)

const (
	catalogRefresh = 3 * time.Hour
	catalogTTL     = 6 * time.Hour
	catalogRetry   = 15 * time.Minute
)

// Excludes routing, mapping, and operator-selected feature settings. The probe
// identity already covers the encrypted credentials, proxy, provider and URL.
func CatalogIdentity(a *model.Account) string {
	protocols := slices.Clone(a.Protocols)
	slices.Sort(protocols)
	b, _ := json.Marshal([]any{ProbeIdentity(a), a.Type, a.AccountType, protocols, a.ResponsesMode == "magpie"})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type reasoningCache struct {
	identity   string
	current    atomic.Pointer[reasoningCatalog]
	generation atomic.Uint64
	loading    atomic.Bool
}
type reasoningCatalog struct {
	models map[string]Reasoning
	// Only mapped models reach consumers. Keep bounded normalized declarations
	// from the same discovery for aliases added immediately after preview.
	directory                 map[string]Reasoning
	fetched, refresh, expires time.Time
	failed                    bool
}

// NoCommonLevels is deliberately omitted from the public Reasoning JSON.
// Keep it in the private cache so a restart cannot widen a key-pool intersection.
type storedCatalog struct {
	Models   map[string]Reasoning
	Disjoint []string
	Covered  []string
}

func (u *Upstream) NeedsReasoningRefresh() bool {
	if u.reasoning == nil || u.reasoning.loading.Load() {
		return false
	}
	c := u.reasoning.current.Load()
	return c == nil || time.Now().After(c.refresh)
}

func (u *Upstream) PublishReasoning(rows map[string]Reasoning) {
	u.publishCatalog(rows, nil)
}

func (u *Upstream) publishCatalog(rows, directory map[string]Reasoning) {
	if u.reasoning == nil {
		return
	}
	now := time.Now()
	next := reasoningCatalog{models: rows, directory: directory, fetched: now, refresh: now.Add(catalogRefresh), expires: now.Add(catalogTTL)}
	if rows == nil {
		next = reasoningCatalog{}
		if c := u.reasoning.current.Load(); c != nil && now.Before(c.expires) {
			next = *c
		}
		next.refresh = now.Add(catalogRetry)
		next.failed = true
	}
	u.reasoning.current.Store(&next)
}

func (u *Upstream) DiscoveredReasoning() map[string]Reasoning {
	if u.reasoning != nil {
		if c := u.reasoning.current.Load(); c != nil && time.Now().Before(c.expires) {
			return c.models
		}
	}
	return nil
}

type CatalogStatus struct {
	State     string     `json:"state"`
	FetchedAt *time.Time `json:"fetched_at,omitempty"`
}

func (u *Upstream) CatalogStatus() *CatalogStatus {
	if u.reasoning == nil {
		return nil
	}
	status := &CatalogStatus{State: "pending"}
	c := u.reasoning.current.Load()
	if c != nil && time.Now().Before(c.expires) {
		status.FetchedAt = &c.fetched
		status.State = "ready"
		if len(c.models) == 0 {
			status.State = "undeclared"
		}
	}
	if c != nil && c.refresh.IsZero() {
		status.State = "pending"
	}
	if c != nil && c.failed {
		status.State = "failed"
	}
	if u.reasoning.loading.Load() {
		status.State = "refreshing"
	}
	return status
}

func (u *Upstream) mappedRows(rows map[string]Reasoning) map[string]Reasoning {
	out := make(map[string]Reasoning)
	for name := range u.Mappings {
		actual := u.mapModel(name)
		if row, ok := rows[actual]; ok {
			out[actual] = row
		}
	}
	return out
}

func (u *Upstream) inheritCatalog(old *reasoningCatalog) {
	if old == nil || !time.Now().Before(old.expires) {
		return
	}
	next := *old
	rows := old.directory
	if rows == nil {
		rows = old.models
	}
	next.models = u.mappedRows(rows)
	next.refresh = time.Time{} // refresh new mappings without losing existing ones
	u.reasoning.current.Store(&next)
}

// Called before publishing the new snapshot. Read only cold accounts, in
// batches. A missing or damaged cache must not block startup or routing.
func (h *snapshotHolder) restoreCatalogs(snap *Snapshot) {
	var ids []uint
	for id, u := range snap.Accounts {
		if u.reasoning != nil && u.reasoning.current.Load() == nil {
			ids = append(ids, id)
		}
	}
	for batch := range slices.Chunk(ids, 400) {
		var saved []model.ModelCatalog
		now := time.Now()
		if err := h.db.Where("account_id IN ? AND fetched_at > ?", batch, now.Add(-catalogTTL)).Find(&saved).Error; err != nil {
			slog.Warn("catalog restore unavailable", "error", err)
			return
		}
		for _, r := range saved {
			u := snap.Accounts[r.AccountID]
			if u == nil || u.reasoning == nil || r.Identity != u.reasoning.identity || r.FetchedAt.After(now) || !now.Before(r.FetchedAt.Add(catalogTTL)) {
				continue
			}
			var data storedCatalog
			if json.Unmarshal(r.Payload, &data) != nil || data.Models == nil {
				continue
			}
			for _, id := range data.Disjoint {
				if row, ok := data.Models[id]; ok {
					row.NoCommonLevels = true
					data.Models[id] = row
				}
			}
			c := &reasoningCatalog{models: u.mappedRows(data.Models), directory: data.Models, fetched: r.FetchedAt, refresh: r.FetchedAt.Add(catalogRefresh), expires: r.FetchedAt.Add(catalogTTL)}
			covered := make(map[string]bool, len(data.Covered))
			for _, id := range data.Covered {
				covered[id] = true
			}
			for name := range u.Mappings {
				if !covered[u.mapModel(name)] {
					c.refresh = time.Time{}
					break
				}
			}
			u.reasoning.current.Store(c)
		}
	}
}

// The latest started read owns publication. Never hold a lock during network
// requests. A late reply cannot replace a newer discovery or a changed account.
func (g *Gateway) BeginCatalog(u *Upstream, manual bool) uint64 {
	h := &g.snap
	h.mu.Lock()
	defer h.mu.Unlock()
	if u == nil || u.reasoning == nil {
		return 0
	}
	current := h.get().Accounts[u.ID]
	if current == nil || current.reasoning != u.reasoning || (!manual && u.reasoning.loading.Load()) {
		return 0
	}
	u.reasoning.loading.Store(true)
	return u.reasoning.generation.Add(1)
}

// FinishCatalog returns false for superseded requests. Their responses must
// also be discarded by manual discovery, even when the database is current.
func (g *Gateway) FinishCatalog(u *Upstream, ticket uint64, rows map[string]Reasoning) bool {
	if ticket == 0 {
		return false
	}
	h := &g.snap
	h.mu.Lock()
	defer h.mu.Unlock()
	if u.reasoning.generation.Load() != ticket {
		return false
	}
	defer u.reasoning.loading.Store(false)
	if current := h.get().Accounts[u.ID]; current == nil || current.reasoning != u.reasoning {
		return false
	}
	if rows == nil {
		u.PublishReasoning(nil)
		return true
	}
	data := storedCatalog{Models: u.mappedRows(rows)}
	// Retain a small catalog beyond current mappings without copying any raw
	// upstream documents or unbounded model inventories.
	if len(rows) <= 1024 {
		data.Models = rows
	}
	for name := range u.Mappings {
		data.Covered = append(data.Covered, u.mapModel(name))
	}
	for id, r := range data.Models {
		if r.NoCommonLevels {
			data.Disjoint = append(data.Disjoint, id)
		}
	}
	u.publishCatalog(u.mappedRows(data.Models), data.Models)
	raw, err := json.Marshal(data)
	if err == nil {
		record := model.ModelCatalog{AccountID: u.ID, Identity: u.reasoning.identity, FetchedAt: u.reasoning.current.Load().fetched, Payload: raw}
		err = h.db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "account_id"}}, DoUpdates: clause.AssignmentColumns([]string{"identity", "fetched_at", "payload"})}).Create(&record).Error
	}
	if err != nil {
		slog.Warn("catalog persistence unavailable", "account", u.ID, "error", err)
	}
	return true
}

func (u *Upstream) MatchesCatalog(a *model.Account) bool {
	return u.reasoning != nil && u.reasoning.identity == CatalogIdentity(a)
}

// CatalogKey binds management observations to the active discovery context.
func (u *Upstream) CatalogKey() string {
	if u.reasoning == nil {
		return ""
	}
	return u.reasoning.identity
}
