package api

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"yzapi/internal/gateway"
)

const codexCatalogQuery = "/models?client_version=0.177.1"

type catalogEntry struct {
	ID       string          `json:"id"`
	Slug     string          `json:"slug"`
	Levels   json.RawMessage `json:"supported_reasoning_levels"`
	Flat     json.RawMessage `json:"reasoning_levels"`
	Default  string          `json:"default_reasoning_level"`
	Version  string          `json:"multi_agent_version"`
	Multi    string          `json:"multi_agent_reasoning_effort"`
	Thinking json.RawMessage `json:"thinking"`
}

func catalogLevels(raw json.RawMessage) []string {
	var list []json.RawMessage
	if len(raw) > 16384 || json.Unmarshal(raw, &list) != nil {
		return nil
	}
	var out []string
	for _, val := range list {
		var v string
		if json.Unmarshal(val, &v) != nil {
			var item struct {
				Effort string `json:"effort"`
			}
			if json.Unmarshal(val, &item) != nil {
				continue
			}
			v = item.Effort
		}
		v = strings.ToLower(strings.TrimSpace(v))
		if gateway.FixedEffort(v) || v == "ultra" || v == "persistent" {
			out = append(out, v)
		}
	}
	return out
}

// Only consume positive model-level wire declarations. Generic media,
// text descriptions and accepting a parameter are not capability evidence.
func readCatalogFeatures(item json.RawMessage, r *gateway.Reasoning) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(item, &fields) != nil {
		return
	}
	list := func(key string) []string {
		var values []string
		if raw := fields[key]; len(raw) <= 16384 && json.Unmarshal(raw, &values) == nil {
			return values
		}
		return nil
	}
	declared := list("responses_features")
	yes := func(key string) bool { return string(fields[key]) == "true" }
	for _, feature := range capabilities {
		on := slices.Contains(declared, feature)
		switch feature {
		case "codex_persistent":
			r.Persistent = r.Persistent || on || yes("supports_persistent")
			continue
		case "websocket":
			on = on || yes("prefer_websockets") || yes("supports_websockets")
		case "audio":
			on = on || slices.Contains(list("input_modalities"), "audio") || yes("supports_audio_input")
		case "video":
			on = on || yes("supports_video_read")
		case "compact":
			on = on || yes("supports_compact")
		case "cache":
			on = on || yes("supports_prompt_cache_write")
		case "background":
			on = on || yes("supports_background")
		case "storage":
			on = on || yes("supports_response_storage")
		case "files":
			on = on || yes("supports_files")
		case "server_video":
			on = on || yes("supports_server_video_read")
		}
		if on {
			r.Features = append(r.Features, feature)
		}
	}
}

// Combine complementary declarations only within this key and exact model.
// A capability-only row must not erase fixed levels from another endpoint.
func mergeCatalogEntry(old, next gateway.Reasoning) gateway.Reasoning {
	for proto, d := range old.Declarations {
		if current := next.Declaration(proto); current == nil || d.Scoped && !current.Scoped {
			next.Declare(d)
		}
	}
	if old.Native != nil && next.Declaration(old.Native.Protocol) == nil {
		next.Declare(old.Native)
	}
	if len(next.Levels) == 0 {
		next.Levels, next.Default = old.Levels, old.Default
		next.Ultra, next.MultiVersion = old.Ultra, old.MultiVersion
	}
	next.Persistent = next.Persistent || old.Persistent
	for _, f := range old.Features {
		if !slices.Contains(next.Features, f) {
			next.Features = append(next.Features, f)
		}
	}
	return next
}

func parseReasoningCatalog(raw []byte) map[string]gateway.Reasoning {
	return parseCatalogWithCodexIDs(raw, nil)
}

func parseCatalogWithCodexIDs(raw []byte, codexIDs map[string]bool) map[string]gateway.Reasoning {
	results := map[string]gateway.Reasoning{}
	var doc struct {
		Data, Models []json.RawMessage
		Error        json.RawMessage
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Data == nil && doc.Models == nil || len(doc.Error) > 0 && string(doc.Error) != "null" {
		return nil
	}
	for _, item := range append(doc.Data, doc.Models...) {
		var row catalogEntry
		if json.Unmarshal(item, &row) != nil {
			continue
		}
		// Match model discovery: the provider ID may include a namespace
		// shared by several catalog entries with the same display slug.
		name := row.ID
		if name == "" {
			name = row.Slug
		}
		if name == "" || len(name) > 512 {
			continue
		}
		// Magpie can list bare IDs in /models and declare their levels only
		// under unprefixed slugs in /codex/models.
		if codexIDs != nil && strings.HasPrefix(name, "codex/") {
			codexIDs[name] = true
		}
		levels := catalogLevels(row.Levels)
		if len(levels) == 0 {
			levels = catalogLevels(row.Flat)
		}
		var thinking struct{ Levels, Modes json.RawMessage }
		if len(row.Thinking) > 0 && json.Unmarshal(row.Thinking, &thinking) == nil {
			if len(levels) == 0 {
				levels = catalogLevels(thinking.Levels)
			}
			levels = append(levels, catalogLevels(thinking.Modes)...)
		}
		r := gateway.NormalizeReasoning(levels, row.Default, row.Multi)
		readCatalogFeatures(item, &r)
		if r.Ultra != "" {
			switch row.Version {
			case "v1", "v2", "v3":
				r.MultiVersion = row.Version
			}
		}
		if len(r.Levels) > 0 || r.Persistent || len(r.Features) > 0 {
			results[name] = mergeCatalogEntry(results[name], r)
		}
	}
	return results
}

// A non-nil empty list is a successful negative result. Do not retry
// credentials or throttled endpoints through alternate paths.
func (s *Server) fetchCatalog(ctx context.Context, url, key, proxy string) ([]byte, int) {
	return s.fetchCatalogProtocol(ctx, url, key, proxy, "")
}

func (s *Server) fetchCatalogProtocol(ctx context.Context, url, key, proxy, proto string) ([]byte, int) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	resp, err := s.upstreamRequest(ctx, http.MethodGet, url, key, proto, proxy, nil)
	if err != nil {
		return nil, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, resp.StatusCode
	}
	const limit = 8 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(b) > limit {
		return nil, 0
	}
	return b, 200
}

func (s *Server) readLevels(ctx context.Context, base, key, proxy string, magpie bool, raw []byte, versioned bool) map[string]gateway.Reasoning {
	return s.readCatalogLevels(ctx, base, key, proxy, magpie, raw, versioned)
}

func (s *Server) readCatalogLevels(ctx context.Context, base, key, proxy string, magpie bool, raw []byte, versioned bool, protocols ...string) map[string]gateway.Reasoning {
	var rows map[string]gateway.Reasoning
	if raw == nil {
		b, status := s.fetchCatalog(ctx, base+"/models", key, proxy)
		if status != 200 && status != 400 && status != 404 {
			return nil
		}
		raw = b
	}
	codexIDs := make(map[string]bool)
	if raw != nil {
		rows = parseCatalogWithCodexIDs(raw, codexIDs)
		if rows == nil {
			return nil
		}
	}
	// On mixed relays consume explicit native declarations from the same
	// primary document. Do not issue additional requests or switch credentials.
	if rows != nil && len(protocols) > 0 {
		readInlineNative(raw, protocols, rows)
	}
	// The unversioned catalog can contain only a subset of the models.
	// Chat-only relays can expose exactly the same Codex catalog.
	for _, path := range []string{codexCatalogQuery, "/codex/models"} {
		if path == codexCatalogQuery && versioned {
			continue
		}
		if path == "/codex/models" && !magpie && len(codexIDs) == 0 {
			continue
		}
		b, status := s.fetchCatalog(ctx, base+path, key, proxy)
		if status == 400 || status == 404 || status == 405 {
			continue
		}
		if status != 200 {
			return nil // never replace a complete catalog with a partial refresh
		}
		var extra map[string]gateway.Reasoning
		if path == codexCatalogQuery {
			extra = parseCatalogWithCodexIDs(b, codexIDs)
		} else {
			extra = parseReasoningCatalog(b)
		}
		if extra != nil && path == codexCatalogQuery && len(protocols) > 0 {
			readInlineNative(b, protocols, extra)
		}
		if extra == nil {
			return nil
		}
		if rows == nil {
			rows = make(map[string]gateway.Reasoning)
		}
		for id, entry := range extra {
			if path == "/codex/models" && !strings.Contains(id, "/") && codexIDs["codex/"+id] {
				id = "codex/" + id
			}
			rows[id] = mergeCatalogEntry(rows[id], entry)
		}
	}
	return rows
}

// A pool rotates credentials after route selection. Manual and scheduled
// discovery both need the intersection of every key, including empty rows.
func intersectCatalog(common, rows map[string]gateway.Reasoning) {
	for id, other := range rows {
		if _, ok := common[id]; !ok && len(other.Levels) > 0 {
			common[id] = gateway.Reasoning{NoCommonLevels: true, PoolLevels: "incomplete"}
		}
	}
	for id, row := range common {
		other := rows[id]
		hadFixed := len(row.Levels) > 0 || len(other.Levels) > 0
		missing := (len(row.Levels) == 0 && !row.NoCommonLevels) || len(other.Levels) == 0
		row.Levels = slices.DeleteFunc(row.Levels, func(v string) bool { return !slices.Contains(other.Levels, v) })
		if hadFixed && len(row.Levels) == 0 {
			row.NoCommonLevels = true
			if missing || row.PoolLevels == "incomplete" {
				row.PoolLevels = "incomplete"
			} else {
				row.PoolLevels = "disjoint"
			}
		}
		if row.Default != other.Default {
			row.Default = ""
		}
		if row.MultiVersion != other.MultiVersion {
			row.MultiVersion = ""
		}
		if row.Ultra != other.Ultra || !slices.Contains(row.Levels, row.Ultra) {
			row.Ultra, row.MultiVersion = "", ""
		}
		row.Persistent = row.Persistent && other.Persistent
		row.Features = slices.DeleteFunc(row.Features, func(f string) bool { return !slices.Contains(other.Features, f) })
		old := row
		row.Native = nil
		row.Declarations = nil
		for _, p := range textProtocols {
			n := gateway.CommonNative(old.Declaration(p), other.Declaration(p))
			// No shared fallback needs masking when the pool has no levels.
			if n != nil && n.Scoped && len(row.Levels) == 0 && len(n.Levels) == 0 && !n.Thinking && len(n.Features) == 0 {
				continue
			}
			row.Declare(n)
		}
		if len(row.Levels) == 0 && !row.NoCommonLevels && !row.Persistent && len(row.Features) == 0 && len(row.Declarations) == 0 {
			delete(common, id)
		} else {
			common[id] = row
		}
	}
}

func (s *Server) poolCatalog(ctx context.Context, up *gateway.Upstream, first map[string]gateway.Reasoning) map[string]gateway.Reasoning {
	protocols := slices.Collect(maps.Keys(up.Protocols))
	proto := nativeCatalogProtocol(up.Type, protocols)
	common := first
	for i, key := range up.APIKeys {
		if i == 0 && first != nil {
			continue
		}
		var rows map[string]gateway.Reasoning
		if proto != "" {
			rows, _ = s.readNativeCatalog(ctx, up.BaseURL, key, up.ProxyURL, proto, nil, protocols...)
		} else {
			rows = s.readCatalogLevels(ctx, up.BaseURL, key, up.ProxyURL, up.ResponsesMode == "magpie", nil, false, protocols...)
		}
		if rows == nil {
			return nil
		}
		if i == 0 {
			common = rows
		} else {
			intersectCatalog(common, rows)
		}
	}
	return common
}

func (s *Server) refreshReasoning(ctx context.Context, up *gateway.Upstream) {
	ticket := s.gw.BeginCatalog(up, false)
	if ticket == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	s.gw.FinishCatalog(up, ticket, s.poolCatalog(ctx, up, nil))
}

// Run independently of inference, login and snapshot rebuilds. Never run
// provider activation checks, inference requests or custom task endpoints.
func (s *Server) StartReasoningRefresh(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			var wg sync.WaitGroup
			slots := make(chan struct{}, 3)
			for _, up := range s.gw.Snapshot().Accounts {
				// The next tick retries any deferred refreshes. Do not
				// publish failures or extend catalog lifetimes under load.
				if s.gw.Busy() {
					break
				}
				if !up.NeedsReasoningRefresh() || len(up.APIKeys) == 0 || !catalogProvider(up.Provider) {
					continue
				}
				select {
				case <-ctx.Done():
					return
				case slots <- struct{}{}:
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-slots }()
					s.refreshReasoning(ctx, up)
				}()
			}
			wg.Wait()
			select {
			case <-ctx.Done():
				return
			case <-s.reasoningWake:
			case <-ticker.C:
			}
		}
	}()
}
