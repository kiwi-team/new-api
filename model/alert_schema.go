package model

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The deployment identity stays stable across the reset so obsolete Redis
// and spool contents can be retired within this deployment's namespace.
const (
	alertSchemaAdopting        = -1 // unmarked v2 controls continue to govern admission
	alertSchemaDiscarding      = 1
	alertSchemaBuilding        = 2
	alertSchemaUntimedReceipts = 3
	alertSchemaCurrent         = 4
)

var readyAlertDB atomic.Pointer[gorm.DB]
var discardedAlertDB atomic.Pointer[gorm.DB]

func AlertSchemaReady() bool { return DB != nil && readyAlertDB.Load() == DB }

func alertControlsEnabled() bool {
	return common.AlertingControlsEnabled && (DB == nil || DB != discardedAlertDB.Load() || AlertSchemaReady())
}

// These are the exclusively retired tables and their released column
// signatures. alert_observations also exists, with another shape, on the log DB.
var retiredAlertTables = map[string][2]string{
	"alert_migrations":           {"object_id", "executor"},
	"alert_lifecycles":           {"first_output_at", "finished_at"},
	"alert_observations":         {"payload_hash", "receipt_nonce"},
	"alert_observation_receipts": {"payload_hash", "terminal_key"},
	"alert_metric_histories":     {"namespace", "model_hash"},
	"alert_metric_buckets":       {"namespace", "shard"},
	"alert_worker_checkpoints":   {"usage_healthy", "coverage_started_at"},
	"alert_outboxes":             {"reference", "published_at"},
	"alert_notification_limits":  {"count", "expires_at"},
	"alert_dead_letters":         {"payload_hash", "error_code"},
	"alert_job_attempts":         {"job_id", "http_status"},
}

// Shared names are discarded only during the persisted release reset. This
// never contains a business table, log table or the deployment identity.
var sharedAlertTables = map[string][2]string{
	"alert_rules":                  {"evaluation_cursor", "config"},
	"alert_rule_revisions":         {"rule_id", "config"},
	"alert_targets":                {"address_hint", "ciphertext"},
	"alert_rule_states":            {"highest_tier", "config_version"},
	"alert_jobs":                   {"dedup_key", "available_at"},
	"alert_events":                 {"receipt_nonce", "dedup_key"},
	"alert_event_receipts":         {"dedup_key", "event_id"},
	"alert_incidents":              {"rule_id", "handling_status"},
	"alert_report_periods":         {"target_key", "initial_status"},
	"alert_disable_holds":          {"dedup_key", "target_key"},
	"alert_channel_model_controls": {"target_key", "manual_paused"},
	"alert_channel_policies":       {"channel_id", "protection_mode"},
	"alert_audits":                 {"operation", "object_id"},
	"alert_admission_guards":       {"subject", "revision"},
	"alert_cleanup_controls":       {"id", "next_run"},
}

type alertSchemaCatalog struct {
	columns map[string]map[string]bool
	retired []string
	stage   int
}

// An earlier trial may already have added v2 columns to a released database.
// A positive retired-table signature wins until a completed reset is recorded.
func (c alertSchemaCatalog) released() bool {
	if len(c.retired) > 0 {
		return true
	}
	if c.modern() {
		return false
	}
	for name, sig := range sharedAlertTables {
		if c.columns[name][sig[0]] && c.columns[name][sig[1]] {
			return true
		}
	}
	return false
}

func (c alertSchemaCatalog) modern() bool {
	return c.columns["alert_rule_states"]["cumulative_base_quota"] || c.columns["alert_disable_holds"]["independent_probe"] || c.columns["alert_admission_guards"]["subject"]
}

func readAlertSchema(db *gorm.DB) (alertSchemaCatalog, error) {
	result := alertSchemaCatalog{columns: map[string]map[string]bool{}}
	tables := []string{"alert_deployments"}
	for name := range sharedAlertTables {
		tables = append(tables, name)
	}
	for name := range retiredAlertTables {
		tables = append(tables, name)
	}
	var q string
	switch db.Dialector.Name() {
	case "postgres":
		q = "SELECT table_name,column_name FROM information_schema.columns WHERE table_schema=current_schema() AND table_name IN ?"
	case "mysql":
		q = "SELECT TABLE_NAME AS table_name,COLUMN_NAME AS column_name FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name IN ?"
	case "sqlite":
		q = "SELECT m.name AS table_name,p.name AS column_name FROM sqlite_master m JOIN pragma_table_info(m.name) p WHERE m.type='table' AND m.name IN ?"
	default:
		return result, errors.New("unsupported alert control database")
	}
	var rows []struct{ TableName, ColumnName string }
	if err := db.Raw(q, tables).Scan(&rows).Error; err != nil {
		return result, err
	}
	for _, row := range rows {
		if result.columns[row.TableName] == nil {
			result.columns[row.TableName] = map[string]bool{}
		}
		result.columns[row.TableName][row.ColumnName] = true
	}
	for name, sig := range retiredAlertTables {
		if result.columns[name][sig[0]] && result.columns[name][sig[1]] {
			result.retired = append(result.retired, name)
		}
	}
	slices.Sort(result.retired)
	if result.columns["alert_deployments"]["schema_version"] {
		var d AlertDeployment
		if err := db.Select("schema_version").Where("id = ?", 1).Limit(1).Find(&d).Error; err != nil {
			return result, err
		}
		result.stage = d.SchemaVersion
	}
	return result, nil
}

func EnsureAlertSchema(ctx context.Context) error {
	if AlertSchemaReady() {
		return nil
	}
	if DB == nil {
		return errors.New("alert control database unavailable")
	}
	return migrateAlertSchema(ctx, DB)
}

func MigrateAlertModels(db *gorm.DB) error {
	return migrateAlertSchema(db.Statement.Context, db)
}

func migrateAlertSchema(ctx context.Context, db *gorm.DB) error {
	inspection, cancel := context.WithTimeout(ctx, time.Second)
	cat, err := readAlertSchema(db.WithContext(inspection))
	cancel()
	if err != nil {
		return err
	}
	if cat.stage == alertSchemaCurrent && len(cat.retired) == 0 {
		readyAlertDB.Store(db)
		return nil
	}
	if cat.stage > alertSchemaCurrent {
		return errors.New("alert database requires a newer application")
	}
	if cat.stage == alertSchemaDiscarding || cat.stage == alertSchemaBuilding || cat.stage == 0 && (cat.released() || !cat.modern() && len(cat.columns["alert_rules"]) == 0) {
		discardedAlertDB.Store(db)
	}
	if err := withAlertSchemaLock(db.WithContext(ctx), cat.stage == alertSchemaUntimedReceipts, rebuildAlertSchema); err != nil {
		return err
	}
	readyAlertDB.Store(db)
	return nil
}

func rebuildAlertSchema(db *gorm.DB) error {
	current, err := readAlertSchema(db)
	if err != nil {
		return err
	}
	if current.stage > alertSchemaCurrent {
		return errors.New("alert database requires a newer application")
	}
	if current.stage == 0 || current.stage == alertSchemaDiscarding {
		for name, sig := range sharedAlertTables {
			cols := current.columns[name]
			// The earliest trial stored only the primary subject in the guard table.
			if name == "alert_admission_guards" && cols["subject"] {
				continue
			}
			if len(cols) > 0 && (!cols[sig[0]] || !cols[sig[1]]) {
				return fmt.Errorf("unrecognized control schema for %s", name)
			}
		}
	}
	if current.stage == 0 {
		// The committed phase precedes all destructive DDL, including MySQL's
		// implicit commits. An unmarked installation with v2 columns is adopted.
		phase := alertSchemaBuilding
		if current.released() {
			phase = alertSchemaDiscarding
		} else if current.modern() {
			phase = alertSchemaAdopting
		}
		if err := db.AutoMigrate(&AlertDeployment{}); err != nil {
			return err
		}
		row := AlertDeployment{ID: 1, Namespace: common.GetUUID()}
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return err
		}
		if err := db.Model(&AlertDeployment{}).Where("id=1").UpdateColumn("schema_version", phase).Error; err != nil {
			return err
		}
		current.stage = phase
	}
	drop := current.retired
	if current.stage == alertSchemaDiscarding {
		drop = slices.Clone(current.retired)
		for name := range sharedAlertTables {
			drop = append(drop, name)
		}
		slices.Sort(drop)
	}
	for _, name := range drop {
		if len(current.columns[name]) == 0 {
			continue
		}
		// PostgreSQL's GORM DropTable adds CASCADE. A dependency outside the
		// allowlist must instead block the reset without being modified.
		if err := db.Exec("DROP TABLE IF EXISTS ?", clause.Table{Name: name}).Error; err != nil {
			return fmt.Errorf("retire %s: %w", name, err)
		}
	}
	if current.stage == alertSchemaCurrent {
		return nil
	}
	if current.stage == alertSchemaDiscarding {
		if err := db.Model(&AlertDeployment{}).Where("id=1").UpdateColumn("schema_version", alertSchemaBuilding).Error; err != nil {
			return err
		}
	}
	if current.stage == alertSchemaUntimedReceipts {
		// Existing receipts have no recoverable creation date. Add a nullable
		// column and let bounded maintenance adopt them after deployment.
		m := db.Migrator()
		if !current.columns["alert_event_receipts"]["event_at"] {
			if err := m.AddColumn(&AlertEventReceipt{}, "EventAt"); err != nil {
				return err
			}
		}
		for _, index := range alertControlUpgradeIndexes {
			if m.HasIndex(index.table, index.name) {
				continue
			}
			if db.Dialector.Name() == "postgres" {
				// A competing v3 binary finished its schema after our initial
				// inspection. Retry through the online PostgreSQL upgrade.
				return ErrAlertConflict
			}
			if db.Dialector.Name() == "mysql" {
				query := fmt.Sprintf("CREATE INDEX %s ON %s (%s) ALGORITHM=INPLACE LOCK=NONE", index.name, index.table, index.columns)
				if err := db.Exec(query).Error; err != nil {
					return err
				}
			} else if err := m.CreateIndex(index.model, index.name); err != nil {
				return err
			}
		}
	} else if err := db.AutoMigrate(AlertModels()...); err != nil {
		return err
	}
	return db.Model(&AlertDeployment{}).Where("id=1").UpdateColumn("schema_version", alertSchemaCurrent).Error
}

var alertControlUpgradeIndexes = []struct {
	model                any
	table, name, columns string
}{
	{&AlertEventReceipt{}, "alert_event_receipts", "idx_alert_event_receipts_event_at", "event_at"},
	{&AlertJob{}, "alert_jobs", "idx_alert_job_recovery", "kind,status,id"},
}

// PostgreSQL must commit the metadata-only ADD COLUMN before indexing. This
// keeps its exclusive table lock short, and allows reads and writes throughout
// both concurrent index builds (including recovery after an interrupted build).
func preparePostgresAlertControlIndexes(db *gorm.DB) error {
	if !db.Migrator().HasColumn(&AlertEventReceipt{}, "EventAt") {
		if err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SET LOCAL lock_timeout='750ms'").Error; err != nil {
				return err
			}
			return tx.Migrator().AddColumn(&AlertEventReceipt{}, "EventAt")
		}); err != nil {
			return err
		}
	}
	for _, index := range alertControlUpgradeIndexes {
		var valid []bool
		if err := db.Raw("SELECT indisvalid FROM pg_index WHERE indexrelid=to_regclass(?) AND indrelid=to_regclass(?)", index.name, index.table).Scan(&valid).Error; err != nil {
			return err
		}
		if len(valid) > 0 {
			if valid[0] {
				continue
			}
			if err := db.Exec("DROP INDEX CONCURRENTLY " + index.name).Error; err != nil {
				return err
			}
		}
		query := fmt.Sprintf("CREATE INDEX CONCURRENTLY %s ON %s (%s)", index.name, index.table, index.columns)
		if err := db.Exec(query).Error; err != nil {
			return err
		}
	}
	return nil
}

func withAlertSchemaLock(db *gorm.DB, upgradeReceipts bool, fn func(*gorm.DB) error) error {
	return db.Connection(func(conn *gorm.DB) error {
		conn = conn.Session(&gorm.Session{NewDB: true})
		// Session settings and advisory locks must stay on this physical
		// connection, and be restored even if the migration context expired.
		restore := func(query string) {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(db.Statement.Context), time.Second)
			defer cancel()
			if err := conn.WithContext(ctx).Exec(query).Error; err != nil {
				// Never put an advisory lock or modified session limits back in the pool.
				if raw, ok := conn.Statement.ConnPool.(*sql.Conn); ok {
					_ = raw.Raw(func(any) error { return driver.ErrBadConn })
				}
			}
		}
		switch db.Dialector.Name() {
		case "sqlite":
			var timeout int
			if err := conn.Raw("PRAGMA busy_timeout").Scan(&timeout).Error; err != nil {
				return err
			}
			if err := conn.Exec("PRAGMA busy_timeout=100").Error; err != nil {
				return err
			}
			defer restore(fmt.Sprintf("PRAGMA busy_timeout=%d", timeout))
			// A competing deferred transaction either observes the committed
			// phase or gets SQLITE_BUSY when upgrading its read snapshot.
			return conn.Transaction(fn)
		case "postgres":
			if upgradeReceipts {
				// Concurrent index builds span transactions. Take the same key as
				// the transaction-scoped schema lock, on this pinned connection.
				var owned bool
				if err := conn.Raw("SELECT pg_try_advisory_lock(58413371, 2)").Scan(&owned).Error; err != nil {
					return err
				}
				if !owned {
					return ErrAlertConflict
				}
				defer restore("SELECT pg_advisory_unlock(58413371, 2)")
				var deployment AlertDeployment
				if err := conn.Select("schema_version").First(&deployment, 1).Error; err != nil {
					return err
				}
				if deployment.SchemaVersion == alertSchemaUntimedReceipts {
					if err := preparePostgresAlertControlIndexes(conn); err != nil {
						return err
					}
				}
			}
			return conn.Transaction(func(tx *gorm.DB) error {
				var owned bool
				if err := tx.Raw("SELECT pg_try_advisory_xact_lock(58413371, 2)").Scan(&owned).Error; err != nil {
					return err
				}
				if !owned {
					return ErrAlertConflict
				}
				if err := tx.Exec("SET LOCAL lock_timeout='750ms'").Error; err != nil {
					return err
				}
				return fn(tx)
			})
		case "mysql":
			const lock = "CONCAT('newapi:alert-reset:', SHA1(DATABASE()))"
			var owned, timeout int
			if err := conn.Raw("SELECT GET_LOCK(" + lock + ", 0)").Scan(&owned).Error; err != nil {
				return err
			}
			if owned != 1 {
				return ErrAlertConflict
			}
			defer restore("SELECT RELEASE_LOCK(" + lock + ")")
			if err := conn.Raw("SELECT @@SESSION.lock_wait_timeout").Scan(&timeout).Error; err != nil {
				return err
			}
			if err := conn.Exec("SET SESSION lock_wait_timeout=1").Error; err != nil {
				return err
			}
			defer restore(fmt.Sprintf("SET SESSION lock_wait_timeout=%d", timeout))
			return fn(conn)
		default:
			return errors.New("unsupported alert control database")
		}
	})
}
