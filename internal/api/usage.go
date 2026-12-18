package api

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/logstore"
	"yzapi/internal/model"
	"yzapi/internal/provider"
)

type usageRow struct {
	Hour             time.Time
	UserID           uint
	GroupID          uint
	APIKeyID         uint
	AccountID        uint
	Provider         string
	RequestModel     string
	ModelGroup       string
	APIType          string
	Requests         int64
	Attempts         int64
	Success          int64
	Failed           int64
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	CachedTokens     int64
	UnknownUsage     int64
	LatencyMs        int64
	CostMicros       int64
	CostUnverified   int64
	BillMicros       int64
}

type dist struct {
	Key              string `json:"key"`
	Name             string `json:"name"`
	Requests         int64  `json:"requests"`
	Attempts         int64  `json:"attempts"` // upstream attempts booked on this dimension (tokens follow attempts)
	TotalTokens      int64  `json:"total_tokens"`
	CachedTokens     int64  `json:"cached_tokens"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	UnknownUsage     int64  `json:"unknown_usage"`
	CostUnverified   int64  `json:"cost_unverified"` // requests whose cost currency is unverified (excluded from cost)
	costMicros       int64
	billMicros       int64
	Cost             float64 `json:"cost"` // display currency; for a user's own report this is the billed amount
	// Admin reports only: billed amount (cost x coefficient) and margin (bill - cost).
	Bill   float64 `json:"bill,omitempty"`
	Margin float64 `json:"margin,omitempty"`
}

// setMoney fills the display amounts. billed (a user's own report) shows the billed
// amount as "cost" and nothing else, so cost price and coefficient never reach users.
func (d *dist) setMoney(s *Server, billed bool) {
	if billed {
		d.Cost = s.costOut(d.billMicros)
		return
	}
	d.Cost, d.Bill, d.Margin = s.costOut(d.costMicros), s.costOut(d.billMicros), s.costOut(d.billMicros-d.costMicros)
}

type trendPoint struct {
	Time             time.Time        `json:"time"`
	Requests         int64            `json:"requests"`
	Success          int64            `json:"success"`
	Failed           int64            `json:"failed"`
	TotalTokens      int64            `json:"total_tokens"`
	PromptTokens     int64            `json:"prompt_tokens"`
	CompletionTokens int64            `json:"completion_tokens"`
	CachedTokens     int64            `json:"cached_tokens"`
	Cost             float64          `json:"cost"`
	Bill             float64          `json:"bill,omitempty"` // admin reports only
	Series           map[string]int64 `json:"series"`
}

// names resolves display names for ids.
type nameMaps struct {
	users, groups, accounts, keys map[uint]string
}

func (s *Server) loadNames() nameMaps {
	nm := nameMaps{users: map[uint]string{}, groups: map[uint]string{}, accounts: map[uint]string{}, keys: map[uint]string{}}
	var us []struct {
		ID   uint
		Name string
	}
	s.db.Model(&model.User{}).Select("id, username AS name").Scan(&us)
	for _, u := range us {
		nm.users[u.ID] = u.Name
	}
	us = nil
	s.db.Model(&model.UserGroup{}).Select("id, name").Scan(&us)
	for _, u := range us {
		nm.groups[u.ID] = u.Name
	}
	us = nil
	s.db.Model(&model.Account{}).Select("id, name").Scan(&us)
	for _, u := range us {
		nm.accounts[u.ID] = u.Name
	}
	us = nil
	s.db.Model(&model.APIKey{}).Select("id, name").Scan(&us)
	for _, u := range us {
		nm.keys[u.ID] = u.Name
	}
	return nm
}

func nameOr(m map[uint]string, id uint, deleted string) string {
	if id == 0 {
		return "-"
	}
	if n, ok := m[id]; ok {
		return n
	}
	return "#" + strconv.FormatUint(uint64(id), 10) + " " + deleted
}

func applyUsageFilters(c *gin.Context, q *gorm.DB, scopedUser uint, from, to time.Time) *gorm.DB {
	q = q.Where("hour >= ? AND hour <= ?", from.Truncate(time.Hour), to)
	if scopedUser > 0 {
		q = q.Where("user_id = ?", scopedUser)
	} else if v := queryUint(c, "user_id"); v > 0 {
		q = q.Where("user_id = ?", v)
	}
	if v := queryUint(c, "group_id"); v > 0 && !c.GetBool("consolePublic") {
		q = q.Where("group_id = ?", v)
	}
	if v := queryUint(c, "account_id"); v > 0 && !c.GetBool("consolePublic") {
		q = q.Where("account_id = ?", v)
	}
	if v := queryUint(c, "api_key_id"); v > 0 {
		q = q.Where("api_key_id = ?", v)
	}
	if v := c.Query("provider"); v != "" && !c.GetBool("consoleHideProvider") {
		q = q.Where("provider = ?", v)
	}
	if v := c.Query("api_type"); v != "" {
		q = q.Where("api_type = ?", v)
	} else {
		// File management has its own report. Keep historical rows (including
		// null API types) and never suppress any metered activity.
		q = excludeUnmeteredFiles(q)
	}
	if v := c.Query("model"); v != "" {
		q = q.Where("request_model = ?", v)
	}
	return q
}

func excludeUnmeteredFiles(q *gorm.DB) *gorm.DB {
	return q.Where("(api_type IS NULL OR api_type <> ? OR total_tokens <> 0 OR cost_micros <> 0 OR bill_micros <> 0)", "files")
}

// clientDist aggregates the range's call logs by detected client. The hourly rollup has
// no client dimension, so this reads raw logs (retention window only) and follows the
// same filters; unverified-currency rows contribute no cost.
func (s *Server) clientDist(c *gin.Context, scopedUser uint, from, to time.Time) []*dist {
	// Same hour window as the rollup query (applyUsageFilters): [from truncated to the
	// hour, the hour containing `to` inclusive), so the rows add up to the summary.
	q := applyLogFiltersWindow(c, s.db.Model(&model.CallLog{}).
		Where("created_at >= ? AND created_at < ?", from.Truncate(time.Hour), to.Truncate(time.Hour).Add(time.Hour)), scopedUser)
	if c.Query("api_type") == "" {
		q = excludeUnmeteredFiles(q)
	}
	var rows []struct {
		Client       string
		Requests     int64
		TotalTokens  int64
		CachedTokens int64
		PromptTokens int64
		CompTokens   int64
		CostMicros   int64
		BillMicros   int64
		Unverified   int64
	}
	q.Select("client, COUNT(*) AS requests, SUM(total_tokens) AS total_tokens, SUM(cached_tokens) AS cached_tokens, SUM(prompt_tokens) AS prompt_tokens, SUM(completion_tokens) AS comp_tokens, " +
		"SUM(CASE WHEN cost_ledger = '" + model.CostLedgerUnverified + "' THEN 0 ELSE cost_micros END) AS cost_micros, " +
		"SUM(CASE WHEN cost_ledger = '" + model.CostLedgerUnverified + "' THEN 0 ELSE bill_micros END) AS bill_micros, " +
		"SUM(CASE WHEN cost_ledger = '" + model.CostLedgerUnverified + "' THEN 1 ELSE 0 END) AS unverified").
		Group("client").Order("requests DESC").Scan(&rows)
	out := make([]*dist, 0, len(rows))
	for _, r := range rows {
		name := r.Client
		if name == "" {
			name = "unknown"
		}
		d := &dist{Key: name, Name: name, Requests: r.Requests, TotalTokens: r.TotalTokens, CachedTokens: r.CachedTokens,
			PromptTokens: r.PromptTokens, CompletionTokens: r.CompTokens, CostUnverified: r.Unverified, costMicros: r.CostMicros, billMicros: r.BillMicros}
		d.setMoney(s, scopedUser != 0)
		out = append(out, d)
	}
	return out
}

func (s *Server) usageReport(c *gin.Context, scopedUser uint, from, to time.Time) (gin.H, error) {
	q := applyUsageFilters(c, s.db.Model(&model.UsageHourly{}), scopedUser, from, to)
	var rows []usageRow
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	nm := s.loadNames()
	groupBy := c.DefaultQuery("group_by", "model")
	billed := scopedUser != 0 // a user's own report: amounts are what they are charged
	byDay := to.Sub(from) > 48*time.Hour

	summary := dist{}
	trend := map[int64]*trendPoint{}
	agg := map[string]map[string]*dist{
		"provider": {}, "model": {}, "model_group": {}, "account": {}, "group": {}, "user": {}, "api_key": {},
	}
	add := func(kind, key, name string, r *usageRow) {
		d, ok := agg[kind][key]
		if !ok {
			d = &dist{Key: key, Name: name}
			agg[kind][key] = d
		}
		d.Requests += r.Requests
		d.Attempts += r.Attempts
		d.TotalTokens += r.TotalTokens
		d.CachedTokens += r.CachedTokens
		d.PromptTokens += r.PromptTokens
		d.CompletionTokens += r.CompletionTokens
		d.UnknownUsage += r.UnknownUsage
		d.CostUnverified += r.CostUnverified
		d.costMicros += r.CostMicros
		d.billMicros += r.BillMicros
		d.setMoney(s, billed)
	}
	for i := range rows {
		r := &rows[i]
		summary.Requests += r.Requests
		summary.TotalTokens += r.TotalTokens
		summary.CachedTokens += r.CachedTokens
		summary.PromptTokens += r.PromptTokens
		summary.CompletionTokens += r.CompletionTokens
		summary.UnknownUsage += r.UnknownUsage
		summary.CostUnverified += r.CostUnverified
		summary.costMicros += r.CostMicros
		summary.billMicros += r.BillMicros

		bucket := r.Hour
		if byDay {
			y, m, d := r.Hour.Local().Date()
			bucket = time.Date(y, m, d, 0, 0, 0, 0, time.Local)
		}
		tp, ok := trend[bucket.Unix()]
		if !ok {
			tp = &trendPoint{Time: bucket, Series: map[string]int64{}}
			trend[bucket.Unix()] = tp
		}
		tp.Requests += r.Requests
		tp.Success += r.Success
		tp.Failed += r.Failed
		tp.TotalTokens += r.TotalTokens
		tp.PromptTokens += r.PromptTokens
		tp.CompletionTokens += r.CompletionTokens
		tp.CachedTokens += r.CachedTokens
		if billed {
			tp.Cost += s.costOut(r.BillMicros)
		} else {
			tp.Cost += s.costOut(r.CostMicros)
			tp.Bill += s.costOut(r.BillMicros)
		}
		sk := r.RequestModel
		if groupBy == "api_key" {
			sk = nameOr(nm.keys, r.APIKeyID, "(已删除)")
		}
		tp.Series[sk] += r.TotalTokens

		pname := r.Provider
		if p, ok := provider.Get(r.Provider); ok {
			pname = p.Name
		}
		add("provider", r.Provider, pname, r)
		add("model", r.RequestModel, r.RequestModel, r)
		mg := r.ModelGroup
		if mg == "" {
			mg = "-"
		}
		add("model_group", mg, mg, r)
		add("account", strconv.FormatUint(uint64(r.AccountID), 10), nameOr(nm.accounts, r.AccountID, "(已删除)"), r)
		add("group", strconv.FormatUint(uint64(r.GroupID), 10), nameOr(nm.groups, r.GroupID, "(已删除)"), r)
		add("user", strconv.FormatUint(uint64(r.UserID), 10), nameOr(nm.users, r.UserID, "(已删除)"), r)
		add("api_key", strconv.FormatUint(uint64(r.APIKeyID), 10), nameOr(nm.keys, r.APIKeyID, "(已删除)"), r)
	}
	// Fill empty buckets so charts are continuous.
	step := time.Hour
	start := from.Truncate(time.Hour)
	if byDay {
		step = 24 * time.Hour
		y, m, d := from.Local().Date()
		start = time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	}
	for t := start; !t.After(to); t = t.Add(step) {
		if _, ok := trend[t.Unix()]; !ok {
			trend[t.Unix()] = &trendPoint{Time: t, Series: map[string]int64{}}
		}
	}
	tl := make([]*trendPoint, 0, len(trend))
	for _, tp := range trend {
		tl = append(tl, tp)
	}
	sort.Slice(tl, func(i, j int) bool { return tl[i].Time.Before(tl[j].Time) })

	toList := func(kind string) []*dist {
		out := make([]*dist, 0, len(agg[kind]))
		for _, d := range agg[kind] {
			out = append(out, d)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].TotalTokens > out[j].TotalTokens })
		return out
	}
	var success, failed int64
	for _, r := range rows {
		success += r.Success
		failed += r.Failed
	}
	summary.setMoney(s, billed)
	sum := gin.H{"requests": summary.Requests, "success": success, "failed": failed, "prompt_tokens": summary.PromptTokens,
		"completion_tokens": summary.CompletionTokens, "total_tokens": summary.TotalTokens, "cached_tokens": summary.CachedTokens,
		"unknown_usage": summary.UnknownUsage, "cost": summary.Cost, "cost_unverified": summary.CostUnverified}
	if !billed {
		sum["bill"], sum["margin"] = summary.Bill, summary.Margin
	}
	return gin.H{
		"summary":        sum,
		"currency":       s.pricer.Currency(),
		"trend":          tl,
		"by_provider":    toList("provider"),
		"by_model":       toList("model"),
		"by_model_group": toList("model_group"),
		"by_account":     toList("account"),
		"by_group":       toList("group"),
		"by_user":        toList("user"),
		"by_api_key":     toList("api_key"),
		"by_client":      s.clientDist(c, scopedUser, from, to), // from raw logs, see clientDist
	}, nil
}

func (s *Server) adminUsage(c *gin.Context) {
	from, to, msg := parseTimeRange(c)
	if msg != "" {
		badRequest(c, msg)
		return
	}
	rep, err := s.usageReport(c, 0, from, to)
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(200, rep)
}

func (s *Server) userUsage(c *gin.Context) {
	s.consoleFilters(c)
	from, to, msg := parseTimeRange(c)
	if msg != "" {
		badRequest(c, msg)
		return
	}
	rep, err := s.usageReport(c, cur(c).ID, from, to)
	if err != nil {
		serverError(c, err)
		return
	}
	if c.GetBool("consoleHideProvider") {
		delete(rep, "by_provider")
	}
	delete(rep, "by_account")
	delete(rep, "by_group")
	delete(rep, "by_user")
	delete(rep, "by_model_group")
	c.JSON(200, rep)
}

// ---- overview ----

func (s *Server) overviewLive(c *gin.Context) {
	ls := s.gw.Live()
	for i := range ls.Groups {
		g := &ls.Groups[i]
		g.MoneyUsed, g.MoneyQuota = s.costOut(g.MoneyUsedMicros), s.quotaOut(g.MoneyQuotaMicros)
	}
	c.JSON(200, ls)
}

func (s *Server) overviewUsage(c *gin.Context) {
	if c.Query("range") == "" {
		c.Request.URL.RawQuery += "&range=24h"
	}
	from, to, msg := parseTimeRange(c)
	if msg != "" {
		badRequest(c, msg)
		return
	}
	rep, err := s.usageReport(c, 0, from, to)
	if err != nil {
		serverError(c, err)
		return
	}
	sum := rep["summary"].(gin.H)
	var activeUsers, activeKeys int64
	s.db.Model(&model.UsageHourly{}).Where("hour >= ? AND hour <= ? AND user_id > 0", from.Truncate(time.Hour), to).Distinct("user_id").Count(&activeUsers)
	s.db.Model(&model.UsageHourly{}).Where("hour >= ? AND hour <= ? AND api_key_id > 0", from.Truncate(time.Hour), to).Distinct("api_key_id").Count(&activeKeys)
	total := sum["total_tokens"].(int64)
	cached := sum["cached_tokens"].(int64)
	reqs := sum["requests"].(int64)
	failed := sum["failed"].(int64)
	var cacheRate, failRate float64
	if total > 0 {
		cacheRate = float64(cached) / float64(total)
	}
	if reqs > 0 {
		failRate = float64(failed) / float64(reqs)
	}
	c.JSON(200, gin.H{
		"tokens":       gin.H{"total": total, "prompt": sum["prompt_tokens"], "completion": sum["completion_tokens"], "cached": cached, "cache_rate": cacheRate},
		"cost":         gin.H{"total": sum["cost"], "bill": sum["bill"], "margin": sum["margin"], "currency": rep["currency"]},
		"requests":     gin.H{"total": reqs, "success": sum["success"], "failed": failed, "fail_rate": failRate},
		"active_users": activeUsers,
		"active_keys":  activeKeys,
		"trend":        rep["trend"],
	})
}

// ---- metering maintenance ----

// rebuildUsage recomputes the hourly rollup from raw call logs for a time range.
func (s *Server) rebuildUsage(c *gin.Context) {
	var in struct {
		From time.Time `json:"from"`
		To   time.Time `json:"to"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.From.IsZero() {
		badRequest(c, "from/to (RFC3339) are required")
		return
	}
	if in.To.IsZero() {
		in.To = time.Now()
	}
	if in.To.Sub(in.From) > 92*24*time.Hour {
		badRequest(c, "最多一次重建 92 天")
		return
	}
	retention := s.st.Get().Basic.LogRetentionDays
	if !logstore.RebuildAllowed(in.From, retention, time.Now()) {
		fail(c, 400, "outside_retention", fmt.Sprintf("起始时间早于调用日志保留期（%d 天），原始明细已不完整，拒绝重建以免抹掉历史聚合", retention))
		return
	}
	hours, rows, err := logstore.Rebuild(s.db, in.From, in.To, retention)
	if errors.Is(err, logstore.ErrRebuildOutsideRetention) {
		msg := "该区间的原始明细已清理，无法重建；调大保留期不会恢复已删除的明细"
		if pb, ok, perr := logstore.PurgedBefore(s.db); perr == nil && ok {
			msg = fmt.Sprintf("该区间的原始明细已于 %s 之前清理，无法重建；调大保留期不会恢复已删除的明细", pb.Local().Format("2006-01-02 15:04"))
		}
		fail(c, 400, "outside_retention", msg)
		return
	}
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(200, gin.H{"hours": hours, "rows": rows, "from": in.From, "to": in.To})
}

// reconcileUsage reports hours where the rollup and the raw logs disagree.
func (s *Server) reconcileUsage(c *gin.Context) {
	from, to, msg := parseTimeRange(c)
	if msg != "" {
		badRequest(c, msg)
		return
	}
	mm, err := logstore.Reconcile(s.db, from, to)
	if err != nil {
		serverError(c, err)
		return
	}
	if mm == nil {
		mm = []logstore.Mismatch{}
	}
	c.JSON(200, gin.H{"from": from, "to": to, "mismatches": mm, "consistent": len(mm) == 0})
}

// meteringStatus exposes journal health.
func (s *Server) meteringStatus(c *gin.Context) {
	if s.eng.Logs == nil {
		c.JSON(200, logstore.Stats{})
		return
	}
	c.JSON(200, s.eng.Logs.Stats())
}
