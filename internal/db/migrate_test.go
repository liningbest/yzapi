package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

	"yzapi/internal/config"
	"yzapi/internal/model"
)

// oldCallLog mirrors the pre-upgrade schema: request_id had a plain index named
// idx_call_logs_request_id, which AutoMigrate alone will not turn into a unique one.
type oldCallLog struct {
	ID        uint   `gorm:"primaryKey"`
	RequestID string `gorm:"size:40;index"`
	Result    string `gorm:"size:16"`
}

func (oldCallLog) TableName() string { return "call_logs" }

func TestMigrateCallLogRequestIDUpgradesOldSchema(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&oldCallLog{}); err != nil {
		t.Fatal(err)
	}
	db.Create(&[]oldCallLog{{RequestID: "dup", Result: "old"}, {RequestID: "dup", Result: "new"}, {RequestID: "solo"}})

	if err := migrateCallLogRequestID(db); err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.CallLog{}); err != nil {
		t.Fatal(err)
	}
	if !db.Migrator().HasIndex(&model.CallLog{}, "uq_call_logs_request_id") {
		t.Fatal("unique index missing after upgrade")
	}
	var rows []model.CallLog
	db.Order("id").Find(&rows)
	if len(rows) != 2 || rows[0].RequestID != "dup" || rows[0].Result != "new" {
		t.Fatalf("expected duplicates collapsed to the newest row, got %+v", rows)
	}
	// The upsert used by the journal writer must now be accepted.
	err = db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "request_id"}}, DoNothing: true}).
		Create(&model.CallLog{RequestID: "dup"}).Error
	if err != nil {
		t.Fatalf("ON CONFLICT insert failed after migration: %v", err)
	}
}

// A database upgraded once with a nullable attempts column (NULL on old rows) must
// survive the switch to NOT NULL: SQLite rebuilds the table and would reject NULLs.
func TestMigrateUsageHourlyAttemptsFillsNulls(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.UsageHourly{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("ALTER TABLE usage_hourlies DROP COLUMN attempts").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("ALTER TABLE usage_hourlies ADD COLUMN attempts bigint").Error; err != nil {
		t.Fatal(err)
	}
	db.Exec("INSERT INTO usage_hourlies (hour, user_id, group_id, api_key_id, account_id, provider, request_model, model_group, api_type, requests, success, failed, prompt_tokens, completion_tokens, total_tokens, cached_tokens, unknown_usage, latency_ms) VALUES ('2026-09-01 10:00:00', 1, 1, 0, 2, 'openai', 'm', '', 'text', 1, 1, 0, 5, 0, 5, 0, 0, 0)")
	if err := db.AutoMigrate(&model.UsageHourly{}); err == nil {
		t.Log("driver accepted NULL on NOT NULL rebuild; migration still must zero it")
	}
	if err := migrateUsageHourlyAttempts(db); err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.UsageHourly{}); err != nil {
		t.Fatalf("AutoMigrate after fill: %v", err)
	}
	var row model.UsageHourly
	if err := db.First(&row).Error; err != nil || row.Attempts != 0 || row.TotalTokens != 5 {
		t.Fatalf("row after migration: %+v %v", row, err)
	}
	var nulls int64
	db.Raw("SELECT COUNT(*) FROM usage_hourlies WHERE attempts IS NULL").Scan(&nulls)
	if nulls != 0 {
		t.Fatalf("%d NULL attempts remain", nulls)
	}
}

// Upgrading to billed amounts (1.0.59): rows written before coefficients existed were
// charged at cost, so the first start fills bill = cost (coefficient 1) on logs and
// rollups; unverified-currency logs are left out; a second start changes nothing.
func TestMigrateBillBackfill(t *testing.T) {
	cfg := &config.Config{DBDSN: filepath.Join(t.TempDir(), "y.db")}
	db, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"ALTER TABLE usage_hourlies DROP COLUMN bill_micros",
		"ALTER TABLE call_logs DROP COLUMN bill_micros",
		"ALTER TABLE call_logs DROP COLUMN bill_factor",
		"DELETE FROM settings WHERE key = '" + billBackfillMarker + "'", // a pre-1.0.59 database has no marker
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	db.Exec("INSERT INTO call_logs (request_id, cost_micros, cost_ledger, created_at) VALUES ('a', 700, 'USD', CURRENT_TIMESTAMP), ('b', 900, 'unverified', CURRENT_TIMESTAMP)")
	db.Exec("INSERT INTO usage_hourlies (hour, user_id, group_id, api_key_id, account_id, provider, request_model, model_group, api_type, requests, success, failed, prompt_tokens, completion_tokens, total_tokens, cached_tokens, unknown_usage, latency_ms, attempts, cost_micros) VALUES ('2026-09-01 10:00:00', 1, 1, 0, 2, 'openai', 'm', '', 'text', 1, 1, 0, 5, 0, 5, 0, 0, 0, 1, 700)")
	sqlDB, _ := db.DB()
	sqlDB.Close()

	check := func() {
		t.Helper()
		db, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { s, _ := db.DB(); s.Close() }()
		var ls []model.CallLog
		db.Order("request_id").Find(&ls)
		if len(ls) != 2 || ls[0].BillMicros != 700 || ls[0].BillFactor != 1 || ls[1].BillMicros != 0 || ls[1].BillFactor != 0 {
			t.Fatalf("logs %+v", ls)
		}
		var h model.UsageHourly
		db.First(&h)
		if h.BillMicros != 700 {
			t.Fatalf("rollup bill %d", h.BillMicros)
		}
	}
	check()
	check()
}

// An upgrade interrupted after the columns were added but before the backfill committed
// (columns present, marker absent) finishes the backfill on the next start; rows that
// 1.0.59 already billed are left alone.
func TestMigrateBillBackfillResumesAfterInterruption(t *testing.T) {
	cfg := &config.Config{DBDSN: filepath.Join(t.TempDir(), "y.db")}
	db, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("DELETE FROM settings WHERE key = ?", billBackfillMarker)
	db.Exec("INSERT INTO call_logs (request_id, cost_micros, cost_ledger, bill_micros, bill_factor, created_at) VALUES ('old', 700, 'USD', 0, 0, CURRENT_TIMESTAMP), ('new', 1000, 'USD', 2000, 2, CURRENT_TIMESTAMP)")
	db.Exec("INSERT INTO usage_hourlies (hour, user_id, group_id, api_key_id, account_id, provider, request_model, model_group, api_type, requests, success, failed, prompt_tokens, completion_tokens, total_tokens, cached_tokens, unknown_usage, latency_ms, attempts, cost_micros, bill_micros) VALUES ('2026-09-01 10:00:00', 1, 1, 0, 2, 'openai', 'm', '', 'text', 1, 1, 0, 5, 0, 5, 0, 0, 0, 1, 700, 0), ('2026-09-01 11:00:00', 1, 1, 0, 2, 'openai', 'm', '', 'text', 1, 1, 0, 5, 0, 5, 0, 0, 0, 1, 1000, 2000)")
	s, _ := db.DB()
	s.Close()

	db, err = Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s, _ := db.DB(); s.Close() }()
	var ls []model.CallLog
	db.Order("request_id").Find(&ls)
	if len(ls) != 2 || ls[0].RequestID != "new" || ls[0].BillMicros != 2000 || ls[0].BillFactor != 2 || ls[1].BillMicros != 700 || ls[1].BillFactor != 1 {
		t.Fatalf("logs after resumed backfill %+v", ls)
	}
	var hs []model.UsageHourly
	db.Order("hour").Find(&hs)
	if len(hs) != 2 || hs[0].BillMicros != 700 || hs[1].BillMicros != 2000 {
		t.Fatalf("rollups after resumed backfill %+v", hs)
	}
	var n int64
	db.Model(&model.Setting{}).Where("key = ?", billBackfillMarker).Count(&n)
	if n != 1 {
		t.Fatal("marker not written")
	}
}

// An hour holding both old calls (no coefficient) and calls 1.0.59 already billed gets
// the old calls' cost added to the rows they were booked on (700 + 2000 = 2700), a
// legacy row of the same hour without a bill gets its old calls' cost, and an older hour
// whose logs are purged gets bill = cost.
func TestMigrateBillBackfillMixedHour(t *testing.T) {
	cfg := &config.Config{DBDSN: filepath.Join(t.TempDir(), "y.db")}
	db, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("DELETE FROM settings WHERE key = ?", billBackfillMarker)
	h := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	for _, l := range []model.CallLog{
		{RequestID: "old", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 700, CostLedger: model.CostLedgerUSD, CreatedAt: h.Add(5 * time.Minute)},
		{RequestID: "old-other-key", UserID: 3, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 300, CostLedger: model.CostLedgerUSD, CreatedAt: h.Add(6 * time.Minute)},
		{RequestID: "new", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 1000, CostLedger: model.CostLedgerUSD, BillMicros: 2000, BillFactor: 2, CreatedAt: h.Add(40 * time.Minute)},
	} {
		if err := db.Create(&l).Error; err != nil {
			t.Fatal(err)
		}
	}
	db.Exec("UPDATE call_logs SET bill_factor = 0, bill_micros = 0 WHERE request_id LIKE 'old%'")
	for _, r := range []model.UsageHourly{
		{Hour: h, UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 2, CostMicros: 1700, BillMicros: 2000},
		{Hour: h, UserID: 3, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 1, CostMicros: 300},
		{Hour: h.Add(-24 * time.Hour), UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 1, CostMicros: 500},
	} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	s, _ := db.DB()
	s.Close()

	db, err = Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s, _ := db.DB(); s.Close() }()
	var hs []model.UsageHourly
	db.Order("hour, user_id").Find(&hs)
	if len(hs) != 3 || hs[0].BillMicros != 500 || hs[1].BillMicros != 2700 || hs[2].BillMicros != 300 {
		t.Fatalf("rollup bills %v", []int64{hs[0].BillMicros, hs[1].BillMicros, hs[2].BillMicros})
	}
	var sum int64
	db.Model(&model.CallLog{}).Select("SUM(bill_micros)").Where("created_at >= ?", h).Scan(&sum)
	if sum != 3000 {
		t.Fatalf("log bills %d, want 3000", sum)
	}
}

// The same hour written with different offsets (logs in +08:00, the rollup in UTC) is
// stored as different text in SQLite; the backfill must still find the rollup row.
func TestMigrateBillBackfillMixedHourOffsets(t *testing.T) {
	cfg := &config.Config{DBDSN: filepath.Join(t.TempDir(), "y.db")}
	db, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("DELETE FROM settings WHERE key = ?", billBackfillMarker)
	cst := time.FixedZone("CST", 8*3600)
	h := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	for _, l := range []model.CallLog{
		{RequestID: "old", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 700, CostLedger: model.CostLedgerUSD, CreatedAt: h.Add(5 * time.Minute).In(cst)},
		{RequestID: "new", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 1000, CostLedger: model.CostLedgerUSD, BillMicros: 2000, BillFactor: 2, CreatedAt: h.Add(40 * time.Minute).In(cst)},
	} {
		if err := db.Create(&l).Error; err != nil {
			t.Fatal(err)
		}
	}
	db.Exec("UPDATE call_logs SET bill_factor = 0, bill_micros = 0 WHERE request_id = 'old'")
	if err := db.Create(&model.UsageHourly{Hour: h, UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 2, CostMicros: 1700, BillMicros: 2000}).Error; err != nil {
		t.Fatal(err)
	}
	s, _ := db.DB()
	s.Close()

	for i := 0; i < 2; i++ { // a second start must not add it again
		db, err = Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var r model.UsageHourly
		db.Where("user_id = 1").First(&r)
		s, _ := db.DB()
		s.Close()
		if r.BillMicros != 2700 {
			t.Fatalf("start %d: rollup bill %d, want 2700", i+1, r.BillMicros)
		}
	}
}

// A database whose first backfill ran on an early 1.0.59 build (marker written, the
// mixed-offset hour left with only the new bill) is repaired once from its logs; a row
// holding more than its retained logs (an hour at the retention edge) is not lowered.
func TestMigrateBillRepairAfterEarlyBackfill(t *testing.T) {
	cfg := &config.Config{DBDSN: filepath.Join(t.TempDir(), "y.db")}
	db, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("DELETE FROM settings WHERE key = ?", billRepairMarker) // the early build had no repair
	cst := time.FixedZone("CST", 8*3600)
	h := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	for _, l := range []model.CallLog{
		{RequestID: "old", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 700, CostLedger: model.CostLedgerUSD, BillMicros: 700, BillFactor: 1, CreatedAt: h.Add(5 * time.Minute).In(cst)},
		{RequestID: "new", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 1000, CostLedger: model.CostLedgerUSD, BillMicros: 2000, BillFactor: 2, CreatedAt: h.Add(40 * time.Minute).In(cst)},
		{RequestID: "edge", UserID: 4, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 100, CostLedger: model.CostLedgerUSD, BillMicros: 100, BillFactor: 1, CreatedAt: h.Add(-48 * time.Hour)},
	} {
		if err := db.Create(&l).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []model.UsageHourly{
		{Hour: h, UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 2, CostMicros: 1700, BillMicros: 2000},
		{Hour: h.Add(-48 * time.Hour), UserID: 4, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 3, CostMicros: 300, BillMicros: 300},
	} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	s, _ := db.DB()
	s.Close()

	for i := 0; i < 2; i++ {
		db, err = Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var a, e model.UsageHourly
		db.Where("user_id = 1").First(&a)
		db.Where("user_id = 4").First(&e)
		s, _ := db.DB()
		s.Close()
		if a.BillMicros != 2700 || e.BillMicros != 300 {
			t.Fatalf("start %d: rollup bills %d / %d, want 2700 / 300", i+1, a.BillMicros, e.BillMicros)
		}
	}
}

// One rollup key split over two rows (the same hour stored with different offsets) is
// compared by its sum: a correct split is left alone, a short one is raised once.
func TestMigrateBillRepairSplitRows(t *testing.T) {
	for _, tc := range []struct {
		name       string
		a, b, want int64
	}{{"correct", 700, 2000, 2700}, {"short", 700, 1000, 2700}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{DBDSN: filepath.Join(t.TempDir(), "y.db")}
			db, err := Open(cfg)
			if err != nil {
				t.Fatal(err)
			}
			db.Exec("DELETE FROM settings WHERE key = ?", billRepairMarker)
			cst := time.FixedZone("CST", 8*3600)
			h := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
			for _, l := range []model.CallLog{
				{RequestID: "a", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 700, CostLedger: model.CostLedgerUSD, BillMicros: 700, BillFactor: 1, CreatedAt: h.Add(5 * time.Minute)},
				{RequestID: "b", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 1000, CostLedger: model.CostLedgerUSD, BillMicros: 2000, BillFactor: 2, CreatedAt: h.Add(40 * time.Minute).In(cst)},
			} {
				if err := db.Create(&l).Error; err != nil {
					t.Fatal(err)
				}
			}
			for _, r := range []model.UsageHourly{
				{Hour: h, UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 1, CostMicros: 700, BillMicros: tc.a},
				{Hour: h.In(cst), UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 1, CostMicros: 1000, BillMicros: tc.b},
			} {
				if err := db.Create(&r).Error; err != nil {
					t.Fatal(err)
				}
			}
			s, _ := db.DB()
			s.Close()
			for i := 0; i < 2; i++ {
				db, err = Open(cfg)
				if err != nil {
					t.Fatal(err)
				}
				var rows, sum int64
				db.Model(&model.UsageHourly{}).Where("user_id = 1").Count(&rows)
				db.Model(&model.UsageHourly{}).Select("SUM(bill_micros)").Where("user_id = 1").Scan(&sum)
				s, _ := db.DB()
				s.Close()
				if rows != 2 || sum != tc.want {
					t.Fatalf("start %d: %d rows summing %d, want 2 rows summing %d", i+1, rows, sum, tc.want)
				}
			}
		})
	}
}

// An hour the first repair doubled (two rows of one key, each set to the full bill) is
// set back to its logs when the hour is complete: after the recorded purge boundary.
func TestMigrateBillRepairUndoesDoubling(t *testing.T) {
	cfg := &config.Config{DBDSN: filepath.Join(t.TempDir(), "y.db")}
	db, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cst := time.FixedZone("CST", 8*3600)
	h := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	db.Exec("DELETE FROM settings WHERE key = ?", billRepairMarker)
	db.Create(&model.Setting{Key: "migration.bill_backfill_repair", Value: "done", UpdatedAt: time.Now()}) // the first repair ran
	db.Create(&model.Setting{Key: "logs_purged_before", Value: h.Add(-24 * time.Hour).Format(time.RFC3339), UpdatedAt: time.Now()})
	for _, l := range []model.CallLog{
		{RequestID: "a", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 700, CostLedger: model.CostLedgerUSD, BillMicros: 700, BillFactor: 1, CreatedAt: h.Add(5 * time.Minute)},
		{RequestID: "b", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 1000, CostLedger: model.CostLedgerUSD, BillMicros: 2000, BillFactor: 2, CreatedAt: h.Add(40 * time.Minute).In(cst)},
	} {
		if err := db.Create(&l).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []model.UsageHourly{
		{Hour: h, UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 1, CostMicros: 700, BillMicros: 2700},
		{Hour: h.In(cst), UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 1, CostMicros: 1000, BillMicros: 2700},
	} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	s, _ := db.DB()
	s.Close()
	for i := 0; i < 2; i++ {
		db, err = Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		db.Model(&model.UsageHourly{}).Select("SUM(bill_micros)").Where("user_id = 1").Scan(&sum)
		s, _ := db.DB()
		s.Close()
		if sum != 2700 {
			t.Fatalf("start %d: rollup bill %d, want 2700", i+1, sum)
		}
	}
}

// A split hour whose logs were partly purged (SQLite's text comparison with mixed offsets
// can remove logs after the recorded boundary) keeps its correct rollup: the repair never
// lowers a key to an incomplete set of logs.
func TestMigrateBillRepairKeepsPartlyPurgedHour(t *testing.T) {
	cfg := &config.Config{DBDSN: filepath.Join(t.TempDir(), "y.db")}
	db, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cst := time.FixedZone("CST", 8*3600)
	h := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	db.Exec("DELETE FROM settings WHERE key = ?", billRepairMarker)
	db.Create(&model.Setting{Key: "logs_purged_before", Value: h.Add(-24 * time.Hour).Format(time.RFC3339), UpdatedAt: time.Now()})
	// The 700 log of this hour is gone; only the 2,000 one remains.
	if err := db.Create(&model.CallLog{RequestID: "b", UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", CostMicros: 1000, CostLedger: model.CostLedgerUSD, BillMicros: 2000, BillFactor: 2, CreatedAt: h.Add(40 * time.Minute).In(cst)}).Error; err != nil {
		t.Fatal(err)
	}
	for _, r := range []model.UsageHourly{
		{Hour: h, UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 1, CostMicros: 700, BillMicros: 700},
		{Hour: h.In(cst), UserID: 1, GroupID: 1, AccountID: 2, Provider: "openai", RequestModel: "m", APIType: "text", Requests: 1, CostMicros: 1000, BillMicros: 2000},
	} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	s, _ := db.DB()
	s.Close()
	for i := 0; i < 2; i++ {
		db, err = Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		db.Model(&model.UsageHourly{}).Select("SUM(bill_micros)").Where("user_id = 1").Scan(&sum)
		s, _ := db.DB()
		s.Close()
		if sum != 2700 {
			t.Fatalf("start %d: rollup bill %d, want 2700 kept", i+1, sum)
		}
	}
}
