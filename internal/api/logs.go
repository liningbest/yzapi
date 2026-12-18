package api

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/essink"
	"yzapi/internal/model"
)

func applyLogFilters(c *gin.Context, q *gorm.DB, scopedUser uint) *gorm.DB {
	from, to := timeRange(c)
	return applyLogFiltersWindow(c, q.Where("created_at >= ? AND created_at <= ?", from, to), scopedUser)
}

// applyLogFiltersWindow applies every log filter except the time range, which the
// caller has already added (the usage report uses hour bounds, the log list exact ones).
func applyLogFiltersWindow(c *gin.Context, q *gorm.DB, scopedUser uint) *gorm.DB {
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
	}
	if v := c.Query("result"); v != "" {
		q = q.Where("result = ?", v)
	}
	if v := c.Query("status_code"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			q = q.Where("status_code = ?", n)
		}
	}
	if v := c.Query("model"); v != "" {
		q = q.Where("request_model = ?", v)
	}
	if v := c.Query("client"); v != "" {
		q = q.Where("client = ?", v)
	}
	if v := strings.TrimSpace(c.Query("client_ip")); v != "" {
		q = q.Where("client_ip LIKE ? ESCAPE '\\'", likeEscape(v))
	}
	if v := strings.TrimSpace(c.Query("q")); v != "" {
		l := likeEscape(v)
		if c.GetBool("consolePublic") {
			return q.Where("request_id LIKE ? ESCAPE '\\' OR request_model LIKE ? ESCAPE '\\' OR client_ip LIKE ? ESCAPE '\\'", l, l, l)
		}
		q = q.Where("request_id LIKE ? ESCAPE '\\' OR request_model LIKE ? ESCAPE '\\' OR upstream_model LIKE ? ESCAPE '\\' OR client_ip LIKE ? ESCAPE '\\' OR error LIKE ? ESCAPE '\\'", l, l, l, l, l)
	}
	return q
}

func logSortOrder(c *gin.Context) string {
	switch c.Query("sort") {
	case "created_asc":
		return "id ASC"
	case "latency_desc":
		return "latency_ms DESC, id DESC"
	case "tokens_desc":
		return "total_tokens DESC, id DESC"
	case "cost_desc":
		return "bill_micros DESC, id DESC"
	default:
		return "id DESC"
	}
}

func (s *Server) listLogs(c *gin.Context) {
	pg := paging(c)
	q := applyLogFilters(c, s.db.Model(&model.CallLog{}), 0)
	if v := c.Query("requested_effort"); v != "" {
		q = q.Where("requested_effort = ?", v)
	}
	if v := c.Query("effective_effort"); v != "" {
		q = q.Where("effective_effort = ?", v)
	}
	var total int64
	q.Count(&total)
	var rows []model.CallLog
	if err := q.Order(logSortOrder(c)).Offset(pg.Offset).Limit(pg.Size).Find(&rows).Error; err != nil {
		serverError(c, err)
		return
	}
	if rows == nil {
		rows = []model.CallLog{}
	}
	for i := range rows {
		s.fillCost(&rows[i])
	}
	listResp(c, rows, total)
}

func (s *Server) getLog(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var l model.CallLog
	if err := s.db.First(&l, id).Error; err != nil {
		notFound(c)
		return
	}
	s.fillCost(&l)
	c.JSON(200, l)
}

type esBodyFetcher interface {
	FetchBody(ctx context.Context, requestID string, createdAt time.Time) (*essink.Record, error)
}

func (s *Server) getLogBody(c *gin.Context) {
	id, ok := idParam(c)
	if !ok {
		return
	}
	var l model.CallLog
	if err := s.db.First(&l, id).Error; err != nil {
		notFound(c)
		return
	}
	fetcher, ok := s.eng.ES.(esBodyFetcher)
	if !ok || fetcher == nil {
		c.JSON(200, gin.H{"available": false})
		return
	}
	rec, err := fetcher.FetchBody(c.Request.Context(), l.RequestID, l.CreatedAt)
	if err != nil {
		c.JSON(200, gin.H{"available": false, "error": err.Error()})
		return
	}
	if rec == nil {
		c.JSON(200, gin.H{"available": false})
		return
	}
	c.JSON(200, gin.H{
		"available":          true,
		"request_body":       rec.Request,
		"response_body":      rec.Response,
		"request_truncated":  rec.RequestTruncated,
		"response_truncated": rec.ResponseTruncated,
	})
}

func (s *Server) logFilters(c *gin.Context) {
	var users []struct {
		ID       uint   `json:"id"`
		Username string `json:"username"`
	}
	s.db.Model(&model.User{}).Select("id, username").Order("username").Scan(&users)
	var accounts []struct {
		ID       uint   `json:"id"`
		Name     string `json:"name"`
		Provider string `json:"provider"`
	}
	s.db.Model(&model.Account{}).Select("id, name, provider").Order("name").Scan(&accounts)
	var groups []struct {
		ID   uint   `json:"id"`
		Name string `json:"name"`
	}
	s.db.Model(&model.UserGroup{}).Select("id, name").Order("name").Scan(&groups)
	var apiKeys []struct {
		ID     uint   `json:"id"`
		UserID uint   `json:"user_id"`
		Name   string `json:"name"`
		Prefix string `json:"prefix"`
		Suffix string `json:"suffix"`
	}
	s.db.Model(&model.APIKey{}).Select("id, user_id, name, prefix, suffix").Order("id DESC").Limit(500).Scan(&apiKeys)
	if apiKeys == nil {
		apiKeys = []struct {
			ID     uint   `json:"id"`
			UserID uint   `json:"user_id"`
			Name   string `json:"name"`
			Prefix string `json:"prefix"`
			Suffix string `json:"suffix"`
		}{}
	}
	var providers []string
	s.db.Model(&model.Account{}).Distinct("provider").Order("provider").Pluck("provider", &providers)
	var models []string
	s.db.Model(&model.ModelMapping{}).Distinct("request_model").Order("request_model").Pluck("request_model", &models)
	var clients []string
	s.db.Model(&model.CallLog{}).Where("client <> ''").Distinct("client").Order("client").Pluck("client", &clients)
	if snap := s.gw.Snapshot(); snap.VirtualModel != "" {
		models = append([]string{snap.VirtualModel}, models...)
	}
	if users == nil {
		users = []struct {
			ID       uint   `json:"id"`
			Username string `json:"username"`
		}{}
	}
	c.JSON(200, gin.H{"users": users, "accounts": accounts, "groups": groups, "api_keys": apiKeys, "providers": orEmpty(providers), "models": orEmpty(models), "clients": orEmpty(clients)})
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ---- user console ----

// A filter on a redacted field also discloses information via the result count.
// Set policy before either the rollup or raw-log queries run.
func (s *Server) consoleFilters(c *gin.Context) {
	op := s.st.Get().Operation
	c.Set("consolePublic", op.PublicMode)
	c.Set("consoleHideProvider", op.HideUpstream())
}

func (s *Server) userLogs(c *gin.Context) {
	s.consoleFilters(c)
	pg := paging(c)
	q := applyLogFilters(c, s.db.Model(&model.CallLog{}), cur(c).ID)
	var total int64
	q.Count(&total)
	var rows []model.CallLog
	if err := q.Order("id DESC").Offset(pg.Offset).Limit(pg.Size).Find(&rows).Error; err != nil {
		serverError(c, err)
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, l := range rows {
		if c.GetBool("consolePublic") {
			l.Error, l.RouteLabel = "", ""
			if c.GetBool("consoleHideProvider") {
				l.Provider, l.UpstreamModel = "", ""
			}
		}
		out = append(out, gin.H{
			"id": l.ID, "request_id": l.RequestID, "api_key_id": l.APIKeyID, "api_key_name": l.APIKeyName,
			"provider": l.Provider, "request_model": l.RequestModel, "upstream_model": l.UpstreamModel, "api_type": l.APIType,
			"requested_effort": l.RequestedEffort, "effective_effort": l.EffectiveEffort, "client_protocol": l.ClientProtocol, "stream": l.Stream, "client": l.Client, "client_ip": l.ClientIP,
			"prompt_tokens": l.PromptTokens, "completion_tokens": l.CompletionTokens, "total_tokens": l.TotalTokens,
			"cached_tokens": l.CachedTokens, "tokens_known": l.TokensKnown, "result": l.Result, "status_code": l.StatusCode,
			"failure_stage": l.FailureStage, "body_read_ms": l.BodyReadMs, "first_event_ms": l.FirstEventMs,
			"latency_ms": l.LatencyMs, "first_byte_ms": l.FirstByteMs, "first_content_ms": l.FirstContentMs, "queue_wait_ms": l.QueueWaitMs, "error": l.Error, "route_label": l.RouteLabel, "created_at": l.CreatedAt,
			"usage_status": l.UsageStatus, "est_prompt_tokens": l.EstPromptTokens, "usage_corrected": l.UsageCorrected,
			"cost": s.displayBill(&l), "cost_known": l.CostKnown, "cost_unverified": l.CostLedger == model.CostLedgerUnverified,
		})
	}
	listResp(c, out, total)
}
