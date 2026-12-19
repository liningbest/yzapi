package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
	"yzapi/internal/pricing"
	"yzapi/internal/settings"
)

// ---- configuration snapshots: routing config (accounts, mappings, model groups, their
// user-group bindings) plus every settings section, captured before each change so an
// operator can roll back a bad edit in one click. ----

const maxConfigSnapshots = 50

// configPayloadVersion 2: accounts carry their encrypted key (v1 lost it because
// Account.APIKeyEnc is json:"-"), prices are a complete set (an empty set is restored
// as empty), and the payload carries a checksum.
// v3 distinguishes an intentionally empty pool from a legacy omission.
const configPayloadVersion = 3

// snapshotAccount is the persisted form of an account: the public Account plus the
// encrypted key, which the public JSON shape deliberately omits. Never returned to the
// browser; getConfigSnapshot builds a summary instead.
type snapshotAccount struct {
	model.Account
	APIKeyEnc  string `json:"api_key_enc,omitempty"`
	APIKeysEnc string `json:"api_keys_enc,omitempty"`
}

type configPayload struct {
	Version     int                   `json:"version"`
	Accounts    []snapshotAccount     `json:"accounts"`
	ModelGroups []model.ModelGroup    `json:"model_groups"`
	GroupLinks  []userGroupModelGroup `json:"group_links"`
	Settings    map[string]string     `json:"settings"` // key -> raw JSON value
	Prices      *[]model.ModelPrice   `json:"prices"`   // nil only in v1 snapshots written before prices existed
	Meta        map[string]int        `json:"meta"`
	Checksum    string                `json:"checksum,omitempty"` // sha256 of the payload with Checksum empty
}

// sealPayload marshals the payload with its checksum filled in.
func sealPayload(p *configPayload) ([]byte, error) {
	p.Checksum = ""
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	p.Checksum = hex.EncodeToString(sum[:])
	return json.Marshal(p)
}

// openPayload parses a snapshot and verifies its checksum when it has one.
func openPayload(data []byte) (*configPayload, error) {
	var p configPayload
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	if p.Checksum != "" {
		want := p.Checksum
		p.Checksum = ""
		raw, err := json.Marshal(&p)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != want {
			// Old snapshots predate fields on accounts, mappings or prices.
			// sealPayload appends the checksum as the last property. Verify
			// those original bytes without injecting today's zero values.
			prefix, ok := bytes.CutSuffix(data, []byte(`,"checksum":"`+want+`"}`))
			if !ok || len(want) != sha256.Size*2 {
				return nil, errSnapshotCorrupt
			}
			h := sha256.New()
			h.Write(prefix)
			h.Write([]byte("}"))
			if hex.EncodeToString(h.Sum(nil)) != want {
				return nil, errSnapshotCorrupt
			}
		}
		p.Checksum = want
	}
	return &p, nil
}

type snapshotError string

func (e snapshotError) Error() string { return string(e) }

const errSnapshotCorrupt = snapshotError("snapshot checksum mismatch")

type userGroupModelGroup struct {
	UserGroupID  uint `json:"user_group_id"`
	ModelGroupID uint `json:"model_group_id"`
}

func (userGroupModelGroup) TableName() string { return "user_group_model_groups" }

// captureConfig serialises the current routing configuration and settings.
func (s *Server) captureConfig(tx *gorm.DB) ([]byte, error) {
	p := configPayload{Version: configPayloadVersion}
	var accounts []model.Account
	if err := tx.Preload("Mappings").Order("id").Find(&accounts).Error; err != nil {
		return nil, err
	}
	p.Accounts = make([]snapshotAccount, 0, len(accounts))
	for _, a := range accounts {
		p.Accounts = append(p.Accounts, snapshotAccount{Account: a, APIKeyEnc: a.APIKeyEnc, APIKeysEnc: a.APIKeysEnc})
	}
	if err := tx.Order("id").Find(&p.ModelGroups).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("user_group_model_groups").Find(&p.GroupLinks).Error; err != nil {
		return nil, err
	}
	var rows []model.Setting
	if err := tx.Find(&rows).Error; err != nil {
		return nil, err
	}
	p.Settings = map[string]string{}
	for _, r := range rows {
		switch r.Key {
		case "basic", "performance", "vector", "smart_route", "compliance", "elasticsearch", "pricing":
			p.Settings[r.Key] = r.Value
		}
	}
	prices := []model.ModelPrice{}
	if err := tx.Order("id").Find(&prices).Error; err != nil {
		return nil, err
	}
	p.Prices = &prices
	p.Meta = map[string]int{"accounts": len(p.Accounts), "model_groups": len(p.ModelGroups), "prices": len(prices)}
	return sealPayload(&p)
}

func (s *Server) insertSnapshot(actor, reason string) (uint, error) {
	data, err := s.captureConfig(s.db)
	if err != nil {
		return 0, err
	}
	snap := model.ConfigSnapshot{Actor: actor, Reason: reason, Data: model.JSON(data), CreatedAt: time.Now()}
	if err := s.db.Create(&snap).Error; err != nil {
		return 0, err
	}
	return snap.ID, nil
}

func (s *Server) trimSnapshots() {
	var ids []uint
	s.db.Model(&model.ConfigSnapshot{}).Order("id DESC").Offset(maxConfigSnapshots).Pluck("id", &ids)
	if len(ids) > 0 {
		s.db.Where("id IN ?", ids).Delete(&model.ConfigSnapshot{})
	}
}

// migrateConfigSnapshotSecrets re-encrypts any legacy plaintext Elasticsearch secrets
// stored inside historical config_snapshots rows and re-seals their checksums.
func migrateConfigSnapshotSecrets(db *gorm.DB, cipher *crypto.Cipher) error {
	if cipher == nil {
		return nil
	}
	var snaps []model.ConfigSnapshot
	if err := db.Order("id").Find(&snaps).Error; err != nil {
		return err
	}
	for _, snap := range snaps {
		p, err := openPayload([]byte(snap.Data))
		if err != nil {
			continue // leave corrupt snapshots untouched so restore continues to reject them
		}
		rawES, ok := p.Settings["elasticsearch"]
		if !ok || rawES == "" {
			continue
		}
		encES, changed, err := settings.EncryptElasticsearchJSON(rawES, cipher)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		p.Settings["elasticsearch"] = encES
		sealed, err := sealPayload(p)
		if err != nil {
			return err
		}
		if err := db.Model(&model.ConfigSnapshot{}).Where("id = ?", snap.ID).Update("data", model.JSON(sealed)).Error; err != nil {
			return err
		}
	}
	return nil
}

// snapshotConfig stores a snapshot and trims the history.
func (s *Server) snapshotConfig(actor, reason string) error {
	if _, err := s.insertSnapshot(actor, reason); err != nil {
		return err
	}
	s.trimSnapshots()
	return nil
}

// autoSnapshot is a middleware for mutating routing/settings endpoints: it captures the
// configuration before the handler runs. Read-only and probe endpoints are excluded.
// If the handler rejects the request with 4xx (no mutation occurred), the pre-taken
// snapshot is discarded without evicting older history.
func (s *Server) autoSnapshot() gin.HandlerFunc {
	skip := []string{"/test", "/discover", "/test-model", "/test-effort", "/test-capability", "/probe-history/", "/cache-check", "/reset-health", "/vector/test", "/elasticsearch/test", "/config/snapshots", "/prices/lookup", "/prices/import"}
	return func(c *gin.Context) {
		if c.Request.Method == "GET" {
			c.Next()
			return
		}
		p := c.Request.URL.Path
		for _, sfx := range skip {
			if strings.Contains(p, sfx) {
				c.Next()
				return
			}
		}
		snapID, err := s.insertSnapshot(cur(c).Username, c.Request.Method+" "+p)
		if err != nil {
			serverError(c, err)
			return
		}
		c.Next()
		status := c.Writer.Status()
		if status >= 400 && status < 500 {
			s.db.Delete(&model.ConfigSnapshot{}, snapID)
			return
		}
		s.trimSnapshots()
	}
}

func (s *Server) listConfigSnapshots(c *gin.Context) {
	var rows []model.ConfigSnapshot
	if err := s.db.Select("id", "actor", "reason", "created_at").Order("id DESC").Limit(maxConfigSnapshots).Find(&rows).Error; err != nil {
		serverError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		out = append(out, gin.H{"id": r.ID, "actor": r.Actor, "reason": r.Reason, "created_at": r.CreatedAt})
	}
	c.JSON(200, gin.H{"items": out, "total": len(out)})
}

func (s *Server) createConfigSnapshot(c *gin.Context) {
	var in struct {
		Reason string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&in)
	if strings.TrimSpace(in.Reason) == "" {
		in.Reason = "manual"
	}
	if err := s.snapshotConfig(cur(c).Username, strings.TrimSpace(in.Reason)); err != nil {
		serverError(c, err)
		return
	}
	c.JSON(200, gin.H{})
}

func (s *Server) getConfigSnapshot(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var snap model.ConfigSnapshot
	if err := s.db.First(&snap, id).Error; err != nil {
		notFound(c)
		return
	}
	p, err := openPayload([]byte(snap.Data))
	if err != nil {
		p = &configPayload{}
	}
	// Summary only; encrypted account keys and Elasticsearch secrets are never returned to the browser.
	accounts := make([]gin.H, 0, len(p.Accounts))
	for _, a := range p.Accounts {
		accounts = append(accounts, gin.H{"id": a.ID, "name": a.Name, "provider": a.Provider, "base_url": a.BaseURL, "enabled": a.Enabled, "mappings": len(a.Mappings), "priority": a.Priority, "weight": a.Weight})
	}
	groups := make([]gin.H, 0, len(p.ModelGroups))
	for _, g := range p.ModelGroups {
		groups = append(groups, gin.H{"id": g.ID, "name": g.Name, "type": g.Type, "models": g.Models})
	}
	safeSettings := maskSnapshotSettings(p.Settings)
	c.JSON(200, gin.H{"id": snap.ID, "actor": snap.Actor, "reason": snap.Reason, "created_at": snap.CreatedAt, "version": p.Version,
		"accounts": accounts, "model_groups": groups, "settings": safeSettings, "meta": p.Meta, "corrupt": err != nil})
}

func maskSnapshotSettings(raw map[string]string) map[string]string {
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if k == "elasticsearch" {
			var es settings.Elasticsearch
			if json.Unmarshal([]byte(v), &es) == nil {
				if es.APIKey != "" {
					es.APIKey = masked
				}
				if es.Password != "" {
					es.Password = masked
				}
				if b, err := json.Marshal(es); err == nil {
					out[k] = string(b)
					continue
				}
			}
		}
		out[k] = v
	}
	return out
}

// restoreConfigSnapshot replaces the live routing configuration and settings with the
// snapshot in one transaction (a fresh snapshot of the current state is taken first so
// the restore itself can be undone), then reloads settings, pricer and gateway.
func (s *Server) restoreConfigSnapshot(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var snap model.ConfigSnapshot
	if err := s.db.First(&snap, id).Error; err != nil {
		notFound(c)
		return
	}
	p, err := openPayload([]byte(snap.Data))
	if err != nil {
		fail(c, 409, "snapshot_corrupt", "快照校验失败，拒绝恢复："+err.Error())
		return
	}
	if err := s.snapshotConfig(cur(c).Username, "before restore of #"+strings.TrimSpace(c.Param("id"))); err != nil {
		serverError(c, err)
		return
	}
	var missingKeys, checkPools []string
	var priceRowsSkipped []string
	var priceRowsMerged int
	err = s.st.WithTx(func(tx *gorm.DB, _ settings.All) error {
		// Make the first operation a write. In SQLite WAL mode a writer
		// committing after a read would otherwise cause SQLITE_BUSY_SNAPSHOT
		// on promotion. The mapping delete rolls back with the whole restore.
		if err := tx.Exec("DELETE FROM model_mappings").Error; err != nil {
			return err
		}
		// v1 snapshots carry no keys: keep the key the same account (by id) has now, and
		// restore an account whose key is nowhere to be found disabled rather than with an
		// empty credential that would fail against the upstream.
		current := map[uint]model.Account{}
		var live []model.Account
		if err := tx.Select("id", "provider", "base_url", "proxy_url", "api_key_enc", "api_keys_enc").Find(&live).Error; err != nil {
			return err
		}
		for _, a := range live {
			current[a.ID] = a
		}
		for _, stmt := range []string{"DELETE FROM accounts", "DELETE FROM user_group_model_groups", "DELETE FROM model_groups"} {
			if err := tx.Exec(stmt).Error; err != nil {
				return err
			}
		}
		for i := range p.ModelGroups {
			g := p.ModelGroups[i]
			if err := tx.Create(&g).Error; err != nil {
				return err
			}
		}
		for i := range p.Accounts {
			a := p.Accounts[i].Account
			a.APIKeyEnc = p.Accounts[i].APIKeyEnc
			a.APIKeysEnc = p.Accounts[i].APIKeysEnc
			// A legacy payload omitted all additional credentials. Only borrow
			// existing keys for the same connection, never for a changed destination.
			live, exists := current[a.ID]
			same := exists && live.Provider == a.Provider && live.BaseURL == a.BaseURL && live.ProxyURL == a.ProxyURL
			if p.Version < 3 {
				if same {
					a.APIKeysEnc = live.APIKeysEnc
				}
				checkPools = append(checkPools, a.Name)
			}
			if a.APIKeyEnc == "" {
				if k := live.APIKeyEnc; same && k != "" {
					a.APIKeyEnc = k
				} else {
					a.Enabled = false
					a.Note = strings.TrimSpace("[恢复时密钥缺失，请重新填写] " + a.Note)
					missingKeys = append(missingKeys, a.Name)
				}
			}
			maps := a.Mappings
			a.Mappings = nil
			disabled := !a.Enabled
			if err := tx.Create(&a).Error; err != nil {
				return err
			}
			if disabled { // gorm's default:true tag turns a false Enabled into true on Create
				if err := tx.Model(&model.Account{}).Where("id = ?", a.ID).Update("enabled", false).Error; err != nil {
					return err
				}
			}
			for j := range maps {
				m := maps[j]
				m.AccountID = a.ID
				if err := tx.Create(&m).Error; err != nil {
					return err
				}
			}
		}
		var liveGroupIDs []uint
		if err := tx.Model(&model.UserGroup{}).Pluck("id", &liveGroupIDs).Error; err != nil {
			return err
		}
		validGroup := make(map[uint]bool, len(liveGroupIDs))
		for _, gid := range liveGroupIDs {
			validGroup[gid] = true
		}
		for _, l := range p.GroupLinks {
			if !validGroup[l.UserGroupID] {
				continue
			}
			if err := tx.Exec("INSERT INTO user_group_model_groups (user_group_id, model_group_id) VALUES (?, ?)", l.UserGroupID, l.ModelGroupID).Error; err != nil {
				return err
			}
		}
		// The price table is restored as a whole set, an empty set included; only a v1
		// snapshot written before the table existed (field absent) leaves it untouched.
		if p.Prices != nil {
			if err := tx.Exec("DELETE FROM model_prices").Error; err != nil {
				return err
			}
			// A snapshot written before the unique (provider, pattern) key existed may
			// hold rows that only differ in case, or rows the current validation rejects:
			// normalise and de-duplicate exactly like the upgrade migration does, and
			// report what was dropped instead of restoring a table that breaks the key.
			rows, skipped, merged := pricing.NormalizeRows(*p.Prices)
			priceRowsSkipped, priceRowsMerged = skipped, merged
			for i := range rows {
				pr := rows[i]
				disabled := !pr.Enabled // read before Create: gorm writes the default:true back into the struct
				if err := tx.Create(&pr).Error; err != nil {
					return err
				}
				if disabled {
					if err := tx.Model(&model.ModelPrice{}).Where("id = ?", pr.ID).Update("enabled", false).Error; err != nil {
						return err
					}
				}
			}
		}
		// Rows were inserted with their original ids; on Postgres the serial sequences do
		// not follow explicit ids, so move them past the highest id in use.
		if tx.Dialector.Name() == "postgres" {
			for _, table := range []string{"accounts", "model_mappings", "model_groups", "model_prices"} {
				if err := tx.Exec("SELECT setval(pg_get_serial_sequence('" + table + "', 'id'), COALESCE((SELECT MAX(id) FROM " + table + "), 0) + 1, false)").Error; err != nil {
					return err
				}
			}
		}
		// Sections absent from the snapshot were at their defaults back then: drop the row.
		for _, k := range []string{"basic", "performance", "vector", "smart_route", "compliance", "elasticsearch", "pricing"} {
			v, ok := p.Settings[k]
			if !ok {
				if err := tx.Where("key = ?", k).Delete(&model.Setting{}).Error; err != nil {
					return err
				}
				continue
			}
			if k == "elasticsearch" && s.cipher != nil {
				encVal, _, merr := settings.EncryptElasticsearchJSON(v, s.cipher)
				if merr != nil {
					return merr
				}
				v = encVal
			}
			if err := tx.Save(&model.Setting{Key: k, Value: v, UpdatedAt: time.Now()}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		serverError(c, err)
		return
	}
	if len(missingKeys) > 0 {
		slog.Warn("config restore: accounts restored disabled because the snapshot carries no key", "snapshot", snap.ID, "accounts", missingKeys)
	}
	if len(priceRowsSkipped) > 0 || priceRowsMerged > 0 {
		slog.Warn("config restore: price rows normalised for the unique key", "snapshot", snap.ID, "skipped", priceRowsSkipped, "merged", priceRowsMerged)
	}
	out := gin.H{"restored": snap.ID, "missing_keys": missingKeys, "legacy_key_pools": checkPools, "price_rows_skipped": priceRowsSkipped, "price_rows_merged": priceRowsMerged}
	// The database now holds the restored configuration. Every runtime copy is
	// refreshed (one failure never skips the others) and every failure is reported in
	// one 503 that still carries the restore report.
	if failed := s.refreshRuntimes("prices", "gateway", "vector"); len(failed) > 0 {
		reloadFailed(c, failed, out)
		return
	}
	c.JSON(200, out)
}
