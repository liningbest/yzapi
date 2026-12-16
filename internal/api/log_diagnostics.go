package api

import (
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/model"
)

type disconnectCounts struct {
	Stage   string `json:"stage"`
	Total   int64  `json:"total"`
	Under10 int64  `json:"under10"`
	From10  int64  `json:"from10"`
	Near60  int64  `json:"near60"`
	From65  int64  `json:"from65"`
	From120 int64  `json:"from120"`
}

type accountTiming struct {
	AccountID   uint    `json:"account_id"`
	AccountName string  `json:"account_name"`
	Calls       int64   `json:"calls"`
	Disconnects int64   `json:"disconnects"`
	Headers     int64   `json:"headers"`
	HeaderAvg   float64 `json:"header_avg"`
	SlowHeaders int64   `json:"slow_headers"`
	Events      int64   `json:"events"`
	EventAvg    float64 `json:"event_avg"`
	Contents    int64   `json:"contents"`
	ContentAvg  float64 `json:"content_avg"`
}

// Run only on demand. Apply the list's filters, independent of its pagination.
// Exclude missing milestones (including pre-upgrade rows) from timing averages.
func (s *Server) logDiagnostics(c *gin.Context) {
	from, to := timeRange(c)
	base := s.db.WithContext(c.Request.Context()).Model(&model.CallLog{}).Where("created_at >= ? AND created_at <= ?", from, to)
	q := applyLogFiltersWindow(c, base, 0)
	stages := []disconnectCounts{}
	accounts := []accountTiming{}
	if err := q.Session(&gorm.Session{}).Where("status_code = 499").Select(`failure_stage AS stage, count(*) AS total,
 sum(case when latency_ms < 10000 then 1 else 0 end) AS under10,
 sum(case when latency_ms >= 10000 and latency_ms < 55000 then 1 else 0 end) AS from10,
 sum(case when latency_ms >= 55000 and latency_ms < 65000 then 1 else 0 end) AS near60,
 sum(case when latency_ms >= 65000 and latency_ms < 120000 then 1 else 0 end) AS from65,
 sum(case when latency_ms >= 120000 then 1 else 0 end) AS from120`).
		Group("failure_stage").Order("total DESC, failure_stage").Scan(&stages).Error; err != nil {
		serverError(c, err)
		return
	}
	if err := q.Where("account_id > 0").Select(`account_id, max(account_name) AS account_name, count(*) AS calls,
 sum(case when status_code = 499 then 1 else 0 end) AS disconnects,
 count(nullif(header_wait_ms,0)) AS headers, coalesce(avg(nullif(header_wait_ms,0)),0) AS header_avg,
 sum(case when header_wait_ms >= 60000 then 1 else 0 end) AS slow_headers,
 count(nullif(first_event_ms,0)) AS events, coalesce(avg(nullif(first_event_ms,0)),0) AS event_avg,
 count(nullif(first_content_ms,0)) AS contents, coalesce(avg(nullif(first_content_ms,0)),0) AS content_avg`).
		Group("account_id").Order("disconnects DESC, calls DESC, account_id").Scan(&accounts).Error; err != nil {
		serverError(c, err)
		return
	}
	c.JSON(200, gin.H{"stages": stages, "accounts": accounts})
}
