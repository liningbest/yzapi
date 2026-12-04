package logstore

import (
	"context"
	"testing"
	"time"

	"yzapi/internal/model"
)

// Settled task bindings are purged after max(retention, 7 days); unsettled ones and
// anything younger than a week stay, whatever the log retention.
func TestCustomTaskCleanupKeepsAWeekAndUnsettled(t *testing.T) {
	db := testDB(t)
	s, err := New(db, t.TempDir(), func() int { return 1 })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	now := time.Now()
	rows := []struct {
		id    string
		state string
		age   time.Duration
		keep  bool
	}{
		{"billed-3d", model.TaskBillingBilled, 3 * 24 * time.Hour, true},        // > retention, < 7 days
		{"billed-8d", model.TaskBillingBilled, 8 * 24 * time.Hour, false},       // settled and old
		{"abandoned-8d", model.TaskBillingAbandoned, 8 * 24 * time.Hour, false}, // settled and old
		{"pending-30d", model.TaskBillingPending, 30 * 24 * time.Hour, true},    // never purged unsettled
		{"pending-log-30d", model.TaskBillingPendingLog, 30 * 24 * time.Hour, true},
	}
	for i, r := range rows {
		ct := model.CustomTask{UserID: 1, Endpoint: "/t", TaskID: r.id, AccountID: 1, BillingState: r.state}
		if err := db.Create(&ct).Error; err != nil {
			t.Fatal(i, err)
		}
		db.Model(&ct).Update("created_at", now.Add(-r.age))
	}
	s.cleanup()
	for _, r := range rows {
		var n int64
		db.Model(&model.CustomTask{}).Where("task_id = ?", r.id).Count(&n)
		if (n == 1) != r.keep {
			t.Fatalf("%s kept=%v want %v", r.id, n == 1, r.keep)
		}
	}
}
