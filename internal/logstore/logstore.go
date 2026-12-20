// Package logstore persists call logs durably and maintains hourly rollups.
//
// Metering must not be lost, so records are appended to an on-disk journal in the
// request path (cheap, sequential write) and a background writer moves them into the
// database in transactions that insert the raw logs and update the hourly rollup
// together. A checkpoint records how far the journal has been committed; on restart the
// uncommitted tail is replayed. call_logs.request_id is unique, so replaying a batch that
// was already committed is a no-op.
package logstore

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"yzapi/internal/model"
)

const (
	journalFile     = "calls.jsonl"
	checkpointFile  = "calls.ckpt"
	rotateAfter     = 32 << 20 // truncate the journal once fully committed and larger than this
	batchMax        = 500
	overflowMax     = 32768
	syncInterval    = time.Second
	pollInterval    = 500 * time.Millisecond
	maxRetryBackoff = 5 * time.Second
)

type Store struct {
	sqlite  *SQLiteWriter
	db      *gorm.DB
	retDays func() int

	mu       sync.Mutex // guards journal append state
	path     string
	ckptPath string
	f        *os.File
	size     int64 // logical end of journal (bytes appended)
	dirty    bool  // bytes written since last fsync
	syncEach bool  // fsync on every Record (YZAPI_JOURNAL_FSYNC=always)
	overflow []*model.CallLog
	fixCost  func(*model.CallLog) // converts records journaled by an older binary into the cost ledger

	ckpt         atomic.Int64 // committed offset
	gen          atomic.Int64 // journal generation (bumped on rotation), mirrored in the database
	sharedState  bool         // mirror journal_state in DB only on single-instance SQLite (multi-instance PG keeps per-host local journals)
	notify       chan struct{}
	stop         chan struct{}
	closeOnce    sync.Once
	wg           sync.WaitGroup
	dropped      atomic.Int64
	replayed     atomic.Int64
	failures     atomic.Int64
	syncFailures atomic.Int64
	lastOK       atomic.Int64 // unix seconds of last successful commit
}

// New opens (or creates) the journal under dataDir/data/journal and starts the writer.
// The uncommitted journal tail is replayed before New returns so restarts never lose
// records that reached the journal.
// Option configures a Store before it replays the journal or starts any goroutine.
type Option func(*Store)

// WithCostFixer installs the hook applied to every record before it is committed. It is
// a constructor option, not a setter, so the very first replay (which happens inside
// New) already goes through it and nothing can race the background writer.
func WithCostFixer(fn func(*model.CallLog)) Option { return func(s *Store) { s.fixCost = fn } }

func New(db *gorm.DB, dataDir string, retentionDays func() int, opts ...Option) (*Store, error) {
	dir := filepath.Join(dataDir, "data", "journal")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	s := &Store{db: db, retDays: retentionDays, path: filepath.Join(dir, journalFile),
		ckptPath: filepath.Join(dir, checkpointFile), sharedState: db.Dialector.Name() == "sqlite",
		notify: make(chan struct{}, 1), stop: make(chan struct{}),
		syncEach: os.Getenv("YZAPI_JOURNAL_FSYNC") == "always"}
	if s.sharedState {
		s.sqlite = newSQLiteWriter()
	}
	for _, o := range opts {
		o(s)
	}
	if err := s.openJournal(); err != nil {
		return nil, err
	}
	// Reconcile the two checkpoints on single-instance SQLite. The database boundary is
	// written in the same transaction as the commit, the file checkpoint only afterwards,
	// so after a crash between the two the database is ahead and wins. Multi-instance
	// PostgreSQL deployments keep per-host local journals and must never share one DB
	// offset across hosts.
	if s.sharedState {
		if gen, off, ok, err := JournalState(db); err == nil {
			s.gen.Store(gen)
			if ok && off > s.ckpt.Load() && s.lineBoundary(off) {
				s.ckpt.Store(off)
				if werr := os.WriteFile(s.ckptPath, []byte(strconv.FormatInt(off, 10)), 0o640); werr != nil {
					slog.Warn("writing the journal checkpoint failed", "err", werr)
				}
			}
			if err := saveJournalState(db, gen, s.ckpt.Load()); err != nil {
				slog.Warn("recording the journal boundary failed; backups taken before the next commit replay the whole journal", "err", err)
			}
		} else {
			slog.Warn("reading the journal boundary failed", "err", err)
		}
	}
	if n, err := s.drain(); err != nil {
		slog.Warn("journal replay incomplete; will keep retrying in background", "err", err, "replayed", n)
	} else if n > 0 {
		slog.Info("replayed journal records into the database", "records", n)
	}
	// Databases from before the purge marker existed: assume everything older than the
	// current retention window may already be gone (conservative for rebuilds). This must
	// succeed, otherwise a later rebuild could not tell purged hours from empty ones.
	if _, ok, err := PurgedBefore(db); err != nil {
		return nil, err
	} else if !ok {
		if err := setPurgedBefore(db, s.cutoff()); err != nil {
			return nil, fmt.Errorf("initialise purge boundary: %w", err)
		}
	}
	if err := s.upgradeUsageRollup(); err != nil {
		return nil, fmt.Errorf("upgrade usage rollup: %w", err)
	}
	s.wg.Add(3)
	go s.writer()
	go s.syncer()
	go s.janitor()
	return s, nil
}

// purgedKey is the settings row that records how far raw call logs have been purged.
// Rebuilding the rollup for hours before it would replace real history with zeros.
const purgedKey = "logs_purged_before"

// journalStateKey stores "<generation>:<offset>" in the settings table: the journal
// offset up to which every record is committed, written in the same transaction as the
// commit itself. A database snapshot therefore carries its own exact replay boundary,
// which a backup uses as the restored checkpoint (see internal/backup). Rotation bumps
// the generation, because offsets restart at 0.
const journalStateKey = "journal_state"

// RotateMu serialises journal rotation against a backup's copy of the journal files
// (process-wide, across Store instances): a copy taken under it and the generation read
// with it describe the same file contents.
var RotateMu sync.Mutex

// JournalState returns the committed journal boundary recorded in db. ok is false when
// none has been recorded (databases written before this marker existed).
func JournalState(db *gorm.DB) (gen, offset int64, ok bool, err error) {
	var row model.Setting
	if err := db.Where("key = ?", journalStateKey).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, 0, false, nil
		}
		return 0, 0, false, err
	}
	g, o, found := strings.Cut(row.Value, ":")
	if !found {
		return 0, 0, false, fmt.Errorf("journal state %q is malformed", row.Value)
	}
	if gen, err = strconv.ParseInt(g, 10, 64); err != nil {
		return 0, 0, false, fmt.Errorf("journal state %q is malformed", row.Value)
	}
	if offset, err = strconv.ParseInt(o, 10, 64); err != nil || offset < 0 {
		return 0, 0, false, fmt.Errorf("journal state %q is malformed", row.Value)
	}
	return gen, offset, true, nil
}

func saveJournalState(db *gorm.DB, gen, offset int64) error {
	return db.Save(&model.Setting{Key: journalStateKey, Value: strconv.FormatInt(gen, 10) + ":" + strconv.FormatInt(offset, 10), UpdatedAt: time.Now()}).Error
}

// PurgedBefore returns the persisted purge boundary. ok is false only when no boundary
// has ever been written; a failed read or an unparsable value is an error, which callers
// must treat as "unknown completeness", never as "nothing was purged".
func PurgedBefore(db *gorm.DB) (t time.Time, ok bool, err error) {
	var row model.Setting
	if err := db.Where("key = ?", purgedKey).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, fmt.Errorf("read purge boundary: %w", err)
	}
	t, perr := time.Parse(time.RFC3339, row.Value)
	if perr != nil {
		return time.Time{}, false, fmt.Errorf("purge boundary %q is malformed: %w", row.Value, perr)
	}
	return t, true, nil
}

// setPurgedBefore advances the persisted purge boundary (it never moves backwards).
func setPurgedBefore(db *gorm.DB, t time.Time) error {
	cur, ok, err := PurgedBefore(db)
	if err != nil {
		return err
	}
	if ok && !t.After(cur) {
		return nil
	}
	return db.Save(&model.Setting{Key: purgedKey, Value: t.UTC().Format(time.RFC3339), UpdatedAt: time.Now()}).Error
}

// maintMu serialises raw-log purging against rollup rebuilds within this process, so a
// rebuild cannot check the boundary and then aggregate hours the janitor is deleting.
// (Multi-instance deployments on PostgreSQL run the janitor on every instance; a rebuild
// there should be issued while no instance is inside its hourly cleanup.)
var maintMu sync.Mutex

func (s *Store) cutoff() time.Time {
	days := s.retDays()
	if days <= 0 {
		days = 30
	}
	return time.Now().AddDate(0, 0, -days)
}

func (s *Store) openJournal() error {
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	size := st.Size()
	// Drop a partially written last line (crash mid-append), scanning backwards in chunks
	// so a torn line larger than 1 MiB never truncates earlier valid records.
	if size > 0 {
		lastByte := make([]byte, 1)
		if _, err := f.ReadAt(lastByte, size-1); err == nil && lastByte[0] != '\n' {
			const chunk = 1 << 20
			pos := size
			newSize := int64(0)
			buf := make([]byte, chunk)
			for pos > 0 {
				n := min(pos, int64(chunk))
				pos -= n
				if _, err := f.ReadAt(buf[:n], pos); err != nil {
					newSize = size // do not discard on read error
					break
				}
				if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
					newSize = pos + int64(i) + 1
					break
				}
			}
			size = newSize
			_ = f.Truncate(size)
		}
	}
	if _, err := f.Seek(size, io.SeekStart); err != nil {
		f.Close()
		return err
	}
	ck := int64(0)
	if b, err := os.ReadFile(s.ckptPath); err == nil {
		if v, err := strconv.ParseInt(string(bytes.TrimSpace(b)), 10, 64); err == nil && v >= 0 && v <= size {
			ck = v
		}
	}
	s.f, s.size = f, size
	s.ckpt.Store(ck)
	return nil
}

// lineBoundary reports whether off is a valid checkpoint for the open journal: within
// the file and either 0 or just after a newline.
func (s *Store) lineBoundary(off int64) bool {
	if off < 0 || off > s.size {
		return false
	}
	if off == 0 {
		return true
	}
	b := make([]byte, 1)
	if _, err := s.f.ReadAt(b, off-1); err != nil {
		return false
	}
	return b[0] == '\n'
}

// Record appends a call log to the journal. It never blocks on the database.
//
// Durability boundary, stated precisely:
//   - When write(2) succeeds, the record is in the OS page cache before Record returns:
//     it survives a crash of this process, not a power loss.
//   - The syncer fsyncs dirty bytes about once per second; with YZAPI_JOURNAL_FSYNC=always
//     Record fsyncs before returning. A failed fsync leaves the bytes marked dirty (retried
//     on the next tick) and is counted in Stats.SyncFailures / yzapi_metering_sync_failures_total,
//     so "always" cannot promise stable storage when the device itself fails.
//   - If write(2) fails, the record is kept in memory only (Stats.OverflowRecords) and is
//     lost if the process dies before the journal becomes writable again; once the overflow
//     is full further records are dropped and counted.
//
// Callers needing a hard guarantee should alert on overflow_records, dirty and sync_failures.
func (s *Store) Record(l *model.CallLog) { s.RecordDurable(l) }

// RecordDurable is Record reporting whether the record reached the journal (write(2)
// succeeded). false means it is held in memory only (see HasPending) or was dropped, and
// is lost if the process exits before the journal becomes writable again.
func (s *Store) RecordDurable(l *model.CallLog) bool {
	b, err := json.Marshal(l)
	if err != nil {
		s.dropped.Add(1)
		return false
	}
	b = append(b, '\n')
	s.mu.Lock()
	if s.f != nil {
		var n int
		if n, err = s.f.Write(b); err == nil {
			s.size += int64(len(b))
			s.dirty = true
			if s.syncEach {
				if serr := s.f.Sync(); serr != nil {
					// Keep dirty so the periodic syncer retries; count it for /metrics.
					s.syncFailures.Add(1)
				} else {
					s.dirty = false
				}
			}
		} else if n > 0 {
			// A short write left a torn line; drop it so the next record starts clean.
			_ = s.f.Truncate(s.size)
			_, _ = s.f.Seek(s.size, io.SeekStart)
		}
	} else {
		err = errors.New("journal closed")
	}
	if err != nil {
		// Disk problem: keep the record in memory so a transient error still loses nothing.
		if len(s.overflow) < overflowMax {
			s.overflow = append(s.overflow, l)
		} else if n := s.dropped.Add(1); n == 1 || n%1000 == 0 {
			slog.Error("journal unavailable and overflow full, dropping records", "err", err, "dropped_total", n)
		}
	}
	s.mu.Unlock()
	s.wake()
	return err == nil
}

// Writable reports whether records currently reach the journal: it is open and nothing
// waits in the in-memory overflow (a failed write leaves the record there until the
// journal takes it). Callers about to start work whose charge must not be lost check it
// first; it is a snapshot, so they still use RecordDurable's answer for the record.
func (s *Store) Writable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.f != nil && len(s.overflow) == 0
}

// HasPending reports whether a record with this request ID is held in the in-memory
// overflow (journal unwritable), i.e. recorded but neither durable nor committed yet.
func (s *Store) HasPending(requestID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.overflow {
		if l.RequestID == requestID {
			return true
		}
	}
	return false
}

func (s *Store) wake() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// Stats for /metrics and the settings page.
type Stats struct {
	PendingBytes    int64      `json:"pending_bytes"`
	OverflowRecords int        `json:"overflow_records"` // held only in memory (journal unwritable)
	Dirty           bool       `json:"dirty"`            // bytes written but not yet fsynced
	Dropped         int64      `json:"dropped"`
	Replayed        int64      `json:"replayed"`
	Failures        int64      `json:"write_failures"`
	SyncFailures    int64      `json:"sync_failures"`
	LastCommit      *time.Time `json:"last_commit_at"`
	PurgedBefore    *time.Time `json:"purged_before"`  // raw logs older than this are gone; rebuilds refuse earlier hours
	AttemptsSince   *time.Time `json:"attempts_since"` // rollup hours from here carry attempt counts / attribution; earlier ones were never recorded
}

func (s *Store) Stats() Stats {
	s.mu.Lock()
	size, overflow, dirty := s.size, len(s.overflow), s.dirty
	s.mu.Unlock()
	st := Stats{PendingBytes: size - s.ckpt.Load(), OverflowRecords: overflow, Dirty: dirty, Dropped: s.dropped.Load(),
		Replayed: s.replayed.Load(), Failures: s.failures.Load(), SyncFailures: s.syncFailures.Load()}
	if pb, ok, err := PurgedBefore(s.db); err == nil && ok {
		st.PurgedBefore = &pb
	}
	if u, err := readUsageUpgrade(s.db); err == nil && u != nil {
		since := u.AttemptsSince
		st.AttemptsSince = &since
	}
	if t := s.lastOK.Load(); t > 0 {
		tt := time.Unix(t, 0)
		st.LastCommit = &tt
	}
	return st
}

// Dropped reports records lost for good (journal unwritable and overflow full).
func (s *Store) Dropped() int64 { return s.dropped.Load() }

func (s *Store) writer() {
	defer s.wg.Done()
	poll := time.NewTicker(pollInterval)
	defer poll.Stop()
	backoff := time.Duration(0)
	for {
		select {
		case <-s.notify:
			// The journal is already durable under the configured policy.
			// Coalesce wakeups, never writes or fsyncs, during stored turns.
			if s.sqlite.Interactive() {
				time.Sleep(5 * time.Millisecond)
			}
		case <-poll.C:
		case <-s.stop:
			for i := 0; i < 3; i++ {
				if _, err := s.drain(); err == nil {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
			s.fsync()
			return
		}
		if backoff > 0 {
			time.Sleep(backoff)
		}
		if _, err := s.drain(); err != nil {
			if n := s.failures.Add(1); n == 1 || n%50 == 0 {
				slog.Error("committing journal to database failed; will retry", "err", err, "failures", n)
			}
			backoff = min(max(backoff*2, 200*time.Millisecond), maxRetryBackoff)
		} else {
			backoff = 0
		}
	}
}

// syncer flushes the journal to stable storage on its own schedule so a stalled database
// commit or retry backoff cannot delay it.
func (s *Store) syncer() {
	defer s.wg.Done()
	t := time.NewTicker(syncInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.fsync()
		case <-s.stop:
			return
		}
	}
}

// fsync flushes dirty journal bytes. On failure the data stays marked dirty so the next
// tick retries, and the failure is counted so operators can see it.
func (s *Store) fsync() {
	s.mu.Lock()
	if s.dirty && s.f != nil {
		if err := s.f.Sync(); err != nil {
			s.syncFailures.Add(1)
			if n := s.syncFailures.Load(); n == 1 || n%100 == 0 {
				slog.Warn("journal fsync failed; retrying", "err", err, "failures", n)
			}
		} else {
			s.dirty = false
		}
	}
	s.mu.Unlock()
}

// drain commits every uncommitted journal record (and overflow records) to the database.
func (s *Store) drain() (int, error) {
	total := 0
	for {
		limit := batchMax
		if s.sqlite.Interactive() {
			limit = 24
		}
		batch, next, err := s.readBatch(limit)
		if err != nil {
			return total, err
		}
		// Overflow records are copied into the batch but only removed after the commit
		// succeeds, so a database failure keeps them for the next attempt.
		s.mu.Lock()
		took := 0
		if len(batch) < limit && len(s.overflow) > 0 {
			took = min(limit-len(batch), len(s.overflow))
			batch = append(batch, s.overflow[:took]...)
		}
		s.mu.Unlock()
		if len(batch) == 0 {
			// Advance past skipped/corrupt lines so the checkpoint catches up to s.size
			// and rotation is never permanently stalled.
			if next > s.ckpt.Load() {
				if s.sharedState {
					_ = saveJournalState(s.db, s.gen.Load(), next)
				}
				s.ckpt.Store(next)
				_ = os.WriteFile(s.ckptPath, []byte(strconv.FormatInt(next, 10)), 0o640)
			}
			s.maybeRotate()
			return total, nil
		}
		if err := s.sqlite.Write(func() error { return s.commitAt(batch, next) }); err != nil {
			return total, err
		}
		if took > 0 {
			s.mu.Lock()
			s.overflow = append(s.overflow[:0], s.overflow[took:]...)
			s.mu.Unlock()
		}
		s.ckpt.Store(next)
		_ = os.WriteFile(s.ckptPath, []byte(strconv.FormatInt(next, 10)), 0o640)
		s.lastOK.Store(time.Now().Unix())
		total += len(batch)
	}
}

// readBatch parses up to batchMax journal lines starting at the checkpoint.
func (s *Store) readBatch(limit int) ([]*model.CallLog, int64, error) {
	s.mu.Lock()
	end := s.size
	s.mu.Unlock()
	start := s.ckpt.Load()
	if start >= end {
		return nil, start, nil
	}
	f, err := os.Open(s.path)
	if err != nil {
		return nil, start, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(io.NewSectionReader(f, start, end-start), int(min(end-start, 256<<10)))
	var batch []*model.CallLog
	off := start
	for len(batch) < limit {
		line, err := r.ReadBytes('\n')
		if err != nil {
			break // EOF or a partial line: stop before it
		}
		off += int64(len(line))
		var l model.CallLog
		if json.Unmarshal(line, &l) != nil || l.RequestID == "" {
			continue // corrupt line: skip it rather than block the journal forever
		}
		l.ID = 0
		batch = append(batch, &l)
	}
	return batch, off, nil
}

// commit inserts the batch and updates the hourly rollup in one transaction, skipping
// request ids that already exist so replays are idempotent.
func (s *Store) commit(batch []*model.CallLog) error { return s.commitAt(batch, -1) }

// commitAt commits a batch and, when next >= 0, records next as the committed journal
// boundary in the same transaction.
func (s *Store) commitAt(batch []*model.CallLog, next int64) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if next >= 0 && s.sharedState {
			if err := saveJournalState(tx, s.gen.Load(), next); err != nil {
				return err
			}
		}
		ids := make([]string, 0, len(batch))
		for _, l := range batch {
			ids = append(ids, l.RequestID)
		}
		var existing []string
		if err := tx.Model(&model.CallLog{}).Where("request_id IN ?", ids).Pluck("request_id", &existing).Error; err != nil {
			return err
		}
		skip := make(map[string]bool, len(existing))
		for _, id := range existing {
			skip[id] = true
		}
		fresh := make([]*model.CallLog, 0, len(batch))
		seen := map[string]bool{}
		for _, l := range batch {
			if skip[l.RequestID] || seen[l.RequestID] {
				s.replayed.Add(1)
				continue
			}
			seen[l.RequestID] = true
			fresh = append(fresh, l)
		}
		if len(fresh) == 0 {
			return nil
		}
		for _, l := range fresh {
			normalizeLegacyUsage(l) // journal written by an older binary
			if s.fixCost != nil {
				s.fixCost(l)
			}
			normalizeLegacyBill(l)
		}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "request_id"}}, DoNothing: true}).
			CreateInBatches(fresh, 256).Error; err != nil {
			return err
		}
		return applyRollup(tx, fresh)
	})
}

type dimKey struct {
	hour                            int64
	user, group, key, account       uint
	provider, reqModel, mg, apiType string
}

// Aggregate folds call logs into hourly rows (exported for the rebuild tool).
// logAttempt is the subset of the gateway's per-attempt record that accounting needs.
type logAttempt struct {
	AccountID        uint   `json:"account_id"`
	Provider         string `json:"provider"`
	UsageStatus      string `json:"usage_status"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	CostMicros       int64  `json:"cost_micros"`
}

// Aggregate folds call logs into hourly rows. Request-level counters go to the account
// that answered (CallLog.AccountID); tokens go to the account of the attempt that
// consumed them, so a request retried across accounts is one request whose tokens are
// split by attempt. Any difference between the request totals and the attempt totals
// (logs written before attempts carried usage) stays on the answering account, so user,
// group and key totals always equal the request totals. Both the live commit path and
// Rebuild use this function.
func Aggregate(batch []*model.CallLog) []*model.UsageHourly {
	agg := map[dimKey]*model.UsageHourly{}
	row := func(l *model.CallLog, h time.Time, accountID uint, provider string) *model.UsageHourly {
		k := dimKey{h.Unix(), l.UserID, l.GroupID, l.APIKeyID, accountID, provider, l.RequestModel, l.ModelGroup, l.APIType}
		u, ok := agg[k]
		if !ok {
			u = &model.UsageHourly{Hour: h, UserID: l.UserID, GroupID: l.GroupID, APIKeyID: l.APIKeyID, AccountID: accountID,
				Provider: provider, RequestModel: l.RequestModel, ModelGroup: l.ModelGroup, APIType: l.APIType}
			agg[k] = u
		}
		return u
	}
	for _, l := range batch {
		h := l.CreatedAt.Truncate(time.Hour)
		u := row(l, h, l.AccountID, l.Provider)
		u.Requests++
		if l.Result == "success" {
			u.Success++
		} else {
			u.Failed++
		}
		u.CachedTokens += l.CachedTokens
		u.LatencyMs += l.LatencyMs
		if l.UsageStatus == model.UsagePartial || l.UsageStatus == model.UsageUnknown {
			u.UnknownUsage++
		}
		// A row whose currency is unverified is counted, never summed as USD.
		costOK := l.CostLedger != model.CostLedgerUnverified
		if !costOK {
			u.CostUnverified++
		}
		var attempts []logAttempt
		if len(l.Attempts) > 0 {
			_ = json.Unmarshal([]byte(l.Attempts), &attempts)
		}
		var ap, ac, acost int64
		for _, a := range attempts {
			au := row(l, h, a.AccountID, a.Provider)
			au.Attempts++
			if a.UsageStatus != model.UsageConfirmed && a.UsageStatus != model.UsagePartial {
				continue
			}
			au.PromptTokens += a.PromptTokens
			au.CompletionTokens += a.CompletionTokens
			au.TotalTokens += a.PromptTokens + a.CompletionTokens
			ap += a.PromptTokens
			ac += a.CompletionTokens
			if costOK {
				au.CostMicros += a.CostMicros
				acost += a.CostMicros
			}
		}
		if costOK {
			u.BillMicros += l.BillMicros // the charge is the caller's, booked on the answering account
		}
		if rcost := l.CostMicros - acost; costOK && rcost > 0 {
			u.CostMicros += rcost // cost not attributable to an attempt stays on the answering account
		}
		// Whatever the request knows beyond its attempts is booked on the answering
		// account: prompt / completion remainders (legacy logs without per-attempt usage)
		// and any total-only remainder (provider-reported tokens outside prompt and
		// completion, kept by normalizeLegacyUsage). The invariant is that the rollup's
		// TotalTokens for a request always equals CallLog.TotalTokens, which is what
		// Reconcile checks.
		rp, rc := max(l.PromptTokens-ap, 0), max(l.CompletionTokens-ac, 0)
		rt := max(l.TotalTokens-(ap+ac)-rp-rc, 0)
		u.PromptTokens += rp
		u.CompletionTokens += rc
		u.TotalTokens += rp + rc + rt
	}
	out := make([]*model.UsageHourly, 0, len(agg))
	for _, u := range agg {
		out = append(out, u)
	}
	return out
}

func applyRollup(tx *gorm.DB, batch []*model.CallLog) error {
	for _, u := range Aggregate(batch) {
		err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "hour"}, {Name: "user_id"}, {Name: "group_id"}, {Name: "api_key_id"}, {Name: "account_id"},
				{Name: "provider"}, {Name: "request_model"}, {Name: "model_group"}, {Name: "api_type"}},
			DoUpdates: clause.Assignments(map[string]any{
				"requests":          gorm.Expr("usage_hourlies.requests + ?", u.Requests),
				"attempts":          gorm.Expr("COALESCE(usage_hourlies.attempts, 0) + ?", u.Attempts), // column added later; old rows may hold NULL
				"success":           gorm.Expr("usage_hourlies.success + ?", u.Success),
				"failed":            gorm.Expr("usage_hourlies.failed + ?", u.Failed),
				"prompt_tokens":     gorm.Expr("usage_hourlies.prompt_tokens + ?", u.PromptTokens),
				"completion_tokens": gorm.Expr("usage_hourlies.completion_tokens + ?", u.CompletionTokens),
				"total_tokens":      gorm.Expr("usage_hourlies.total_tokens + ?", u.TotalTokens),
				"cached_tokens":     gorm.Expr("usage_hourlies.cached_tokens + ?", u.CachedTokens),
				"unknown_usage":     gorm.Expr("usage_hourlies.unknown_usage + ?", u.UnknownUsage),
				"latency_ms":        gorm.Expr("usage_hourlies.latency_ms + ?", u.LatencyMs),
				"cost_micros":       gorm.Expr("COALESCE(usage_hourlies.cost_micros, 0) + ?", u.CostMicros),
				"cost_unverified":   gorm.Expr("COALESCE(usage_hourlies.cost_unverified, 0) + ?", u.CostUnverified),
				"bill_micros":       gorm.Expr("COALESCE(usage_hourlies.bill_micros, 0) + ?", u.BillMicros),
			}),
		}).Create(u).Error
		if err != nil {
			return err
		}
	}
	return nil
}

// ErrRebuildOutsideRetention is returned when a rebuild range reaches into hours whose
// raw logs may already have been purged: rebuilding there would erase real history.
var ErrRebuildOutsideRetention = errors.New("range starts before the log retention window; raw logs are no longer complete")

// RebuildAllowed reports whether [from, ...] lies entirely inside the retention window.
// A one-hour margin protects against the janitor running while the rebuild executes.
func RebuildAllowed(from time.Time, retentionDays int, now time.Time) bool {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	oldest := now.AddDate(0, 0, -retentionDays).Add(time.Hour)
	return !from.Truncate(time.Hour).Before(oldest.Truncate(time.Hour))
}

// Rebuild recomputes the hourly rollup for [from, to] from the raw call logs. Callers
// must check RebuildAllowed first (Rebuild enforces it too).
func Rebuild(db *gorm.DB, from, to time.Time, retentionDays int) (hours int, rows int, err error) {
	if !RebuildAllowed(from, retentionDays, time.Now()) {
		return 0, 0, ErrRebuildOutsideRetention
	}
	corrected := 0
	defer func() {
		if err == nil && corrected > 0 {
			slog.Info("rebuild corrected request-level usage of legacy call logs from their attempt records", "rows", corrected)
		}
	}()
	from = from.Truncate(time.Hour)
	to = to.Truncate(time.Hour).Add(time.Hour)
	maintMu.Lock()
	defer maintMu.Unlock()
	err = db.Transaction(func(tx *gorm.DB) error {
		// The persisted purge boundary wins over the current retention setting: raising
		// the retention later does not bring purged raw logs back. It is checked inside
		// the transaction and under the maintenance lock; a read failure refuses the
		// rebuild because completeness cannot be established.
		if err := purgeBoundaryAllows(tx, from); err != nil {
			return err
		}
		if err := tx.Where("hour >= ? AND hour < ?", from, to).Delete(&model.UsageHourly{}).Error; err != nil {
			return err
		}
		for h := from; h.Before(to); h = h.Add(time.Hour) {
			var logs []*model.CallLog
			if err := tx.Where("created_at >= ? AND created_at < ?", h, h.Add(time.Hour)).Find(&logs).Error; err != nil {
				return err
			}
			if len(logs) == 0 {
				continue
			}
			hours++
			for _, l := range logs {
				if !normalizeLegacyUsage(l) {
					continue
				}
				// Older gateways stored only the final attempt's usage on the request; the
				// attempt records are the evidence, so the request row is corrected here in
				// the same transaction and flagged, keeping logs, rollup and reconcile aligned.
				err := tx.Model(&model.CallLog{}).Where("id = ?", l.ID).Updates(map[string]any{
					"prompt_tokens": l.PromptTokens, "completion_tokens": l.CompletionTokens, "total_tokens": l.TotalTokens,
					"usage_status": l.UsageStatus, "tokens_known": l.TokensKnown, "usage_corrected": true}).Error
				if err != nil {
					return err
				}
				corrected++
			}
			agg := Aggregate(logs)
			rows += len(agg)
			if err := tx.CreateInBatches(agg, 256).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return hours, rows, err
}

// Mismatch is one hour whose rollup differs from the raw logs.
// normalizeLegacyBill gives a record written before price coefficients (1.0.58 and
// older, replayed from the journal after an upgrade) the bill it had then: its cost at
// coefficient 1. 1.0.59+ always stamps a coefficient >= 0.01.
func normalizeLegacyBill(l *model.CallLog) {
	if l.BillFactor > 0 {
		return
	}
	l.BillFactor = 1
	if l.CostLedger != model.CostLedgerUnverified {
		l.BillMicros = l.CostMicros
	}
}

type Mismatch struct {
	Hour             time.Time `json:"hour"`
	LogRequests      int64     `json:"log_requests"`
	RollupRequests   int64     `json:"rollup_requests"`
	LogTokens        int64     `json:"log_tokens"`
	RollupTokens     int64     `json:"rollup_tokens"`
	LogCost          int64     `json:"log_cost"`          // ledger micros, unverified rows excluded
	RollupCost       int64     `json:"rollup_cost"`       // ledger micros
	LogUnverified    int64     `json:"log_unverified"`    // requests whose cost currency is unverified
	RollupUnverified int64     `json:"rollup_unverified"` // the rollup's count of the same
	LogBill          int64     `json:"log_bill"`          // billed amount, ledger micros, unverified rows excluded
	RollupBill       int64     `json:"rollup_bill"`
}

// normalizeLegacyUsage re-derives a request's usage from its attempt records when the
// two disagree. Gateways before round 8 stored only the final attempt's usage on the
// request (a retried request lost the failed attempt's tokens; a passed-through 400 with
// usage was stored as 0 / none). The fold used here is the same one finish() applies to
// live requests, so a corrected row is exactly what the current gateway would have
// written. Rows whose attempts carry no usage evidence at all are left alone. Returns
// true when the row was changed; calling it again is a no-op.
func normalizeLegacyUsage(l *model.CallLog) bool {
	if len(l.Attempts) == 0 {
		return false
	}
	var attempts []logAttempt
	if json.Unmarshal([]byte(l.Attempts), &attempts) != nil {
		return false
	}
	var hasUnknown, hasPartial, hasConfirmed, evidence bool
	var p, c int64
	for _, a := range attempts {
		switch a.UsageStatus {
		case model.UsageConfirmed:
			hasConfirmed, evidence = true, true
			p += a.PromptTokens
			c += a.CompletionTokens
		case model.UsagePartial:
			hasPartial, evidence = true, true
			p += a.PromptTokens
			c += a.CompletionTokens
		case model.UsageUnknown, model.UsageNone:
			evidence = true
			if a.UsageStatus == model.UsageUnknown {
				hasUnknown = true
			}
		}
	}
	if !evidence {
		return false
	}
	status := model.UsageNone
	switch {
	case hasUnknown:
		status = model.UsageUnknown
	case hasPartial:
		status = model.UsagePartial
	case hasConfirmed:
		status = model.UsageConfirmed
	}
	if p+c == l.PromptTokens+l.CompletionTokens && status == l.UsageStatus {
		return false
	}
	if p+c < l.PromptTokens+l.CompletionTokens {
		// The request knows more than its attempts (should not happen); never drop tokens.
		return false
	}
	extra := max(l.TotalTokens-l.PromptTokens-l.CompletionTokens, 0) // provider-reported extras (e.g. reasoning)
	l.PromptTokens, l.CompletionTokens = p, c
	l.TotalTokens = p + c + extra
	l.UsageStatus = status
	l.TokensKnown = status == model.UsageConfirmed
	l.UsageCorrected = true
	return true
}

// usageUpgradeKey records the one-time rollup upgrade (attempt attribution + attempts
// column + legacy usage correction). Hours before AttemptsSince have no recorded attempt
// counts: their attempts value is 0 because nothing was recorded, not because nothing
// was attempted.
const usageUpgradeKey = "usage_rollup_upgrade_v2"

// usageUpgradeVersion bumps whenever the rollup derivation changes in a way that makes
// already-upgraded databases rebuild their complete window once more:
//
//	2: per-attempt attribution + attempts column
//	3: total-only remainder (provider extras kept by normalizeLegacyUsage) enters the rollup
const usageUpgradeVersion = 3

type usageUpgrade struct {
	Version       int       `json:"version"`
	At            time.Time `json:"at"`
	AttemptsSince time.Time `json:"attempts_since"`
	Hours         int       `json:"hours"`
}

func readUsageUpgrade(db *gorm.DB) (*usageUpgrade, error) {
	var row model.Setting
	if err := db.Where("key = ?", usageUpgradeKey).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var u usageUpgrade
	if err := json.Unmarshal([]byte(row.Value), &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// upgradeUsageRollup runs once per database: fills NULL attempts left by a nullable
// column, then rebuilds every hour whose raw logs are still complete so the rollup
// carries real attempt counts and per-attempt attribution, and legacy under-reported
// requests are corrected. Hours before the window keep their old rollup (attempts 0 =
// not recorded). Safe to re-run: the marker is only written after success.
func (s *Store) upgradeUsageRollup() error {
	done, err := readUsageUpgrade(s.db)
	if err != nil {
		return err
	}
	if done != nil && done.Version >= usageUpgradeVersion {
		return nil
	}
	if err := s.db.Exec("UPDATE usage_hourlies SET attempts = 0 WHERE attempts IS NULL").Error; err != nil {
		return err
	}
	now := time.Now()
	from := s.cutoff().Add(time.Hour).Truncate(time.Hour)
	if pb, ok, err := PurgedBefore(s.db); err != nil {
		return err
	} else if ok && pb.Add(time.Hour).Truncate(time.Hour).After(from) {
		from = pb.Add(time.Hour).Truncate(time.Hour)
	}
	var first model.CallLog
	res := s.db.Order("created_at ASC").Limit(1).Find(&first)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 1 && first.CreatedAt.Truncate(time.Hour).After(from) {
		from = first.CreatedAt.Truncate(time.Hour) // nothing older exists: shorter rebuild
	}
	hours, _, err := Rebuild(s.db, from, now, s.retDays())
	if err != nil {
		return err
	}
	if done != nil && done.AttemptsSince.Before(from) {
		from = done.AttemptsSince // attempt counts were already recorded from the earlier upgrade on
	}
	b, _ := json.Marshal(usageUpgrade{Version: usageUpgradeVersion, At: now, AttemptsSince: from, Hours: hours})
	if err := s.db.Save(&model.Setting{Key: usageUpgradeKey, Value: string(b), UpdatedAt: now}).Error; err != nil {
		return err
	}
	slog.Info("usage rollup upgraded: rebuilt from raw logs", "version", usageUpgradeVersion, "from", from, "hours", hours)
	return nil
}

// purgeBoundaryAllows reports whether hours from `from` onwards still have complete raw
// logs according to the persisted boundary.
func purgeBoundaryAllows(db *gorm.DB, from time.Time) error {
	pb, ok, err := PurgedBefore(db)
	if err != nil {
		return err
	}
	if ok && from.Truncate(time.Hour).Before(pb.Add(time.Hour).Truncate(time.Hour)) {
		return ErrRebuildOutsideRetention
	}
	return nil
}

// Reconcile compares raw logs against the rollup per hour and returns the differences.
// Both sides are evaluated on the same whole-hour window [from, to] so a range that
// starts or ends mid-hour cannot produce spurious mismatches.
func Reconcile(db *gorm.DB, from, to time.Time) ([]Mismatch, error) {
	from = from.Truncate(time.Hour)
	toExcl := to.Truncate(time.Hour).Add(time.Hour)
	type hourSum struct {
		Hour                                     time.Time
		Requests, Tokens, Cost, Unverified, Bill int64
	}
	// Bucket raw logs in Go so the query stays portable across SQLite and PostgreSQL.
	var raw []struct {
		CreatedAt   time.Time
		TotalTokens int64
		CostMicros  int64
		CostLedger  string
		BillMicros  int64
	}
	if err := db.Model(&model.CallLog{}).Select("created_at, total_tokens, cost_micros, cost_ledger, bill_micros").Where("created_at >= ? AND created_at < ?", from, toExcl).Scan(&raw).Error; err != nil {
		return nil, err
	}
	byHour := map[int64]*hourSum{}
	for _, r := range raw {
		h := r.CreatedAt.Truncate(time.Hour)
		x, ok := byHour[h.Unix()]
		if !ok {
			x = &hourSum{Hour: h}
			byHour[h.Unix()] = x
		}
		x.Requests++
		x.Tokens += r.TotalTokens
		if r.CostLedger == model.CostLedgerUnverified {
			x.Unverified++
		} else {
			x.Cost += r.CostMicros
			x.Bill += r.BillMicros
		}
	}
	var roll []struct {
		Hour                                     time.Time
		Requests, Tokens, Cost, Unverified, Bill int64
	}
	if err := db.Model(&model.UsageHourly{}).Select("hour, SUM(requests) AS requests, SUM(total_tokens) AS tokens, SUM(COALESCE(cost_micros, 0)) AS cost, SUM(COALESCE(cost_unverified, 0)) AS unverified, SUM(COALESCE(bill_micros, 0)) AS bill").
		Where("hour >= ? AND hour < ?", from, toExcl).Group("hour").Scan(&roll).Error; err != nil {
		return nil, err
	}
	rollMap := map[int64]hourSum{}
	for _, r := range roll {
		rollMap[r.Hour.Unix()] = hourSum{Hour: r.Hour, Requests: r.Requests, Tokens: r.Tokens, Cost: r.Cost, Unverified: r.Unverified, Bill: r.Bill}
	}
	mismatch := func(l, r hourSum) Mismatch {
		return Mismatch{Hour: l.Hour, LogRequests: l.Requests, RollupRequests: r.Requests, LogTokens: l.Tokens, RollupTokens: r.Tokens,
			LogCost: l.Cost, RollupCost: r.Cost, LogUnverified: l.Unverified, RollupUnverified: r.Unverified, LogBill: l.Bill, RollupBill: r.Bill}
	}
	var out []Mismatch
	for k, l := range byHour {
		r := rollMap[k]
		if r.Requests != l.Requests || r.Tokens != l.Tokens || r.Cost != l.Cost || r.Unverified != l.Unverified || r.Bill != l.Bill {
			out = append(out, mismatch(*l, r))
		}
	}
	for k, r := range rollMap {
		if _, ok := byHour[k]; !ok && (r.Requests != 0 || r.Tokens != 0 || r.Cost != 0 || r.Unverified != 0 || r.Bill != 0) {
			out = append(out, mismatch(hourSum{Hour: time.Unix(k, 0)}, r))
		}
	}
	return out, nil
}

// maybeRotate truncates a fully committed, large journal so it does not grow forever.
func (s *Store) maybeRotate() {
	RotateMu.Lock()
	defer RotateMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil || s.size < rotateAfter || s.ckpt.Load() != s.size {
		return
	}
	// New generation first (SQLite only): a backup never sees new-generation offsets paired
	// with the old generation's content. On a failed truncate the old boundary is put back.
	gen := s.gen.Load()
	if s.sharedState {
		if err := saveJournalState(s.db, gen+1, 0); err != nil {
			return
		}
	}
	if err := s.f.Truncate(0); err != nil {
		if s.sharedState {
			_ = saveJournalState(s.db, gen, s.size)
		}
		return
	}
	s.gen.Store(gen + 1)
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		return
	}
	s.size = 0
	s.ckpt.Store(0)
	_ = os.WriteFile(s.ckptPath, []byte("0"), 0o640)
}

func (s *Store) janitor() {
	defer s.wg.Done()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	s.cleanup()
	for {
		select {
		case <-t.C:
			s.cleanup()
		case <-s.stop:
			return
		}
	}
}

func (s *Store) cleanup() {
	s.cleanupNow()
}

func (s *Store) sqliteWrite(fn func() error) error {
	if s.sqlite == nil {
		return fn()
	}
	return s.sqlite.Write(fn)
}

func (s *Store) cleanupNow() {
	maintMu.Lock()
	defer maintMu.Unlock()
	cutoff := s.cutoff()
	// Persist the boundary first: if we crash mid-delete, rebuilds still refuse the range.
	if err := s.sqliteWrite(func() error { return setPurgedBefore(s.db, cutoff) }); err != nil {
		slog.Warn("could not record purge boundary; skipping cleanup this round", "err", err)
		return
	}
	for _, tbl := range []any{&model.CallLog{}, &model.RouteDecision{}, &model.AuditLog{}} {
		// Delete in real bounded batches (GORM ignores .Limit() on Delete) so SQLite
		// and PostgreSQL do not hold a single long write lock.
		limit := 5000
		if s.sqlite != nil && s.sqlite.Interactive() {
			limit = 1000
		}
		for i := 0; i < 100; i++ {
			var ids []uint
			if err := s.db.Model(tbl).Where("created_at < ?", cutoff).Limit(limit).Pluck("id", &ids).Error; err != nil {
				slog.Warn("log cleanup select failed", "err", err)
				break
			}
			if len(ids) == 0 {
				break
			}
			if err := s.sqliteWrite(func() error { return s.db.Where("id IN ?", ids).Delete(tbl).Error }); err != nil {
				slog.Warn("log cleanup delete failed", "err", err)
				break
			}
			if len(ids) < limit {
				break
			}
		}
	}
	_ = s.sqliteWrite(func() error {
		return s.db.Where("hour < ?", cutoff.AddDate(0, 0, -365)).Delete(&model.UsageHourly{}).Error
	})
	s.cleanupCustomTasks(cutoff)
}

// minCustomTaskRetention keeps asynchronous task bindings for at least a week whatever
// the log retention, so a short retention cannot orphan a task the client still polls.
const minCustomTaskRetention = 7 * 24 * time.Hour

// cleanupCustomTasks removes settled (billed / abandoned) task bindings older than the
// later of the log cutoff and one week. Unsettled rows stay until they settle.
func (s *Store) cleanupCustomTasks(cutoff time.Time) {
	taskCutoff := cutoff
	if floor := time.Now().Add(-minCustomTaskRetention); taskCutoff.After(floor) {
		taskCutoff = floor
	}
	settled := []string{model.TaskBillingBilled, model.TaskBillingAbandoned}
	limit := 5000
	if s.sqlite != nil && s.sqlite.Interactive() {
		limit = 1000
	}
	for i := 0; i < 100; i++ {
		var ids []uint
		if err := s.db.Model(&model.CustomTask{}).Where("created_at < ? AND billing_state IN ? AND NOT (native = ? AND endpoint = ?)", taskCutoff, settled, true, "/files").
			Limit(limit).Pluck("id", &ids).Error; err != nil {
			slog.Warn("custom task cleanup select failed", "err", err)
			return
		}
		if len(ids) == 0 {
			return
		}
		if err := s.sqliteWrite(func() error { return s.db.Where("id IN ?", ids).Delete(&model.CustomTask{}).Error }); err != nil {
			slog.Warn("custom task cleanup delete failed", "err", err)
			return
		}
		if len(ids) < limit {
			return
		}
	}
}

// Close flushes the journal and commits what it can within ctx.
func (s *Store) Close(ctx context.Context) {
	s.closeOnce.Do(func() {
		close(s.stop)
	})
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	s.mu.Lock()
	if s.f != nil {
		_ = s.f.Sync()
		_ = s.f.Close()
		s.f = nil
	}
	s.mu.Unlock()
}
