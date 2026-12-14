package gateway

import (
	"log/slog"
	"sync"
	"time"

	"gorm.io/gorm"

	"yzapi/internal/model"
)

// quotaUse is one subject's consumption in the current calendar month: tokens, and the
// billed amount (cost x coefficient) in ledger micros.
type quotaUse struct {
	Tokens int64
	Bill   int64
}

// quotaTracker tracks monthly token and billed-amount usage per user group and per user.
type quotaTracker struct {
	db     *gorm.DB
	mu     sync.RWMutex
	groups map[uint]quotaUse
	users  map[uint]quotaUse
	month  time.Time
}

func newQuotaTracker(db *gorm.DB) *quotaTracker {
	q := &quotaTracker{db: db, groups: map[uint]quotaUse{}, users: map[uint]quotaUse{}}
	q.refresh()
	return q
}

func monthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
}

func (q *quotaTracker) load(start time.Time, col string) (map[uint]quotaUse, error) {
	type row struct {
		ID     uint
		Tokens int64
		Bill   int64
	}
	var rows []row
	if err := q.db.Model(&model.UsageHourly{}).
		Select(col+" AS id, SUM(total_tokens) AS tokens, SUM(bill_micros) AS bill").
		Where("hour >= ?", start).Group(col).Scan(&rows).Error; err != nil {
		return nil, err
	}
	m := make(map[uint]quotaUse, len(rows))
	for _, r := range rows {
		m[r.ID] = quotaUse{Tokens: r.Tokens, Bill: r.Bill}
	}
	return m, nil
}

// keepMax never lets a refresh lower a counter below what was already observed: logs
// are persisted asynchronously, so the DB may lag the in-memory counters by seconds.
func keepMax(fresh, seen map[uint]quotaUse) {
	for id, v := range seen {
		f := fresh[id]
		if v.Tokens > f.Tokens {
			f.Tokens = v.Tokens
		}
		if v.Bill > f.Bill {
			f.Bill = v.Bill
		}
		fresh[id] = f
	}
}

func (q *quotaTracker) refresh() {
	start := monthStart(time.Now())
	groups, err := q.load(start, "group_id")
	if err == nil {
		var users map[uint]quotaUse
		if users, err = q.load(start, "user_id"); err == nil {
			q.mu.Lock()
			if q.month == start {
				keepMax(groups, q.groups)
				keepMax(users, q.users)
			}
			q.groups, q.users, q.month = groups, users, start
			q.mu.Unlock()
			return
		}
	}
	slog.Warn("quota refresh query failed, keeping in-memory counters", "err", err)
}

// add books one settled call against its group and user.
func (q *quotaTracker) add(groupID, userID uint, tokens, bill int64) {
	if tokens <= 0 && bill <= 0 {
		return
	}
	tokens, bill = max(tokens, 0), max(bill, 0)
	q.mu.Lock()
	if m := monthStart(time.Now()); m != q.month {
		q.groups, q.users, q.month = map[uint]quotaUse{}, map[uint]quotaUse{}, m
	}
	g := q.groups[groupID]
	g.Tokens += tokens
	g.Bill += bill
	q.groups[groupID] = g
	if userID != 0 {
		u := q.users[userID]
		u.Tokens += tokens
		u.Bill += bill
		q.users[userID] = u
	}
	q.mu.Unlock()
}

func (q *quotaTracker) get(m func() map[uint]quotaUse, id uint) quotaUse {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if monthStart(time.Now()) != q.month {
		return quotaUse{}
	}
	return m()[id]
}

func (q *quotaTracker) group(id uint) quotaUse {
	return q.get(func() map[uint]quotaUse { return q.groups }, id)
}

func (q *quotaTracker) user(id uint) quotaUse {
	return q.get(func() map[uint]quotaUse { return q.users }, id)
}

// usage is the group's tokens this month.
func (q *quotaTracker) usage(groupID uint) int64 { return q.group(groupID).Tokens }

// quotaLimits are the monthly caps and operation-mode money guards applying to one caller (0 = none).
type quotaLimits struct {
	GroupTokens, GroupMoney, UserTokens, UserMoney int64
	EnforcesMoney                                  bool // true when prepaid balance or 5h/24h money windows are active
}

func (l quotaLimits) money() bool { return l.GroupMoney > 0 || l.UserMoney > 0 || l.EnforcesMoney }

// check returns the error for the first cap the caller has reached, or nil.
func (q *quotaTracker) check(groupID, userID uint, l quotaLimits) *GatewayError {
	g, u := q.group(groupID), q.user(userID)
	switch {
	case l.UserTokens > 0 && u.Tokens >= l.UserTokens:
		return ErrUserQuotaExceeded
	case l.UserMoney > 0 && u.Bill >= l.UserMoney:
		return ErrUserMoneyQuotaExceeded
	case l.GroupTokens > 0 && g.Tokens >= l.GroupTokens:
		return ErrQuotaExceeded
	case l.GroupMoney > 0 && g.Bill >= l.GroupMoney:
		return ErrMoneyQuotaExceeded
	}
	return nil
}
