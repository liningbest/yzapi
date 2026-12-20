// Package db opens the database and runs migrations.
package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"yzapi/internal/config"
	"yzapi/internal/model"
	"yzapi/internal/pricing"
	"yzapi/internal/vector"
)

func Open(cfg *config.Config) (*gorm.DB, error) {
	gcfg := &gorm.Config{
		Logger:                                   logger.Default.LogMode(logger.Silent),
		DisableForeignKeyConstraintWhenMigrating: true,
		PrepareStmt:                              true,
		TranslateError:                           true, // driver error codes -> gorm.ErrDuplicatedKey (SQLite 2067, PostgreSQL 23505)
	}
	if cfg.Dev {
		gcfg.Logger = logger.Default.LogMode(logger.Warn)
	}

	var (
		db  *gorm.DB
		err error
	)
	switch cfg.DBDriver {
	case "postgres", "postgresql", "pg":
		if cfg.DBDSN == "" {
			return nil, fmt.Errorf("YZAPI_DB_DSN is required for postgres")
		}
		db, err = gorm.Open(postgres.Open(cfg.DBDSN), gcfg)
		if err != nil {
			return nil, err
		}
		sqlDB, _ := db.DB()
		configurePool(sqlDB, cfg, 50, 10, time.Hour, 0)
	default:
		dsn := cfg.DBDSN
		if dsn == "" {
			dir := filepath.Join(cfg.DataDir, "data", "db")
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return nil, err
			}
			dsn = filepath.Join(dir, "yzapi.db")
		}
		// WAL + busy timeout gives good concurrent read performance on a single node.
		dsn += "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(OFF)&_pragma=cache_size(-65536)"
		db, err = gorm.Open(sqlite.Open(dsn), gcfg)
		if err != nil {
			return nil, err
		}
		sqlDB, _ := db.DB()
		// SQLite allows one writer; keep the pool small to avoid lock churn.
		configurePool(sqlDB, cfg, 8, 8, 0, 0)
	}

	if err := migrateCallLogRequestID(db); err != nil {
		return nil, fmt.Errorf("migrate call_logs.request_id: %w", err)
	}
	if err := migrateUsageHourlyAttempts(db); err != nil {
		return nil, fmt.Errorf("migrate usage_hourlies.attempts: %w", err)
	}
	if err := migrateIdempotencyKeys(db); err != nil {
		return nil, fmt.Errorf("migrate create idempotency keys: %w", err)
	}
	if err := db.AutoMigrate(model.All()...); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := ensureHotPathIndexes(db); err != nil {
		// Indexes are an optional read-path optimization. A second instance may
		// still be finishing the same concurrent build during startup, so do not
		// make a healthy database unavailable just because this best-effort step
		// needs to be retried on the next restart.
		slog.Warn("hot-path PostgreSQL indexes were not created", "err", err)
	}
	if err := migrateBillBackfill(db); err != nil {
		return nil, fmt.Errorf("backfill billed amounts: %w", err)
	}
	if err := migrateBillRepair(db); err != nil {
		return nil, fmt.Errorf("repair billed amounts: %w", err)
	}
	if err := migrateModelPriceKey(db); err != nil {
		return nil, fmt.Errorf("migrate model_prices key: %w", err)
	}
	if err := migrateLegacyCacheWrite1h(db); err != nil {
		return nil, fmt.Errorf("migrate model_prices cache_write_1h: %w", err)
	}
	ensureCanonicalEmailUniqueIndex(db)
	slog.Info("database ready", "driver", cfg.DBDriver)
	return db, nil
}

func configurePool(sqlDB interface {
	SetMaxOpenConns(int)
	SetMaxIdleConns(int)
	SetConnMaxLifetime(time.Duration)
	SetConnMaxIdleTime(time.Duration)
}, cfg *config.Config, defaultOpen, defaultIdle int, defaultLifetime, defaultIdleTime time.Duration) {
	open := cfg.DBMaxOpenConns
	if open <= 0 {
		open = defaultOpen
	}
	idle := cfg.DBMaxIdleConns
	if idle <= 0 {
		idle = defaultIdle
	}
	if idle > open {
		idle = open
	}
	lifetime := cfg.DBConnMaxLifetime
	if lifetime <= 0 {
		lifetime = defaultLifetime
	}
	idleTime := cfg.DBConnMaxIdleTime
	if idleTime <= 0 {
		idleTime = defaultIdleTime
	}
	sqlDB.SetMaxOpenConns(open)
	sqlDB.SetMaxIdleConns(idle)
	sqlDB.SetConnMaxLifetime(lifetime)
	sqlDB.SetConnMaxIdleTime(idleTime)
}

// ensureHotPathIndexes adds only the indexes that are useful for the shared
// PostgreSQL deployment. SQLite already has the corresponding single-column
// indexes and its single-writer path is more sensitive to extra write indexes.
// Concurrent builds keep an existing PostgreSQL service writable while a large
// database adds the indexes. IF NOT EXISTS keeps this migration safe across
// restarts and old databases.
func ensureHotPathIndexes(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	const lockID int64 = 738421906
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return nil
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, lockID) }()
	// Preserve values supplied by the role, database, or DSN. This connection is
	// returned to database/sql after the index work, so session-level SET values
	// must never leak into later migrations or application queries.
	var previousLockTimeout, previousStatementTimeout string
	if err := conn.QueryRowContext(ctx, `SHOW lock_timeout`).Scan(&previousLockTimeout); err != nil {
		return err
	}
	if err := conn.QueryRowContext(ctx, `SHOW statement_timeout`).Scan(&previousStatementTimeout); err != nil {
		return err
	}
	defer func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(resetCtx, `SELECT set_config('lock_timeout', $1, false)`, previousLockTimeout)
		_, _ = conn.ExecContext(resetCtx, `SELECT set_config('statement_timeout', $1, false)`, previousStatementTimeout)
	}()
	// Bound startup waits caused by a long-running transaction or a concurrent
	// deployment. A later instance can retry the optional index build.
	if _, err := conn.ExecContext(ctx, `SET lock_timeout = '2s'`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `SET statement_timeout = '60s'`); err != nil {
		return err
	}
	indexes := []struct {
		name  string
		query string
	}{
		{"idx_balance_debits_user_settled_created", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_balance_debits_user_settled_created ON balance_debits (user_id, settled, created_at)`},
		{"idx_balance_debits_settled_created_id", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_balance_debits_settled_created_id ON balance_debits (settled, created_at, id)`},
		{"idx_custom_tasks_billing_updated_id", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_custom_tasks_billing_updated_id ON custom_tasks (billing_state, updated_at, id)`},
	}
	var firstErr error
	for _, index := range indexes {
		var valid bool
		err := conn.QueryRowContext(ctx, `
			SELECT i.indisvalid
			FROM pg_class c
			JOIN pg_index i ON i.indexrelid = c.oid
			WHERE c.relname = $1
			  AND c.relnamespace = (SELECT oid FROM pg_namespace WHERE nspname = current_schema())`, index.name).Scan(&valid)
		if err == nil && valid {
			continue
		}
		if err != nil && err != sql.ErrNoRows {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err == nil && !valid {
			if _, dropErr := conn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+index.name); dropErr != nil {
				if firstErr == nil {
					firstErr = dropErr
				}
				continue
			}
		}
		if _, createErr := conn.ExecContext(ctx, index.query); createErr != nil {
			if firstErr == nil {
				firstErr = createErr
			}
		}
	}
	return firstErr
}

// migrateIdempotencyKeys prepares databases created before the create idempotency
// keys were enforced (1.0.34+). It runs once, in one transaction, under a database
// level lock on PostgreSQL (several instances may start at once) with the checks
// repeated inside the lock:
//   - duplicate account names are renamed "<name> #<id>" (never deleted, so no
//     credential is lost); every candidate is checked against every name in use and
//     stays valid UTF-8 within the column;
//   - duplicate sensitive words collapse to one row that is enabled if any copy was;
//   - samples get their text hash filled, then duplicates collapse to the copy that
//     carries the live state (enabled, vectorised), merging what the others had
//     (vector, non-empty note, threshold) so no effective rule or vector is lost.
//
// Every dropped row is logged with its content. The unique index of each table is
// created inside the same transaction, right after its cleanup, so the function
// returns with the keys in force: no writer can recreate a duplicate between the
// cleanup and the index (AutoMigrate afterwards finds the indexes present).
func migrateIdempotencyKeys(db *gorm.DB) error {
	need := false
	for _, k := range idempotencyKeys {
		need = need || keyMissing(db, k.table, k.index, k.cols)
	}
	if !need {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "postgres" {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(7461227)").Error; err != nil { // arbitrary constant: idempotency key migration
				return err
			}
		}
		identity, err := currentVectorIdentity(tx)
		if err != nil {
			return fmt.Errorf("resolve the vector identity before de-duplicating samples: %w", err)
		}
		for _, k := range idempotencyKeys {
			if !keyMissing(tx, k.table, k.index, k.cols) {
				continue
			}
			var err error
			switch k.table {
			case "accounts":
				err = migrateAccountNames(tx)
			case "sensitive_words":
				err = migrateDuplicateWords(tx)
			case "audit_samples":
				err = migrateDuplicateSamples(tx, "audit_samples", "policy_group_id", identity)
			case "route_samples":
				err = migrateDuplicateSamples(tx, "route_samples", "label", identity)
			}
			if err != nil {
				return err
			}
			if err := ensureUniqueIndex(tx, k.table, k.index, k.cols); err != nil {
				return err
			}
		}
		return nil
	})
}

// currentVectorIdentity resolves the identity the runtime will stamp on and load
// vectors with, through the same rule as the runtime (vector.Identity: account base
// URL and mapped upstream model). Empty when the vector service is not configured or
// the settings table does not exist yet; a malformed setting or a query error aborts
// the migration rather than letting it pick vectors on a guess.
func currentVectorIdentity(tx *gorm.DB) (string, error) {
	if !tx.Migrator().HasTable("settings") {
		return "", nil
	}
	var raw string
	if err := tx.Raw("SELECT value FROM settings WHERE key = 'vector'").Scan(&raw).Error; err != nil {
		return "", err
	}
	if raw == "" {
		return "", nil
	}
	var v struct {
		AccountID uint   `json:"account_id"`
		Model     string `json:"model"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return "", fmt.Errorf("vector setting is not valid JSON: %w", err)
	}
	r, err := vector.Identity(tx, v.AccountID, v.Model)
	if err != nil {
		return "", err
	}
	return r.Identity, nil
}

// vectorUsable reports whether a stored vector loads under the current identity: the
// engines' rule (exact match, or a legacy vector stored without an identity).
func vectorUsable(stored, identity string) bool {
	return vector.Compatible(stored, identity)
}

// indexDef is what the migration needs to know about one named index.
type indexDef struct {
	unique bool
	plain  bool // no WHERE predicate, no expression column, valid and ready
	cols   []string
}

// describeIndex reads ONE index by name straight from the dialect's catalog, so an
// unrelated index on the same table (an expression index the driver's enumerator
// cannot parse, say) never affects the answer. SQLite: PRAGMA index_list /
// index_xinfo; PostgreSQL: pg_index scoped to the table and current schema. Any other
// dialect is an error (fail closed).
func describeIndex(db *gorm.DB, table, name string) (found bool, d indexDef, err error) {
	switch db.Dialector.Name() {
	case "sqlite", "sqlite3":
		var list []struct {
			Seq     int
			Name    string
			Unique  int
			Origin  string
			Partial int
		}
		if err := db.Raw("PRAGMA index_list(" + quoteIdent(table) + ")").Scan(&list).Error; err != nil {
			return false, d, err
		}
		for _, ix := range list {
			if ix.Name != name {
				continue
			}
			found = true
			d.unique = ix.Unique != 0
			d.plain = ix.Partial == 0
		}
		if !found {
			return false, d, nil
		}
		var xinfo []struct {
			Seqno int
			Cid   int
			Name  *string
			Desc  int
			Coll  string
			Key   int
		}
		if err := db.Raw("PRAGMA index_xinfo(" + quoteIdent(name) + ")").Scan(&xinfo).Error; err != nil {
			return true, d, err
		}
		for _, x := range xinfo {
			if x.Key != 1 {
				continue
			}
			if x.Cid < 0 || x.Name == nil { // -2: expression column
				d.plain = false
				continue
			}
			// The key compares exact strings: a NOCASE / RTRIM collation or a DESC
			// column would change which rows collide, so it is not the managed key.
			if !strings.EqualFold(x.Coll, "BINARY") || x.Desc != 0 {
				d.plain = false
			}
			d.cols = append(d.cols, *x.Name)
		}
		return true, d, nil
	case "postgres":
		var row struct {
			Unique bool
			Plain  bool
			Cols   string
		}
		// plain also requires each key column to use its column's own collation, the
		// type's default operator class and no ordering option, i.e. the semantics of a
		// plain CREATE UNIQUE INDEX (col, ...).
		res := db.Raw(`SELECT i.indisunique AS "unique",
			(i.indpred IS NULL AND i.indexprs IS NULL AND i.indisvalid AND i.indisready
			 AND COALESCE((SELECT bool_and(i.indcollation[k.ord-1] = a.attcollation AND oc.opcdefault AND i.indoption[k.ord-1] = 0)
			 	FROM unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
			 	JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
			 	JOIN pg_opclass oc ON oc.oid = i.indclass[k.ord-1]), false)) AS plain,
			COALESCE((SELECT string_agg(a.attname, ',' ORDER BY k.ord) FROM unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
				JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum), '') AS cols
			FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relname = ? AND i.indrelid = ?::regclass AND n.nspname = current_schema()`, name, table).Scan(&row)
		if res.Error != nil {
			return false, d, res.Error
		}
		if res.RowsAffected == 0 {
			return false, d, nil
		}
		d.unique, d.plain = row.Unique, row.Plain
		if row.Cols != "" {
			d.cols = strings.Split(row.Cols, ",")
		}
		return true, d, nil
	}
	return false, d, fmt.Errorf("cannot verify index %s on %s: unsupported dialect %s", name, table, db.Dialector.Name())
}

func quoteIdent(s string) string { return "\"" + strings.ReplaceAll(s, "\"", "\"\"") + "\"" }

// correctUniqueIndex reports whether table has an index of that name that is UNIQUE
// over exactly these columns in this order, with no predicate and no expression (a
// partial or expression index does not cover the whole table and is not the key). A
// same-named index with any other definition is replaced. Metadata that cannot be
// read is an error (fail closed), never "correct".
func correctUniqueIndex(db *gorm.DB, table, name string, cols []string) (exists, correct bool, err error) {
	found, d, err := describeIndex(db, table, name)
	if err != nil || !found {
		return found, false, err
	}
	if !d.unique || !d.plain || len(d.cols) != len(cols) {
		return true, false, nil
	}
	for i := range cols {
		if d.cols[i] != cols[i] {
			return true, false, nil
		}
	}
	return true, true, nil
}

// ensureUniqueIndex drops a same-named index whose definition is wrong and creates
// the unique index; cleanup must have run before.
func ensureUniqueIndex(tx *gorm.DB, table, name string, cols []string) error {
	exists, correct, err := correctUniqueIndex(tx, table, name, cols)
	if err != nil {
		return err
	}
	if correct {
		return nil
	}
	if exists {
		slog.Warn("replacing an index whose definition does not match the create idempotency key", "table", table, "index", name)
		if err := tx.Migrator().DropIndex(table, name); err != nil {
			return err
		}
	}
	if err := tx.Exec("CREATE UNIQUE INDEX " + name + " ON " + table + " (" + strings.Join(cols, ", ") + ")").Error; err != nil {
		return err
	}
	if _, ok, err := correctUniqueIndex(tx, table, name, cols); err != nil || !ok {
		return fmt.Errorf("index %s on %s is not the expected unique index after creation (%v)", name, table, err)
	}
	return nil
}

var idempotencyKeys = []struct {
	table, index string
	cols         []string
}{
	{"accounts", "uq_accounts_name", []string{"name"}},
	{"sensitive_words", "uq_sensitive_words_key", []string{"policy_group_id", "word"}},
	{"audit_samples", "uq_audit_samples_key", []string{"policy_group_id", "text_hash"}},
	{"route_samples", "uq_route_samples_key", []string{"label", "text_hash"}},
}

// keyMissing reports whether a table exists without its correct unique key. A
// metadata read error counts as missing so the locked migration re-examines it.
func keyMissing(db *gorm.DB, table, index string, cols []string) bool {
	if !db.Migrator().HasTable(table) {
		return false
	}
	_, correct, _ := correctUniqueIndex(db, table, index, cols)
	return !correct
}

// migrateAccountNames renames the later copies of a duplicated account name to a
// name nobody uses.
func migrateAccountNames(tx *gorm.DB) error {
	var all []struct {
		ID   uint
		Name string
	}
	if err := tx.Raw("SELECT id, name FROM accounts ORDER BY id").Scan(&all).Error; err != nil {
		return err
	}
	used := map[string]bool{}
	firstOf := map[string]uint{}
	for _, a := range all {
		used[a.Name] = true
		if _, ok := firstOf[a.Name]; !ok {
			firstOf[a.Name] = a.ID
		}
	}
	for _, a := range all {
		if firstOf[a.Name] == a.ID {
			continue // the oldest keeps the name
		}
		candidate := ""
		for n := 0; ; n++ {
			suffix := fmt.Sprintf(" #%d", a.ID)
			if n > 0 {
				suffix = fmt.Sprintf(" #%d-%d", a.ID, n)
			}
			candidate = pricing.TruncateUTF8(a.Name, 64-len(suffix)) + suffix
			if !used[candidate] {
				break
			}
		}
		used[candidate] = true
		if err := tx.Exec("UPDATE accounts SET name = ? WHERE id = ?", candidate, a.ID).Error; err != nil {
			return err
		}
		slog.Warn("renamed a duplicate account name so names can be unique", "id", a.ID, "old", a.Name, "new", candidate)
	}
	return nil
}

// migrateDuplicateWords collapses (policy_group_id, word) duplicates: the survivor is
// an enabled copy when there is one (else the oldest), and it is enabled if any copy
// was; the first non-empty note is kept.
func migrateDuplicateWords(tx *gorm.DB) error {
	var rows []struct {
		ID            uint
		PolicyGroupID uint
		Word          string
		Note          string
		Enabled       bool
	}
	if err := tx.Raw("SELECT id, policy_group_id, word, note, enabled FROM sensitive_words ORDER BY id").Scan(&rows).Error; err != nil {
		return err
	}
	groups := map[string][]int{}
	var order []string
	for i, r := range rows {
		k := fmt.Sprintf("%d|%s", r.PolicyGroupID, r.Word)
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], i)
	}
	for _, k := range order {
		idx := groups[k]
		if len(idx) < 2 {
			continue
		}
		win := idx[0]
		for _, i := range idx {
			if rows[i].Enabled && !rows[win].Enabled {
				win = i
			}
		}
		enabled, note := rows[win].Enabled, rows[win].Note
		for _, i := range idx {
			if i == win {
				continue
			}
			enabled = enabled || rows[i].Enabled
			if note == "" {
				note = rows[i].Note
			}
			if err := tx.Exec("DELETE FROM sensitive_words WHERE id = ?", rows[i].ID).Error; err != nil {
				return err
			}
			slog.Warn("removed a duplicate sensitive word (merged into the surviving row)", "id", rows[i].ID, "kept", rows[win].ID,
				"policy_group_id", rows[i].PolicyGroupID, "word", rows[i].Word, "enabled", rows[i].Enabled, "note", rows[i].Note)
		}
		if err := tx.Exec("UPDATE sensitive_words SET enabled = ?, note = ? WHERE id = ?", enabled, note, rows[win].ID).Error; err != nil {
			return err
		}
	}
	return nil
}

// migrateDuplicateSamples fills text_hash and collapses (group, text_hash) duplicates
// in audit_samples / route_samples. The survivor is the copy with the most live state:
// a vector built with the configured identity first, then any vector (the newest,
// since it was built most recently), then enabled, then the oldest. The merged row is
// enabled if any copy was, takes a vector from a dropped copy when it has none, and
// keeps the first non-empty note and non-zero threshold. A dropped vector of another
// identity is logged with that identity so it can be rebuilt.
func migrateDuplicateSamples(tx *gorm.DB, table, group, identity string) error {
	if !tx.Migrator().HasColumn(table, "text_hash") {
		if err := tx.Exec("ALTER TABLE " + table + " ADD COLUMN text_hash varchar(64) NOT NULL DEFAULT ''").Error; err != nil {
			return err
		}
	}
	hasEnabled := tx.Migrator().HasColumn(table, "enabled")
	hasThreshold := tx.Migrator().HasColumn(table, "threshold")
	var unhashed []struct {
		ID   uint
		Text string
	}
	if err := tx.Raw("SELECT id, text FROM " + table + " WHERE text_hash = ''").Scan(&unhashed).Error; err != nil {
		return err
	}
	for _, r := range unhashed {
		if err := tx.Exec("UPDATE "+table+" SET text_hash = ? WHERE id = ?", model.TextKey(r.Text), r.ID).Error; err != nil {
			return err
		}
	}
	type row struct {
		ID          uint
		Group       string
		TextHash    string
		Note        string
		Enabled     bool
		Threshold   float64
		Vector      []byte
		VectorDim   int
		VectorModel string
	}
	cols := "id, " + group + " AS \"group\", text_hash, note, vector, vector_dim, vector_model"
	if hasEnabled {
		cols += ", enabled"
	}
	if hasThreshold {
		cols += ", threshold"
	}
	var rows []row
	if err := tx.Raw("SELECT " + cols + " FROM " + table + " ORDER BY id").Scan(&rows).Error; err != nil {
		return err
	}
	groups := map[string][]int{}
	var order []string
	for i, r := range rows {
		k := r.Group + "|" + r.TextHash
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], i)
	}
	hasVector := func(r row) bool { return r.VectorDim > 0 && len(r.Vector) > 0 }
	score := func(r row) int {
		s := 0
		if hasVector(r) {
			s += 2
			if vectorUsable(r.VectorModel, identity) {
				s += 4
			}
		}
		if !hasEnabled || r.Enabled {
			s++
		}
		return s
	}
	for _, k := range order {
		idx := groups[k]
		if len(idx) < 2 {
			continue
		}
		win := idx[0]
		for _, i := range idx {
			// Strictly better wins; on a tie between two vectorised copies the newer
			// vector wins (it was built most recently, closest to the current config).
			if score(rows[i]) > score(rows[win]) || (score(rows[i]) == score(rows[win]) && hasVector(rows[i]) && rows[i].ID > rows[win].ID) {
				win = i
			}
		}
		merged := rows[win]
		for _, i := range idx {
			if i == win {
				continue
			}
			d := rows[i]
			merged.Enabled = merged.Enabled || d.Enabled
			if merged.Note == "" {
				merged.Note = d.Note
			}
			if merged.Threshold == 0 {
				merged.Threshold = d.Threshold
			}
			if (merged.VectorDim == 0 || len(merged.Vector) == 0) && d.VectorDim > 0 && len(d.Vector) > 0 {
				merged.Vector, merged.VectorDim, merged.VectorModel = d.Vector, d.VectorDim, d.VectorModel
			}
			if err := tx.Exec("DELETE FROM "+table+" WHERE id = ?", d.ID).Error; err != nil {
				return err
			}
			slog.Warn("removed a duplicate sample (merged into the surviving row)", "table", table, "id", d.ID, "kept", merged.ID,
				group, d.Group, "enabled", d.Enabled, "vector_dim", d.VectorDim, "vector_model", d.VectorModel, "threshold", d.Threshold, "note", d.Note)
		}
		set := "note = ?, vector = ?, vector_dim = ?, vector_model = ?"
		args := []any{merged.Note, merged.Vector, merged.VectorDim, merged.VectorModel}
		if hasEnabled {
			set += ", enabled = ?"
			args = append(args, merged.Enabled)
		}
		if hasThreshold {
			set += ", threshold = ?"
			args = append(args, merged.Threshold)
		}
		args = append(args, merged.ID)
		if err := tx.Exec("UPDATE "+table+" SET "+set+" WHERE id = ?", args...).Error; err != nil {
			return err
		}
	}
	return nil
}

// migrateModelPriceKey makes (provider, pattern) unique on model_prices. Rows created
// before the index are lower-cased and de-duplicated first (edited over untouched,
// manual over built-in, then the older row), then the unique index is created. Lookups
// always lower-cased both sides, so nothing changes for pricing.
func migrateModelPriceKey(db *gorm.DB) error {
	m := db.Migrator()
	if !m.HasTable(&model.ModelPrice{}) || m.HasIndex(&model.ModelPrice{}, "uq_model_prices_key") {
		return nil
	}
	// Several instances may start against one PostgreSQL at once: the whole
	// normalise → de-duplicate → index step runs under an advisory lock and re-checks
	// the index inside it, so only the first instance does the work and the others
	// find it done. SQLite has a single writer, so the transaction itself serialises.
	return db.Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "postgres" {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(7461226)").Error; err != nil { // arbitrary constant: model_prices key migration
				return err
			}
			if tx.Migrator().HasIndex(&model.ModelPrice{}, "uq_model_prices_key") {
				return nil
			}
		}
		removed, err := pricing.DedupePrices(tx)
		if err != nil {
			return err
		}
		if removed > 0 {
			slog.Warn("removed duplicate price rows before adding the unique (provider, pattern) index", "rows", removed)
		}
		return tx.Exec("CREATE UNIQUE INDEX IF NOT EXISTS uq_model_prices_key ON model_prices (provider, pattern)").Error
	})
}

// migrateUsageHourlyAttempts prepares databases where usage_hourlies.attempts was added
// as a nullable column (first 4526658 upgrade) for the NOT NULL definition: AutoMigrate
// rebuilds the table on SQLite and would fail on NULL values, so they are zeroed first.
// A zero here means "not recorded", never "zero attempts" (see logstore attempts_since).
func migrateUsageHourlyAttempts(db *gorm.DB) error {
	m := db.Migrator()
	if !m.HasTable(&model.UsageHourly{}) || !m.HasColumn(&model.UsageHourly{}, "attempts") {
		return nil
	}
	res := db.Exec("UPDATE usage_hourlies SET attempts = 0 WHERE attempts IS NULL")
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		slog.Info("filled NULL attempts on existing usage rollup rows before tightening the column", "rows", res.RowsAffected)
	}
	return nil
}

// migrateCallLogRequestID upgrades databases created before request_id became unique.
// AutoMigrate never replaces an existing non-unique index, so the old index is dropped
// explicitly after duplicate rows (which only replays could have produced) are removed,
// keeping the newest copy of each request.
func migrateCallLogRequestID(db *gorm.DB) error {
	m := db.Migrator()
	if !m.HasTable(&model.CallLog{}) {
		return nil
	}
	if m.HasIndex(&model.CallLog{}, "uq_call_logs_request_id") {
		return nil
	}
	res := db.Exec("DELETE FROM call_logs WHERE id NOT IN (SELECT MAX(id) FROM call_logs GROUP BY request_id)")
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		slog.Warn("removed duplicate call log rows before adding the unique request_id index", "rows", res.RowsAffected)
	}
	if m.HasIndex(&model.CallLog{}, "idx_call_logs_request_id") {
		if err := m.DropIndex(&model.CallLog{}, "idx_call_logs_request_id"); err != nil {
			return err
		}
	}
	return nil
}

// billBackfillMarker records in settings that migrateBillBackfill has committed.
const billBackfillMarker = "migration.bill_backfill"

// migrateBillBackfill runs until it has committed once (1.0.59): before price
// coefficients existed every call was charged at cost, so existing logs and rollups get
// bill = cost with coefficient 1. It is keyed on a marker written in the same
// transaction, not on the columns being new, so an upgrade interrupted between adding
// the columns and the backfill finishes it on the next start. On PostgreSQL an advisory
// lock serialises instances starting at once and the marker is re-checked under it.
// Rows written by 1.0.59+ before the marker existed carry bill_factor > 0 and a bill,
// so they are left alone.
func migrateBillBackfill(db *gorm.DB) error {
	var n int64
	if err := db.Model(&model.Setting{}).Where("key = ?", billBackfillMarker).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "postgres" {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(7461228)").Error; err != nil { // arbitrary constant: bill backfill
				return err
			}
			if err := tx.Model(&model.Setting{}).Where("key = ?", billBackfillMarker).Count(&n).Error; err != nil || n > 0 {
				return err
			}
		}
		if err := backfillRollupBill(tx); err != nil {
			return err
		}
		if err := tx.Exec("UPDATE call_logs SET bill_micros = cost_micros, bill_factor = 1 WHERE bill_factor = 0 AND (cost_ledger IS NULL OR cost_ledger <> ?)",
			model.CostLedgerUnverified).Error; err != nil {
			return err
		}
		return tx.Create(&model.Setting{Key: billBackfillMarker, Value: "done", UpdatedAt: time.Now()}).Error
	})
}

// rollupKey is the hourly rollup's dimension key (the same as logstore.Aggregate's).
type rollupKey struct {
	hour                      int64
	user, group, key, account uint
	provider, model, mg, api  string
}

// backfillRollupBill gives the hourly rollup the bill of the calls recorded before
// coefficients existed, without touching what 1.0.59 already booked:
//   - an hour holding a 1.0.59 log (bill_factor > 0) may mix old and new calls, so each
//     old log's cost (its bill at coefficient 1) is added to the row it was booked on
//     (the answering account, as Aggregate books the bill); old logs of such recent
//     hours are still inside the retention window;
//   - every other hour only holds old calls (their logs may be purged already), so a
//     row without a bill gets bill = cost.
//
// It runs before call_logs are backfilled, while old logs still carry bill_factor 0.
func backfillRollupBill(tx *gorm.DB) error {
	var newTimes []time.Time
	if err := tx.Model(&model.CallLog{}).Where("bill_factor > 0").Pluck("created_at", &newTimes).Error; err != nil {
		return err
	}
	newHours := make(map[int64]bool, len(newTimes))
	for _, t := range newTimes {
		newHours[t.Truncate(time.Hour).Unix()] = true
	}

	if len(newHours) > 0 {
		var legacy []struct {
			CreatedAt                            time.Time
			UserID, GroupID, APIKeyID, AccountID uint
			Provider, RequestModel, ModelGroup   string
			APIType                              string
			CostMicros                           int64
		}
		if err := tx.Model(&model.CallLog{}).
			Select("created_at, user_id, group_id, api_key_id, account_id, provider, request_model, model_group, api_type, cost_micros").
			Where("bill_factor = 0 AND cost_micros <> 0 AND (cost_ledger IS NULL OR cost_ledger <> ?)", model.CostLedgerUnverified).
			Scan(&legacy).Error; err != nil {
			return err
		}
		add := map[rollupKey]int64{}
		for _, l := range legacy {
			h := l.CreatedAt.Truncate(time.Hour)
			if !newHours[h.Unix()] {
				continue
			}
			add[rollupKey{h.Unix(), l.UserID, l.GroupID, l.APIKeyID, l.AccountID, l.Provider, l.RequestModel, l.ModelGroup, l.APIType}] += l.CostMicros
		}
		if len(add) > 0 {
			// Hours are matched as instants in Go, never by comparing stored values in SQL:
			// SQLite keeps timestamps as text, and the same hour written with different
			// offsets (UTC, +08:00) would fall outside a text range.
			type match struct {
				id uint
				v  int64
			}
			var hits []match
			var batch []model.UsageHourly
			if err := tx.Model(&model.UsageHourly{}).
				Select("id, hour, user_id, group_id, api_key_id, account_id, provider, request_model, model_group, api_type").
				FindInBatches(&batch, 1000, func(_ *gorm.DB, _ int) error {
					for _, r := range batch {
						k := rollupKey{r.Hour.Truncate(time.Hour).Unix(), r.UserID, r.GroupID, r.APIKeyID, r.AccountID, r.Provider, r.RequestModel, r.ModelGroup, r.APIType}
						if v, ok := add[k]; ok {
							hits = append(hits, match{r.ID, v})
							delete(add, k)
						}
					}
					return nil
				}).Error; err != nil {
				return err
			}
			for _, m := range hits {
				if err := tx.Model(&model.UsageHourly{}).Where("id = ?", m.id).
					Update("bill_micros", gorm.Expr("COALESCE(bill_micros, 0) + ?", m.v)).Error; err != nil {
					return err
				}
			}
			if len(add) > 0 {
				slog.Warn("bill backfill: old calls without a matching rollup row; run a usage rebuild for those hours", "rows", len(add))
			}
		}
	}

	var zero []struct {
		ID   uint
		Hour time.Time
	}
	if err := tx.Model(&model.UsageHourly{}).Select("id, hour").Where("bill_micros = 0 AND cost_micros <> 0").Scan(&zero).Error; err != nil {
		return err
	}
	ids := make([]uint, 0, len(zero))
	for _, z := range zero {
		if !newHours[z.Hour.Truncate(time.Hour).Unix()] {
			ids = append(ids, z.ID)
		}
	}
	for len(ids) > 0 {
		n := min(len(ids), 500)
		if err := tx.Exec("UPDATE usage_hourlies SET bill_micros = cost_micros WHERE id IN ?", ids[:n]).Error; err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

// billRepairMarker records that migrateBillRepair has committed. It is the second
// version: the first raised short rows only and, before it summed the rows of one hour,
// could double an hour split over rows stored with different offsets; databases it ran
// on are repaired again.
const billRepairMarker = "migration.bill_backfill_repair.v2"

// migrateBillRepair runs once, after migrateBillBackfill, and makes every rollup key's
// billed amount agree with its call logs, which are the record:
//   - an early 1.0.59 build ran the backfill comparing stored timestamps in SQL, so on
//     SQLite an hour written with different offsets could keep only the new calls' bill
//     while its logs were backfilled in full, and that build's completion marker stops
//     the backfill from running again;
//   - the first version of this repair compared each row rather than the sum of the rows
//     of one hour (the same hour stored with different offsets is several rows), so it
//     could double such an hour.
//
// Logs are summed per rollup key (the answering account, as logstore.Aggregate books the
// bill; hours matched as instants) and a key whose rows hold less is raised by the
// shortfall. A key is never lowered to its logs: whether an hour still holds all of its
// logs cannot be told reliably (on SQLite the purge compares stored timestamps as text,
// so with mixed offsets it may already have removed logs of a later hour), and lowering
// would erase real history. Not even rows that look doubled are lowered: two rows of one
// key that each hold the amount of its remaining logs are also what a correct booking
// leaves after the purge removed one of two equal calls. (The build whose repair could
// double an hour was never released.) On a fresh upgrade (the fixed backfill) nothing
// changes.
func migrateBillRepair(db *gorm.DB) error {
	var n int64
	if err := db.Model(&model.Setting{}).Where("key = ?", billRepairMarker).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "postgres" {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(7461229)").Error; err != nil { // arbitrary constant: bill repair
				return err
			}
			if err := tx.Model(&model.Setting{}).Where("key = ?", billRepairMarker).Count(&n).Error; err != nil || n > 0 {
				return err
			}
		}
		want := map[rollupKey]int64{}
		var logs []model.CallLog
		if err := tx.Model(&model.CallLog{}).
			Select("id, created_at, user_id, group_id, api_key_id, account_id, provider, request_model, model_group, api_type, bill_micros").
			Where("bill_micros <> 0 AND (cost_ledger IS NULL OR cost_ledger <> ?)", model.CostLedgerUnverified).
			FindInBatches(&logs, 1000, func(_ *gorm.DB, _ int) error {
				for _, l := range logs {
					want[rollupKey{l.CreatedAt.Truncate(time.Hour).Unix(), l.UserID, l.GroupID, l.APIKeyID, l.AccountID, l.Provider, l.RequestModel, l.ModelGroup, l.APIType}] += l.BillMicros
				}
				return nil
			}).Error; err != nil {
			return err
		}
		if len(want) > 0 {
			// One key may own several rows (the same hour stored with different offsets is
			// different text on SQLite): their sum is what the rollup books for it.
			type held struct {
				ids  []uint // the key's rows; a shortfall is added to the first
				bill int64  // their sum
			}
			have := map[rollupKey]*held{}
			var batch []model.UsageHourly
			if err := tx.Model(&model.UsageHourly{}).
				Select("id, hour, user_id, group_id, api_key_id, account_id, provider, request_model, model_group, api_type, bill_micros").
				FindInBatches(&batch, 1000, func(_ *gorm.DB, _ int) error {
					for _, r := range batch {
						k := rollupKey{r.Hour.Truncate(time.Hour).Unix(), r.UserID, r.GroupID, r.APIKeyID, r.AccountID, r.Provider, r.RequestModel, r.ModelGroup, r.APIType}
						if _, ok := want[k]; !ok {
							continue
						}
						h := have[k]
						if h == nil {
							h = &held{}
							have[k] = h
						}
						h.ids = append(h.ids, r.ID)
						h.bill += r.BillMicros
					}
					return nil
				}).Error; err != nil {
				return err
			}
			fixes := 0
			for k, h := range have {
				diff := want[k] - h.bill
				if diff <= 0 {
					continue
				}
				if err := tx.Model(&model.UsageHourly{}).Where("id = ?", h.ids[0]).
					Update("bill_micros", gorm.Expr("bill_micros + ?", diff)).Error; err != nil {
					return err
				}
				fixes++
			}
			if fixes > 0 {
				slog.Warn("bill repair: raised hourly rollup bills to their call logs", "keys", fixes)
			}
		}
		return tx.Create(&model.Setting{Key: billRepairMarker, Value: "done", UpdatedAt: time.Now()}).Error
	})
}

const legacyCacheWrite1hMarker = "migration.cache_write_1h_v1"

// migrateLegacyCacheWrite1h copies values from an intermediate development column
// (cache_write1h_per_m) into cache_write_1h_per_m exactly once, without overwriting
// any subsequent admin edits.
func migrateLegacyCacheWrite1h(db *gorm.DB) error {
	if !db.Migrator().HasColumn(&model.ModelPrice{}, "cache_write1h_per_m") {
		return nil
	}
	var marker model.Setting
	if err := db.Where("key = ?", legacyCacheWrite1hMarker).First(&marker).Error; err == nil {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE model_prices SET cache_write_1h_per_m = cache_write1h_per_m WHERE cache_write_1h_per_m = 0 AND cache_write1h_per_m > 0").Error; err != nil {
			return err
		}
		return tx.Create(&model.Setting{Key: legacyCacheWrite1hMarker, Value: "done", UpdatedAt: time.Now()}).Error
	})
}

// ensureCanonicalEmailUniqueIndex backfills canonical_email for legacy users (leaving
// any pre-existing duplicate rows blank with a warning so upgrades never break) and then
// enforces uniqueness of non-empty canonical_email via a partial unique index (supported
// by both SQLite and PostgreSQL).
func ensureCanonicalEmailUniqueIndex(db *gorm.DB) {
	var existing []string
	if err := db.Model(&model.User{}).Where("canonical_email <> ''").Pluck("canonical_email", &existing).Error; err == nil {
		seen := make(map[string]struct{}, len(existing))
		for _, c := range existing {
			seen[c] = struct{}{}
		}
		var legacy []struct {
			ID    uint
			Email string
		}
		if err := db.Model(&model.User{}).
			Select("id, email").
			Where("email <> '' AND canonical_email = ''").
			Order("id ASC").
			Find(&legacy).Error; err == nil && len(legacy) > 0 {
			skipped := 0
			for _, u := range legacy {
				canon := model.CanonicalEmail(u.Email)
				if canon == "" {
					continue
				}
				if _, dup := seen[canon]; dup {
					skipped++
					continue
				}
				if err := db.Model(&model.User{}).Where("id = ?", u.ID).Update("canonical_email", canon).Error; err == nil {
					seen[canon] = struct{}{}
				}
			}
			if skipped > 0 {
				slog.Warn("legacy duplicate emails left without canonical_email during backfill", "skipped", skipped)
			}
		}
	}
	if err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS uq_users_canonical_email ON users(canonical_email) WHERE canonical_email <> ''").Error; err != nil {
		slog.Warn("could not create partial unique index uq_users_canonical_email", "err", err)
	}
}
