package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

func historyIdentity(a *model.Account, m *model.ModelMapping) string {
	return gateway.CatalogIdentity(a) + "|" + m.UpstreamModel
}

// Legacy quick checks specify the upstream name only. Never attach their
// history to a guessed mapping or credential when there are aliases.
func (s *Server) saveQuickProbe(a *model.Account, p *capabilityProbe, r capabilityResult) {
	if a.ID == 0 || len(a.Mappings) == 0 {
		return
	}
	var target *model.ModelMapping
	for i := range a.Mappings {
		m := &a.Mappings[i]
		actual := m.UpstreamModel
		if actual == "" {
			actual = m.RequestModel
		}
		if actual == p.name {
			if target != nil {
				return
			}
			target = m
		}
	}
	if target == nil {
		return
	}
	keys, err := s.capabilityKeys(a)
	if err != nil {
		return
	}
	for i, key := range keys {
		if key == p.key {
			s.saveProbe(a, target, p.kind, i, r, p.pending)
			return
		}
	}
}

func (s *Server) saveProbe(a *model.Account, m *model.ModelMapping, kind string, index int, r capabilityResult, paths []string) {
	r.Proof = ""
	raw, _ := json.Marshal(r)
	row := model.ProbeHistory{AccountID: a.ID, Mapping: m.RequestModel, Identity: historyIdentity(a, m), Kind: kind, KeyIndex: index, Evidence: string(raw)}
	if len(paths) > 0 {
		data, _ := json.Marshal(paths)
		enc, err := s.cipher.Encrypt(string(data))
		if err == nil {
			row.Pending = enc
		} else {
			slog.Warn("probe cleanup target unavailable", "account", a.ID)
		}
	}
	if err := s.db.Create(&row).Error; err != nil {
		slog.Warn("probe history unavailable", "account", a.ID)
		return
	}
	s.db.Where("account_id = ? AND NOT EXISTS (SELECT 1 FROM accounts WHERE id = ?)", a.ID, a.ID).Delete(&model.ProbeHistory{})
	s.db.Where("created_at < ?", time.Now().Add(-30*24*time.Hour)).Delete(&model.ProbeHistory{})
}

func (s *Server) historyTarget(c *gin.Context) (*model.Account, *model.ModelMapping) {
	id, ok := idParam(c)
	if !ok {
		return nil, nil
	}
	mid, _ := strconv.ParseUint(c.Query("mapping_id"), 10, 64)
	var m model.ModelMapping
	var a model.Account
	if mid == 0 || s.db.Where("account_id = ?", id).First(&m, mid).Error != nil || s.db.First(&a, id).Error != nil {
		capabilityError(c, staleProbe)
		return nil, nil
	}
	return &a, &m
}
func (s *Server) probeHistory(c *gin.Context) {
	a, m := s.historyTarget(c)
	if a == nil {
		return
	}
	var rows []model.ProbeHistory
	if e := s.db.Where("account_id = ? AND mapping = ? AND created_at >= ?", a.ID, m.RequestModel, time.Now().Add(-30*24*time.Hour)).Order("id desc").Limit(200).Find(&rows).Error; e != nil {
		serverError(c, e)
		return
	}
	type entry struct {
		model.ProbeHistory
		Result capabilityResult `json:"result"`
		Retry  bool             `json:"retry"`
		Stale  bool             `json:"stale"`
	}
	data := []entry{}
	for _, row := range rows {
		old := row.Identity != historyIdentity(a, m)
		v := entry{ProbeHistory: row, Retry: cur(c).Role == model.RoleAdmin && !old && row.Pending != "" && row.Attempts < 5, Stale: old}
		if json.Unmarshal([]byte(row.Evidence), &v.Result) == nil {
			if row.Pending == "" && row.Attempts > 0 {
				v.Result.CleanupFailed = false
			}
			data = append(data, v)
		}
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(200, data)
}

var cleanupLocks sync.Map

func (s *Server) retryCleanup(c *gin.Context) {
	if !s.admitProbe(c) {
		return
	}
	defer s.releaseProbe()
	a, m := s.historyTarget(c)
	if a == nil {
		return
	}
	id, _ := strconv.ParseUint(c.Param("probe"), 10, 64)
	if _, busy := cleanupLocks.LoadOrStore(id, true); busy {
		capabilityError(c, staleProbe)
		return
	}
	defer cleanupLocks.Delete(id)
	var row model.ProbeHistory
	if id == 0 || s.db.Where("account_id = ? AND mapping = ? AND identity = ? AND attempts < 5 AND pending <> '' AND created_at >= ?", a.ID, m.RequestModel, historyIdentity(a, m), time.Now().Add(-30*24*time.Hour)).First(&row, id).Error != nil {
		capabilityError(c, staleProbe)
		return
	}
	keys, e := s.capabilityKeys(a)
	if e != nil || row.KeyIndex < 0 || row.KeyIndex >= len(keys) {
		capabilityError(c, staleProbe)
		return
	}
	text, e := s.cipher.Decrypt(row.Pending)
	var paths []string
	if e != nil || json.Unmarshal([]byte(text), &paths) != nil || len(paths) == 0 {
		capabilityError(c, staleProbe)
		return
	}
	if s.db.Model(&row).Where("attempts = ? AND pending = ?", row.Attempts, row.Pending).Update("attempts", row.Attempts+1).RowsAffected != 1 {
		capabilityError(c, staleProbe)
		return
	}
	p := capabilityProbe{s: s, ctx: context.Background(), base: strings.TrimRight(a.BaseURL, "/"), proxy: a.ProxyURL, key: keys[row.KeyIndex]}
	for _, target := range paths {
		method, path, _ := strings.Cut(target, " ")
		parts := strings.Split(path, "/")
		if len(parts) < 3 || !gateway.ValidFileID(parts[2]) || parts[0] != "" || !(method == http.MethodDelete && len(parts) == 3 && (parts[1] == "responses" || parts[1] == "files") || method == "POST" && len(parts) == 4 && parts[1] == "responses" && parts[3] == "cancel") {
			capabilityError(c, staleProbe)
			return
		}
		p.cleanup(method, path)
	}
	pending := ""
	if len(p.pending) > 0 {
		raw, _ := json.Marshal(p.pending)
		pending, e = s.cipher.Encrypt(string(raw))
		if e != nil {
			serverError(c, e)
			return
		}
	}
	if s.db.Model(&row).Where("pending = ?", row.Pending).Update("pending", pending).RowsAffected != 1 {
		capabilityError(c, staleProbe)
		return
	}
	c.JSON(200, gin.H{"ok": pending == "", "steps": p.steps})
}
