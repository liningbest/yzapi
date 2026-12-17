package api

import (
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"yzapi/internal/model"
)

func createFundedUser(tx *gorm.DB, u *model.User) error {
	if err := tx.Create(u).Error; err != nil {
		return err
	}
	if u.BalanceMicros == 0 {
		return nil
	}
	return tx.Create(&model.BalanceAdjustment{UserID: u.ID, AmountMicros: u.BalanceMicros, Initial: true}).Error
}

// Use settled debits as the source of truth. The log's prepaid_debit flag
// only marks pending recovery and is cleared at settlement. The ledger keeps
// settled rows for seven days, independently of call log retention.
func (s *Server) balanceHistory(c *gin.Context) {
	uid := cur(c).ID
	pg := paging(c)
	entries := []gin.H{}
	var total int64
	if c.Query("kind") == "spend" {
		q := s.db.Table("balance_debits AS d").
			Where("d.user_id = ? AND d.settled = ? AND d.bill_micros > 0 AND d.created_at >= ?", uid, true, time.Now().Add(-7*24*time.Hour))
		var rows []struct {
			RequestID    string
			RequestModel string
			CreatedAt    time.Time
			BillMicros   int64
			CostKnown    *bool
		}
		if err := q.Count(&total).Error; err != nil {
			serverError(c, err)
			return
		}
		if err := q.Select("d.request_id, l.request_model, d.created_at, d.bill_micros, l.cost_known").
			Joins("LEFT JOIN call_logs AS l ON l.request_id = d.request_id AND l.user_id = d.user_id").
			Order("d.id DESC").Limit(pg.Size).Offset(pg.Offset).Scan(&rows).Error; err != nil {
			serverError(c, err)
			return
		}
		for _, r := range rows {
			entries = append(entries, gin.H{"at": r.CreatedAt, "kind": "spend", "model": r.RequestModel, "request_id": r.RequestID, "amount": -s.costOut(r.BillMicros), "partial": r.CostKnown != nil && !*r.CostKnown})
		}
	} else {
		// Keep legacy redemption history even if the administrator deleted the code.
		var rows []struct {
			CreatedAt    time.Time
			Kind         string
			AmountMicros int64
		}
		const source = `(SELECT id, created_at, 'redeem' AS kind, amount_micros FROM redemption_uses WHERE user_id = ?
      UNION ALL SELECT id, created_at, CASE WHEN initial THEN 'initial' ELSE 'adjust' END AS kind, amount_micros FROM balance_adjustments WHERE user_id = ?) AS entries`
		q := s.db.Table(source, uid, uid)
		if err := q.Count(&total).Error; err != nil {
			serverError(c, err)
			return
		}
		if err := q.Order("created_at DESC, kind, id DESC").Limit(pg.Size).Offset(pg.Offset).Scan(&rows).Error; err != nil {
			serverError(c, err)
			return
		}
		for _, r := range rows {
			entries = append(entries, gin.H{"at": r.CreatedAt, "kind": r.Kind, "amount": s.costOut(r.AmountMicros)})
		}
	}
	c.JSON(200, gin.H{"items": entries, "total": total, "currency": s.pricer.Currency()})
}
