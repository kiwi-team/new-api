package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/cachex"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/clickhouse"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestQuotaDataPersistenceDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "quota.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN not configured")
				}
				driver = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(4)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			related := []any{&CliendUserQuota{}, &Token{}, &RateLimitBucket{}, &User{}, &SystemTaskLock{}, &UsageAdjustment{}, &UIDConsumptionRefund{}}
			models := append([]any{&QuotaData{}, &QuotaDataEventRecord{}, &QuotaDataBatchCheckpoint{}}, related...)
			for _, model := range models {
				require.False(t, db.Migrator().HasTable(model), "use an empty disposable database")
			}
			t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(models...)) })
			oldDB, oldType, oldRedis := DB, common.MainDatabaseType(), common.RedisEnabled
			DB, common.RedisEnabled = db, false
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			initCol()
			t.Cleanup(func() { DB, common.RedisEnabled = oldDB, oldRedis; common.SetMainDatabaseType(oldType); initCol() })
			t.Setenv("REDIS_CONN_STRING", "")
			testQuotaDataSchemaMigration(t, related)
			var version string
			query := "SELECT version()"
			if dialect == "sqlite" {
				query = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Logf("database version: %s", version)
			t.Run("all counters and refunds", testQuotaDataCounters)
			t.Run("all dimensions", testQuotaDataDimensions)
			t.Run("UID refunds", testUIDConsumptionRefund)
			t.Run("Redis checkpoints", func(t *testing.T) {
				q := testQuotaQueue(t, "TEST_REDIS_URL")
				t.Run("all counters and refunds", testQuotaDataCounters)
				t.Run("all dimensions", testQuotaDataDimensions)
				t.Run("recovery", func(t *testing.T) { testQuotaBatchRecovery(t, q) })
			})
			t.Run("v1 cutover", testQuotaDataCutover)
			t.Run("model name length", testQuotaDataModelNameLength)
			t.Run("event deduplication", testQuotaDataEventDeduplication)
			t.Run("atomic failure and recovery", testQuotaDataEventRollback)
			t.Run("concurrent consumers", testQuotaDataConcurrentConsumers)
			t.Run("settlement discount consistency", testSettlementDiscountConsistency)
			t.Run("durable spool recovery", testQuotaDataSpoolRecovery)
			t.Run("legacy migration", func(t *testing.T) { testQuotaDataEventMigration(t, related) })
			t.Run("existing keyed buckets migration", func(t *testing.T) { testQuotaDataKeyedMigration(t, related) })
			t.Run("interrupted bucket migration", func(t *testing.T) { testQuotaDataInterruptedMigration(t, related) })
			t.Run("released rc52 migration", func(t *testing.T) {
				resetQuotaDataState(t)
				require.NoError(t, DB.Migrator().DropTable(&QuotaData{}))
				require.NoError(t, DB.Table("quota_data").AutoMigrate(&releasedQuotaDataRC52{}))
				sample := releasedQuotaDataRC52{ReleasedQuotaDataRC45: ReleasedQuotaDataRC45{UserID: 11, ModelName: "history", Quota: 300, Count: 3}, CacheReadTokens: 37, CacheCreationTokens: 54}
				require.NoError(t, DB.Table("quota_data").Create(&sample).Error)
				require.NoError(t, DB.Migrator().DropTable(&UIDConsumptionRefund{}))
				testQuotaDataSchemaMigration(t, related)
				require.True(t, DB.Migrator().HasIndex(&UIDConsumptionRefund{}, "uid_refund_source"))
				var after releasedQuotaDataRC52
				require.NoError(t, DB.Table("quota_data").First(&after).Error)
				assert.Equal(t, sample, after)
			})
			t.Run("released rc45 migration", func(t *testing.T) {
				resetQuotaDataState(t)
				require.NoError(t, DB.Migrator().DropTable(&QuotaData{}))
				require.NoError(t, DB.Table("quota_data").AutoMigrate(&ReleasedQuotaDataRC45{}))
				legacyModelName := strings.Repeat("m", 64)
				var before []ReleasedQuotaDataRC45
				for range 2 {
					row := ReleasedQuotaDataRC45{UserID: 1, Username: "legacy", ModelName: legacyModelName, CreatedAt: 3600, TokenUsed: 15, Count: 1, Quota: 100}
					require.NoError(t, DB.Table("quota_data").Create(&row).Error)
					before = append(before, row)
				}
				testQuotaDataSchemaMigration(t, related)
				var after []ReleasedQuotaDataRC45
				require.NoError(t, DB.Table("quota_data").Order("id").Find(&after).Error)
				assert.Equal(t, before, after, "released data and row IDs must remain unchanged")
				var legacyCount int64
				require.NoError(t, DB.Model(&QuotaData{}).Where("bucket_key IS NULL").Count(&legacyCount).Error)
				assert.EqualValues(t, 2, legacyCount)
			})
			t.Run("model name length after upgrade", testQuotaDataModelNameLength)
			t.Run("funds and resource leases", func(t *testing.T) {
				user := createReserveTestUser(t, 100)
				token := createReserveTestToken(t, 100)
				for _, expected := range []bool{true, false} {
					ok, err := TryReserveUserQuota(user.Id, 80)
					require.NoError(t, err)
					assert.Equal(t, expected, ok)
					ok, err = TryReserveTokenQuota(token.Id, token.Key, 80, false)
					require.NoError(t, err)
					assert.Equal(t, expected, ok)
				}
				require.NoError(t, IncreaseUserQuota(user.Id, 10, false))
				require.NoError(t, IncreaseTokenQuota(token.Id, token.Key, 10))
				assert.Equal(t, 30, getUserQuotaFromDB(t, user.Id))
				assert.Equal(t, 30, getTokenFromDB(t, token.Id).RemainQuota)
				token = getTokenFromDB(t, token.Id)
				token.Group = "restricted"
				require.NoError(t, token.Update())
				assert.EqualValues(t, 2, getTokenFromDB(t, token.Id).AuthVersion)
				useUserCacheMiniRedis(t)
				token = getTokenFromDB(t, token.Id)
				_, err := cacheInitToken(token)
				require.NoError(t, err)
				cachedToken, err := cacheGetTokenByKey(token.Key)
				require.NoError(t, err)
				assert.Equal(t, 30, cachedToken.RemainQuota)
				assert.Equal(t, "restricted", cachedToken.Group)
				ctx := t.Context()
				until := time.Now().Add(time.Minute).Unix()
				ok, err := AcquireResourceLease(ctx, "log_export:1", "node-a", until)
				require.NoError(t, err)
				require.True(t, ok)
				ok, err = AcquireResourceLease(ctx, "log_export:1", "node-b", until)
				require.NoError(t, err)
				assert.False(t, ok)
				require.NoError(t, ReleaseResourceLease(ctx, "log_export:1", "node-b"))
				require.NoError(t, RenewResourceLease(ctx, "log_export:1", "node-a", until+10))
				require.NoError(t, ReleaseResourceLease(ctx, "log_export:1", "node-a"))
				ok, err = AcquireResourceLease(ctx, "log_export:1", "node-b", until)
				require.NoError(t, err)
				assert.True(t, ok)
				assert.ErrorIs(t, RenewResourceLease(ctx, "log_export:1", "node-a", until+20), ErrSystemTaskLockLost)
			})
			t.Run("shared security limit", func(t *testing.T) {
				key := uuid.NewString()
				for _, expected := range []bool{true, true, false} {
					allowed, ttl, err := TakeSecurityRateLimit(context.Background(), key, 2, 30)
					require.NoError(t, err)
					assert.Equal(t, expected, allowed)
					assert.Positive(t, ttl)
				}
			})
		})
	}
}

// Every upgrade is repeated to ensure a restart only checks the quota schema.
// In particular, nullable bucket keys must not trigger a recurring table rebuild.
func testQuotaDataSchemaMigration(t *testing.T, models []any) {
	t.Helper()
	recorder := &migrationSQLRecorder{}
	db := DB.Session(&gorm.Session{Logger: recorder})
	for pass := range 2 {
		recorder.reset()
		require.NoError(t, migrateQuotaDataSchema(db))
		require.NoError(t, db.AutoMigrate(models...))
		for _, statement := range recorder.statements {
			normalized := strings.ToUpper(strings.TrimSpace(statement))
			if strings.Contains(normalized, "QUOTA_DATA") {
				assert.False(t, strings.HasPrefix(normalized, "DELETE "), "startup must not delete historical statistics: %s", statement)
				if pass == 1 {
					assert.False(t, strings.HasPrefix(normalized, "UPDATE "), "second startup must not update historical rows: %s", statement)
				}
			}
		}
		if pass == 1 {
			for _, mutation := range recorder.schemaMutations() {
				assert.NotContains(t, strings.ToLower(mutation), "quota_data", "second startup must not repeat quota DDL")
				assert.NotContains(t, strings.ToLower(mutation), "uid_consumption_refunds", "second startup must not repeat UID refund DDL")
			}
		}
	}
}

func testQuotaDataModelNameLength(t *testing.T) {
	for _, tc := range []struct {
		name      string
		modelName string
		valid     bool
	}{
		{name: "64 ASCII characters", modelName: strings.Repeat("m", 64), valid: true},
		{name: "65 ASCII characters", modelName: strings.Repeat("m", 65), valid: true},
		{name: "128 ASCII characters", modelName: strings.Repeat("m", 128), valid: true},
		{name: "128 Unicode characters", modelName: strings.Repeat("模型", 64), valid: true},
		{name: "129 ASCII characters", modelName: strings.Repeat("m", 129)},
		{name: "129 Unicode characters", modelName: strings.Repeat("模", 129)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetQuotaDataState(t)
			params := quotaDataTestEvent()
			params.ModelName = tc.modelName
			err := LogQuotaData(&params)
			if !tc.valid {
				require.ErrorIs(t, err, errInvalidQuotaDataEvent)
				var pending int64
				require.NoError(t, DB.Model(&QuotaDataEventRecord{}).Count(&pending).Error)
				assert.Zero(t, pending)
				return
			}
			require.NoError(t, err)
			require.NoError(t, SaveQuotaDataCache())
			require.NoError(t, LogQuotaData(&params))
			require.NoError(t, SaveQuotaDataCache())
			params.Quota, params.IsSettlementAdjustment = -20, true
			require.NoError(t, LogQuotaData(&params))
			require.NoError(t, SaveQuotaDataCache())
			var rows []QuotaData
			require.NoError(t, DB.Find(&rows).Error)
			require.Len(t, rows, 1)
			assert.Equal(t, tc.modelName, rows[0].ModelName)
			assert.Equal(t, 2, rows[0].Count)
			assert.Equal(t, 180, rows[0].Quota)
			assert.Equal(t, 30, rows[0].TokenUsed)
			duplicate := rows[0]
			duplicate.Id = 0
			assert.Error(t, DB.Create(&duplicate).Error, "the bucket must remain unique after migration")
		})
	}
}

func testQuotaDataEventDeduplication(t *testing.T) {
	resetQuotaDataState(t)
	params := quotaDataTestEvent()
	params.EventID = uuid.NewString()
	event, err := newQuotaDataEvent(&params)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, enqueueQuotaDataEvent(event))
	require.NoError(t, enqueueQuotaDataEvent(event))
	require.NoError(t, applyQuotaDataEvents(ctx, []QuotaDataEvent{event, event}))
	require.NoError(t, SaveQuotaDataCache())
	require.NoError(t, applyQuotaDataEvents(ctx, []QuotaDataEvent{event}))
	var row QuotaData
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 100, row.Quota)
	assert.Equal(t, 1, row.Count)
	var receipts int64
	require.NoError(t, DB.Model(&QuotaDataEventRecord{}).Where("state = ?", "applied").Count(&receipts).Error)
	assert.EqualValues(t, 1, receipts)
	params.Quota++
	conflict, err := newQuotaDataEvent(&params)
	require.NoError(t, err)
	assert.ErrorIs(t, enqueueQuotaDataEvent(conflict), errInvalidQuotaDataEvent)
	assert.ErrorIs(t, applyQuotaDataEvents(ctx, []QuotaDataEvent{conflict}), errInvalidQuotaDataEvent)
	var uid CliendUserQuota
	require.NoError(t, DB.First(&uid).Error)
	assert.Equal(t, 100, uid.UsedQuota)
	// A different action is not suppressed just because it has the same bucket.
	params.EventID = uuid.NewString()
	params.Quota = 0
	zero, err := newQuotaDataEvent(&params)
	require.NoError(t, err)
	require.NoError(t, enqueueQuotaDataEvent(zero))
	require.NoError(t, applyQuotaDataEvents(ctx, []QuotaDataEvent{event, zero}))
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 2, row.Count)
	assert.Equal(t, 100, row.Quota)
	legacy := QuotaDataEventRecord{EventID: uuid.NewString(), Source: "database", State: "applied"}
	require.NoError(t, DB.Create(&legacy).Error)
	require.NoError(t, DB.Model(&QuotaDataEventRecord{}).Where("source = ?", quotaSQLSource).Update("next_attempt", 1).Error)
	require.NoError(t, SaveQuotaDataCache())
	var kept []QuotaDataEventRecord
	require.NoError(t, DB.Find(&kept).Error)
	require.Len(t, kept, 1)
	assert.Equal(t, legacy.EventID, kept[0].EventID)
	require.NoError(t, applyQuotaDataEvents(ctx, []QuotaDataEvent{zero}))
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 2, row.Count, "stale poll after GC must not recreate an event")
}

func testQuotaDataEventRollback(t *testing.T) {
	for _, table := range []string{"quota_data", "cliend_user_quota", "quota_data_events"} {
		t.Run(table, func(t *testing.T) {
			resetQuotaDataState(t)
			params := quotaDataTestEvent()
			require.NoError(t, LogQuotaData(&params))
			injected := errors.New("injected quota transaction failure")
			callback := func(tx *gorm.DB) {
				if tx.Statement.Table == table {
					tx.AddError(injected)
				}
			}
			processor := DB.Callback().Create()
			operation := "create"
			if table == "quota_data_events" {
				processor = DB.Callback().Update()
				operation = "update"
			}
			require.NoError(t, processor.Before("gorm:"+operation).Register("quota_event_failure", callback))
			assert.ErrorIs(t, SaveQuotaDataCache(), injected)
			require.NoError(t, processor.Remove("quota_event_failure"))
			for _, model := range []any{&QuotaData{}, &CliendUserQuota{}, &QuotaDataBatchCheckpoint{}} {
				var count int64
				require.NoError(t, DB.Model(model).Count(&count).Error)
				assert.Zero(t, count)
			}
			var row QuotaDataEventRecord
			require.NoError(t, DB.First(&row).Error)
			assert.Equal(t, quotaSQLPending, row.State)
			require.NoError(t, SaveQuotaDataCache())
			require.NoError(t, SaveQuotaDataCache())
			var q QuotaData
			require.NoError(t, DB.First(&q).Error)
			assert.Equal(t, 100, q.Quota)
			var uid CliendUserQuota
			require.NoError(t, DB.First(&uid).Error)
			assert.Equal(t, 100, uid.UsedQuota)
		})
	}
}

func testQuotaDataConcurrentConsumers(t *testing.T) {
	resetQuotaDataState(t)
	params := quotaDataTestEvent()
	first, err := newQuotaDataEvent(&params)
	require.NoError(t, err)
	second, err := newQuotaDataEvent(&params)
	require.NoError(t, err)
	require.NoError(t, enqueueQuotaDataEvent(first))
	require.NoError(t, enqueueQuotaDataEvent(second))
	start := make(chan struct{})
	results := make(chan error, 3)
	var wg sync.WaitGroup
	for _, batch := range [][]QuotaDataEvent{{first}, {second, first}, {second}} {
		wg.Go(func() { <-start; results <- applyQuotaDataEvents(context.Background(), batch) })
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	var rows []QuotaData
	require.NoError(t, DB.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, 200, rows[0].Quota)
	assert.Equal(t, 2, rows[0].Count)
	var uid CliendUserQuota
	require.NoError(t, DB.First(&uid).Error)
	assert.Equal(t, 200, uid.UsedQuota)
}

func testQuotaDataEventMigration(t *testing.T, models []any) {
	resetQuotaDataState(t)
	// Recreate the released layout (no bucket key or token auth version), then
	// insert representative duplicate rows without the new creation hook.
	require.NoError(t, DB.Migrator().DropIndex(&QuotaData{}, "idx_quota_data_bucket"))
	require.NoError(t, DB.Migrator().DropColumn(&QuotaData{}, "BucketKey"))
	require.NoError(t, DB.Migrator().DropColumn(&Token{}, "AuthVersion"))
	if common.MainDatabaseType() != common.DatabaseTypeSQLite {
		require.NoError(t, DB.Table("cliend_user_quota").Migrator().AlterColumn(&releasedUIDQuota{}, "UsedQuota"))
	}
	params := quotaDataTestEvent()
	var before []QuotaData
	for range 2 {
		row := quotaDataDelta(&params, 3600)
		require.NoError(t, DB.Session(&gorm.Session{SkipHooks: true}).
			Clauses(clause.Returning{Columns: []clause.Column{{Name: "id"}}}).Omit("bucket_key").Create(row).Error)
		before = append(before, *row)
	}
	require.NoError(t, DB.Create(&CliendUserQuota{ClientUserId: params.ClientUserId, UsedQuota: 200}).Error)
	require.NoError(t, DB.Table("tokens").Create(map[string]any{"user_id": 1, "key": "migration-token", "name": "migration", "status": 1}).Error)
	testQuotaDataSchemaMigration(t, models)
	var rows []QuotaData
	require.NoError(t, DB.Where("bucket_key IS NULL").Order("id").Find(&rows).Error)
	assert.Equal(t, before, rows, "migration must preserve every historical row, dimension and counter")
	var uid CliendUserQuota
	require.NoError(t, DB.First(&uid).Error)
	assert.Equal(t, 200, uid.UsedQuota, "migration must not reapply UID amounts")
	// New requests and a later refund target the same historical hour/identity.
	// They must accumulate in one new bucket without updating either legacy row.
	for _, quota := range []int{100, 100, -20} {
		params.EventID, params.Quota = uuid.NewString(), quota
		params.IsSettlementAdjustment = quota < 0
		require.NoError(t, LogQuotaData(&params))
		require.NoError(t, SaveQuotaDataCache())
		// Retry each delivery after commit to protect deduplication at the boundary.
		require.NoError(t, LogQuotaData(&params))
		require.NoError(t, SaveQuotaDataCache())
	}
	rows = nil
	require.NoError(t, DB.Where("bucket_key IS NULL").Order("id").Find(&rows).Error)
	assert.Equal(t, before, rows, "new consumption and refunds must not mutate historical rows")
	rows = nil
	require.NoError(t, DB.Where("bucket_key IS NOT NULL").Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.NotEmpty(t, rows[0].BucketKey)
	assert.Equal(t, 180, rows[0].Quota)
	assert.Equal(t, 2, rows[0].Count)
	duplicate := rows[0]
	duplicate.Id = 0
	assert.Error(t, DB.Create(&duplicate).Error, "non-NULL keys must remain unique")

	// Existing reports must include both generations, including all counters.
	analysis, err := GetModelUsageAnalysis(params.UserId, 0, 7200)
	require.NoError(t, err)
	require.Len(t, analysis, 1)
	assert.Equal(t, &ModelUsageAnalysisRow{
		Date: analysis[0].Date, UserId: params.UserId, Username: params.Username, TokenId: params.TokenId, TokenName: params.TokenName, ModelName: params.ModelName,
		Quota: 380, CostUsd: 380 / common.QuotaPerUnit, TotalRequests: 4,
		CacheWriteRequests: 8, CacheWrite5mRequests: 4, CacheWrite1hRequests: 4, CacheReadRequests: 4,
		CacheWriteTokens: 20, CacheReadTokens: 16, InputTokens: 40, OutputTokens: 20,
		StreamRequests: 4, FrtSumMs: 400, RequestTimeSumMs: 8000, AvgFirstTokenMs: 100, AvgUseTimeMs: 2000,
	}, analysis[0])
	chart, err := GetQuotaDataByUserId(params.UserId, 0, 7200, "")
	require.NoError(t, err)
	require.Len(t, chart, 1)
	assert.Equal(t, 380, chart[0].Quota)
	assert.Equal(t, 4, chart[0].Count)
	assert.Equal(t, 60, chart[0].TokenUsed)
	quota, err := GetQuotaByTime(params.UserId, 0, 7200)
	require.NoError(t, err)
	assert.Equal(t, 380, quota)
	personal, err := GetMonthlyNonProjectQuota(params.ClientUserId, 0)
	require.NoError(t, err)
	assert.Zero(t, personal, "project spending must not enter the personal budget")
	require.NoError(t, DB.First(&uid).Error)
	assert.Equal(t, 380, uid.UsedQuota, "only the net new quota may change UID accounting")
	var token Token
	require.NoError(t, DB.Where(commonKeyCol+" = ?", "migration-token").First(&token).Error)
	assert.EqualValues(t, 1, token.AuthVersion)
	require.NoError(t, IncreaseCliendUserUsedQuota(params.ClientUserId, 1<<32))
	require.NoError(t, DB.First(&uid).Error)
	assert.EqualValues(t, 380+(int64(1)<<32), uid.UsedQuota, "legacy INT must migrate without truncating large totals")
}

// The first Redis implementation required a key with an empty-string default. Preserve its already
// keyed rows and event receipts while relaxing the column for untouched history.
type requiredQuotaDataBucketKey struct {
	BucketKey string `gorm:"size:64;not null;default:''"`
}

func testQuotaDataKeyedMigration(t *testing.T, models []any) {
	resetQuotaDataState(t)
	params := quotaDataTestEvent()
	params.EventID = uuid.NewString()
	require.NoError(t, LogQuotaData(&params))
	require.NoError(t, SaveQuotaDataCache())
	var before QuotaData
	require.NoError(t, DB.First(&before).Error)
	require.NoError(t, DB.Table("quota_data").Migrator().AlterColumn(&requiredQuotaDataBucketKey{}, "BucketKey"))
	require.NoError(t, DB.Exec("CREATE INDEX idx_quota_data_legacy_fixture ON quota_data (username, created_at)").Error)
	t.Cleanup(func() { require.NoError(t, DB.Migrator().DropIndex(&QuotaData{}, "idx_quota_data_legacy_fixture")) })
	testQuotaDataSchemaMigration(t, models)
	assert.True(t, DB.Migrator().HasIndex(&QuotaData{}, "idx_quota_data_legacy_fixture"), "indexes outside the current model tags must survive")
	require.NoError(t, LogQuotaData(&params))
	require.NoError(t, SaveQuotaDataCache())
	var after QuotaData
	require.NoError(t, DB.First(&after).Error)
	assert.Equal(t, before, after, "schema upgrade must preserve applied events and their buckets")
	// Omitted keys must now default to NULL, including on already upgraded DBs.
	for range 2 {
		legacy := before
		legacy.Id = 0
		require.NoError(t, DB.Session(&gorm.Session{SkipHooks: true}).Omit("bucket_key").Create(&legacy).Error)
	}
	var legacyCount int64
	require.NoError(t, DB.Model(&QuotaData{}).Where("bucket_key IS NULL").Count(&legacyCount).Error)
	assert.EqualValues(t, 2, legacyCount)
	duplicate := before
	duplicate.Id = 0
	assert.Error(t, DB.Create(&duplicate).Error, "existing bucket uniqueness must survive the upgrade")
}

func testQuotaDataInterruptedMigration(t *testing.T, models []any) {
	for _, tc := range []struct {
		name         string
		requiredKey  bool
		duplicateKey bool
	}{
		{name: "empty placeholders with old default", requiredKey: true},
		{name: "empty placeholders after dropping default"},
		{name: "nonempty duplicates remain an error", duplicateKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetQuotaDataState(t)
			params := quotaDataTestEvent()
			params.EventID = uuid.NewString()
			require.NoError(t, LogQuotaData(&params))
			require.NoError(t, SaveQuotaDataCache())
			var keyed QuotaData
			require.NoError(t, DB.First(&keyed).Error)
			require.NoError(t, DB.Migrator().DropIndex(&QuotaData{}, "idx_quota_data_bucket"))
			if tc.requiredKey {
				require.NoError(t, DB.Table("quota_data").Migrator().AlterColumn(&requiredQuotaDataBucketKey{}, "BucketKey"))
			}
			// An interrupted old migration can leave duplicate empty strings
			// even after a subsequent startup removed NOT NULL and DEFAULT.
			for range 2 {
				legacy := keyed
				legacy.Id = 0
				if !tc.duplicateKey {
					legacy.BucketKey = ""
				}
				require.NoError(t, DB.Session(&gorm.Session{SkipHooks: true}).Create(&legacy).Error)
			}
			var before []QuotaData
			require.NoError(t, DB.Order("id").Find(&before).Error)
			require.Error(t, DB.Migrator().CreateIndex(&QuotaData{}, "idx_quota_data_bucket"), "reproduce the startup uniqueness failure")
			if tc.duplicateKey {
				require.NoError(t, migrateQuotaDataBuckets(DB))
				assert.Error(t, migrateQuotaDataSchema(DB), "never hide duplicate valid keys by discarding their identity")
			} else {
				testQuotaDataSchemaMigration(t, models)
				var emptyCount, nullCount int64
				require.NoError(t, DB.Model(&QuotaData{}).Where("LENGTH(bucket_key) = 0").Count(&emptyCount).Error)
				require.NoError(t, DB.Model(&QuotaData{}).Where("bucket_key IS NULL").Count(&nullCount).Error)
				assert.Zero(t, emptyCount)
				assert.EqualValues(t, 2, nullCount)
				require.NoError(t, LogQuotaData(&params))
				require.NoError(t, SaveQuotaDataCache())
				duplicate := keyed
				duplicate.Id = 0
				assert.Error(t, DB.Create(&duplicate).Error, "valid keys must remain unique")
			}
			var after []QuotaData
			require.NoError(t, DB.Order("id").Find(&after).Error)
			assert.Equal(t, before, after, "row IDs, valid keys, every dimension and counter must be preserved")
			var uid CliendUserQuota
			require.NoError(t, DB.First(&uid).Error)
			assert.Equal(t, keyed.Quota, uid.UsedQuota, "migration and event redelivery must not reapply UID consumption")
			if tc.duplicateKey {
				// Clean up only these disposable conflicting fixtures so the
				// remaining matrix scenarios can start with a working schema.
				resetQuotaDataState(t)
				require.NoError(t, migrateQuotaDataSchema(DB))
			}
		})
	}
}

type releasedUIDQuota struct {
	UsedQuota int `gorm:"type:int;default:0"`
}

type quotaDataProducerHook struct {
	afterRead func()
	triggered bool
}

func (h *quotaDataProducerHook) BeforeProcess(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
	return ctx, nil
}
func (h *quotaDataProducerHook) AfterProcess(ctx context.Context, cmd redis.Cmder) error {
	if (cmd.Name() != "evalsha" && cmd.Name() != "eval") || cmd.Err() != nil || h.triggered {
		return nil
	}
	if h.afterRead != nil {
		h.triggered = true
		h.afterRead()
	} else if fmt.Sprint(cmd.Args()[2]) == "2" {
		h.triggered = true
		return errors.New("simulated lost append reply")
	}
	return nil
}
func (h *quotaDataProducerHook) BeforeProcessPipeline(ctx context.Context, cmds []redis.Cmder) (context.Context, error) {
	return ctx, nil
}
func (h *quotaDataProducerHook) AfterProcessPipeline(ctx context.Context, cmds []redis.Cmder) error {
	return nil
}

// Exact quota_data model from release v1.0.0-rc.45.
type ReleasedQuotaDataRC45 struct {
	Id        int    `json:"id"`
	UserID    int    `json:"user_id" gorm:"index"`
	Username  string `json:"username" gorm:"index:idx_qdt_model_user_name,priority:2;size:64;default:''"`
	ModelName string `json:"model_name" gorm:"index:idx_qdt_model_user_name,priority:1;size:64;default:''"`
	CreatedAt int64  `json:"created_at" gorm:"bigint;index:idx_qdt_created_at,priority:2"`
	UseGroup  string `json:"use_group" gorm:"index;size:64;default:''"`
	TokenID   int    `json:"token_id" gorm:"index;default:0"`
	ChannelID int    `json:"channel_id" gorm:"index;default:0"`
	NodeName  string `json:"node_name" gorm:"index;size:64;default:''"`
	TokenUsed int    `json:"token_used" gorm:"default:0"`
	Count     int    `json:"count" gorm:"default:0"`
	Quota     int    `json:"quota" gorm:"default:0"`
}

type releasedQuotaDataRC52 struct {
	ReleasedQuotaDataRC45
	CacheReadTokens     int64 `gorm:"default:0"`
	CacheCreationTokens int64 `gorm:"default:0"`
}

func testQuotaQueue(t *testing.T, env string) *quotaRedisQueue {
	t.Helper()
	url := os.Getenv(env)
	if url == "" {
		t.Skip(env + " not configured")
	}
	options, err := redis.ParseURL(url)
	require.NoError(t, err)
	options.MaxRetries = -1
	client := redis.NewClient(options)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	resetQuotaDataState(t)
	t.Setenv("QUOTA_DATA_SPOOL_DIR", t.TempDir())
	q := newQuotaRedisQueue(client, "test:quota-data:"+uuid.NewString())
	prev := quotaQueue
	t.Cleanup(func() {
		quotaQueue = prev
		resetQuotaDataState(t)
		ctx := context.Background()
		var cursor uint64
		for {
			keys, next, err := client.Scan(ctx, cursor, q.prefix+":*", 100).Result()
			require.NoError(t, err)
			if len(keys) > 0 {
				require.NoError(t, client.Del(ctx, keys...).Err())
			}
			if next == 0 {
				break
			}
			cursor = next
		}
	})
	require.NoError(t, q.initialize(t.Context()))
	quotaQueue = q
	return q
}

func testQuotaBatchRecovery(t *testing.T, q *quotaRedisQueue) {
	ctx := t.Context()
	resetQuotaDataState(t)
	params := quotaDataTestEvent()
	params.EventID = uuid.NewString()
	p := quotaPartition(params.EventID)
	require.NoError(t, LogQuotaData(&params))
	require.NoError(t, LogQuotaData(&params))
	_, target, err := q.freeze(ctx, p, true)
	require.NoError(t, err)
	batch, err := q.read(ctx, p, target)
	require.NoError(t, err)
	require.NotNil(t, batch)
	gap := *batch
	gap.seq++
	require.Error(t, gap.commit(ctx))
	const callback = "test:quota_batch_rollback"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "cliend_user_quota" {
			tx.AddError(errors.New("injected UID failure"))
		}
	}))
	err = batch.commit(ctx)
	require.NoError(t, DB.Callback().Update().Remove(callback))
	require.ErrorContains(t, err, "injected UID failure")
	var rows int64
	require.NoError(t, DB.Model(&QuotaData{}).Count(&rows).Error)
	assert.Zero(t, rows)
	commits := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() { commits <- batch.commit(ctx) })
	}
	workers.Wait()
	close(commits)
	for err := range commits {
		require.NoError(t, err)
	}
	// The previous process committed without acknowledging Redis. A second
	// instance must finish the same batch, including after a fresh startup.
	replacement := newQuotaRedisQueue(q.client, q.prefix)
	require.NoError(t, replacement.initialize(ctx))
	conflict := *batch
	conflict.digest = "different"
	require.Error(t, conflict.commit(ctx))
	require.NoError(t, replacement.drain(ctx, p, true))
	require.NoError(t, LogQuotaData(&params))
	require.NoError(t, q.finish(ctx, batch))
	params.Quota++
	require.ErrorIs(t, LogQuotaData(&params), errInvalidQuotaDataEvent)
	params.EventID = uuid.NewString()
	params.IsSettlementAdjustment, params.Quota = true, -30
	require.NoError(t, LogQuotaData(&params))
	require.NoError(t, SaveQuotaDataCache())
	require.NoError(t, batch.commit(ctx))
	var usage QuotaData
	require.NoError(t, DB.First(&usage).Error)
	assert.Equal(t, 70, usage.Quota)
	assert.Equal(t, 1, usage.Count)
	assert.Equal(t, 15, usage.TokenUsed)
	var uid CliendUserQuota
	require.NoError(t, DB.First(&uid).Error)
	assert.Equal(t, 70, uid.UsedQuota)
	require.NoError(t, DB.Model(&QuotaDataBatchCheckpoint{}).Count(&rows).Error)
	assert.EqualValues(t, quotaPartitions, rows)
	require.NoError(t, DB.Model(&QuotaDataEventRecord{}).Count(&rows).Error)
	assert.Zero(t, rows)
	assert.False(t, DB.Migrator().HasTable("quota_data_applied_events"))
}

func TestQuotaDataRealRedisDelivery(t *testing.T) {
	q := testQuotaQueue(t, "TEST_REDIS_URL")
	ctx := t.Context()
	testQuotaBatchRecovery(t, q)
	resetQuotaDataState(t)
	hook := &quotaDataProducerHook{}
	q.client.AddHook(hook)
	params := quotaDataTestEvent()
	params.EventID = uuid.NewString()
	require.NoError(t, LogQuotaData(&params))
	require.True(t, hook.triggered)
	files, err := os.ReadDir(quotaDataSpoolDir())
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.NoError(t, SaveQuotaDataCache())
	files, err = os.ReadDir(quotaDataSpoolDir())
	require.NoError(t, err)
	assert.Empty(t, files)
	var row QuotaData
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 100, row.Quota)
	p := quotaPartition(params.EventID)
	seen := q.key(p) + ":seen:" + params.EventID
	ttl, err := q.client.PTTL(ctx, seen).Result()
	require.NoError(t, err)
	assert.Positive(t, ttl)
	require.NoError(t, LogQuotaData(&params))
	assert.LessOrEqual(t, q.client.PTTL(ctx, seen).Val(), ttl)
	require.NoError(t, q.client.Del(ctx, q.key(p)).Err())
	assert.Error(t, q.initialize(ctx), "a missing partition cannot be silently rebuilt")
}

func TestQuotaDataRedisBatchAndCacheIsolation(t *testing.T) {
	q := testQuotaQueue(t, "TEST_REDIS_URL")
	ctx := t.Context()
	var lateClient *redis.Client
	cache := cachex.NewHybridCache(cachex.HybridCacheConfig[int]{
		Namespace: cachex.Namespace(q.prefix + ":cache"), RedisClient: func() *redis.Client { return lateClient }, RedisCodec: cachex.IntCodec{},
	})
	require.NoError(t, cache.SetWithTTL("value", 1, time.Minute))
	lateClient = q.client
	require.NoError(t, cache.SetWithTTL("value", 2, time.Minute))
	value, found, err := cache.Get("value")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, 2, value)
	params := quotaDataTestEvent()
	events := []LogQuotaDataCache{params, params, params}
	for i, name := range []string{"3", "4", "6"} {
		events[i].EventID = QuotaDataActionID("test", name)
	}
	p := quotaPartition(events[0].EventID)
	key := q.key(p)
	// The first producer's read precedes two other commits to the same
	// active bucket. Its checked sum must not overwrite those increments.
	hook := &quotaDataProducerHook{afterRead: func() {
		require.NoError(t, LogQuotaData(&events[1]))
		require.NoError(t, LogQuotaData(&events[2]))
	}}
	q.client.AddHook(hook)
	require.NoError(t, LogQuotaData(&events[0]))
	require.True(t, hook.triggered)
	require.NoError(t, cache.Purge())
	require.NoError(t, SaveQuotaDataCache())
	var row QuotaData
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 300, row.Quota)
	assert.Equal(t, 3, row.Count)
	assert.Equal(t, 45, row.TokenUsed)
	fields, err := q.client.HGetAll(ctx, key).Result()
	require.NoError(t, err)
	assert.Equal(t, "0", fields["pending"])
	assert.Equal(t, "0", fields["bytes"])
	for field := range fields {
		assert.NotContains(t, field, ":", "no retained batch fields")
	}
	for _, e := range events {
		assert.NotContains(t, fields, "p"+e.EventID)
	}
}

func TestQuotaDataRedisCapacityFallback(t *testing.T) {
	q := testQuotaQueue(t, "TEST_REDIS_URL")
	q.maxEvents = 1
	params := quotaDataTestEvent()
	params.EventID = QuotaDataActionID("test", "0")
	event, err := newQuotaDataEvent(&params)
	require.NoError(t, err)
	require.NoError(t, enqueueQuotaDataEvent(event))
	params.EventID = QuotaDataActionID("test", "1")
	next, err := newQuotaDataEvent(&params)
	require.NoError(t, err)
	require.Equal(t, quotaPartition(event.EventID), quotaPartition(next.EventID))
	require.NoError(t, enqueueQuotaDataEvent(next))
	var count int64
	require.NoError(t, DB.Model(&QuotaDataEventRecord{}).Count(&count).Error)
	assert.Zero(t, count)
	assert.False(t, LocalAlertStatisticsReady())
	require.NoError(t, SaveQuotaDataCache())
	assert.True(t, LocalAlertStatisticsReady())
	var row QuotaData
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 200, row.Quota)
}

// This fixture is intentionally confined to upgrade tests.
type legacyQuotaReceipt struct {
	EventID     string `gorm:"primaryKey;size:64"`
	PayloadHash string `gorm:"size:64;not null"`
	ApplyToken  string `gorm:"size:36;not null"`
	AppliedAt   int64
}

func testQuotaDataCutover(t *testing.T) {
	resetQuotaDataState(t)
	t.Setenv("QUOTA_DATA_SPOOL_DIR", t.TempDir())
	t.Setenv("QUOTA_DATA_REDIS_INGEST_ENABLED", "true")
	savedDB, savedQueue := DB, quotaQueue
	t.Cleanup(func() {
		quotaInitializing.Store(false)
		DB, quotaQueue = savedDB, savedQueue
		require.NoError(t, DB.AutoMigrate(&QuotaDataEventRecord{}))
		resetQuotaDataState(t)
	})
	const table = "quota_data_applied_events"
	require.False(t, DB.Migrator().HasTable(table))
	require.NoError(t, DB.Table(table).AutoMigrate(&legacyQuotaReceipt{}))
	t.Cleanup(func() { require.NoError(t, savedDB.Migrator().DropTable(table)) })
	history := legacyQuotaReceipt{EventID: uuid.NewString(), PayloadHash: "untouched", ApplyToken: uuid.NewString(), AppliedAt: 42}
	require.NoError(t, DB.Table(table).Create(&history).Error)
	recorder := &migrationSQLRecorder{}
	DB = DB.Session(&gorm.Session{Logger: recorder})
	ctx := t.Context()
	legacy := QuotaDataEventRecord{EventID: uuid.NewString(), State: "pending", Source: "database"}
	isolated := QuotaDataEventRecord{EventID: uuid.NewString(), State: "quarantined", Source: "quota_data:v1:events", Payload: "original", LastError: "invalid quota data event: payload checksum mismatch", CreatedAt: 100}
	require.NoError(t, DB.Create(&legacy).Error)
	require.NoError(t, DB.Create(&isolated).Error)
	oldFile := filepath.Join(quotaDataSpoolDir(), "legacy.json")
	require.NoError(t, os.WriteFile(oldFile, []byte("legacy"), 0600))
	for range 2 {
		require.NoError(t, migrateQuotaDataSchema(DB))
		InitQuotaDataQueue()
		require.NoError(t, activateQuotaDataQueue(ctx))
	}
	params := quotaDataTestEvent()
	require.NoError(t, LogQuotaData(&params))
	// A v1 worker scans all pending rows without a source predicate.
	var oldPoll []string
	require.NoError(t, DB.Model(&QuotaDataEventRecord{}).Where("state = ?", "pending").Pluck("event_id", &oldPoll).Error)
	assert.Equal(t, []string{legacy.EventID}, oldPoll)
	// A pre-upgrade v2 SQL row is still owned by v2. A v1 row with the
	// same state must remain untouched.
	require.NoError(t, DB.Model(&QuotaDataEventRecord{}).Where("source = ?", quotaSQLSource).Update("state", "pending").Error)
	require.NoError(t, SaveQuotaDataCache())
	server := useUserCacheMiniRedis(t)
	t.Setenv("REDIS_CONN_STRING", "redis://"+server.Addr())
	const oldStream = "quota_data:v1:events"
	const group = "quota-data-writers-v1"
	require.NoError(t, common.RDB.XGroupCreateMkStream(ctx, oldStream, group, "0-0").Err())
	id, err := common.RDB.XAdd(ctx, &redis.XAddArgs{Stream: oldStream, Values: map[string]any{"event": "legacy"}}).Result()
	require.NoError(t, err)
	require.NoError(t, common.RDB.XReadGroup(ctx, &redis.XReadGroupArgs{Group: group, Consumer: "v1", Streams: []string{oldStream, ">"}, Count: 1, Block: -1}).Err())
	InitQuotaDataQueue()
	require.ErrorContains(t, activateQuotaDataQueue(ctx), "mode or partition count mismatch")
	require.False(t, LocalAlertStatisticsReady())
	// Recreate a fresh v2 deployment alongside the live v1 workers.
	require.NoError(t, DB.Migrator().DropTable(&QuotaDataBatchCheckpoint{}))
	for range 2 {
		require.NoError(t, migrateQuotaDataSchema(DB))
		InitQuotaDataQueue()
		require.NoError(t, activateQuotaDataQueue(ctx))
	}
	require.NotNil(t, quotaQueue)
	params.IsSettlementAdjustment, params.Quota = true, -30
	params.EventID = uuid.NewString()
	require.NoError(t, LogQuotaData(&params))
	require.NoError(t, SaveQuotaDataCache())
	InitQuotaDataQueue()
	require.NoError(t, activateQuotaDataQueue(ctx))
	require.NoError(t, LogQuotaData(&params))
	require.NoError(t, SaveQuotaDataCache())
	var retained []QuotaDataEventRecord
	require.NoError(t, DB.Where("event_id IN ?", []string{legacy.EventID, isolated.EventID}).Find(&retained).Error)
	assert.ElementsMatch(t, []QuotaDataEventRecord{legacy, isolated}, retained)
	raw, err := os.ReadFile(oldFile)
	require.NoError(t, err)
	assert.Equal(t, "legacy", string(raw))
	pending, err := common.RDB.XPending(ctx, oldStream, group).Result()
	require.NoError(t, err)
	assert.EqualValues(t, 1, pending.Count)
	assert.Equal(t, id, pending.Lower)
	assert.EqualValues(t, 1, common.RDB.XLen(ctx, oldStream).Val())
	var row QuotaData
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 70, row.Quota)
	assert.Equal(t, 1, row.Count)
	for _, sql := range recorder.statements {
		require.NotContains(t, strings.ToLower(sql), table)
	}
	var receipts []legacyQuotaReceipt
	require.NoError(t, savedDB.Table(table).Find(&receipts).Error)
	assert.Equal(t, []legacyQuotaReceipt{history}, receipts)
	require.NoError(t, savedDB.Migrator().DropTable(table, &QuotaDataEventRecord{}))
	require.NoError(t, migrateQuotaDataSchema(DB))
	InitQuotaDataQueue()
	require.NoError(t, activateQuotaDataQueue(ctx))
	require.NoError(t, SaveQuotaDataCache())
	assert.False(t, savedDB.Migrator().HasTable(table))
	assert.False(t, savedDB.Migrator().HasTable(&QuotaDataEventRecord{}))
}

func TestQuotaDataRedisConfiguration(t *testing.T) {
	oldClient, oldEnabled, oldSync, prev := common.RDB, common.RedisEnabled, common.SyncFrequency, quotaQueue
	resetQuotaDataState(t)
	t.Setenv("QUOTA_DATA_SPOOL_DIR", t.TempDir())
	t.Cleanup(func() {
		common.RDB, common.RedisEnabled, common.SyncFrequency, quotaQueue = oldClient, oldEnabled, oldSync, prev
		quotaInitializing.Store(false)
		resetQuotaDataState(t)
	})
	for _, url := range []string{"http://invalid", "redis://127.0.0.1:1/3"} {
		t.Setenv("REDIS_CONN_STRING", url)
		t.Setenv("QUOTA_DATA_REDIS_INGEST_ENABLED", "true")
		common.RDB = nil
		require.NoError(t, common.InitRedisClient())
		if common.RDB != nil {
			defer common.RDB.Close()
		}
		InitQuotaDataQueue()
		require.Error(t, activateQuotaDataQueue(t.Context()), "configured Redis must not switch to SQL on error")
		params := quotaDataTestEvent()
		require.NoError(t, LogQuotaData(&params))
		assert.False(t, LocalAlertStatisticsReady())
		require.Error(t, SaveQuotaDataCache())
		var count int64
		require.NoError(t, DB.Model(&QuotaDataEventRecord{}).Count(&count).Error)
		assert.Zero(t, count)
	}
}

func TestQuotaDataRedisNoEviction(t *testing.T) {
	q := testQuotaQueue(t, "TEST_REDIS_CAPACITY_URL")
	ctx := t.Context()
	client := q.client
	policy, err := client.ConfigGet(ctx, "maxmemory-policy").Result()
	require.NoError(t, err)
	require.Equal(t, "noeviction", policy[1])
	config, err := client.ConfigGet(ctx, "maxmemory").Result()
	require.NoError(t, err)
	original := fmt.Sprint(config[1])
	t.Cleanup(func() { require.NoError(t, client.ConfigSet(context.Background(), "maxmemory", original).Err()) })
	params := quotaDataTestEvent()
	require.NoError(t, LogQuotaData(&params))
	require.NoError(t, client.ConfigSet(ctx, "maxmemory", "1").Err())
	require.NoError(t, LogQuotaData(&params))
	assert.False(t, LocalAlertStatisticsReady())
	require.NoError(t, client.ConfigSet(ctx, "maxmemory", original).Err())
	require.NoError(t, SaveQuotaDataCache())
	assert.True(t, LocalAlertStatisticsReady())
	var row QuotaData
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 200, row.Quota)
	assert.Equal(t, 2, row.Count)
}

// Run seed and recover against the same disposable SQLite file, restarting
// the AOF-enabled Redis process between runs. No in-process state survives.
func TestQuotaDataRedisRestart(t *testing.T) {
	url, prefix, phase := os.Getenv("TEST_REDIS_RESTART_URL"), os.Getenv("TEST_REDIS_RESTART_KEY"), os.Getenv("TEST_REDIS_RESTART_PHASE")
	if url == "" {
		t.Skip("disposable restart fixture not configured")
	}
	require.True(t, strings.HasPrefix(prefix, "test:quota-data:"))
	path := os.Getenv("TEST_REDIS_RESTART_DB")
	require.NotEmpty(t, path)
	if phase == "seed" {
		_, err := os.Stat(path)
		require.ErrorIs(t, err, os.ErrNotExist)
	} else {
		require.Equal(t, "recover", phase)
		_, err := os.Stat(path)
		require.NoError(t, err)
	}
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	oldDB, oldQueue := DB, quotaQueue
	DB = db
	t.Cleanup(func() {
		DB, quotaQueue = oldDB, oldQueue
		require.NoError(t, sqlDB.Close())
	})
	options, err := redis.ParseURL(url)
	require.NoError(t, err)
	client := redis.NewClient(options)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	q := newQuotaRedisQueue(client, prefix)
	t.Setenv("REDIS_CONN_STRING", url)
	t.Setenv("QUOTA_DATA_REDIS_INGEST_ENABLED", "true")
	require.NoError(t, migrateQuotaDataSchema(db))
	require.NoError(t, db.AutoMigrate(&CliendUserQuota{}))
	ctx := t.Context()
	params := quotaDataTestEvent()
	params.EventID = QuotaDataActionID("restart", prefix)
	p := quotaPartition(params.EventID)
	require.NoError(t, q.initialize(ctx))
	quotaQueue = q
	if phase == "seed" {
		require.NoError(t, LogQuotaData(&params))
		_, target, err := q.freeze(ctx, p, true)
		require.NoError(t, err)
		require.EqualValues(t, 1, target)
		return
	}
	// Recover the pre-crash batch before a retry could conceal its loss.
	require.NoError(t, SaveQuotaDataCache())
	var row QuotaData
	require.NoError(t, db.First(&row).Error)
	require.NoError(t, LogQuotaData(&params))
	require.NoError(t, SaveQuotaDataCache())
	require.NoError(t, db.First(&row).Error)
	assert.Equal(t, 100, row.Quota)
	assert.Equal(t, 1, row.Count)
	var uid CliendUserQuota
	require.NoError(t, db.First(&uid).Error)
	assert.Equal(t, 100, uid.UsedQuota)
	keys := []string{q.key(p) + ":seen:" + params.EventID}
	for i := range quotaPartitions {
		keys = append(keys, q.key(i+1))
	}
	require.NoError(t, client.Del(ctx, keys...).Err())
}

func TestQuotaDataRedisAlertsAndMonthlyBudget(t *testing.T) {
	q := testQuotaQueue(t, "TEST_REDIS_URL")
	if !DB.Migrator().HasTable(&Option{}) {
		require.NoError(t, DB.AutoMigrate(&Option{}))
		t.Cleanup(func() { require.NoError(t, DB.Migrator().DropTable(&Option{})) })
	}
	oldExport, oldAlerts := common.DataExportEnabled, common.AlertingEnabled
	common.DataExportEnabled, common.AlertingEnabled = true, true
	t.Cleanup(func() {
		common.DataExportEnabled, common.AlertingEnabled = oldExport, oldAlerts
		AlertIngress.Discard()
	})
	params := quotaDataTestEvent()
	params.ProjectName, params.PlanId = "", 0
	params.ClientUserId = uuid.NewString()
	params.CreatedAt = common.GetTimestamp()
	used, err := getMonthlyNonProjectQuotaCached(params.ClientUserId, 1000)
	require.NoError(t, err)
	require.Zero(t, used)
	params.EventID = QuotaDataActionID("test", "0")
	require.NoError(t, LogQuotaData(&params))
	adjustment := params
	adjustment.EventID = QuotaDataActionID("test", "1")
	adjustment.IsSettlementAdjustment, adjustment.Quota = true, -30
	require.NoError(t, LogQuotaData(&adjustment))
	p := quotaPartition(params.EventID)
	_, target, err := q.freeze(t.Context(), p, true)
	require.NoError(t, err)
	batch, err := q.read(t.Context(), p, target)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.NoError(t, batch.commit(t.Context()))
	require.NoError(t, SaveQuotaDataCache())
	ready, err := AlertStatisticsReady(t.Context(), params.CreatedAt)
	require.NoError(t, err)
	require.True(t, ready)
	used, err = getMonthlyNonProjectQuotaCached(params.ClientUserId, 1000)
	require.NoError(t, err)
	assert.EqualValues(t, 70, used)
	var facts []AlertObservation
	AlertIngress.Drain(time.Now(), func(fact AlertObservation) { facts = append(facts, fact) })
	require.Len(t, facts, 2)
	for i, input := range []*LogQuotaDataCache{&params, &adjustment} {
		event, err := newQuotaDataEvent(input)
		require.NoError(t, err)
		assert.Equal(t, AlertUsageObservation(event), facts[i])
	}
	common.DataExportEnabled = false
	params.EventID = uuid.NewString()
	require.NoError(t, LogQuotaData(&params))
	require.NoError(t, SaveQuotaDataCache())
	facts = nil
	AlertIngress.Drain(time.Now(), func(fact AlertObservation) { facts = append(facts, fact) })
	require.Len(t, facts, 1)
	assert.Equal(t, params.EventID, facts[0].SourceID)
	var row QuotaData
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 70, row.Quota)
	assert.Equal(t, 1, row.Count)
}

func TestQuotaDataAmbiguousAndRejectedDeliveries(t *testing.T) {
	testQuotaQueue(t, "TEST_REDIS_URL")
	export := common.DataExportEnabled
	common.DataExportEnabled = true
	t.Cleanup(func() { common.DataExportEnabled = export })
	params := quotaDataTestEvent()
	params.EventID = uuid.NewString()
	event, err := newQuotaDataEvent(&params)
	require.NoError(t, err)
	payload, err := common.Marshal(event)
	require.NoError(t, err)
	require.NoError(t, spoolQuotaDataEvent(payload, time.Now().Add(-quotaDataWindow), false))
	require.NoError(t, SaveQuotaDataCache())
	var count int64
	require.NoError(t, DB.Model(&QuotaData{}).Count(&count).Error)
	assert.Zero(t, count, "a stale uncertain submission cannot be automatically billed again")
	params.EventID = uuid.NewString()
	recordSettledQuotaData(&params)
	params.Quota++
	recordSettledQuotaData(&params)
	require.NoError(t, SaveQuotaDataCache())
	var row QuotaData
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 100, row.Quota)
	assert.Equal(t, 1, row.Count)
	files, err := os.ReadDir(quotaDataSpoolDir())
	require.NoError(t, err)
	require.Len(t, files, 2)
	for _, file := range files {
		require.True(t, strings.HasSuffix(file.Name(), ".quarantined"))
	}
	assert.False(t, LocalAlertStatisticsReady())
}

func TestQuotaDataStartupRetry(t *testing.T) {
	resetQuotaDataState(t)
	server := useUserCacheMiniRedis(t)
	t.Setenv("REDIS_CONN_STRING", "redis://"+server.Addr())
	t.Setenv("QUOTA_DATA_REDIS_INGEST_ENABLED", "true")
	dir := t.TempDir()
	t.Setenv("QUOTA_DATA_SPOOL_DIR", dir)
	prev := quotaQueue
	t.Cleanup(func() {
		quotaQueue = prev
		quotaInitializing.Store(false)
		resetQuotaDataState(t)
	})

	// The first updated node may start before the master has installed
	// the checkpoint table. It must not send these events to v1 or SQL.
	require.NoError(t, DB.Migrator().DropTable(&QuotaDataBatchCheckpoint{}))
	t.Cleanup(func() { require.NoError(t, DB.AutoMigrate(&QuotaDataBatchCheckpoint{})) })
	InitQuotaDataQueue()
	require.Error(t, activateQuotaDataQueue(t.Context()))
	params := quotaDataTestEvent()
	params.EventID = uuid.NewString()
	refund := params
	refund.EventID, refund.IsSettlementAdjustment, refund.Quota = uuid.NewString(), true, -30
	for _, p := range []*LogQuotaDataCache{&params, &refund, &params} {
		require.NoError(t, LogQuotaData(p))
	}
	assert.False(t, LocalAlertStatisticsReady())
	require.Error(t, SaveQuotaDataCache())
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 3)
	old := time.Now().Add(-2 * quotaDataWindow)
	for _, f := range files {
		assert.False(t, strings.HasSuffix(f.Name(), ".json"), "v1 would claim this file")
		require.NoError(t, os.Chtimes(filepath.Join(dir, f.Name()), old, old))
	}
	var count int64
	require.NoError(t, DB.Model(&QuotaDataEventRecord{}).Count(&count).Error)
	assert.Zero(t, count)
	require.Empty(t, server.Keys())

	// Simulate a new process over the same volume. The first worker attempt
	// fails, then it must notice the migration without another API restart.
	InitQuotaDataQueue()
	blocked := make(chan struct{})
	var once sync.Once
	const cb = "test:quota_startup_retry"
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register(cb, func(tx *gorm.DB) {
		if tx.Statement.Table == "quota_data_batch_checkpoints" && tx.Error != nil {
			once.Do(func() { close(blocked) })
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove(cb)) })
	ctx, cancel := context.WithCancel(t.Context())
	done := StartQuotaDataWorkers(ctx)
	defer func() { cancel(); <-done }()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not attempt initialization")
	}
	require.NoError(t, migrateQuotaDataSchema(DB))
	require.Eventually(t, LocalAlertStatisticsReady, 6*time.Second, 20*time.Millisecond)
	cancel()
	<-done
	require.NoError(t, SaveQuotaDataCache())
	require.NoError(t, LogQuotaData(&refund))
	require.NoError(t, SaveQuotaDataCache())
	var row QuotaData
	require.NoError(t, DB.First(&row).Error)
	assert.Equal(t, 70, row.Quota)
	assert.Equal(t, 1, row.Count)
	assert.Equal(t, 15, row.TokenUsed)
	var uid CliendUserQuota
	require.NoError(t, DB.First(&uid).Error)
	assert.Equal(t, 70, uid.UsedQuota)
	require.NoError(t, DB.Model(&QuotaDataEventRecord{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestQuotaDataRollingAlertReadiness(t *testing.T) {
	resetQuotaDataState(t)
	server := useUserCacheMiniRedis(t)
	t.Setenv("QUOTA_DATA_SPOOL_DIR", t.TempDir())
	t.Setenv("REDIS_CONN_STRING", "redis://"+server.Addr())
	t.Setenv("QUOTA_DATA_REDIS_INGEST_ENABLED", "true")
	oldExport, prev := common.DataExportEnabled, quotaQueue
	common.DataExportEnabled = true
	t.Cleanup(func() {
		common.DataExportEnabled, quotaQueue = oldExport, prev
		quotaInitializing.Store(false)
		resetQuotaDataState(t)
	})
	if !DB.Migrator().HasTable(&Option{}) {
		require.NoError(t, DB.AutoMigrate(&Option{}))
		t.Cleanup(func() { require.NoError(t, DB.Migrator().DropTable(&Option{})) })
	}
	ctx := t.Context()
	legacy := QuotaDataEventRecord{EventID: uuid.NewString(), State: "quarantined", Source: "quota_data:v1:events", CreatedAt: 3600}
	require.NoError(t, DB.Create(&legacy).Error)
	InitQuotaDataQueue()
	require.NoError(t, activateQuotaDataQueue(ctx))
	ready, err := AlertStatisticsReady(ctx, 3600_000)
	require.NoError(t, err)
	assert.False(t, ready, "the affected window is incomplete")
	ready, err = AlertStatisticsReady(ctx, 7200_000)
	require.NoError(t, err)
	require.True(t, ready, "historical quarantine does not invalidate later windows")
	id, err := common.RDB.XAdd(ctx, &redis.XAddArgs{Stream: legacy.Source, Values: map[string]any{"event": "v1"}}).Result()
	require.NoError(t, err)
	ready, err = AlertStatisticsReady(ctx, 7200_000)
	require.NoError(t, err)
	assert.False(t, ready)
	require.NoError(t, common.RDB.XDel(ctx, legacy.Source, id).Err())
	ready, err = AlertStatisticsReady(ctx, 7200_000)
	require.NoError(t, err)
	assert.True(t, ready)
}

func testUIDConsumptionRefund(t *testing.T) {
	ctx := t.Context()
	resetQuotaDataState(t)
	oldLogs, oldType := LOG_DB, common.LogDatabaseType()
	LOG_DB = DB
	common.SetLogDatabaseType(common.MainDatabaseType())
	initCol()
	t.Cleanup(func() { LOG_DB = oldLogs; common.SetLogDatabaseType(oldType); initCol() })
	models := []any{&Project{}, &ProjectAllocation{}, &Log{}}
	for _, m := range models {
		require.False(t, DB.Migrator().HasTable(m))
	}
	require.NoError(t, DB.AutoMigrate(models...))
	t.Cleanup(func() { require.NoError(t, DB.Migrator().DropTable(models...)) })
	const unit = 500000
	now := common.GetTimestamp()
	month := common.BillingMonthStartUnix(now)
	old := common.BillingMonthStartUnix(month - 1)
	uid := CliendUserQuota{ClientUserId: "100", FixedQuota: 300, UsedQuota: 500 * unit}
	require.NoError(t, DB.Create(&uid).Error)
	project := Project{ProjectName: "A", ActivePlanId: 7}
	require.NoError(t, DB.Create(&project).Error)
	alloc := ProjectAllocation{ClientUserId: "100", ProjectId: project.Id, PlanId: 3, AllocatedQuota: 200, UsedQuota: 200 * unit}
	other := ProjectAllocation{ClientUserId: "100", ProjectId: project.Id, PlanId: 7, AllocatedQuota: 500, UsedQuota: 100}
	foreign := ProjectAllocation{ClientUserId: "200", ProjectId: project.Id, PlanId: 3, AllocatedQuota: 300, UsedQuota: 200 * unit}
	for _, a := range []*ProjectAllocation{&alloc, &other, &foreign} {
		require.NoError(t, DB.Create(a).Error)
	}
	// No consumption logs exist. Only the first day of each month has usage.
	seed := func(ts int64, amount int, project string, plan int) QuotaData {
		event := quotaDataTestEvent()
		event.ClientUserId, event.ProjectName, event.PlanId, event.Quota = "100", project, plan, amount
		row := quotaDataDelta(&event, ts)
		require.NoError(t, DB.Create(row).Error)
		return *row
	}
	personal := seed(month, 300*unit, "", 0)
	proj := seed(month, 200*unit, "A", 3)
	past := seed(old, 200*unit, "", 0)
	ok, err := CheckClientUserNonProjectBudget("100")
	require.NoError(t, err)
	require.False(t, ok)
	req := RefundRequest{UID: "100", CreatedAt: now, AmountUSD: "100", Reason: "private note"}
	for _, invalid := range []int64{-1, 0, now + 86400} {
		bad := req
		bad.CreatedAt = invalid
		_, err := PreviewUIDRefund(ctx, bad, 1)
		assert.ErrorIs(t, err, ErrRefundTime)
	}
	for _, invalid := range []string{"", "0", "-1", "300.01", "0.000001", "NaN", "1e9", "999999999999"} {
		bad := req
		bad.AmountUSD = invalid
		_, err := PreviewUIDRefund(ctx, bad, 1)
		assert.ErrorIs(t, err, ErrRefundAmount)
	}
	bad := req
	bad.AllocationID = foreign.Id
	_, err = PreviewUIDRefund(ctx, bad, 1)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	plan, err := PreviewUIDRefund(ctx, req, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 300*unit, plan.ScopeUsed)
	assert.EqualValues(t, 400*unit, plan.MonthlyUsed-int64(plan.Refund.RefundQuota))
	req.RefundNo = plan.Refund.RefundNo
	_, err = CommitUIDRefund(ctx, req, 2)
	require.ErrorIs(t, err, ErrRefundUnavailable)
	changed := req
	changed.CreatedAt = old + 86400
	_, err = CommitUIDRefund(ctx, changed, 1)
	require.ErrorIs(t, err, ErrRefundUnavailable)
	for i := range 2 {
		receipt, err := CommitUIDRefund(ctx, req, 1)
		require.NoError(t, err)
		assert.Equal(t, i > 0, receipt.Replayed)
		assert.Equal(t, 100*unit, receipt.Total)
	}
	require.NoError(t, DB.AutoMigrate(&UIDConsumptionRefund{}))
	require.NoError(t, DB.First(&uid, uid.Id).Error)
	assert.Equal(t, 400*unit, uid.UsedQuota)
	ok, err = CheckClientUserNonProjectBudget("100")
	require.NoError(t, err)
	assert.True(t, ok)
	var count int64
	require.NoError(t, DB.Model(&UIDConsumptionRefund{}).Count(&count).Error)
	assert.EqualValues(t, 1, count)

	// The requested allocation is historical. Never substitute the active plan.
	req.AllocationID, req.AmountUSD = alloc.Id, "40"
	plan, err = PreviewUIDRefund(ctx, req, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 200*unit, plan.ScopeUsed)
	req.RefundNo = plan.Refund.RefundNo
	require.NoError(t, DB.Model(&alloc).Update("used_quota", 0).Error)
	_, err = CommitUIDRefund(ctx, req, 1)
	require.ErrorIs(t, err, ErrRefundAmount)
	require.NoError(t, DB.Model(&alloc).Update("used_quota", 200*unit).Error)
	// A log insert failure in shared storage must roll back all four writes.
	require.NoError(t, DB.Callback().Create().Before("gorm:create").Register("test:fail_uid_log", func(tx *gorm.DB) {
		if tx.Statement.Table == "logs" {
			tx.AddError(errors.New("failed refund log insert"))
		}
	}))
	_, err = CommitUIDRefund(ctx, req, 1)
	require.Error(t, err)
	require.NoError(t, DB.Callback().Create().Remove("test:fail_uid_log"))
	require.NoError(t, DB.Model(&UIDConsumptionRefund{}).Count(&count).Error)
	assert.EqualValues(t, 1, count)
	require.NoError(t, DB.First(&alloc, alloc.Id).Error)
	assert.Equal(t, 200*unit, alloc.UsedQuota)
	_, err = CommitUIDRefund(ctx, req, 1)
	require.NoError(t, err)
	require.NoError(t, DB.First(&alloc, alloc.Id).Error)
	assert.Equal(t, 160*unit, alloc.UsedQuota)
	require.NoError(t, DB.First(&other, other.Id).Error)
	assert.Equal(t, 100, other.UsedQuota)
	require.NoError(t, DB.First(&foreign, foreign.Id).Error)
	assert.Equal(t, 200*unit, foreign.UsedQuota)
	used, err := GetMonthlyNonProjectQuota("100", month)
	require.NoError(t, err)
	assert.EqualValues(t, 200*unit, used)
	// Backdate to a day without any traffic. Preserve the actual operation time.
	req = RefundRequest{UID: "100", CreatedAt: old + 10*86400 + 7273, AmountUSD: "50", Reason: "past month"}
	plan, err = PreviewUIDRefund(ctx, req, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 200*unit, plan.MonthlyUsed)
	req.RefundNo = plan.Refund.RefundNo
	_, err = CommitUIDRefund(ctx, req, 1)
	require.NoError(t, err)
	var record UIDConsumptionRefund
	require.NoError(t, DB.Where("refund_no = ?", req.RefundNo).Take(&record).Error)
	assert.Equal(t, req.CreatedAt, record.CreatedAt)
	assert.GreaterOrEqual(t, record.OperatedAt, now)
	var log Log
	require.NoError(t, LOG_DB.Where("request_id = ?", record.LogRequestID).Take(&log).Error)
	assert.Equal(t, req.CreatedAt, log.CreatedAt)
	assert.Equal(t, LogTypeRefund, log.Type)
	assert.Equal(t, -50*unit, log.Quota)
	assert.Empty(t, log.UserId)
	assert.NotContains(t, log.Other+log.Content, req.Reason)
	for _, input := range []QuotaData{personal, proj, past} {
		var actual QuotaData
		require.NoError(t, DB.First(&actual, input.Id).Error)
		assert.Equal(t, input, actual)
	}
	// Repeated credits for the same hour accumulate without adding counters.
	req.CreatedAt++
	req.AmountUSD = "10"
	plan, err = PreviewUIDRefund(ctx, req, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 150*unit, plan.ScopeUsed)
	req.RefundNo = plan.Refund.RefundNo
	_, err = CommitUIDRefund(ctx, req, 1)
	require.NoError(t, err)
	var rows []QuotaData
	hour := req.CreatedAt - req.CreatedAt%3600
	require.NoError(t, DB.Where("created_at = ?", hour).Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, QuotaData{Id: rows[0].Id, BucketKey: rows[0].BucketKey, CreatedAt: hour, ClientUserId: "100", ClientScenairo: "UIDRefund", Quota: -60 * unit}, rows[0])
	// A 02:01 credit in Beijing must stay on the chosen day even if the
	// database server uses UTC and the signed amount is the day's only entry.
	day := old + 10*86400
	stats, err := GetQuotaDataStatistics(day, day+86399, "", "100", "", false, true, false, 0, "", nil, 0, 0, []string{"100"}, nil)
	require.NoError(t, err)
	require.Len(t, stats, 1)
	assert.Equal(t, time.Unix(day, 0).In(time.FixedZone("UTC+8", 8*3600)).Format(time.DateOnly), stats[0].Date)
	assert.Equal(t, -60.0, stats[0].TotalQuota)
	assert.Zero(t, stats[0].TotalCount)
	require.NoError(t, DB.First(&uid, uid.Id).Error)
	assert.Equal(t, 360*unit, uid.UsedQuota)

	// Competing operators choose different dates in the same month.
	requests := [2]RefundRequest{req, req}
	for i := range requests {
		requests[i].CreatedAt += int64(i) * 86400
		requests[i].AmountUSD = "100"
		plan, err = PreviewUIDRefund(ctx, requests[i], i+1)
		require.NoError(t, err)
		requests[i].RefundNo = plan.Refund.RefundNo
	}
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() { _, err := CommitUIDRefund(ctx, requests[i], i+1); errs <- err })
	}
	wg.Wait()
	assert.NotEqual(t, <-errs == nil, <-errs == nil)
	req.AmountUSD = "41"
	_, err = PreviewUIDRefund(ctx, req, 1)
	assert.ErrorIs(t, err, ErrRefundAmount)
	if dsn := os.Getenv("TEST_CLICKHOUSE_DSN"); dsn != "" {
		ch, err := gorm.Open(clickhouse.Open(dsn), &gorm.Config{})
		require.NoError(t, err)
		conn, err := ch.DB()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, conn.Close()) })
		require.False(t, ch.Migrator().HasTable(&Log{}))

		t.Cleanup(func() { require.NoError(t, ch.Migrator().DropTable(&Log{})) })
		LOG_DB = ch
		common.SetLogDatabaseType(common.DatabaseTypeClickHouse)
		initCol()
		for range 2 {
			require.NoError(t, migrateClickHouseLogDB())
		}
		req.AmountUSD = "1"
		plan, err = PreviewUIDRefund(ctx, req, 1)
		require.NoError(t, err)
		req.RefundNo = plan.Refund.RefundNo
		// Fail log insertion after a successful accounting transaction.
		require.NoError(t, ch.Callback().Create().Before("gorm:create").Register("test:fail_delivery", func(tx *gorm.DB) {
			tx.AddError(errors.New("log database unavailable"))
		}))
		receipt, err := CommitUIDRefund(ctx, req, 1)
		require.NoError(t, err)
		assert.True(t, receipt.LogPending)
		require.NoError(t, ch.Callback().Create().Remove("test:fail_delivery"))
		require.NoError(t, deliverUIDRefundLogs(ctx, req.RefundNo))
		receipt, err = CommitUIDRefund(ctx, req, 1)
		require.NoError(t, err)
		assert.True(t, receipt.Replayed)
		assert.False(t, receipt.LogPending)
		// Simulate a lost acknowledgement after a successful insert.
		require.NoError(t, DB.Model(&UIDConsumptionRefund{}).Where("refund_no = ?", req.RefundNo).Update("logged_at", 0).Error)
		require.NoError(t, deliverUIDRefundLogs(ctx, req.RefundNo))
		require.NoError(t, ch.Model(&Log{}).Where("quota = ?", -unit).Count(&count).Error)
		assert.EqualValues(t, 1, count)
	}
}
