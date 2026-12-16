package api

import (
	"math"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/gateway"
	"yzapi/internal/model"
)

type userGroupIn struct {
	Name              string `json:"name"`
	MaxConcurrency    int    `json:"max_concurrency"`
	KeyMaxConcurrency int    `json:"key_max_concurrency"`
	TokenQuota        int64  `json:"token_quota"`
	TokensPerMinute   int64  `json:"tokens_per_minute"`
	RequestsPerMinute int    `json:"requests_per_minute"`
	ModelGroupIDs     []uint `json:"model_group_ids"`
	Enabled           *bool  `json:"enabled"`
	Note              string `json:"note"`
	// BillingFactor: price coefficient 0.01-100 (omitted = 1 on create, unchanged on update).
	BillingFactor *float64 `json:"billing_factor"`
	// MoneyQuota: monthly billed-amount cap in the display currency (omitted = unchanged / none).
	MoneyQuota            *float64 `json:"money_quota"`
	AllowCodexPersistent  *bool    `json:"allow_codex_persistent"`
	AllowPersistent       *bool    `json:"allow_persistent"`
	PersistentMaxTokens   *int     `json:"persistent_max_tokens"`
	MaxReasoningEffort    *string  `json:"max_reasoning_effort"`
	ReasoningEffortAction *string  `json:"reasoning_effort_action"`
}

const (
	minBillingFactor = 0.01
	maxBillingFactor = 100
	maxMoneyQuota    = 1e9
)

// roundFactor keeps 4 decimals.
func roundFactor(f float64) float64 { return math.Round(f*1e4) / 1e4 }

// checkFactor validates a coefficient; allowZero lets a user inherit the group's.
func checkFactor(f *float64, allowZero bool) string {
	if f == nil {
		return ""
	}
	*f = roundFactor(*f)
	if allowZero && *f == 0 {
		return ""
	}
	if math.IsNaN(*f) || *f < minBillingFactor || *f > maxBillingFactor {
		return "价格系数范围 0.01 - 100"
	}
	return ""
}

func checkMoneyQuota(v *float64) string {
	if v != nil && (math.IsNaN(*v) || *v < 0 || *v > maxMoneyQuota) {
		return "金额额度不能为负数且不超过 10 亿"
	}
	return ""
}

func (s *Server) userGroupView(g *model.UserGroup, members int64) gin.H {
	mu := s.gw.GroupMonth(g.ID)
	ids := make([]uint, 0, len(g.ModelGroups))
	mgs := make([]gin.H, 0, len(g.ModelGroups))
	for _, mg := range g.ModelGroups {
		ids = append(ids, mg.ID)
		mgs = append(mgs, gin.H{"id": mg.ID, "name": mg.Name, "type": mg.Type, "models": mg.Models})
	}
	return gin.H{"id": g.ID, "name": g.Name, "max_concurrency": g.MaxConcurrency, "key_max_concurrency": g.KeyMaxConcurrency,
		"token_quota": g.TokenQuota, "tokens_per_minute": g.TokensPerMinute, "requests_per_minute": g.RequestsPerMinute,
		"is_default": g.IsDefault, "enabled": g.Enabled, "note": g.Note,
		"billing_factor": gateway.NormalizeFactor(g.BillingFactor), "money_quota": s.quotaOut(g.MoneyQuotaMicros),
		"money_used_month":       s.costOut(mu.BillMicros),
		"allow_codex_persistent": g.AllowCodexPersistent, "allow_persistent": g.AllowPersistent, "persistent_max_tokens": g.PersistentMaxTokens, "max_reasoning_effort": g.MaxReasoningEffort, "reasoning_effort_action": g.ReasoningEffortAction,
		"model_group_ids": ids, "model_groups": mgs, "members_count": members, "tokens_used_month": mu.Tokens,
		"created_at": g.CreatedAt, "updated_at": g.UpdatedAt}
}

func (s *Server) memberCounts() map[uint]int64 {
	type row struct {
		GroupID uint
		N       int64
	}
	var rows []row
	s.db.Model(&model.User{}).Select("group_id, COUNT(*) AS n").Group("group_id").Scan(&rows)
	m := map[uint]int64{}
	for _, r := range rows {
		m[r.GroupID] = r.N
	}
	return m
}

func (s *Server) listUserGroups(c *gin.Context) {
	q := s.db.Model(&model.UserGroup{}).Preload("ModelGroups")
	if v := strings.TrimSpace(c.Query("q")); v != "" {
		q = q.Where("name LIKE ? ESCAPE '\\'", likeEscape(v))
	}
	var rows []model.UserGroup
	if err := q.Order("is_default DESC, id ASC").Find(&rows).Error; err != nil {
		serverError(c, err)
		return
	}
	mc := s.memberCounts()
	out := make([]gin.H, 0, len(rows))
	for i := range rows {
		out = append(out, s.userGroupView(&rows[i], mc[rows[i].ID]))
	}
	listResp(c, out, int64(len(out)))
}

func (s *Server) getUserGroup(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var g model.UserGroup
	if err := s.db.Preload("ModelGroups").First(&g, id).Error; err != nil {
		notFound(c)
		return
	}
	c.JSON(200, s.userGroupView(&g, s.memberCounts()[g.ID]))
}

func validateUserGroup(in *userGroupIn) string {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 64 {
		return "名称不能为空且不超过 64 字符"
	}
	if in.MaxConcurrency < 0 || in.MaxConcurrency > 100000 || in.KeyMaxConcurrency < 0 || in.KeyMaxConcurrency > 100000 {
		return "并发范围 0-100000"
	}
	if in.TokensPerMinute < 0 || in.RequestsPerMinute < 0 {
		return "每分钟限速不能为负数"
	}
	if in.TokenQuota < 0 {
		return "Token 配额不能为负数"
	}
	if msg := checkFactor(in.BillingFactor, false); msg != "" {
		return msg
	}
	if msg := checkMoneyQuota(in.MoneyQuota); msg != "" {
		return msg
	}
	if in.PersistentMaxTokens != nil && (*in.PersistentMaxTokens < 0 || *in.PersistentMaxTokens > 128000) {
		return "持续推理输出上限须在 0–128000 之间"
	}
	if in.MaxReasoningEffort != nil && !gateway.ValidReasoningEffort(*in.MaxReasoningEffort) {
		return "推理强度上限必须为 low / medium / high / xhigh / max 或留空"
	}
	if in.ReasoningEffortAction != nil {
		a := strings.ToLower(strings.TrimSpace(*in.ReasoningEffortAction))
		if a != "" && a != "downgrade" && a != "reject" {
			return "推理强度超限动作必须为 downgrade 或 reject"
		}
		*in.ReasoningEffortAction = a
	}
	if len(in.ModelGroupIDs) > 100 {
		return "最多授权 100 个模型组"
	}
	if len(in.Note) > 255 {
		return "备注不能超过 255 字符"
	}
	return ""
}

func (s *Server) loadModelGroups(ids []uint) ([]model.ModelGroup, string) {
	if len(ids) == 0 {
		return nil, ""
	}
	var mgs []model.ModelGroup
	if err := s.db.Where("id IN ?", ids).Find(&mgs).Error; err != nil {
		return nil, err.Error()
	}
	if len(mgs) != len(dedupe(ids)) {
		return nil, "部分模型组不存在"
	}
	return mgs, ""
}

func dedupe(ids []uint) []uint {
	seen := map[uint]bool{}
	var out []uint
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (s *Server) createUserGroup(c *gin.Context) {
	var in userGroupIn
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if msg := validateUserGroup(&in); msg != "" {
		badRequest(c, msg)
		return
	}
	mgs, msg := s.loadModelGroups(in.ModelGroupIDs)
	if msg != "" {
		badRequest(c, msg)
		return
	}
	g := model.UserGroup{Name: in.Name, MaxConcurrency: in.MaxConcurrency, KeyMaxConcurrency: in.KeyMaxConcurrency,
		TokenQuota: in.TokenQuota, TokensPerMinute: in.TokensPerMinute, RequestsPerMinute: in.RequestsPerMinute,
		Enabled: in.Enabled == nil || *in.Enabled, Note: in.Note, ModelGroups: mgs, BillingFactor: 1}
	if in.BillingFactor != nil {
		g.BillingFactor = *in.BillingFactor
	}
	if in.MoneyQuota != nil {
		g.MoneyQuotaMicros = s.pricer.FromDisplay(*in.MoneyQuota)
	}
	if in.AllowCodexPersistent != nil {
		g.AllowCodexPersistent = *in.AllowCodexPersistent
	}
	if in.AllowPersistent != nil {
		g.AllowPersistent = *in.AllowPersistent
	}
	if in.PersistentMaxTokens != nil {
		g.PersistentMaxTokens = *in.PersistentMaxTokens
	}
	if in.MaxReasoningEffort != nil {
		g.MaxReasoningEffort = strings.ToLower(strings.TrimSpace(*in.MaxReasoningEffort))
	}
	if in.ReasoningEffortAction != nil {
		g.ReasoningEffortAction = *in.ReasoningEffortAction
	}
	disabled := !g.Enabled // decided before Create: gorm writes default:true back into the struct
	if err := createWithEnabled(s.db, &g, disabled); err != nil {
		conflictOrServerError(c, err, "用户组名称已存在")
		return
	}
	g.Enabled = !disabled
	if !s.reloadRuntimesFor(c, gin.H{"id": g.ID}, "gateway") {
		return
	}
	s.db.Preload("ModelGroups").First(&g, g.ID)
	c.JSON(200, s.userGroupView(&g, 0))
}

func (s *Server) updateUserGroup(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var g model.UserGroup
	if err := s.db.First(&g, id).Error; err != nil {
		notFound(c)
		return
	}
	var in userGroupIn
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if msg := validateUserGroup(&in); msg != "" {
		badRequest(c, msg)
		return
	}
	mgs, msg := s.loadModelGroups(in.ModelGroupIDs)
	if msg != "" {
		badRequest(c, msg)
		return
	}
	if g.IsDefault && in.Enabled != nil && !*in.Enabled {
		fail(c, 409, "is_default", "默认用户组不能禁用")
		return
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		upd := map[string]any{"name": in.Name, "max_concurrency": in.MaxConcurrency, "key_max_concurrency": in.KeyMaxConcurrency,
			"token_quota": in.TokenQuota, "tokens_per_minute": in.TokensPerMinute, "requests_per_minute": in.RequestsPerMinute, "note": in.Note}
		if in.Enabled != nil {
			upd["enabled"] = *in.Enabled
		}
		if in.BillingFactor != nil {
			upd["billing_factor"] = *in.BillingFactor
		}
		if in.MoneyQuota != nil {
			upd["money_quota_micros"] = s.pricer.FromDisplay(*in.MoneyQuota)
		}
		if in.AllowCodexPersistent != nil {
			upd["allow_codex_persistent"] = *in.AllowCodexPersistent
		}
		if in.AllowPersistent != nil {
			upd["allow_persistent"] = *in.AllowPersistent
		}
		if in.PersistentMaxTokens != nil {
			upd["persistent_max_tokens"] = *in.PersistentMaxTokens
		}
		if in.MaxReasoningEffort != nil {
			upd["max_reasoning_effort"] = strings.ToLower(strings.TrimSpace(*in.MaxReasoningEffort))
		}
		if in.ReasoningEffortAction != nil {
			upd["reasoning_effort_action"] = *in.ReasoningEffortAction
		}
		if err := tx.Model(&g).Updates(upd).Error; err != nil {
			return err
		}
		if mgs == nil {
			mgs = []model.ModelGroup{}
		}
		return tx.Model(&g).Association("ModelGroups").Replace(mgs)
	})
	if err != nil {
		if uniqueViolation(err) {
			fail(c, 409, "duplicate", "用户组名称已存在")
			return
		}
		serverError(c, err)
		return
	}
	if !s.reloadRuntimes(c, "gateway") {
		return
	}
	s.db.Preload("ModelGroups").First(&g, id)
	c.JSON(200, s.userGroupView(&g, s.memberCounts()[g.ID]))
}

func (s *Server) deleteUserGroup(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var g model.UserGroup
	if err := s.db.First(&g, id).Error; err != nil {
		notFound(c)
		return
	}
	if g.IsDefault {
		fail(c, 409, "is_default", "默认用户组不能删除")
		return
	}
	if s.memberCounts()[g.ID] > 0 {
		fail(c, 409, "has_members", "该用户组仍有成员，请先迁移成员")
		return
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&g).Association("ModelGroups").Clear(); err != nil {
			return err
		}
		return tx.Delete(&g).Error
	})
	if err != nil {
		serverError(c, err)
		return
	}
	if !s.reloadRuntimes(c, "gateway") {
		return
	}
	c.JSON(200, gin.H{})
}

func (s *Server) setUserGroupEnabled(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	var g model.UserGroup
	if err := s.db.First(&g, id).Error; err != nil {
		notFound(c)
		return
	}
	if g.IsDefault && !in.Enabled {
		fail(c, 409, "is_default", "默认用户组不能禁用")
		return
	}
	if err := s.db.Model(&g).Update("enabled", in.Enabled).Error; err != nil {
		serverError(c, err)
		return
	}
	if !s.reloadRuntimes(c, "gateway") {
		return
	}
	c.JSON(200, gin.H{"enabled": in.Enabled})
}
