package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"gorm.io/gorm"

	"yzapi/internal/model"
)

const (
	// maxTaskTracking: a task no answer has settled after this long is abandoned (a later
	// client query can still settle it while the binding exists).
	maxTaskTracking = 72 * time.Hour
	// pendingLogGrace keeps the reconciler away from settlements a request is finishing.
	pendingLogGrace = 30 * time.Second
	reconcileBatch  = 20
	reconcileLogs   = 50
	reconcileProbes = 4 // concurrent upstream queries per round
)

// taskPollBackoff is the wait before the next reconciler query, by attempts made so far
// (the first query happens firstTaskPoll after creation).
var taskPollBackoff = []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 60 * time.Minute}

func nextTaskPoll(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > len(taskPollBackoff) {
		return taskPollBackoff[len(taskPollBackoff)-1]
	}
	return taskPollBackoff[attempts-1]
}

// reconcileTasks runs every reconcileEvery until Close: it finishes settlements left in
// pending_log (a crash between the claim and the log) and queries tasks no client has
// polled, so a task is charged even if its result is never fetched through the gateway.
func (g *Gateway) reconcileTasks() {
	defer g.wg.Done()
	t := time.NewTicker(g.reconcileEvery)
	defer t.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-t.C:
			g.ReconcileTasksOnce(g.stopCtx)
		}
	}
}

// ReconcileTasksOnce runs one reconciliation round (exported for tests and tools).
func (g *Gateway) ReconcileTasksOnce(ctx context.Context) {
	now := time.Now()
	var logs []model.CustomTask
	if err := g.db.Where("billing_state = ? AND updated_at < ?", model.TaskBillingPendingLog, now.Add(-pendingLogGrace)).
		Order("id").Limit(reconcileLogs).Find(&logs).Error; err != nil {
		slog.Warn("reconcile async tasks: list pending settlements", "err", err)
	}
	for i := range logs {
		g.recordTaskBilling(&logs[i])
	}

	var due []model.CustomTask
	if err := g.db.Where("billing_state = ? AND next_poll_at <= ?", model.TaskBillingPending, now).
		Order("next_poll_at").Limit(reconcileBatch).Find(&due).Error; err != nil {
		slog.Warn("reconcile async tasks: list due tasks", "err", err)
		return
	}
	sem := make(chan struct{}, reconcileProbes)
	var wg sync.WaitGroup
	for i := range due {
		task := &due[i]
		// Claim this round's query with an integer compare-and-set (timestamps do not
		// compare reliably across drivers); only the instance that wins asks upstream.
		next := now.Add(nextTaskPoll(task.PollAttempts + 1))
		res := g.db.Model(&model.CustomTask{}).
			Where("id = ? AND billing_state = ? AND poll_attempts = ?", task.ID, model.TaskBillingPending, task.PollAttempts).
			Updates(map[string]any{"poll_attempts": task.PollAttempts + 1, "next_poll_at": next, "updated_at": now})
		if res.Error != nil || res.RowsAffected != 1 {
			continue
		}
		task.PollAttempts++
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			g.reconcileTask(ctx, task)
		}()
	}
	wg.Wait()
}

func (g *Gateway) abandonTask(task *model.CustomTask, reason string) {
	res := g.db.Model(&model.CustomTask{}).Where("id = ? AND billing_state = ?", task.ID, model.TaskBillingPending).
		Updates(map[string]any{"billing_state": model.TaskBillingAbandoned, "next_poll_at": nil, "updated_at": time.Now()})
	if res.Error == nil && res.RowsAffected == 1 {
		slog.Warn("async task abandoned by the reconciler", "task", task.ID, "task_id", task.TaskID, "account", task.AccountName, "reason", reason)
	}
}

// reconcileTask queries one task at its account and settles it when terminal.
func (g *Gateway) reconcileTask(ctx context.Context, task *model.CustomTask) {
	if time.Since(task.CreatedAt) > maxTaskTracking {
		g.abandonTask(task, "not settled within 72h")
		return
	}
	up, ok := g.snap.get().Accounts[task.AccountID]
	if !ok || !supportsTask(up, task) {
		// Only a deleted account ends tracking; a disabled account or a removed path may
		// come back, so the task just waits for the next round (or the 72h limit).
		var acc model.Account
		if err := g.db.Select("id").First(&acc, task.AccountID).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			g.abandonTask(task, "account deleted")
		}
		return
	}
	ctr := g.accounts.get(up.ID)
	if !ctr.tryAcquire(int64(up.MaxConcurrency)) {
		return // the account is busy serving clients; try next round
	}
	defer ctr.release()
	timeout := time.Duration(g.settings.Get().Performance.RequestTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := g.taskRequest(cctx, up, task, http.MethodGet, "", "", nil, "", http.Header{"Accept": {"application/json"}})
	if err != nil {
		slog.Warn("reconcile async task: upstream query failed", "task", task.ID, "err", err)
		return
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		g.abandonTask(task, "upstream answered 404")
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTaskJSONBytes))
		if err != nil {
			return
		}
		g.trySettleAsyncTask(task, raw)
	}
	// 429 / 5xx / other: stay pending, the backoff already moved next_poll_at.
}

// Close stops the gateway's background loops (quota refresh, task reconciliation) and
// waits for a running reconciliation round, so its last settlement is recorded before
// the call log store closes. Safe to call more than once.
func (g *Gateway) Close() {
	g.stopOnce.Do(func() {
		close(g.stop)
		g.stopCancel() // abort upstream queries in flight instead of waiting out their timeout
		g.health.close()
		if c := g.probeClient.Load(); c != nil {
			c.CloseIdleConnections()
		}
		clearProxyPool(&g.probeProxies)
	})
	g.wg.Wait()
}
