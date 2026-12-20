package logstore

import (
	"sync/atomic"
	"time"

	"yzapi/internal/metrics"
)

// SQLiteWriter coordinates the busy writers of one Store, never reads or
// PostgreSQL. Queue before borrowing a pooled connection so readers can still
// get one. Callers must not nest writes or hold a connection while waiting.
type SQLiteWriter struct {
	slot       chan struct{}
	recent     atomic.Int64
	waiting    atomic.Int64
	wait, hold *metrics.Histogram
}

func newSQLiteWriter() *SQLiteWriter {
	bounds := []float64{.0001, .0005, .001, .002, .005, .01, .025, .05, .1, .25, .5, 1, 5}
	return &SQLiteWriter{slot: make(chan struct{}, 1), wait: metrics.NewHistogram(bounds), hold: metrics.NewHistogram(bounds)}
}

func (s *Store) SQLiteWriter() *SQLiteWriter {
	if s == nil {
		return nil
	}
	return s.sqlite
}

func (w *SQLiteWriter) Write(fn func() error) error {
	if w == nil {
		return fn()
	}
	start := time.Now()
	w.waiting.Add(1)
	w.slot <- struct{}{}
	w.waiting.Add(-1)
	acquired := time.Now()
	w.wait.Observe(acquired.Sub(start).Seconds())
	defer func() { <-w.slot; w.hold.Observe(time.Since(acquired).Seconds()) }()
	return fn()
}

// Keep accounting transactions short while responses are waiting for IDs.
// Preserve large bulk batches for replay and storage-free traffic.
func (w *SQLiteWriter) MarkBinding() { w.recent.Store(time.Now().UnixMilli()) }
func (w *SQLiteWriter) Interactive() bool {
	return w != nil && time.Now().UnixMilli()-w.recent.Load() < 500
}

func (w *SQLiteWriter) Metrics(out *metrics.Writer) {
	if w == nil {
		return
	}
	out.Gauge("yzapi_sqlite_writers_waiting", "Queued journal, task and debit writers", float64(w.waiting.Load()))
	out.Histogram("yzapi_sqlite_writer_wait_seconds", "Wait before acquiring the SQLite write slot", w.wait)
	out.Histogram("yzapi_sqlite_writer_hold_seconds", "Time holding the SQLite write slot", w.hold)
}
