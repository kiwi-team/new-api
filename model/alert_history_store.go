package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// History is append-only. The sealed batch identity and time permit bounded
// retention work to exclude observations accepted after its snapshot.
type AlertHistoryRow struct {
	ID         string `gorm:"size:64;primaryKey;index:,composite:alert_time,priority:2"`
	OccurredAt int64  `gorm:"index:,composite:alert_time,priority:1"`
	BatchID    string `gorm:"size:64;index"`
}

type AlertSample struct {
	AlertHistoryRow
	RequestID                  string `gorm:"size:96"`
	Layer                      string `gorm:"size:20"`
	UserID, TokenID, ChannelID int
	ModelKey                   string `gorm:"size:192"`
	Outcome                    string `gorm:"size:16"`
	DurationMS                 *int64
	TTFTMS                     *int64 `gorm:"column:ttft_ms"`
}

func (AlertSample) TableName() string { return "alert_observations" }

type AlertMetricMinute struct {
	AlertHistoryRow
	Dimension string `gorm:"size:64"`
	Counts    string `gorm:"type:text"`
}

type AlertCoverageMinute struct {
	AlertHistoryRow
	BootID     string `gorm:"size:64"`
	NodeName   string `gorm:"size:160"`
	Members    string `gorm:"type:text"`
	Plan       string `gorm:"size:64"`
	Revision   int64
	Complete   bool
	UsageReady bool
}

type AlertEventEvidence struct {
	AlertHistoryRow
	EventID  int64 `gorm:"index"`
	RuleID   int64
	Evidence string `gorm:"type:text"`
}

func (AlertEventEvidence) TableName() string { return "alert_event_evidence" }

type AlertDeliverySummary struct {
	AlertHistoryRow
	EventID, TargetID int64
	Count             int
	Status            string `gorm:"size:24"`
	ErrorCode         string `gorm:"size:64"`
}

var alertHistoryDB atomic.Pointer[gorm.DB]
var alertMaintenanceDB atomic.Pointer[gorm.DB]
var alertLogSetup sync.Mutex

type alertDatabasePair struct{ main, log *gorm.DB }

var boundAlertStore atomic.Pointer[alertDatabasePair]

func AlertLogDB() *gorm.DB {
	pair := boundAlertStore.Load()
	if pair == nil || DB != pair.main || LOG_DB != pair.log {
		return nil
	}
	return alertHistoryDB.Load()
}
func CloseAlertLog() error {
	alertLogSetup.Lock()
	defer alertLogSetup.Unlock()
	boundAlertStore.Store(nil)
	var result error
	for _, db := range []*gorm.DB{alertHistoryDB.Swap(nil), alertMaintenanceDB.Swap(nil)} {
		if db != nil {
			pool, err := db.DB()
			if err == nil {
				err = pool.Close()
			}
			result = errors.Join(result, err)
		}
	}
	return result
}
func verifyAlertIsolation(ctx context.Context, db *gorm.DB) error {
	if DB.Dialector.Name() == db.Dialector.Name() {
		switch common.LogDatabaseType() {
		case common.DatabaseTypeSQLite:
			var a, b []struct{ Name, File string }
			if err := DB.WithContext(ctx).Raw("PRAGMA database_list").Scan(&a).Error; err != nil {
				return err
			}
			if err := db.WithContext(ctx).Raw("PRAGMA database_list").Scan(&b).Error; err != nil {
				return err
			}
			if len(a) == 0 || len(b) == 0 {
				return errors.New("cannot identify SQLite storage")
			}
			left, e := os.Stat(a[0].File)
			if e != nil {
				return e
			}
			right, e := os.Stat(b[0].File)
			if e != nil {
				return e
			}
			if os.SameFile(left, right) {
				return errors.New("alert history shares the main SQLite database")
			}
		case common.DatabaseTypePostgreSQL, common.DatabaseTypeMySQL:
			// Read the actual catalog selected by each connection. DSNs, host
			// aliases, and PostgreSQL search paths do not identify databases.
			nameQuery := "SELECT pg_catalog.current_database()"
			if common.UsingLogDatabase(common.DatabaseTypeMySQL) {
				nameQuery = "SELECT COALESCE(IF(@@lower_case_table_names=0, DATABASE(), LOWER(DATABASE())), '')"
			}
			var mainName, logName string
			if err := DB.WithContext(ctx).Raw(nameQuery).Scan(&mainName).Error; err != nil {
				return err
			}
			if err := db.WithContext(ctx).Raw(nameQuery).Scan(&logName).Error; err != nil {
				return err
			}
			if mainName == "" || logName == "" {
				return errors.New("cannot identify the selected alert databases")
			}
			if mainName != logName {
				return nil
			}
			// Two independent servers can have identically named databases.
			// Accept that case only with positive server identity evidence.
			q := "SELECT @@server_uuid"
			var a, b string
			for i, target := range []*gorm.DB{DB, db} {
				var value string
				query := q
				if target.Dialector.Name() == "postgres" {
					var version int
					if err := target.WithContext(ctx).Raw("SHOW server_version_num").Scan(&version).Error; err != nil {
						return err
					}
					if version < 100000 {
						query = "SELECT pg_catalog.encode(pg_catalog.pg_read_binary_file('global/pg_control', 0, 8), 'hex')"
					} else {
						query = "SELECT pg_catalog.encode(pg_catalog.int8send(system_identifier::bigint), 'hex') FROM pg_catalog.pg_control_system()"
					}
				}
				if err := target.WithContext(ctx).Raw(query).Scan(&value).Error; err != nil {
					return err
				}
				// pg_control stores the system identifier in native endian order.
				if strings.Contains(query, "pg_read_binary_file") {
					var bytes []string
					for n := 0; n+1 < len(value); n += 2 {
						bytes = append(bytes, value[n:n+2])
					}
					slices.Reverse(bytes)
					value = strings.Join(bytes, "")
				}
				if i == 0 {
					a = value
				} else {
					b = value
				}
			}
			if a == "" || b == "" || a == b {
				return errors.New("alert history shares the main database")
			}
		}
	}
	return nil
}

type alertHistoryOwner struct {
	ID        int    `gorm:"primaryKey;autoIncrement:false"`
	Namespace string `gorm:"size:64"`
}

func bindAlertHistory(ctx context.Context, db *gorm.DB, namespace string) error {
	if len(namespace) < 16 || len(namespace) > 128 {
		return errors.New("alert deployment identity is unavailable")
	}
	stamp := AlertIdentity("alert_history_owner", namespace)
	db = db.WithContext(ctx)
	const table = "alert_history_owners"
	markerExists := db.Migrator().HasTable(table)
	unclaimed := !markerExists
	if markerExists && db.Dialector.Name() != "clickhouse" {
		var owners []string
		if err := db.Model(&alertHistoryOwner{}).Where("id=1").Limit(1).Pluck("namespace", &owners).Error; err != nil {
			return err
		}
		if len(owners) == 1 {
			if owners[0] != stamp {
				return errors.New("alert log database belongs to another deployment")
			}
			return nil
		}
		unclaimed = true
	}
	if unclaimed {
		for _, history := range AlertHistoryTables {
			if db.Migrator().HasTable(history) {
				var ids []string
				if err := db.Table(history).Limit(1).Pluck("id", &ids).Error; err != nil {
					return err
				}
				if len(ids) != 0 {
					return errors.New("existing alert history has no verified deployment owner")
				}
			}
		}
	}
	var owner string
	if db.Dialector.Name() == "clickhouse" {
		// Atomic metadata creation elects exactly one namespace, even when two
		// deployments simultaneously initialize an empty ClickHouse database.
		if err := db.Exec("CREATE TABLE IF NOT EXISTS " + table + " (namespace String DEFAULT '" + stamp + "') ENGINE=TinyLog").Error; err != nil {
			return err
		}
		if err := db.Raw("SELECT default_expression FROM system.columns WHERE database=currentDatabase() AND table=? AND name='namespace'", table).Scan(&owner).Error; err != nil {
			return err
		}
		owner = strings.Trim(owner, "'")
	} else {
		if !db.Migrator().HasTable(table) {
			if err := db.AutoMigrate(&alertHistoryOwner{}); err != nil && !db.Migrator().HasTable(table) {
				return err
			}
		}
		row := alertHistoryOwner{ID: 1, Namespace: stamp}
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return err
		}
		if err := db.Model(&alertHistoryOwner{}).Select("namespace").Where("id=1").Scan(&owner).Error; err != nil {
			return err
		}
	}
	if owner != stamp {
		return errors.New("alert log database belongs to another deployment")
	}
	return nil
}
func PrepareAlertLog(ctx context.Context, isolated bool, retentionHours int64) error {
	if !isolated || DB == nil || LOG_DB == nil || DB == LOG_DB || os.Getenv("LOG_SQL_DSN") == "" {
		return errors.New("alert collection requires an isolated log database")
	}
	alertLogSetup.Lock()
	defer alertLogSetup.Unlock()
	if pair := boundAlertStore.Load(); pair != nil {
		if pair.main == DB && pair.log == LOG_DB {
			return nil
		}
		return errors.New("alert database connection changed")
	}
	db, _, err := chooseDB("LOG_SQL_DSN", true)
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	pool.SetMaxOpenConns(2)
	pool.SetMaxIdleConns(1)
	pool.SetConnMaxLifetime(10 * time.Minute)
	if db.Dialector.Name() != LOG_DB.Dialector.Name() {
		_ = pool.Close()
		return errors.New("alert log connection target changed")
	}
	if err = verifyAlertIsolation(ctx, db); err != nil {
		_ = pool.Close()
		return err
	}
	var source AlertDeployment
	if err = DB.WithContext(ctx).Select("namespace").Take(&source, "id=1").Error; err != nil {
		_ = pool.Close()
		return err
	}
	if err = bindAlertHistory(ctx, db, source.Namespace); err != nil {
		_ = pool.Close()
		return err
	}
	if err = migrateAlertHistory(ctx, db, retentionHours); err != nil {
		_ = pool.Close()
		return err
	}
	maintenance, _, err := chooseDB("LOG_SQL_DSN", true)
	if err != nil {
		_ = pool.Close()
		return err
	}
	mp, err := maintenance.DB()
	if err != nil {
		_ = pool.Close()
		return err
	}
	mp.SetMaxOpenConns(1)
	mp.SetMaxIdleConns(1)
	mp.SetConnMaxLifetime(10 * time.Minute)
	stateDB := maintenance
	if db.Dialector.Name() == "clickhouse" {
		stateDB = DB
	}
	if err = stateDB.WithContext(ctx).AutoMigrate(&AlertCleanupTask{}, &alertCleanupControl{}); err != nil {
		_ = pool.Close()
		_ = mp.Close()
		return err
	}
	alertMaintenanceDB.Store(maintenance)
	alertHistoryDB.Store(db)
	boundAlertStore.Store(&alertDatabasePair{DB, LOG_DB})
	WakeAlertHistory()
	return nil
}

func migrateAlertHistory(ctx context.Context, db *gorm.DB, hours int64) error {
	db = db.WithContext(ctx)
	if db.Dialector.Name() != "clickhouse" {
		if err := db.AutoMigrate(&AlertSample{}, &AlertMetricMinute{}, &AlertCoverageMinute{}, &AlertEventEvidence{}, &AlertDeliverySummary{}); err != nil {
			return err
		}
		const index = "idx_alert_coverage_complete_time"
		if !db.Migrator().HasIndex(&AlertCoverageMinute{}, index) {
			if e := db.Exec("CREATE INDEX " + index + " ON alert_coverage_minutes (complete,occurred_at)").Error; e != nil && !db.Migrator().HasIndex(&AlertCoverageMinute{}, index) {
				return e
			}
		}
		const windowIndex = "idx_alert_metric_dimension_time_id"
		const windowColumns = " ON alert_metric_minutes (dimension, occurred_at, id)"
		// Old unpublished databases may still have metric_time and an index
		// on that column. Leave both in place for existing data and binaries.
		if db.Dialector.Name() == "postgres" {
			var idx struct{ Valid, Building bool }
			check := db.Raw("SELECT i.indisvalid AS valid, EXISTS (SELECT 1 FROM pg_locks WHERE relation=i.indrelid AND granted AND mode='ShareUpdateExclusiveLock') AS building FROM pg_index i WHERE i.indexrelid = to_regclass(?) AND i.indrelid = 'alert_metric_minutes'::regclass", windowIndex).Scan(&idx)
			if check.Error != nil {
				return check.Error
			}
			if check.RowsAffected > 0 {
				if idx.Valid {
					return nil
				}
				if idx.Building {
					return errors.New("alert metric index build is in progress")
				}
				if err := db.Exec("DROP INDEX CONCURRENTLY IF EXISTS " + windowIndex).Error; err != nil {
					return err
				}
			}
			return db.Exec("CREATE INDEX CONCURRENTLY IF NOT EXISTS " + windowIndex + windowColumns).Error
		}
		if db.Migrator().HasIndex(&AlertMetricMinute{}, windowIndex) {
			return nil
		}
		create := "CREATE INDEX " + windowIndex + windowColumns
		if db.Dialector.Name() == "mysql" {
			create += " ALGORITHM=INPLACE LOCK=NONE"
		}
		if err := db.Exec(create).Error; err != nil && !db.Migrator().HasIndex(&AlertMetricMinute{}, windowIndex) {
			return err
		}
		return nil
	}
	if hours <= 0 {
		return errors.New("invalid alert retention")
	}
	columns := []string{
		"request_id String, layer LowCardinality(String), user_id Int64, token_id Int64, channel_id Int64, model_key String, outcome LowCardinality(String), duration_ms Nullable(Int64), ttft_ms Nullable(Int64)",
		"dimension String, counts String",
		"boot_id String, node_name String, members String, plan String, revision Int64, complete Bool, usage_ready Bool DEFAULT false",
		"event_id Int64, rule_id Int64, evidence String",
		"event_id Int64, target_id Int64, count Int64, status LowCardinality(String), error_code String",
	}
	for i, table := range AlertHistoryTables {
		order := "occurred_at,id"
		if table == "alert_metric_minutes" {
			order = "dimension,occurred_at,id"
		}
		sql := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (id String, occurred_at Int64, batch_id String, %s) ENGINE=MergeTree PARTITION BY toDate(toDateTime(intDiv(occurred_at,1000))) ORDER BY (%s) TTL toDateTime(intDiv(occurred_at,1000)) + INTERVAL %d HOUR", table, columns[i], order, hours)
		if err := db.Exec(sql).Error; err != nil {
			return err
		}
	}
	if err := db.Exec("ALTER TABLE alert_coverage_minutes ADD COLUMN IF NOT EXISTS usage_ready Bool DEFAULT false").Error; err != nil {
		return err
	}
	var order string
	if err := db.Raw("SELECT sorting_key FROM system.tables WHERE database=currentDatabase() AND name='alert_metric_minutes'").Scan(&order).Error; err != nil {
		return err
	}
	if strings.ReplaceAll(order, " ", "") == "dimension,occurred_at,id" {
		// Retention can seek by time without duplicating the aggregate payload.
		if err := db.Exec("ALTER TABLE alert_metric_minutes ADD PROJECTION IF NOT EXISTS alert_metric_history_time (SELECT occurred_at,id,batch_id ORDER BY (occurred_at,id))").Error; err != nil {
			return err
		}
	} else {
		// Keep old MergeTree parts readable while benefiting future parts.
		// A forced MATERIALIZE or OPTIMIZE would rewrite existing history.
		if err := db.Exec("ALTER TABLE alert_metric_minutes ADD PROJECTION IF NOT EXISTS alert_metric_history_dimension (SELECT dimension,occurred_at,id,counts ORDER BY (dimension,occurred_at,id))").Error; err != nil {
			return err
		}
	}
	return db.Exec("ALTER TABLE alert_coverage_minutes ADD PROJECTION IF NOT EXISTS alert_coverage_status_time (SELECT complete,occurred_at ORDER BY (complete,occurred_at))").Error
}
