package gateway

import (
	"sync"
	"time"

	"yzapi/internal/model"
)

// One caller commits a group; all callers wait for its result. There is
// no timer, background queue, or shutdown window with uncommitted IDs.
type responseBindings struct {
	mu   sync.Mutex
	open *bindingGroup
	busy bool
}

type bindingGroup struct {
	once sync.Once
	rows []*model.CustomTask
	ok   []bool
}

func (g *Gateway) observeBinding(start time.Time) {
	g.Metrics.Binding.Observe(time.Since(start).Seconds())
}

func (g *Gateway) insertSyncBinding(row *model.CustomTask) bool {
	lane := g.logs.SQLiteWriter()
	if lane == nil {
		return g.insertTask(row)
	}
	lane.MarkBinding()
	start := time.Now()
	q := &g.bindings
	q.mu.Lock()
	// The overwhelmingly common case is one stored response at a time. Keep
	// that path to one writer call and avoid allocating a batch/Once pair. A
	// concurrent caller observes busy and joins a bounded group below.
	if q.open == nil && !q.busy {
		q.busy = true
		q.mu.Unlock()
		var saved bool
		lane.Write(func() error { saved = g.insertTaskNow(row); return nil })
		q.mu.Lock()
		q.busy = false
		q.mu.Unlock()
		g.observeBinding(start)
		if !saved {
			g.Metrics.BindingFailed.Inc()
		}
		return saved
	}
	b := q.open
	if b == nil || len(b.rows) >= 32 {
		b = &bindingGroup{}
		q.open = b
	}
	idx := len(b.rows)
	b.rows = append(b.rows, row)
	q.mu.Unlock()
	b.once.Do(func() {
		lane.Write(func() error {
			q.mu.Lock()
			if q.open == b {
				q.open = nil
			}
			q.mu.Unlock()
			b.ok = make([]bool, len(b.rows))
			if len(b.rows) > 1 {
				// A failed multi-row INSERT (notably an ID collision) must
				// not set generated IDs on rows retried through the owner check.
				copies := make([]model.CustomTask, len(b.rows))
				for i, r := range b.rows {
					copies[i] = *r
				}
				if g.db.Create(&copies).Error == nil {
					for i, r := range b.rows {
						*r = copies[i]
						b.ok[i] = true
					}
					return nil
				}
			}
			for i, r := range b.rows {
				b.ok[i] = g.insertTaskNow(r)
			}
			return nil
		})
	})
	g.observeBinding(start)
	if !b.ok[idx] {
		g.Metrics.BindingFailed.Inc()
	}
	return b.ok[idx]
}
