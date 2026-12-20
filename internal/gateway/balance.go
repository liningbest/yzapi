package gateway

import (
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"yzapi/internal/logstore"
	"yzapi/internal/model"
)

// balanceEntry caches one user's prepaid balance and batches concurrent debits so
// high-concurrency bursts from a single user do not contend on a hot DB row.
type balanceEntry struct {
	balance  int64
	pending  int64  // accumulated online debits (positive = owed to DB) not yet persisted to balance_debits
	stateGen uint64 // bumped on per-user credit() and Phase 1/3 ledger transitions
	loaded   bool
}

type pendingDebit struct {
	requestID  string
	userID     uint
	billMicros int64
}

type balanceTracker struct {
	writer     *logstore.SQLiteWriter
	db         *gorm.DB
	mu         sync.Mutex
	flushMu    sync.Mutex
	m          map[uint]*balanceEntry
	queued     []pendingDebit
	pendingIDs map[string]struct{} // requestIDs currently represented in e.pending (queued or in-flight Phase 1)
}

func (b *balanceTracker) entryLocked(userID uint) *balanceEntry {
	e := b.m[userID]
	if e == nil {
		e = &balanceEntry{}
		b.m[userID] = e
	}
	return e
}

func newBalanceTracker(db *gorm.DB) *balanceTracker {
	b := &balanceTracker{
		db:         db,
		m:          map[uint]*balanceEntry{},
		pendingIDs: map[string]struct{}{},
	}
	// Recover any journaled prepaid call_logs whose balance_debits were never written
	// (e.g. SIGKILL or transient insert failure) and settle all unsettled debits.
	b.flushAll()
	return b
}

type unpersistedCallLog struct {
	RequestID  string
	BillMicros int64
}

// queryUserLedger reads the authoritative DB balance, unsettled balance_debits sum, and
// any durable prepaid call_logs not yet reflected in balance_debits (e.g. after SIGKILL
// or while balance_debits INSERT is temporarily failing).
func (b *balanceTracker) queryUserLedger(userID uint) (dbBal, unsettled int64, unpersisted []unpersistedCallLog, err error) {
	var row struct {
		BalanceMicros int64
	}
	if err = b.db.Model(&model.User{}).Select("balance_micros").Where("id = ?", userID).First(&row).Error; err != nil {
		return 0, 0, nil, err
	}
	if err = b.db.Model(&model.BalanceDebit{}).
		Select("COALESCE(SUM(bill_micros), 0)").
		Where("user_id = ? AND settled = ?", userID, false).
		Scan(&unsettled).Error; err != nil {
		return 0, 0, nil, err
	}
	if err = b.db.Model(&model.CallLog{}).
		Select("request_id, bill_micros").
		Where("user_id = ? AND prepaid_debit = ? AND bill_micros > 0 AND NOT EXISTS (SELECT 1 FROM balance_debits d WHERE d.request_id = call_logs.request_id)", userID, true).
		Find(&unpersisted).Error; err != nil {
		return 0, 0, nil, err
	}
	return row.BalanceMicros, unsettled, unpersisted, nil
}

// refreshUser reconciles one user's cached balance with the authoritative DB ledger
// while preserving any in-memory online debits still waiting to enter balance_debits.
// When loadIfMissing is false, uncached users are left untouched. Returns true when the
// cache is up to date (or intentionally skipped because loadIfMissing is false).
func (b *balanceTracker) refreshUser(userID uint, loadIfMissing bool) bool {
	if b.db == nil {
		if loadIfMissing {
			b.mu.Lock()
			e := b.m[userID]
			if e == nil {
				e = &balanceEntry{}
				b.m[userID] = e
			}
			e.loaded = true
			b.mu.Unlock()
		}
		return true
	}
	for attempt := 0; attempt < 5; attempt++ {
		b.mu.Lock()
		e := b.m[userID]
		if !loadIfMissing && (e == nil || !e.loaded) {
			b.mu.Unlock()
			return true
		}
		var gen uint64
		if e != nil {
			gen = e.stateGen
		}
		b.mu.Unlock()

		dbBal, unsettled, unpersisted, err := b.queryUserLedger(userID)
		if err != nil {
			return false
		}

		b.mu.Lock()
		e = b.m[userID]
		var curGen uint64
		if e != nil {
			curGen = e.stateGen
		}
		if curGen != gen {
			b.mu.Unlock()
			continue
		}
		if e == nil {
			if !loadIfMissing {
				b.mu.Unlock()
				return true
			}
			e = &balanceEntry{}
			b.m[userID] = e
		} else if !loadIfMissing && !e.loaded {
			b.mu.Unlock()
			return true
		}
		var extraUnpersisted int64
		for _, r := range unpersisted {
			if _, inMem := b.pendingIDs[r.RequestID]; !inMem {
				extraUnpersisted += r.BillMicros
			}
		}
		e.balance = dbBal - unsettled - extraUnpersisted - e.pending
		e.loaded = true
		b.mu.Unlock()
		return true
	}
	return false
}

func (b *balanceTracker) ensureLoaded(userID uint) bool {
	b.mu.Lock()
	e, ok := b.m[userID]
	loaded := ok && e.loaded
	b.mu.Unlock()
	if loaded {
		return true
	}
	return b.refreshUser(userID, true)
}

// lookupBalance returns the user's current verified live balance (including unflushed
// online debits). Returns (0, false) if the authoritative balance ledger cannot be read,
// so callers fail closed instead of relying on stale cached figures.
func (b *balanceTracker) lookupBalance(userID uint) (int64, bool) {
	if !b.ensureLoaded(userID) {
		return 0, false
	}
	b.mu.Lock()
	e, ok := b.m[userID]
	if !ok || !e.loaded {
		b.mu.Unlock()
		return 0, false
	}
	bal := e.balance
	b.mu.Unlock()
	return bal, true
}

// check returns ErrBalanceUnavailable when the balance cannot be verified, or
// ErrInsufficientBalance when the user's prepaid balance is exhausted.
func (b *balanceTracker) check(userID uint) *GatewayError {
	bal, ok := b.lookupBalance(userID)
	if !ok {
		return ErrBalanceUnavailable
	}
	if bal <= 0 {
		return ErrInsufficientBalance
	}
	return nil
}

// balanceOf returns the user's current live balance (including unflushed debits),
// or 0 if the balance ledger is currently unavailable.
func (b *balanceTracker) balanceOf(userID uint) int64 {
	bal, ok := b.lookupBalance(userID)
	if !ok {
		return 0
	}
	return bal
}

// debit deducts billMicros in memory and queues an idempotent debit record (keyed by
// requestID) for durable persistence and batched DB settlement.
func (b *balanceTracker) debit(userID uint, requestID string, billMicros int64) {
	if userID == 0 || billMicros <= 0 {
		return
	}
	if requestID == "" {
		requestID = "bal-" + uuid.NewString()
	}
	loaded := b.ensureLoaded(userID)
	b.mu.Lock()
	e := b.m[userID]
	if e == nil {
		e = &balanceEntry{}
		b.m[userID] = e
	}
	if loaded && e.loaded {
		e.balance -= billMicros
	}
	e.pending += billMicros
	b.pendingIDs[requestID] = struct{}{}
	b.queued = append(b.queued, pendingDebit{requestID: requestID, userID: userID, billMicros: billMicros})
	b.mu.Unlock()
}

// credit reconciles the user's cached balance with the authoritative DB state after
// the caller commits a top-up, deduction, or voucher redemption. Reconciling from DB
// instead of adding deltaMicros blindly guarantees each adjustment is counted once even
// if a concurrent first read interleaved between DB commit and this notification, while
// preserving any in-memory online debits not yet persisted to balance_debits.
func (b *balanceTracker) credit(userID uint, deltaMicros int64) {
	if userID == 0 || deltaMicros == 0 {
		return
	}
	if b.db == nil {
		b.mu.Lock()
		e := b.entryLocked(userID)
		e.stateGen++
		if e.loaded {
			e.balance += deltaMicros
		}
		b.mu.Unlock()
		return
	}
	b.mu.Lock()
	b.entryLocked(userID).stateGen++
	b.mu.Unlock()
	if !b.refreshUser(userID, true) {
		b.mu.Lock()
		e := b.entryLocked(userID)
		e.stateGen++
		e.balance = 0
		e.loaded = false
		b.mu.Unlock()
	}
}

// ackPersisted removes any queued online debits whose request_ids are now durably present
// in balance_debits (e.g. recovered from call_logs after an earlier Phase 1 insert failure),
// clearing their e.pending contribution so refreshUser never double-deducts them.
func (b *balanceTracker) ackPersisted(persisted map[string]struct{}, touched map[uint]struct{}) {
	if len(persisted) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var remaining []pendingDebit
	changed := false
	for _, d := range b.queued {
		if _, ok := persisted[d.requestID]; ok {
			delete(b.pendingIDs, d.requestID)
			if e, exists := b.m[d.userID]; exists {
				e.pending -= d.billMicros
				if e.pending < 0 {
					e.pending = 0
				}
				e.stateGen++
			}
			if touched != nil {
				touched[d.userID] = struct{}{}
			}
			changed = true
		} else {
			remaining = append(remaining, d)
		}
	}
	if changed {
		b.queued = remaining
	}
}

// invalidate forces reload from DB on next read after flushing pending debits.
func (b *balanceTracker) invalidate(userID uint) {
	b.flushAll()
	b.mu.Lock()
	e := b.entryLocked(userID)
	e.stateGen++
	e.balance = 0
	e.loaded = false
	b.mu.Unlock()
}

// flushAll durably records queued debits into balance_debits (idempotent by request_id),
// reconciles any durable prepaid call_logs whose balance_debits insert was lost (e.g.
// after SIGKILL or transient DB errors), and atomically settles all unsettled rows into
// users.balance_micros.
func (b *balanceTracker) flushAll() {
	if b.db == nil {
		return
	}
	b.flushMu.Lock()
	defer b.flushMu.Unlock()

	touched := map[uint]struct{}{}

	// Phase 1: batch-insert in-memory queued debits into balance_debits (settled=false).
	b.mu.Lock()
	queued := b.queued
	b.queued = nil
	b.mu.Unlock()

	for len(queued) > 0 {
		// Yield the SQLite writer between chunks. Only acknowledge the
		// committed prefix; failure requeues the entire remaining suffix.
		chunk := queued
		if b.writer != nil && len(chunk) > 200 {
			chunk = chunk[:200]
		}
		now := time.Now()
		recs := make([]model.BalanceDebit, len(chunk))
		for i, d := range chunk {
			recs[i] = model.BalanceDebit{
				RequestID:  d.requestID,
				UserID:     d.userID,
				BillMicros: d.billMicros,
				Settled:    false,
				CreatedAt:  now,
			}
		}
		err := b.writer.Write(func() error {
			return b.db.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "request_id"}},
				DoNothing: true,
			}).CreateInBatches(&recs, 500).Error
		})
		if err != nil {
			slog.Error("persist balance debits batch", "count", len(queued), "err", err)
			// Keep in memory for retry; the durable call_logs row also carries prepaid_debit=true.
			b.mu.Lock()
			b.queued = append(queued, b.queued...)
			b.mu.Unlock()
			break
		} else {
			queued = queued[len(chunk):]
			b.mu.Lock()
			for _, d := range chunk {
				delete(b.pendingIDs, d.requestID)
				e := b.entryLocked(d.userID)
				e.pending -= d.billMicros
				if e.pending < 0 {
					e.pending = 0
				}
				e.stateGen++
				touched[d.userID] = struct{}{}
			}
			b.mu.Unlock()
		}
	}

	// Phase 2: recover any prepaid call_logs missing a balance_debits row (SIGKILL / insert failure),
	// and clear prepaid_debit on call_logs already settled in balance_debits.
	b.recoverFromCallLogsLocked(touched)

	// Phase 3: atomically settle all unsettled balance_debits rows per user.
	b.settleUnsettledLocked(touched)

	// Phase 4: reconcile any already-loaded cache entries whose DB ledger changed via recovery/settlement.
	for uid := range touched {
		b.refreshUser(uid, false)
	}
}

// recoverFromCallLogsLocked scans indexed call_logs(prepaid_debit=true) using keyset
// pagination so large backlogs (>1,000 rows) are recovered in a single pass and marker
// update errors abort cleanly without spinning on the same batch.
func (b *balanceTracker) recoverFromCallLogsLocked(touched map[uint]struct{}) {
	var lastID uint
	for {
		var pending []struct {
			ID         uint
			RequestID  string
			UserID     uint
			BillMicros int64
			CreatedAt  time.Time
		}
		if err := b.db.Model(&model.CallLog{}).
			Select("id, request_id, user_id, bill_micros, created_at").
			Where("prepaid_debit = ? AND id > ?", true, lastID).
			Order("id ASC").
			Limit(1000).
			Find(&pending).Error; err != nil || len(pending) == 0 {
			return
		}
		lastID = pending[len(pending)-1].ID
		reqIDs := make([]string, 0, len(pending))
		for _, p := range pending {
			reqIDs = append(reqIDs, p.RequestID)
		}
		var existing []struct {
			RequestID string
			Settled   bool
		}
		if err := b.db.Model(&model.BalanceDebit{}).
			Select("request_id, settled").
			Where("request_id IN ?", reqIDs).
			Find(&existing).Error; err != nil {
			return
		}
		existMap := make(map[string]bool, len(existing))
		for _, ex := range existing {
			existMap[ex.RequestID] = ex.Settled
		}
		var toInsert []model.BalanceDebit
		var alreadySettled []string
		for _, p := range pending {
			settled, exists := existMap[p.RequestID]
			if !exists {
				if p.UserID > 0 && p.BillMicros > 0 && p.RequestID != "" {
					toInsert = append(toInsert, model.BalanceDebit{
						RequestID:  p.RequestID,
						UserID:     p.UserID,
						BillMicros: p.BillMicros,
						Settled:    false,
						CreatedAt:  p.CreatedAt,
					})
				} else {
					alreadySettled = append(alreadySettled, p.RequestID)
				}
			} else if settled {
				alreadySettled = append(alreadySettled, p.RequestID)
			}
		}
		persisted := make(map[string]struct{}, len(existing)+len(toInsert))
		for _, ex := range existing {
			persisted[ex.RequestID] = struct{}{}
		}
		if len(toInsert) > 0 {
			if err := b.writer.Write(func() error {
				return b.db.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "request_id"}},
					DoNothing: true,
				}).CreateInBatches(&toInsert, 500).Error
			}); err != nil {
				slog.Error("recover balance debits from call_logs", "count", len(toInsert), "err", err)
				b.ackPersisted(persisted, touched)
				return
			}
			for _, r := range toInsert {
				touched[r.UserID] = struct{}{}
				persisted[r.RequestID] = struct{}{}
			}
		}
		b.ackPersisted(persisted, touched)
		if len(alreadySettled) > 0 {
			var res *gorm.DB
			b.writer.Write(func() error {
				res = b.db.Model(&model.CallLog{}).
					Where("request_id IN ? AND prepaid_debit = ?", alreadySettled, true).
					Update("prepaid_debit", false)
				return res.Error
			})
			if res.Error != nil {
				slog.Error("clear prepaid_debit marker on call_logs", "count", len(alreadySettled), "err", res.Error)
				return
			}
			if res.RowsAffected == 0 {
				slog.Warn("clear prepaid_debit marker made no progress", "count", len(alreadySettled))
				return
			}
		}
		if len(pending) < 1000 {
			return
		}
	}
}

func (b *balanceTracker) settleUnsettledLocked(touched map[uint]struct{}) {
	for {
		limit := 1000
		if b.writer.Interactive() {
			limit = 128
		}
		var rows []model.BalanceDebit
		if err := b.db.Where("settled = ?", false).Order("id ASC").Limit(limit).Find(&rows).Error; err != nil || len(rows) == 0 {
			return
		}
		byUser := make(map[uint][]model.BalanceDebit)
		for _, r := range rows {
			byUser[r.UserID] = append(byUser[r.UserID], r)
		}
		settledAny := false
		for uid, list := range byUser {
			ids := make([]uint, 0, len(list))
			reqIDs := make([]string, 0, len(list))
			var total int64
			for _, r := range list {
				ids = append(ids, r.ID)
				reqIDs = append(reqIDs, r.RequestID)
				total += r.BillMicros
			}
			err := b.writer.Write(func() error {
				return b.db.Transaction(func(tx *gorm.DB) error {
					res := tx.Model(&model.BalanceDebit{}).Where("id IN ? AND settled = ?", ids, false).Update("settled", true)
					if res.Error != nil {
						return res.Error
					}
					if res.RowsAffected == 0 {
						return nil
					}
					if int(res.RowsAffected) != len(ids) {
						return gorm.ErrInvalidTransaction
					}
					if err := tx.Model(&model.User{}).Where("id = ?", uid).
						UpdateColumn("balance_micros", gorm.Expr("balance_micros - ?", total)).Error; err != nil {
						return err
					}
					if len(reqIDs) > 0 {
						// Clear prepaid_debit on already-committed call_logs; if a log commits later,
						// recoverFromCallLogsLocked sees settled=true in balance_debits and clears it.
						if err := tx.Model(&model.CallLog{}).Where("request_id IN ?", reqIDs).Update("prepaid_debit", false).Error; err != nil {
							return err
						}
					}
					return nil
				})
			})
			if err != nil {
				slog.Error("settle balance debits", "user_id", uid, "count", len(ids), "total_micros", total, "err", err)
			} else {
				settledAny = true
				touched[uid] = struct{}{}
				b.mu.Lock()
				b.entryLocked(uid).stateGen++
				b.mu.Unlock()
			}
		}
		if !settledAny || len(rows) < limit {
			return
		}
	}
}

// pruneSettled deletes old settled balance_debits rows in batches until caught up,
// releasing flushMu between batches so ongoing debit flushes are never blocked during
// large backlog cleanups.
func (b *balanceTracker) pruneSettled() {
	if b.db == nil {
		return
	}
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for b.pruneSettledBatch(cutoff) {
	}
}

func (b *balanceTracker) pruneSettledBatch(cutoff time.Time) bool {
	b.flushMu.Lock()
	defer b.flushMu.Unlock()
	var rows []struct {
		ID        uint
		RequestID string
	}
	if err := b.db.Model(&model.BalanceDebit{}).
		Select("id, request_id").
		Where("settled = ? AND created_at < ?", true, cutoff).
		Order("id ASC").
		Limit(2000).
		Find(&rows).Error; err != nil || len(rows) == 0 {
		return false
	}
	ids := make([]uint, len(rows))
	reqIDs := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
		reqIDs[i] = r.RequestID
	}
	var deleted int64
	err := b.writer.Write(func() error {
		return b.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&model.CallLog{}).Where("request_id IN ? AND prepaid_debit = ?", reqIDs, true).Update("prepaid_debit", false).Error; err != nil {
				return err
			}
			res := tx.Where("id IN ? AND settled = ?", ids, true).Delete(&model.BalanceDebit{})
			deleted = res.RowsAffected
			return res.Error
		})
	})
	if err != nil {
		slog.Error("prune settled balance debits", "count", len(ids), "err", err)
		return false
	}
	return deleted > 0 && len(rows) == 2000
}

// ---- Trailing 5h / 24h spend window tracker (O(1) 24 hourly ring buckets per user) ----

type userWindow struct {
	buckets [24]struct {
		hour   int64 // unix hour (unix / 3600)
		micros int64
	}
}

type windowTracker struct {
	mu sync.RWMutex
	m  map[uint]*userWindow
}

func newWindowTracker(db *gorm.DB) *windowTracker {
	w := &windowTracker{m: map[uint]*userWindow{}}
	w.hydrate(db)
	return w
}

// hydrate restores the last 24 hours of per-user spend from persisted call_logs so
// 5h and 24h spending caps survive process restarts without resetting to zero.
func (w *windowTracker) hydrate(db *gorm.DB) {
	if db == nil {
		return
	}
	now := time.Now()
	curH := now.Unix() / 3600
	cutoff := now.Add(-24 * time.Hour)
	var rows []struct {
		UserID     uint
		BillMicros int64
		CreatedAt  time.Time
	}
	if err := db.Model(&model.CallLog{}).
		Select("user_id, bill_micros, created_at").
		Where("created_at >= ? AND user_id > 0 AND bill_micros > 0", cutoff).
		Find(&rows).Error; err != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, r := range rows {
		h := r.CreatedAt.Unix() / 3600
		age := curH - h
		if age < 0 || age >= 24 {
			continue
		}
		idx := ((h % 24) + 24) % 24
		uw := w.m[r.UserID]
		if uw == nil {
			uw = &userWindow{}
			w.m[r.UserID] = uw
		}
		if uw.buckets[idx].hour != h {
			uw.buckets[idx].hour = h
			uw.buckets[idx].micros = 0
		}
		uw.buckets[idx].micros += r.BillMicros
	}
}

func (w *windowTracker) add(userID uint, billMicros int64) {
	if userID == 0 || billMicros <= 0 {
		return
	}
	curH := time.Now().Unix() / 3600
	idx := ((curH % 24) + 24) % 24
	w.mu.Lock()
	uw := w.m[userID]
	if uw == nil {
		uw = &userWindow{}
		w.m[userID] = uw
	}
	if uw.buckets[idx].hour != curH {
		uw.buckets[idx].hour = curH
		uw.buckets[idx].micros = 0
	}
	uw.buckets[idx].micros += billMicros
	w.mu.Unlock()
}

func (w *windowTracker) check(userID uint, cap5h, cap24h int64) *GatewayError {
	if cap5h <= 0 && cap24h <= 0 {
		return nil
	}
	curH := time.Now().Unix() / 3600
	w.mu.RLock()
	uw := w.m[userID]
	if uw == nil {
		w.mu.RUnlock()
		return nil
	}
	var sum5h, sum24h int64
	for i := 0; i < 24; i++ {
		age := curH - uw.buckets[i].hour
		if age >= 0 && age < 24 {
			sum24h += uw.buckets[i].micros
			if age < 5 {
				sum5h += uw.buckets[i].micros
			}
		}
	}
	w.mu.RUnlock()
	if cap5h > 0 && sum5h >= cap5h {
		return ErrWindow5hQuotaExceeded
	}
	if cap24h > 0 && sum24h >= cap24h {
		return ErrWindow24hQuotaExceeded
	}
	return nil
}
