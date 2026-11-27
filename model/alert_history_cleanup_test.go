package model

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestAlertHistoryDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres", "mysql", "clickhouse"} {
		t.Run(dialect, func(t *testing.T) {
			ctx := context.Background()
			dsn := os.Getenv("TEST_ALERT_HISTORY_" + map[string]string{"postgres": "POSTGRES", "mysql": "MYSQL", "clickhouse": "CLICKHOUSE"}[dialect] + "_DSN")
			if dialect == "sqlite" {
				dsn = "file:" + filepath.Join(t.TempDir(), "log.db")
			} else if dsn == "" {
				t.Skip("set a dedicated empty TEST_ALERT_HISTORY database")
			}
			t.Setenv("LOG_SQL_DSN", dsn)
			db, logType, err := chooseDB("LOG_SQL_DSN", true)
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = pool.Close() })
			oldMain, oldLog, oldLogType, oldMainType := DB, LOG_DB, common.LogDatabaseType(), common.MainDatabaseType()
			mainEnv := "TEST_ALERT_HISTORY_" + strings.ToUpper(dialect) + "_MAIN_DSN"
			var primary *gorm.DB
			mainType := common.DatabaseTypeSQLite
			if os.Getenv(mainEnv) != "" {
				primary, mainType, err = chooseDB(mainEnv, false)
			} else {
				primary, err = gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "main.db")), &gorm.Config{})
			}
			require.NoError(t, err)
			mainPool, err := primary.DB()
			require.NoError(t, err)
			t.Cleanup(func() {
				DB, LOG_DB = oldMain, oldLog
				common.SetLogDatabaseType(oldLogType)
				common.SetMainDatabaseType(oldMainType)
				initCol()
				_ = mainPool.Close()
			})
			common.SetMainDatabaseType(mainType)
			common.SetLogDatabaseType(logType)
			initCol()
			LOG_DB = db
			DB = db.Session(&gorm.Session{NewDB: true})
			aliasEnv := "TEST_ALERT_HISTORY_" + strings.ToUpper(dialect) + "_ALIAS_DSN"
			if dialect == "sqlite" {
				alias := filepath.Join(t.TempDir(), "same-file.db")
				require.NoError(t, os.Link(strings.TrimPrefix(dsn, "file:"), alias))
				t.Setenv(aliasEnv, "file:"+alias)
			}
			if os.Getenv(aliasEnv) != "" {
				alias, _, err := chooseDB(aliasEnv, true)
				require.NoError(t, err)
				aliasPool, err := alias.DB()
				require.NoError(t, err)
				t.Cleanup(func() { _ = aliasPool.Close() })
				DB = alias
			}
			if dialect != "clickhouse" {
				require.Error(t, verifyAlertIsolation(ctx, db))
				require.Error(t, PrepareAlertLog(ctx, true, 72))
			}
			if dialect == "postgres" {
				rollback := errors.New("end same-catalog check")
				require.ErrorIs(t, db.Transaction(func(otherSchema *gorm.DB) error {
					require.NoError(t, otherSchema.Exec("SET LOCAL search_path='pg_catalog'").Error)
					DB = otherSchema
					require.Error(t, verifyAlertIsolation(ctx, db), "a different search path in the same database cannot isolate history")
					return rollback
				}), rollback)
			}
			peerEnv := "TEST_ALERT_HISTORY_" + strings.ToUpper(dialect) + "_PEER_DSN"
			if os.Getenv(peerEnv) != "" {
				peer, _, err := chooseDB(peerEnv, false)
				require.NoError(t, err)
				peerPool, err := peer.DB()
				require.NoError(t, err)
				t.Cleanup(func() { _ = peerPool.Close() })
				DB = peer
				require.NoError(t, verifyAlertIsolation(ctx, db), "identically named databases on different physical servers")
			}
			DB = primary
			if os.Getenv(mainEnv) != "" {
				tables, err := primary.Migrator().GetTables()
				require.NoError(t, err)
				require.Empty(t, tables, "history matrix requires an empty dedicated main database")
				t.Cleanup(func() { assert.NoError(t, primary.Migrator().DropTable(&AlertDeployment{}, &Option{})) })
			}
			require.NoError(t, primary.AutoMigrate(&AlertDeployment{}))
			require.NoError(t, InitializeAlertNamespace(ctx))
			for _, table := range AlertHistoryTables {
				require.False(t, db.Migrator().HasTable(table), "history matrix requires an empty dedicated log database")
			}
			// The released version had no history schema on a separate log
			// database. Preserve representative pre-existing log rows on upgrade.
			require.False(t, db.Migrator().HasTable("logs"), "upgrade verification requires a fresh dedicated test database")
			if dialect == "clickhouse" {
				require.NoError(t, db.Exec(clickHouseLogCreateTableSQL(72)).Error)
			} else {
				logSchema := db
				if dialect == "mysql" {
					// The released request-log table has utf8mb4 indexes wider
					// than the default COMPACT row format on MySQL 5.7.8 permits.
					logSchema = db.Set("gorm:table_options", "ROW_FORMAT=DYNAMIC")
				}
				require.NoError(t, logSchema.AutoMigrate(&Log{}))
			}
			t.Cleanup(func() { assert.NoError(t, db.Exec("DROP TABLE logs").Error) })
			require.NoError(t, db.Exec("INSERT INTO logs (id,created_at,request_id) VALUES (?,?,?)", 51, time.Now().Unix(), "retained-request").Error)
			// Two roots race to initialize a previously unused target. A shared
			// ClickHouse table default or relational primary key binds just one.
			startBind := make(chan struct{})
			type attempt struct {
				ns  string
				err error
			}
			attempts := make(chan attempt, 2)
			for range 2 {
				go func() { ns := common.GetUUID(); <-startBind; attempts <- attempt{ns, bindAlertHistory(ctx, db, ns)} }()
			}
			close(startBind)
			var winner, loser string
			for range 2 {
				x := <-attempts
				if x.err == nil {
					require.Empty(t, winner)
					winner = x.ns
				} else {
					loser = x.ns
				}
			}
			require.NotEmpty(t, winner)
			require.NotEmpty(t, loser)
			require.ErrorContains(t, bindAlertHistory(ctx, db, loser), "another deployment")
			require.NoError(t, bindAlertHistory(ctx, db, winner))
			require.NoError(t, primary.Model(&AlertDeployment{}).Where("id=1").Update("namespace", winner).Error)
			require.NoError(t, InitializeAlertNamespace(ctx))
			require.NoError(t, PrepareAlertLog(ctx, true, 72))
			require.NoError(t, PrepareAlertLog(ctx, true, 72))
			t.Cleanup(func() {
				assert.NoError(t, CloseAlertLog())
				assert.NoError(t, db.Exec("DROP TABLE IF EXISTS alert_history_owners").Error)
				for _, table := range AlertHistoryTables {
					assert.NoError(t, db.Exec("DROP TABLE IF EXISTS "+table).Error)
				}
				if dialect != "clickhouse" {
					assert.NoError(t, db.Migrator().DropTable(&AlertCleanupTask{}, &alertCleanupControl{}))
				}
			})
			require.NoError(t, CloseAlertLog())
			require.NoError(t, CloseAlertLog())
			var identity AlertDeployment
			require.NoError(t, primary.Take(&identity, 1).Error)
			originalNamespace := identity.Namespace
			require.NoError(t, primary.Model(&identity).Update("namespace", common.GetUUID()).Error)
			require.ErrorContains(t, PrepareAlertLog(ctx, true, 72), "another deployment")
			require.Nil(t, AlertLogDB())
			require.Nil(t, historyStateDB())
			require.NoError(t, primary.Model(&identity).Update("namespace", originalNamespace).Error)
			require.NoError(t, PrepareAlertLog(ctx, true, 72))
			var orig int64
			require.NoError(t, db.Raw("SELECT id FROM logs WHERE request_id = ?", "retained-request").Scan(&orig).Error)
			require.EqualValues(t, 51, orig)
			require.Error(t, PrepareAlertLog(ctx, false, 72))
			oldR, oldEnabled := common.RDB, common.AlertingEnabled
			redisServer := miniredis.RunT(t)
			common.RDB = redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
			common.AlertingEnabled = true
			t.Cleanup(func() { _ = common.RDB.Close(); common.RDB, common.AlertingEnabled = oldR, oldEnabled })
			stamp := time.Now().UTC().Truncate(time.Minute)
			t0 := stamp.UnixMilli()
			a := []AlertSample{{AlertHistoryRow: AlertHistoryRow{ID: "a1", OccurredAt: t0}}, {AlertHistoryRow: AlertHistoryRow{ID: "a2", OccurredAt: t0}}, {AlertHistoryRow: AlertHistoryRow{ID: "a3", OccurredAt: t0 + 60000}}}
			common.AlertingEnabled = false
			require.Error(t, WriteAlertHistory(ctx, AlertHistoryTables[0], &a))
			common.AlertingEnabled = true
			t.Run("shared write limits", func(t *testing.T) { verifyAlertHistoryWriteLimits(t, db, redisServer, t0+300000) })
			pressure := AlertRedisKey("history-write-pressure")
			require.NoError(t, common.RDB.Set(ctx, pressure, 1, time.Minute).Err())
			require.Error(t, WriteAlertHistory(ctx, AlertHistoryTables[0], &a))
			m := []AlertMetricMinute{{AlertHistoryRow: AlertHistoryRow{ID: "b1", OccurredAt: t0 - 60000}}, {AlertHistoryRow: AlertHistoryRow{ID: "b2", OccurredAt: t0}}, {AlertHistoryRow: AlertHistoryRow{ID: "b3", OccurredAt: t0 + 60000}}, {AlertHistoryRow: AlertHistoryRow{ID: "b4", OccurredAt: t0 + 120000}}}
			require.NoError(t, WriteAlertHistory(ctx, AlertHistoryTables[1], &m), "keep minute metrics under write pressure")
			require.NoError(t, common.RDB.Del(ctx, pressure).Err())
			require.NoError(t, WriteAlertHistory(ctx, AlertHistoryTables[0], &a))
			for _, name := range AlertHistoryTables {
				require.False(t, primary.Migrator().HasTable(name), "history must stay out of the main database")
			}
			t.Run("metric window upgrade", func(t *testing.T) { verifyAlertMetricUpgrade(t, db, t0) })
			require.NoError(t, migrateAlertHistory(ctx, db, 72))
			var n int64
			require.NoError(t, db.Model(&AlertSample{}).Count(&n).Error)
			require.EqualValues(t, 3, n)
			assert.Zero(t, common.RDB.Exists(ctx, AlertRedisKey("history-estimate")).Val(), "writing history cannot maintain the old size estimate")
			var version string
			query := "SELECT version()"
			if dialect == "sqlite" {
				query = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Logf("%s %s", dialect, version)
			// Freeze the batches currently matching the administrator's time range.
			// A later arrival may have the same occurred_at and an earlier ID.
			manual := AlertCleanupTask{ID: "snapshot", Kind: "manual", Scope: "total", StartAt: t0 - 60000, EndAt: t0 + 60000, Status: "running"}
			plan, err := snapshotHistory(ctx, db, &manual)
			require.NoError(t, err)
			late := []AlertSample{{AlertHistoryRow: AlertHistoryRow{ID: "a0", OccurredAt: t0}}}
			require.NoError(t, WriteAlertHistory(ctx, AlertHistoryTables[0], &late))
			var ids []string
			require.NoError(t, candidateRange(db, manual, AlertHistoryTables[0], plan[AlertHistoryTables[0]]).Order("id").Pluck("id", &ids).Error)
			assert.Equal(t, []string{"a1", "a2"}, ids)
			manyBoots := *plan[AlertHistoryTables[0]]
			manyBoots.Seals = append([]string(nil), manyBoots.Seals...)
			for i := range 35 {
				manyBoots.Seals = append(manyBoots.Seals, fmt.Sprintf("%032x:%016x", i, i))
			}
			require.NoError(t, candidateRange(db, manual, AlertHistoryTables[0], &manyBoots).Order("id").Pluck("id", &ids).Error)
			assert.Equal(t, []string{"a1", "a2"}, ids)
			require.NoError(t, candidateRange(db, manual, AlertHistoryTables[1], plan[AlertHistoryTables[1]]).Order("id").Pluck("id", &ids).Error)
			assert.Equal(t, []string{"b1", "b2"}, ids)
			partialRange := AlertCleanupTask{Kind: "manual", Scope: "total", StartAt: t0 + 1, EndAt: t0 + 120000}
			require.NoError(t, candidateRange(db, partialRange, AlertHistoryTables[1], nil).Pluck("id", &ids).Error)
			assert.Equal(t, []string{"b3"}, ids)
			missing := t0 - 30*60000
			require.NoError(t, RecordAlertCollectionGap(ctx, missing+1, missing+60000))
			require.NoError(t, RecordAlertCollectionGap(ctx, missing, missing+120000))
			require.NoError(t, RecordAlertCollectionGap(ctx, missing, missing+60000))
			for _, v := range []struct {
				start, end int64
				gap        bool
			}{{missing - 60000, missing, false}, {missing + 60000, missing + 120000, true}, {missing + 120000, missing + 180000, false}} {
				gap, err := AlertHistoryGap(ctx, v.start, v.end)
				require.NoError(t, err)
				assert.Equal(t, v.gap, gap)
			}
			require.NoError(t, primary.AutoMigrate(&Option{}))
			partialAt := t0 - 40*60000
			covered := []AlertCoverageMinute{{AlertHistoryRow: AlertHistoryRow{ID: "coverage-gap", OccurredAt: partialAt}, Complete: false}}
			require.NoError(t, WriteAlertHistory(ctx, AlertHistoryTables[2], &covered))
			adminGap := AlertCleanupTask{ID: "deleted-gap", Kind: "manual", Status: "done", GapStart: missing - 120000, GapEnd: missing - 60000}
			require.NoError(t, historyStateDB().Create(&adminGap).Error)
			// A Redis snapshot from the prior leader can survive a rolling restart.
			require.NoError(t, common.RDB.Set(ctx, AlertRedisKey("disk-status"), `{"disk_sample_valid":true,"free_bytes":1000,"space_observed_at":1234}`, time.Minute).Err())
			require.NoError(t, common.RDB.Set(ctx, AlertRedisKey("history-status"), `{"next_run_at":2468,"measured_at":1234,"sizes":{"alert_observations":9000000000}}`, time.Minute).Err())
			status, err := AlertHistoryStatus(ctx)
			require.NoError(t, err)
			assert.Equal(t, false, status["gaps_incomplete"])
			assert.Equal(t, []alertGapView{{missing, missing + 120000, "late_input"}, {adminGap.GapStart, adminGap.GapEnd, "history_cleanup"}, {partialAt, partialAt + 60000, "partial_coverage"}}, status["gaps"])
			assert.NotContains(t, status, "sizes")
			assert.NotContains(t, status, "measured_at")
			for _, retired := range []string{"disk_sample_valid", "free_bytes", "space_observed_at"} {
				assert.NotContains(t, status, retired)
			}
			assert.EqualValues(t, 2468, status["next_run_at"])
			primaryTables := []any{&alertCleanupControl{}, &AlertEventReceipt{}, &AlertJob{}, &AlertEvent{}, &AlertIncident{}, &AlertDisableHold{}}
			require.NoError(t, primary.AutoMigrate(primaryTables...))
			t.Cleanup(func() { assert.NoError(t, primary.Migrator().DropTable(primaryTables...)) })
			policy := DefaultAlertPolicy()
			policy.IsolatedLogStorage = true
			policy, err = SaveAlertPolicy(ctx, policy)
			require.NoError(t, err)
			state := historyStateDB()
			require.NotNil(t, state)
			if dialect == "clickhouse" {
				f, err := claimHistoryFence(ctx, state, common.AlertingBootID)
				require.NoError(t, err)
				verifyAlertTimeSchedule(t, db, state, f, policy, stamp)
				t.Run("retire old capacity tasks", func(t *testing.T) { verifyRetiredAlertCleanup(t, db, state, f, policy, stamp, plan) })
				encoded, err := common.Marshal(plan)
				require.NoError(t, err)
				manual.Plan = string(encoded)
				require.NoError(t, state.Create(&manual).Error)
				for range 2 {
					require.NoError(t, state.Take(&manual, "id=?", manual.ID).Error)
					require.NoError(t, common.UnmarshalJsonStr(manual.Plan, &plan))
					require.NoError(t, advanceHistoryMutation(ctx, db, state, f, &manual, plan))
					require.NoError(t, state.Take(&manual, "id=?", manual.ID).Error)
					var pending alertHistoryMutation
					require.NoError(t, common.UnmarshalJsonStr(manual.Mutation, &pending))
					require.Eventually(t, func() bool {
						var complete uint8
						return db.Raw("SELECT max(is_done) FROM system.mutations WHERE database=currentDatabase() AND table=? AND position(command,?)>0", pending.Table, pending.Marker).Scan(&complete).Error == nil && complete == 1
					}, 4*time.Second, 30*time.Millisecond)
					require.NoError(t, advanceHistoryMutation(ctx, db, state, f, &manual, plan))
				}
				require.NoError(t, db.Model(&AlertSample{}).Order("id").Pluck("id", &ids).Error)
				assert.Equal(t, []string{"a0", "a3"}, ids)
				require.NoError(t, db.Model(&AlertMetricMinute{}).Order("id").Pluck("id", &ids).Error)
				assert.Equal(t, []string{"b3", "b4"}, ids)
				// Coverage from the preceding schema cannot attest to settled usage.
				require.NoError(t, db.Exec("ALTER TABLE alert_coverage_minutes DROP COLUMN usage_ready").Error)
				require.NoError(t, db.Exec("INSERT INTO alert_coverage_minutes(id,occurred_at) VALUES (?,?)", "before-upgrade", t0).Error)
				require.NoError(t, migrateAlertHistory(ctx, db, 72))
				var upgraded AlertCoverageMinute
				require.NoError(t, db.Take(&upgraded, "id=?", "before-upgrade").Error)
				assert.False(t, upgraded.UsageReady)
				return
			}
			require.NoError(t, db.AutoMigrate(&AlertCleanupTask{}, &alertCleanupControl{}))

			oldMaintenance := alertMaintenanceDB.Swap(db)
			t.Cleanup(func() { alertMaintenanceDB.Store(oldMaintenance) })
			start, end := stamp.Add(time.Minute), stamp.Add(2*time.Minute)
			first, err := RequestAlertCleanup(ctx, 1, "same", start, end)
			require.NoError(t, err)
			second, err := RequestAlertCleanup(ctx, 1, "same", start, end)
			require.NoError(t, err)
			assert.Equal(t, first.ID, second.ID)
			_, err = RequestAlertCleanup(ctx, 1, "same", start, end.Add(time.Hour))
			require.ErrorIs(t, err, ErrAlertConflict)
			fence, err := claimHistoryFence(ctx, db, "first")
			require.NoError(t, err)
			_, err = claimHistoryFence(ctx, db, common.AlertingBootID)
			require.Error(t, err)
			require.NoError(t, db.Model(&alertCleanupControl{}).Where("id=?", "fence").UpdateColumn("expires", 0).Error)
			next, err := claimHistoryFence(ctx, db, common.AlertingBootID)
			require.NoError(t, err)
			remove := func(tx *gorm.DB) error {
				return candidateRange(tx, manual, AlertHistoryTables[0], plan[AlertHistoryTables[0]]).Delete(&AlertHistoryRow{}).Error
			}
			require.Error(t, fence.transaction(ctx, db, remove))
			require.NoError(t, db.Model(&AlertSample{}).Count(&n).Error)
			assert.EqualValues(t, 4, n)
			require.NoError(t, next.transaction(ctx, db, remove))
			require.NoError(t, db.Model(&AlertSample{}).Count(&n).Error)
			assert.EqualValues(t, 2, n)
			common.AlertingEnabled = false
			require.True(t, ownsHistory(ctx, next.Owner))
			// Administrative cleanup continues while history collection is off.
			require.NoError(t, advanceHistory(ctx, db, db, next, policy, stamp))
			require.NoError(t, db.Take(first, "id=?", first.ID).Error)
			require.Equal(t, "done", first.Status)
			assert.EqualValues(t, 2, first.Removed)
			require.NoError(t, db.Model(&AlertMetricMinute{}).Order("id").Pluck("id", &ids).Error)
			assert.Equal(t, []string{"b1", "b2", "b4"}, ids)
			gap, err := AlertHistoryGap(ctx, start.UnixMilli(), end.UnixMilli())
			require.NoError(t, err)
			assert.True(t, gap)
			t.Run("retire old capacity tasks", func(t *testing.T) { verifyRetiredAlertCleanup(t, db, db, next, policy, stamp, plan) })
			cutoff := stamp.Add(-72 * time.Hour).UnixMilli()
			for i, at := range []int64{cutoff - 1, cutoff, cutoff + 1} {
				require.NoError(t, db.Create(&AlertSample{AlertHistoryRow: AlertHistoryRow{ID: fmt.Sprintf("expiry-%d", i), OccurredAt: at}}).Error)
			}
			// The first tick schedules the next due time. A subsequent poll before
			// that deadline cannot queue work, regardless of the historical table size.
			verifyAlertTimeSchedule(t, db, db, next, policy, stamp.Add(-time.Hour))
			require.NoError(t, scheduleHistory(ctx, db, db, next, policy, stamp.Add(-time.Second)))
			require.NoError(t, db.Model(&AlertCleanupTask{}).Where("kind=?", "expiry").Count(&n).Error)
			assert.Zero(t, n)
			require.NoError(t, scheduleHistory(ctx, db, db, next, policy, stamp))
			require.NoError(t, scheduleHistory(ctx, db, db, next, policy, stamp))
			var expired AlertCleanupTask
			require.NoError(t, db.Take(&expired, "kind=?", "expiry").Error)
			assert.Equal(t, cutoff, expired.EndAt)
			require.NoError(t, advanceHistory(ctx, db, db, next, policy, stamp))
			require.NoError(t, db.Take(&expired, "id=?", expired.ID).Error)
			assert.Equal(t, "done", expired.Status)
			assert.EqualValues(t, 1, expired.Removed)
			require.NoError(t, db.Model(&AlertSample{}).Order("id").Pluck("id", &ids).Error)
			assert.Equal(t, []string{"a0", "expiry-1", "expiry-2"}, ids)
			require.NoError(t, db.Model(&AlertCleanupTask{}).Where("kind=?", "expiry").Count(&n).Error)
			assert.EqualValues(t, 1, n)

			// A pending pass spans two further deadlines. Neither missed tick
			// queues a second expiry, and a retention extension invalidates it.
			nextDue := stamp.Add(time.Hour)
			require.NoError(t, scheduleHistory(ctx, db, db, next, policy, nextDue))
			changedAt := nextDue.Add(2*time.Hour + time.Minute)
			require.NoError(t, scheduleHistory(ctx, db, db, next, policy, changedAt))
			require.NoError(t, db.Model(&AlertCleanupTask{}).Where("kind=? AND status=?", "expiry", "waiting").Count(&n).Error)
			assert.EqualValues(t, 1, n)
			var schedule alertCleanupControl
			require.NoError(t, db.Take(&schedule, "id=?", "schedule").Error)
			assert.EqualValues(t, 2, schedule.Skipped)
			policy.RetentionHours = 96
			policy.CleanupIntervalMinutes = 360
			policy, err = SaveAlertPolicy(ctx, policy)
			require.NoError(t, err)
			require.NoError(t, scheduleHistory(ctx, db, db, next, policy, changedAt))
			require.NoError(t, db.Take(&schedule, "id=?", "schedule").Error)
			assert.Equal(t, changedAt.Add(6*time.Hour).UnixMilli(), schedule.NextRun)
			require.NoError(t, advanceHistory(ctx, db, db, next, policy, changedAt))
			require.NoError(t, db.Model(&AlertCleanupTask{}).Where("kind=? AND status=?", "expiry", "superseded").Count(&n).Error)
			assert.EqualValues(t, 1, n)
			require.NoError(t, db.Model(&AlertSample{}).Order("id").Pluck("id", &ids).Error)
			assert.Equal(t, []string{"a0", "expiry-1", "expiry-2"}, ids)
		})
	}
}

func verifyAlertHistoryWriteLimits(t *testing.T, db *gorm.DB, server *miniredis.Miniredis, at int64) {
	t.Helper()
	ctx := t.Context()
	peer := redis.NewClient(&redis.Options{Addr: server.Addr()})
	first := common.RDB
	t.Cleanup(func() {
		common.RDB = first
		assert.NoError(t, peer.Close())
		server.FastForward(2 * time.Minute)
	})

	// This window starts with an empty Redis. A full 500-row batch fits.
	summaries := make([]AlertDeliverySummary, 501)
	for i := range summaries {
		summaries[i] = AlertDeliverySummary{AlertHistoryRow: AlertHistoryRow{ID: fmt.Sprintf("limit-delivery-%03d", i), OccurredAt: at}, Count: 1}
	}
	require.ErrorContains(t, WriteAlertHistory(ctx, AlertHistoryTables[4], &summaries), "batch too large")
	summaries = summaries[:500]
	require.NoError(t, WriteAlertHistory(ctx, AlertHistoryTables[4], &summaries))
	var n int64
	require.NoError(t, db.Model(&AlertDeliverySummary{}).Count(&n).Error)
	assert.EqualValues(t, 500, n)
	evidence := []AlertEventEvidence{{AlertHistoryRow: AlertHistoryRow{ID: "limit-evidence", OccurredAt: at}, Evidence: strings.Repeat("x", 1<<20)}}
	require.ErrorContains(t, WriteAlertHistory(ctx, AlertHistoryTables[3], &evidence), "batch too large")

	// Each set of 12 coverage records consumes just over half of the
	// cluster window after encoding. Each TEXT field also fits MySQL 5.7.
	rows := make([]AlertCoverageMinute, 12)
	members := strings.Repeat("x", 48*1024)
	for i := range rows {
		rows[i] = AlertCoverageMinute{AlertHistoryRow: AlertHistoryRow{ID: fmt.Sprintf("limit-first-%02d", i), OccurredAt: at}, Complete: true, Members: members}
	}
	require.NoError(t, WriteAlertHistory(ctx, AlertHistoryTables[2], &rows))
	common.RDB = peer
	require.NoError(t, peer.Del(ctx, AlertRedisKey("history-write-pressure")).Err())
	for i := range rows {
		rows[i].ID = fmt.Sprintf("limit-second-%02d", i)
	}
	evidence[0].Evidence = "{}"
	require.Error(t, WriteAlertHistory(ctx, AlertHistoryTables[3], &evidence), "optional history cannot use the remaining quota reserved for metrics")
	require.Error(t, WriteAlertHistory(ctx, AlertHistoryTables[2], &rows), "a second gateway shares the first gateway's limit")
	server.FastForward(119 * time.Second)
	require.Error(t, WriteAlertHistory(ctx, AlertHistoryTables[2], &rows))
	require.NoError(t, db.Model(&AlertCoverageMinute{}).Count(&n).Error)
	assert.EqualValues(t, 12, n)
	server.FastForward(time.Second)
	require.NoError(t, WriteAlertHistory(ctx, AlertHistoryTables[3], &evidence))
	require.NoError(t, WriteAlertHistory(ctx, AlertHistoryTables[2], &rows))
	require.NoError(t, db.Model(&AlertCoverageMinute{}).Count(&n).Error)
	assert.EqualValues(t, 24, n)
	require.NoError(t, db.Model(&AlertEventEvidence{}).Count(&n).Error)
	assert.EqualValues(t, 1, n)
	assert.Zero(t, peer.Exists(ctx, AlertRedisKey("disk-sample"), AlertRedisKey("history-credit")).Val())
}

// The automatic scheduler may probe the oldest timestamp and ClickHouse TTL
// state. It must never measure the table or its indexes in a background poll.
func verifyAlertTimeSchedule(t *testing.T, db, state *gorm.DB, fence historyFence, policy AlertPolicy, now time.Time) {
	t.Helper()
	var statements bytes.Buffer
	recorder := logger.New(log.New(&statements, "", 0), logger.Config{LogLevel: logger.Info, ParameterizedQueries: true})
	measured := db.Session(&gorm.Session{Logger: recorder})
	require.NoError(t, scheduleHistory(t.Context(), measured, state, fence, policy, now))
	sql := strings.ToLower(statements.String())
	require.NotEmpty(t, sql)
	for _, sizeProbe := range []string{"pg_total_relation_size", "pg_relation_size", "data_length", "index_length", "dbstat", "bytes_on_disk", "system.disks", "pragma database_list"} {
		assert.NotContains(t, sql, sizeProbe)
	}
	assert.Zero(t, common.RDB.Exists(t.Context(), AlertRedisKey("history-estimate")).Val())
}

// A partially upgraded database can contain any stage of the old half-table
// cleanup. Even a persisted executable plan or mutation cannot authorize a
// further deletion. A previously committed gap remains visible to evaluators.
func verifyRetiredAlertCleanup(t *testing.T, db, state *gorm.DB, fence historyFence, policy AlertPolicy, now time.Time, plan alertCleanupPlan) {
	t.Helper()
	ctx := t.Context()
	// Upgrade a control table that still has the old per-table threshold. Its
	// last cleanup timestamp remains visible after both the upgrade and restart.
	require.NoError(t, state.Exec("ALTER TABLE alert_cleanup_controls ADD COLUMN threshold BIGINT").Error)
	table := AlertHistoryTables[3]
	lastCleaned := now.Add(-time.Hour).UnixMilli()
	require.NoError(t, state.Exec("INSERT INTO alert_cleanup_controls (id, threshold, last_cleaned) VALUES (?, ?, ?)", table, 1, lastCleaned).Error)
	for range 2 {
		require.NoError(t, state.AutoMigrate(&AlertCleanupTask{}, &alertCleanupControl{}))
	}
	status, err := AlertHistoryStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, lastCleaned, status["last_cleaned_at"].(map[string]int64)[table])

	var before []string
	require.NoError(t, db.Model(&AlertSample{}).Order("id").Pluck("id", &before).Error)
	require.NotEmpty(t, before)
	var metricIDs []string
	require.NoError(t, db.Model(&AlertMetricMinute{}).Order("id").Pluck("id", &metricIDs).Error)
	var mutationCount int64
	if db.Dialector.Name() == "clickhouse" {
		require.NoError(t, db.Raw("SELECT count() FROM system.mutations WHERE database=currentDatabase() AND position(command,'alert_cleanup_')>0").Scan(&mutationCount).Error)
	}
	seals := plan[AlertHistoryTables[0]].Seals
	require.NotEmpty(t, seals)
	raw, err := common.Marshal(map[string]any{AlertHistoryTables[0]: map[string]any{"Seals": seals, "Count": 10, "CountDone": true, "Ranked": 5, "EndTime": now.Add(time.Minute).UnixMilli(), "EndID": "z"}})
	require.NoError(t, err)
	gapStart := now.Add(-4 * time.Hour).UnixMilli()
	pressure := AlertRedisKey("history-write-pressure")
	require.NoError(t, common.RDB.Set(ctx, pressure, 1, time.Minute).Err())
	t.Cleanup(func() { assert.NoError(t, common.RDB.Del(context.Background(), pressure).Err()) })
	for _, phase := range []string{"waiting", "pending", "planning", "running"} {
		old := AlertCleanupTask{ID: "legacy-" + phase, Kind: "capacity", Status: phase, Scope: "total", EndAt: math.MaxInt64, Revision: policy.Revision, RetryAt: now.Add(24 * time.Hour).UnixMilli()}
		if phase == "planning" || phase == "running" {
			old.Plan = string(raw)
			old.Target = 5
		}
		if phase == "running" {
			old.Scope = AlertHistoryTables[0]
			old.Removed = 2
			old.GapStart, old.GapEnd = gapStart, gapStart+60000
			if db.Dialector.Name() == "clickhouse" {
				old.Mutation = `{"Table":"alert_observations","Marker":"alert_cleanup_previous","Rows":2}`
			}
		}
		require.NoError(t, state.Create(&old).Error)
		require.NoError(t, advanceHistory(ctx, db, state, fence, policy, now), "retire %s before processing a retry or write-pressure wait", phase)
		var stopped AlertCleanupTask
		require.NoError(t, state.Take(&stopped, "id=?", old.ID).Error)
		require.Equal(t, "superseded", stopped.Status)
		assert.Positive(t, stopped.FinishedAt)
		assert.Equal(t, old.Removed, stopped.Removed)
		assert.Equal(t, old.Target, stopped.Target)
		assert.Equal(t, old.GapStart, stopped.GapStart)
		assert.Equal(t, old.GapEnd, stopped.GapEnd)
		assert.Equal(t, old.Mutation, stopped.Mutation)
	}
	var after []string
	require.NoError(t, db.Model(&AlertSample{}).Order("id").Pluck("id", &after).Error)
	assert.Equal(t, before, after)
	require.NoError(t, db.Model(&AlertMetricMinute{}).Order("id").Pluck("id", &after).Error)
	assert.Equal(t, metricIDs, after)
	gap, err := AlertHistoryGap(ctx, gapStart, gapStart+60000)
	require.NoError(t, err)
	assert.True(t, gap)
	if db.Dialector.Name() == "clickhouse" {
		var after int64
		require.NoError(t, db.Raw("SELECT count() FROM system.mutations WHERE database=currentDatabase() AND position(command,'alert_cleanup_')>0").Scan(&after).Error)
		assert.Equal(t, mutationCount, after)
	}
}

// The intermediate schema had an extra metric_time column and used it in
// an index. Existing rows must remain readable even when it is out of sync.
func verifyAlertMetricUpgrade(t *testing.T, db *gorm.DB, at int64) {
	t.Helper()
	ctx := context.Background()
	const idx = "idx_alert_metric_dimension_time_id"
	require.False(t, db.Migrator().HasColumn(&AlertMetricMinute{}, "metric_time"))
	if db.Dialector.Name() == "clickhouse" {
		var key string
		require.NoError(t, db.Raw("SELECT sorting_key FROM system.tables WHERE database=currentDatabase() AND name='alert_metric_minutes'").Scan(&key).Error)
		require.Equal(t, "dimension,occurred_at,id", strings.ReplaceAll(key, " ", ""))
		require.NoError(t, db.Exec("RENAME TABLE alert_metric_minutes TO alert_metric_minutes_before_upgrade").Error)
		require.NoError(t, db.Exec("CREATE TABLE alert_metric_minutes (id String,occurred_at Int64,batch_id String,dimension String,metric_time Int64,counts String) ENGINE=MergeTree PARTITION BY toDate(toDateTime(intDiv(occurred_at,1000))) ORDER BY (occurred_at,id) TTL toDateTime(intDiv(occurred_at,1000)) + INTERVAL 72 HOUR").Error)
		require.NoError(t, db.Exec("INSERT INTO alert_metric_minutes SELECT id,occurred_at,batch_id,dimension,occurred_at+7000,counts FROM alert_metric_minutes_before_upgrade").Error)
		require.NoError(t, db.Exec("DROP TABLE alert_metric_minutes_before_upgrade").Error)
	} else {
		require.True(t, db.Migrator().HasIndex(&AlertMetricMinute{}, idx))
		if db.Dialector.Name() == "mysql" {
			require.NoError(t, db.Exec("DROP INDEX "+idx+" ON alert_metric_minutes").Error)
		} else {
			require.NoError(t, db.Exec("DROP INDEX "+idx).Error)
		}
		require.NoError(t, db.Exec("ALTER TABLE alert_metric_minutes ADD COLUMN metric_time BIGINT").Error)
		require.NoError(t, db.Exec("UPDATE alert_metric_minutes SET metric_time=occurred_at+7000").Error)
		require.NoError(t, db.Exec("CREATE INDEX idx_alert_metric_minutes_alert_dimension ON alert_metric_minutes (dimension,metric_time)").Error)
	}
	for range 2 {
		require.NoError(t, migrateAlertHistory(ctx, db, 72))
	}
	var original int64
	require.NoError(t, db.Table("alert_metric_minutes").Where("id=?", "b2").Select("metric_time").Scan(&original).Error)
	require.Equal(t, at+7000, original)
	var oldIDs []string
	require.NoError(t, db.Model(&AlertMetricMinute{}).Where("dimension=? AND occurred_at>=? AND occurred_at<?", "", at, at+60000).Order("occurred_at,id").Pluck("id", &oldIDs).Error)
	require.Equal(t, []string{"b2"}, oldIDs)
	vs := []AlertMetricMinute{{AlertHistoryRow: AlertHistoryRow{ID: "index-upgrade-check", OccurredAt: at}, Dimension: "v2", Counts: "{}"}}
	require.NoError(t, WriteAlertHistory(ctx, AlertHistoryTables[1], &vs))
	var ids []string
	require.NoError(t, db.Model(&AlertMetricMinute{}).Where("dimension=? AND occurred_at>=? AND occurred_at<?", "v2", at, at+60000).Order("occurred_at,id").Pluck("id", &ids).Error)
	require.Equal(t, []string{"index-upgrade-check"}, ids)
	switch db.Dialector.Name() {
	case "postgres":
		var def string
		require.NoError(t, db.Raw("SELECT pg_get_indexdef(to_regclass(?))", idx).Scan(&def).Error)
		require.Contains(t, def, "(dimension, occurred_at, id)")
	case "mysql":
		var cols []string
		require.NoError(t, db.Raw("SELECT column_name FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='alert_metric_minutes' AND index_name=? ORDER BY seq_in_index", idx).Scan(&cols).Error)
		require.Equal(t, []string{"dimension", "occurred_at", "id"}, cols)
	case "sqlite":
		var cols []string
		require.NoError(t, db.Raw("SELECT name FROM pragma_index_info(?) ORDER BY seqno", idx).Scan(&cols).Error)
		require.Equal(t, []string{"dimension", "occurred_at", "id"}, cols)
	case "clickhouse":
		var definition string
		require.NoError(t, db.Raw("SELECT create_table_query FROM system.tables WHERE database=currentDatabase() AND name='alert_metric_minutes'").Scan(&definition).Error)
		require.Contains(t, definition, "PROJECTION alert_metric_history_dimension")
		require.NoError(t, db.Exec("ALTER TABLE alert_metric_minutes DELETE WHERE id='index-upgrade-check' SETTINGS mutations_sync=1").Error)
		return
	}
	require.NoError(t, db.Where("id=?", "index-upgrade-check").Delete(&AlertMetricMinute{}).Error)
}
