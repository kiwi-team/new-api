package model

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestAlertSchemaReset(t *testing.T) {
	// These names and columns come from the released f5c057b3e schema.
	// Keep this independent of the production allowlist so an omitted table
	// or misspelled fingerprint fails the upgrade test.
	released := map[string][2]string{
		"alert_lifecycles":           {"first_output_at", "finished_at"},
		"alert_observations":         {"payload_hash", "receipt_nonce"},
		"alert_observation_receipts": {"payload_hash", "terminal_key"},
		"alert_metric_buckets":       {"namespace", "shard"},
		"alert_metric_histories":     {"namespace", "model_hash"},
		"alert_worker_checkpoints":   {"usage_healthy", "coverage_started_at"},
		"alert_notification_limits":  {"count", "expires_at"},
		"alert_job_attempts":         {"job_id", "http_status"},
		"alert_migrations":           {"object_id", "executor"},
		"alert_outboxes":             {"reference", "published_at"},
		"alert_dead_letters":         {"payload_hash", "error_code"},
	}
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			var driver gorm.Dialector
			switch engine {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "reset.db") + "?_pragma=journal_mode(WAL)")
			case "mysql":
				dsn := os.Getenv("ALERT_RESET_TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("isolated MySQL database not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("ALERT_RESET_TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("isolated PostgreSQL database not configured")
				}
				driver = postgresMigrationDialector{postgres.Dialector{Config: &postgres.Config{DSN: dsn, PreferSimpleProtocol: true}}}
			}
			db, err := gorm.Open(driver)
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			tables, err := db.Migrator().GetTables()
			require.NoError(t, err)
			require.Empty(t, tables, "must start from a dedicated empty database")
			clean := func() {
				names, err := db.Migrator().GetTables()
				require.NoError(t, err)
				for _, name := range names {
					if name != "sqlite_sequence" {
						require.NoError(t, db.Migrator().DropTable(name))
					}
				}
			}
			t.Cleanup(clean)
			q := "SELECT version()"
			if engine == "sqlite" {
				q = "SELECT sqlite_version()"
			}
			var v string
			require.NoError(t, db.Raw(q).Scan(&v).Error)
			t.Log(v)
			t.Run("upgrade untimed receipts", func(t *testing.T) {
				defer clean()
				require.NoError(t, db.AutoMigrate(&AlertDeployment{}))
				require.NoError(t, db.Create(&AlertDeployment{ID: 1, Namespace: "receipt-upgrade", SchemaVersion: 3}).Error)
				require.NoError(t, db.Exec("CREATE TABLE alert_jobs (id INTEGER PRIMARY KEY, kind VARCHAR(16), status VARCHAR(24))").Error)
				require.NoError(t, db.Exec("INSERT INTO alert_jobs (id,kind,status) VALUES (1,'notify','pending'),(2,'notify','pending')").Error)
				if engine == "postgres" {
					// A canceled concurrent build also leaves an invalid catalog entry.
					require.Error(t, db.Exec("CREATE UNIQUE INDEX CONCURRENTLY idx_alert_job_recovery ON alert_jobs (kind)").Error)
				}
				require.NoError(t, db.Exec("CREATE TABLE alert_event_receipts (dedup_key VARCHAR(64) PRIMARY KEY, event_id BIGINT)").Error)
				require.NoError(t, db.Exec("INSERT INTO alert_event_receipts (dedup_key, event_id) VALUES (?, ?)", "old-key", 17).Error)
				for range 2 {
					require.NoError(t, MigrateAlertModels(db))
				}
				var count int64
				require.NoError(t, db.Model(&AlertEventReceipt{}).Where("dedup_key = ? AND event_id = ? AND event_at IS NULL", "old-key", 17).Count(&count).Error)
				assert.EqualValues(t, 1, count)
				require.True(t, db.Migrator().HasIndex(&AlertEventReceipt{}, "EventAt"))
				require.True(t, db.Migrator().HasIndex(&AlertJob{}, "idx_alert_job_recovery"))
				require.Error(t, db.Create(&AlertEventReceipt{DedupKey: "old-key", EventID: 18}).Error)
				var current AlertDeployment
				require.NoError(t, db.First(&current, 1).Error)
				assert.Equal(t, "receipt-upgrade", current.Namespace)
				assert.Equal(t, alertSchemaCurrent, current.SchemaVersion)
			})
			for _, scenario := range []string{"fresh", "released", "partial release", "mixed trial", "resume discarding", "resume building", "unmarked new"} {
				t.Run(scenario, func(t *testing.T) {
					defer clean()
					// Business state, including a previously disabled credential
					// and independent notification settings, survives every reset.
					require.NoError(t, db.Exec("CREATE TABLE tokens (id INTEGER PRIMARY KEY, status INTEGER, alert_threshold INTEGER)").Error)
					require.NoError(t, db.Exec("INSERT INTO tokens VALUES (7,2,100)").Error)
					require.NoError(t, db.AutoMigrate(&Option{}))
					require.NoError(t, db.Create(&Option{Key: "QuotaReminderEnabled", Value: "true"}).Error)
					ns := "release-deployment-0123456789"
					if scenario != "fresh" {
						require.NoError(t, db.AutoMigrate(&AlertRule{}, &AlertTarget{}, &AlertEvent{}, &AlertJob{}))
						require.NoError(t, db.Create(&AlertRule{Name: "preexisting"}).Error)
						require.NoError(t, db.Create(&AlertTarget{Name: "old-recipient"}).Error)
						require.NoError(t, db.Create(&AlertEvent{DedupKey: "old-event"}).Error)
						require.NoError(t, db.Create(&AlertJob{DedupKey: "old-job", Status: "pending"}).Error)
						require.NoError(t, db.Exec("CREATE TABLE alert_deployments (id INTEGER PRIMARY KEY, namespace VARCHAR(64))").Error)
						require.NoError(t, db.Exec("INSERT INTO alert_deployments VALUES (1,?)", ns).Error)
						require.NoError(t, db.Create(&Option{Key: AlertPolicyOption, Value: "trial-policy"}).Error)
					}
					if scenario == "released" || scenario == "mixed trial" {
						// Retired table/column signatures from the released AlertModels.
						for name, columns := range released {
							require.NoError(t, db.Exec("CREATE TABLE ? (id INTEGER PRIMARY KEY, ? VARCHAR(32), ? VARCHAR(32))", clause.Table{Name: name}, clause.Column{Name: columns[0]}, clause.Column{Name: columns[1]}).Error)
							require.NoError(t, db.Exec("INSERT INTO ? VALUES (1,'old','old')", clause.Table{Name: name}).Error)
						}
					}
					if scenario == "mixed trial" || scenario == "unmarked new" {
						require.NoError(t, db.AutoMigrate(&AlertAdmissionGuard{}, &alertCleanupControl{}, &AlertRuleState{}, &AlertDisableHold{}))
						require.NoError(t, db.Create(&AlertAdmissionGuard{Subject: "token/7"}).Error)
						require.NoError(t, db.Create(&AlertDisableHold{DedupKey: "old-hold", Active: true, TokenID: 7}).Error)
					}
					if scenario == "resume discarding" || scenario == "resume building" {
						require.NoError(t, db.AutoMigrate(&AlertDeployment{}))
						phase := alertSchemaDiscarding
						if scenario == "resume building" {
							phase = alertSchemaBuilding
							// All released tables were dropped before entering this phase.
							for _, name := range []string{"alert_rules", "alert_targets", "alert_events", "alert_jobs"} {
								require.NoError(t, db.Migrator().DropTable(name))
							}
						}
						require.NoError(t, db.Model(&AlertDeployment{}).Where("id=1").UpdateColumn("schema_version", phase).Error)
					}
					if scenario == "mixed trial" {
						require.NoError(t, db.Exec("CREATE TABLE users (id INTEGER PRIMARY KEY, used_quota BIGINT, setting TEXT)").Error)
						require.NoError(t, db.Exec("INSERT INTO users VALUES(7,188,'native daily report')").Error)
						require.NoError(t, db.Exec("CREATE TABLE channels (id INTEGER PRIMARY KEY,status INTEGER)").Error)
						require.NoError(t, db.Exec("INSERT INTO channels VALUES(8,2)").Error)
						require.NoError(t, db.Exec("CREATE TABLE quota_data (id INTEGER PRIMARY KEY,quota BIGINT)").Error)
						require.NoError(t, db.Exec("INSERT INTO quota_data VALUES(9,4141)").Error)
					}
					// Both nodes start concurrently. A loser retries the same normal
					// startup entry point after the winner releases its DDL lock.
					var group sync.WaitGroup
					done := make(chan error, 2)
					for range 2 {
						group.Go(func() { done <- MigrateAlertModels(db) })
					}
					group.Wait()
					close(done)
					passed := false
					for err := range done {
						if err == nil {
							passed = true
						} else {
							t.Logf("concurrent initialization: %v", err)
						}
					}
					require.True(t, passed)
					require.NoError(t, MigrateAlertModels(db))
					var n int64
					for _, table := range []any{&AlertRule{}, &AlertTarget{}, &AlertEvent{}, &AlertJob{}, &AlertAdmissionGuard{}, &AlertDisableHold{}} {
						require.NoError(t, db.Unscoped().Model(table).Count(&n).Error)
						if scenario == "unmarked new" {
							assert.EqualValues(t, 1, n, fmt.Sprintf("%T", table))
						} else {
							assert.Zero(t, n, fmt.Sprintf("%T", table))
						}
					}
					for name := range released {
						require.False(t, db.Migrator().HasTable(name), name)
					}
					var row AlertDeployment
					require.NoError(t, db.First(&row, 1).Error)
					assert.Equal(t, alertSchemaCurrent, row.SchemaVersion)
					if scenario != "fresh" {
						require.Equal(t, ns, row.Namespace)
					}
					var token struct {
						Status         int
						AlertThreshold int
					}
					require.NoError(t, db.Table("tokens").Take(&token).Error)
					assert.Equal(t, 2, token.Status)
					assert.Equal(t, 100, token.AlertThreshold)
					var reminder Option
					require.NoError(t, db.Where(map[string]any{"key": "QuotaReminderEnabled"}).Take(&reminder).Error)
					assert.Equal(t, "true", reminder.Value)
					if scenario != "fresh" {
						var policy Option
						require.NoError(t, db.Where(map[string]any{"key": AlertPolicyOption}).Take(&policy).Error)
						assert.Equal(t, "trial-policy", policy.Value)
					}
					if scenario == "mixed trial" {
						var user struct {
							UsedQuota int64
							Setting   string
						}
						require.NoError(t, db.Table("users").Where("id=7").Take(&user).Error)
						assert.EqualValues(t, 188, user.UsedQuota)
						assert.Equal(t, "native daily report", user.Setting)
						var status, quota int
						require.NoError(t, db.Table("channels").Select("status").Where("id=8").Scan(&status).Error)
						require.NoError(t, db.Table("quota_data").Select("quota").Where("id=9").Scan(&quota).Error)
						assert.Equal(t, 2, status)
						assert.Equal(t, 4141, quota)
					}
					// A late old replica can re-create its own table after success;
					// the durable end marker protects all new controls and history.
					require.NoError(t, db.Create(&AlertRule{Name: "created-after-reset"}).Error)
					require.NoError(t, db.Exec("CREATE TABLE alert_outboxes (id INTEGER PRIMARY KEY, reference VARCHAR(8), published_at BIGINT)").Error)
					require.NoError(t, MigrateAlertModels(db))
					require.NoError(t, db.Model(&AlertRule{}).Where("name=?", "created-after-reset").Count(&n).Error)
					require.EqualValues(t, 1, n)
					require.False(t, db.Migrator().HasTable("alert_outboxes"))
				})
			}
			t.Run("release lock and retry", func(t *testing.T) {
				defer clean()
				require.NoError(t, db.AutoMigrate(&AlertRule{}))
				require.NoError(t, db.Create(&AlertRule{Name: "released rule"}).Error)
				require.NoError(t, db.Exec("CREATE TABLE alert_outboxes (id INTEGER PRIMARY KEY, reference VARCHAR(8), published_at BIGINT)").Error)
				require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
					// A normal read transaction keeps a metadata lock on MySQL
					// and PostgreSQL. On SQLite take its sole writer slot.
					if engine == "sqlite" {
						require.NoError(t, tx.Exec("INSERT INTO alert_outboxes VALUES (1,'held',0)").Error)
					} else {
						var count int64
						require.NoError(t, tx.Table("alert_outboxes").Count(&count).Error)
					}
					ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
					defer cancel()
					err := migrateAlertSchema(ctx, db)
					require.Error(t, err)
					require.NoError(t, ctx.Err(), "DDL should release its queue position before the outer timeout")
					return nil
				}))
				require.NoError(t, MigrateAlertModels(db))
				var count int64
				require.NoError(t, db.Model(&AlertRule{}).Count(&count).Error)
				assert.Zero(t, count)
				assert.False(t, db.Migrator().HasTable("alert_outboxes"))
			})
			// A new-shaped observation table on the primary is never mistaken
			// for the old payload-hash/receipt-nonce storage.
			require.NoError(t, db.Exec("CREATE TABLE alert_observations (id INTEGER PRIMARY KEY, occurred_at BIGINT)").Error)
			require.NoError(t, db.Exec("INSERT INTO alert_observations VALUES (1,?)", time.Now().UnixMilli()).Error)
			require.NoError(t, MigrateAlertModels(db))
			var retained int64
			require.NoError(t, db.Table("alert_observations").Count(&retained).Error)
			assert.EqualValues(t, 1, retained)
		})
	}
}
