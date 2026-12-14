package api

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/crypto"
	"yzapi/internal/model"
)

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{2,63}$`)

func (s *Server) adminCount(tx *gorm.DB) int64 {
	var n int64
	tx.Model(&model.User{}).Where("role = ? AND enabled = ?", model.RoleAdmin, true).Count(&n)
	return n
}

var (
	errLastAdmin   = errors.New("last admin")
	errEmailExists = errors.New("email exists")
)

// guardedAdminWrite runs fn in a transaction while holding adminMu. fn re-checks the
// admin count on the transaction and returns errLastAdmin to refuse. Single-process
// guarantee; multi-instance deployments need a database-level lock here.
func (s *Server) guardedAdminWrite(c *gin.Context, fn func(tx *gorm.DB) error) bool {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	err := s.db.Transaction(fn)
	if errors.Is(err, errLastAdmin) {
		fail(c, 409, "last_admin", "系统至少需要保留一名管理员")
		return false
	}
	if errors.Is(err, errEmailExists) || uniqueViolation(err) {
		fail(c, 409, "email_exists", "该邮箱已被其他用户使用")
		return false
	}
	if err != nil {
		serverError(c, err)
		return false
	}
	return true
}

// wouldRemoveLastAdmin reports whether disabling / demoting / deleting u leaves no
// enabled administrator. Must be evaluated inside guardedAdminWrite on a user row
// re-read inside that transaction (see freshUser): the role read before the lock may
// be stale.
func (s *Server) wouldRemoveLastAdmin(tx *gorm.DB, u *model.User) bool {
	return u.Role == model.RoleAdmin && u.Enabled && s.adminCount(tx) <= 1
}

// freshUser reloads the user inside the guarded transaction so the decision uses the
// role / enabled state current at write time, not the snapshot taken before the lock.
func freshUser(tx *gorm.DB, id uint) (*model.User, error) {
	var u model.User
	if err := tx.First(&u, id).Error; err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Server) listUsers(c *gin.Context) {
	pg := paging(c)
	q := s.db.Model(&model.User{}).Preload("Group")
	if v := c.Query("role"); v != "" {
		q = q.Where("role = ?", v)
	}
	if v := queryUint(c, "group_id"); v > 0 {
		q = q.Where("group_id = ?", v)
	}
	if v, ok := queryBool(c, "enabled"); ok {
		q = q.Where("enabled = ?", v)
	}
	if v := strings.TrimSpace(c.Query("q")); v != "" {
		q = q.Where("username LIKE ? ESCAPE '\\' OR note LIKE ? ESCAPE '\\'", likeEscape(v), likeEscape(v))
	}
	var total int64
	q.Count(&total)
	var rows []model.User
	if err := q.Order("id ASC").Offset(pg.Offset).Limit(pg.Size).Find(&rows).Error; err != nil {
		serverError(c, err)
		return
	}
	// key counts
	type kc struct {
		UserID uint
		N      int64
	}
	var counts []kc
	ids := make([]uint, 0, len(rows))
	for _, u := range rows {
		ids = append(ids, u.ID)
	}
	if len(ids) > 0 {
		s.db.Model(&model.APIKey{}).Select("user_id, COUNT(*) AS n").Where("user_id IN ?", ids).Group("user_id").Scan(&counts)
	}
	cm := map[uint]int64{}
	for _, k := range counts {
		cm[k.UserID] = k.N
	}
	admins := s.adminCount(s.db)
	out := make([]gin.H, 0, len(rows))
	for i := range rows {
		v := s.adminUserView(&rows[i])
		v["api_keys_count"] = cm[rows[i].ID]
		v["is_last_admin"] = rows[i].Role == model.RoleAdmin && rows[i].Enabled && admins <= 1
		out = append(out, v)
	}
	listResp(c, out, total)
}

func (s *Server) getUser(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var u model.User
	if err := s.db.Preload("Group").First(&u, id).Error; err != nil {
		notFound(c)
		return
	}
	c.JSON(200, s.adminUserView(&u))
}

func (s *Server) resolveGroup(id uint) (uint, string) {
	if id == 0 {
		var g model.UserGroup
		if err := s.db.Where("is_default = ?", true).First(&g).Error; err != nil {
			return 0, "默认用户组不存在"
		}
		return g.ID, ""
	}
	var g model.UserGroup
	if err := s.db.First(&g, id).Error; err != nil {
		return 0, "用户组不存在"
	}
	if !g.Enabled {
		return 0, "用户组已禁用"
	}
	return g.ID, ""
}

func (s *Server) createUser(c *gin.Context) {
	var in struct {
		Username  string     `json:"username"`
		Email     string     `json:"email"`
		Password  string     `json:"password"`
		GroupID   uint       `json:"group_id"`
		Role      string     `json:"role"`
		Note      string     `json:"note"`
		ExpiresAt *time.Time `json:"expires_at"`
		userBillingIn
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	in.Username = strings.TrimSpace(in.Username)
	if !usernameRe.MatchString(in.Username) {
		badRequest(c, "用户名需为 3-64 位 ASCII 字符，以字母或数字开头，仅允许字母、数字、点、下划线和连字符")
		return
	}
	if msg := validPassword(in.Password); msg != "" {
		badRequest(c, msg)
		return
	}
	if in.Role == "" {
		in.Role = model.RoleUser
	}
	if in.Role != model.RoleUser && in.Role != model.RoleAdmin && in.Role != model.RoleReadOnlyAdmin {
		badRequest(c, "角色无效")
		return
	}
	gid, msg := s.resolveGroup(in.GroupID)
	if msg != "" {
		badRequest(c, msg)
		return
	}
	if msg := in.check(); msg != "" {
		badRequest(c, msg)
		return
	}
	h, err := crypto.HashPassword(in.Password)
	if err != nil {
		serverError(c, err)
		return
	}
	rawEmail := strings.TrimSpace(in.Email)
	canon := canonicalEmail(rawEmail)
	if canon != "" {
		if taken, err := s.isCanonicalEmailTaken(s.db, canon, 0); err != nil {
			serverError(c, err)
			return
		} else if taken {
			fail(c, 409, "email_exists", "该邮箱已被其他用户使用")
			return
		}
	}
	u := model.User{Username: in.Username, Email: rawEmail, CanonicalEmail: canon, PasswordHash: h, Role: in.Role, GroupID: gid, Enabled: true, MustChangePassword: true, Note: in.Note, ExpiresAt: in.ExpiresAt}
	in.apply(s, func(col string, v any) {
		switch col {
		case "billing_factor":
			u.BillingFactor = v.(float64)
		case "token_quota":
			u.TokenQuota = v.(int64)
		case "money_quota_micros":
			u.MoneyQuotaMicros = v.(int64)
		}
	})
	if err := s.db.Create(&u).Error; err != nil {
		if uniqueViolation(err) {
			s.respondUserUniqueConflict(c, canon, 0, "该邮箱已被其他用户使用")
			return
		}
		serverError(c, err)
		return
	}
	s.db.Preload("Group").First(&u, u.ID)
	c.JSON(200, s.adminUserView(&u))
}

func (s *Server) updateUser(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var u model.User
	if err := s.db.First(&u, id).Error; err != nil {
		notFound(c)
		return
	}
	var in struct {
		Email        *string    `json:"email"`
		GroupID      *uint      `json:"group_id"`
		Role         *string    `json:"role"`
		Note         *string    `json:"note"`
		ExpiresAt    *time.Time `json:"expires_at"`
		ClearExpires bool       `json:"clear_expires_at"`
		userBillingIn
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if msg := in.check(); msg != "" {
		badRequest(c, msg)
		return
	}
	upd := map[string]any{}
	in.apply(s, func(col string, v any) { upd[col] = v })
	if in.GroupID != nil {
		gid, msg := s.resolveGroup(*in.GroupID)
		if msg != "" {
			badRequest(c, msg)
			return
		}
		upd["group_id"] = gid
	}
	if in.Role != nil {
		if *in.Role != model.RoleUser && *in.Role != model.RoleAdmin && *in.Role != model.RoleReadOnlyAdmin {
			badRequest(c, "角色无效")
			return
		}
		upd["role"] = *in.Role
	}
	if in.Email != nil {
		rawEmail := strings.TrimSpace(*in.Email)
		upd["email"] = rawEmail
		upd["canonical_email"] = canonicalEmail(rawEmail)
	}
	if in.ClearExpires {
		upd["expires_at"] = nil
	} else if in.ExpiresAt != nil {
		upd["expires_at"] = *in.ExpiresAt
	}
	if in.Note != nil {
		upd["note"] = *in.Note
	}
	if len(upd) > 0 {
		demote := in.Role != nil && *in.Role != model.RoleAdmin
		ok := s.guardedAdminWrite(c, func(tx *gorm.DB) error {
			cur, err := freshUser(tx, u.ID)
			if err != nil {
				return err
			}
			if demote && s.wouldRemoveLastAdmin(tx, cur) {
				return errLastAdmin
			}
			if in.Email != nil {
				if canon, _ := upd["canonical_email"].(string); canon != "" {
					taken, err := s.isCanonicalEmailTaken(tx, canon, cur.ID)
					if err != nil {
						return err
					}
					if taken {
						return errEmailExists
					}
				}
			}
			if in.Role != nil && *in.Role != cur.Role {
				upd["session_version"] = gorm.Expr("session_version + 1")
			} else {
				delete(upd, "session_version")
			}
			return tx.Model(cur).Updates(upd).Error
		})
		if !ok {
			return
		}
	}
	s.auth.invalidate(u.ID)
	s.gw.InvalidateKeys()
	s.db.Preload("Group").First(&u, id)
	c.JSON(200, s.adminUserView(&u))
}

func (s *Server) deleteUser(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var u model.User
	if err := s.db.First(&u, id).Error; err != nil {
		notFound(c)
		return
	}
	if u.ID == cur(c).ID {
		fail(c, 409, "self", "不能删除当前登录账号")
		return
	}
	ok = s.guardedAdminWrite(c, func(tx *gorm.DB) error {
		cur, err := freshUser(tx, u.ID)
		if err != nil {
			return err
		}
		if s.wouldRemoveLastAdmin(tx, cur) {
			return errLastAdmin
		}
		if err := tx.Where("user_id = ?", id).Delete(&model.APIKey{}).Error; err != nil {
			return err
		}
		return tx.Delete(cur).Error
	})
	if !ok {
		return
	}
	s.auth.invalidate(id)
	s.gw.InvalidateKeys()
	c.JSON(200, gin.H{})
}

func (s *Server) setUserEnabled(c *gin.Context) {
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
	var u model.User
	if err := s.db.First(&u, id).Error; err != nil {
		notFound(c)
		return
	}
	if !in.Enabled && u.ID == cur(c).ID {
		fail(c, 409, "self", "不能禁用当前登录账号")
		return
	}
	upd := map[string]any{"enabled": in.Enabled}
	if !in.Enabled {
		upd["session_version"] = gorm.Expr("session_version + 1")
	}
	ok = s.guardedAdminWrite(c, func(tx *gorm.DB) error {
		cur, err := freshUser(tx, u.ID)
		if err != nil {
			return err
		}
		if !in.Enabled && s.wouldRemoveLastAdmin(tx, cur) {
			return errLastAdmin
		}
		return tx.Model(cur).Updates(upd).Error
	})
	if !ok {
		return
	}
	s.auth.invalidate(id)
	s.gw.InvalidateKeys()
	c.JSON(200, gin.H{"enabled": in.Enabled})
}

func (s *Server) resetUserPassword(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid body")
		return
	}
	if msg := validPassword(in.Password); msg != "" {
		badRequest(c, msg)
		return
	}
	var u model.User
	if err := s.db.First(&u, id).Error; err != nil {
		notFound(c)
		return
	}
	h, err := crypto.HashPassword(in.Password)
	if err != nil {
		serverError(c, err)
		return
	}
	if err := s.db.Model(&u).Updates(map[string]any{"password_hash": h, "locked": false, "failed_logins": 0,
		"must_change_password": true, "session_version": gorm.Expr("session_version + 1")}).Error; err != nil {
		serverError(c, err)
		return
	}
	s.auth.invalidate(id)
	s.gw.InvalidateKeys()
	c.JSON(200, gin.H{})
}

func (s *Server) unlockUser(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	res := s.db.Model(&model.User{}).Where("id = ?", id).Updates(map[string]any{"locked": false, "failed_logins": 0})
	if res.Error != nil {
		serverError(c, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		notFound(c)
		return
	}
	s.auth.invalidate(id)
	s.gw.InvalidateKeys()
	c.JSON(200, gin.H{})
}

// userBillingIn is the per-user billing part of the admin user forms; omitted fields
// are left unchanged.
type userBillingIn struct {
	BillingFactor *float64 `json:"billing_factor"` // 0 = inherit the group's, else 0.01-100
	TokenQuota    *int64   `json:"token_quota"`    // monthly tokens, 0 = none
	MoneyQuota    *float64 `json:"money_quota"`    // monthly billed amount in the display currency, 0 = none
}

func (in *userBillingIn) check() string {
	if msg := checkFactor(in.BillingFactor, true); msg != "" {
		return msg
	}
	if in.TokenQuota != nil && *in.TokenQuota < 0 {
		return "Token 配额不能为负数"
	}
	return checkMoneyQuota(in.MoneyQuota)
}

func (in *userBillingIn) apply(s *Server, set func(col string, v any)) {
	if in.BillingFactor != nil {
		set("billing_factor", *in.BillingFactor)
	}
	if in.TokenQuota != nil {
		set("token_quota", *in.TokenQuota)
	}
	if in.MoneyQuota != nil {
		set("money_quota_micros", s.pricer.FromDisplay(*in.MoneyQuota))
	}
}

// adminUserView adds what only admins see: the user's coefficient, own monthly caps
// and this month's consumption (cost-side figures stay out of userView, which users
// get for themselves).
func (s *Server) adminUserView(u *model.User) gin.H {
	v := userView(u)
	mu := s.gw.UserMonth(u.ID)
	v["billing_factor"] = u.BillingFactor
	v["token_quota"] = u.TokenQuota
	v["money_quota"] = s.quotaOut(u.MoneyQuotaMicros)
	v["tokens_used_month"] = mu.Tokens
	v["money_used_month"] = s.costOut(mu.BillMicros)
	if balMicros, ok := s.gw.LookupUserBalanceMicros(u.ID); ok {
		v["balance"] = s.costOut(balMicros)
		v["balance_micros"] = balMicros
	} else {
		v["balance_unavailable"] = true
	}
	return v
}
