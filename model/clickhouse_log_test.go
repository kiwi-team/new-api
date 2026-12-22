package model

import (
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/clickhouse"
	"gorm.io/gorm"
)

func TestIsClickHouseDSN(t *testing.T) {
	cases := []struct {
		dsn  string
		want bool
	}{
		{"clickhouse://default:pass@localhost:9000/logs", true},
		{"tcp://localhost:9000/logs", true},
		{"http://localhost:8123/logs", true},
		{"https://localhost:8443/logs", true},
		{"postgres://root:pass@localhost:5432/db", false},
		{"postgresql://root:pass@localhost:5432/db", false},
		{"root:pass@tcp(localhost:3306)/db", false},
		{"local", false},
		{"", false},
	}
	for _, c := range cases {
		assert.Equalf(t, c.want, isClickHouseDSN(c.dsn), "dsn=%q", c.dsn)
	}
}

func TestNormalizeClickHouseDSN(t *testing.T) {
	// https without secure gets secure=true appended
	normalized := normalizeClickHouseDSN("https://default:pass@localhost:8443/logs")
	assert.Contains(t, normalized, "secure=true")
	assert.True(t, strings.HasPrefix(normalized, "https://"))

	// https that already specifies secure is left untouched
	assert.Equal(t,
		"https://localhost:8443/logs?secure=false",
		normalizeClickHouseDSN("https://localhost:8443/logs?secure=false"),
	)

	// non-https schemes are returned verbatim
	assert.Equal(t, "clickhouse://localhost:9000/logs", normalizeClickHouseDSN("clickhouse://localhost:9000/logs"))
	assert.Equal(t, "tcp://localhost:9000/logs", normalizeClickHouseDSN("tcp://localhost:9000/logs"))
}

func TestChooseDBRejectsClickHouseForMainDatabase(t *testing.T) {
	original, had := os.LookupEnv("SQL_DSN")
	t.Cleanup(func() {
		if had {
			require.NoError(t, os.Setenv("SQL_DSN", original))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
	require.NoError(t, os.Setenv("SQL_DSN", "clickhouse://default:pass@localhost:9000/logs"))

	db, dbType, err := chooseDB("SQL_DSN", false)
	require.Error(t, err)
	assert.Nil(t, db)
	assert.Equal(t, common.DatabaseType(""), dbType)
	assert.Contains(t, err.Error(), "does not support ClickHouse")
}

func TestClickHouseLogTTLExpression(t *testing.T) {
	assert.Equal(t, "", clickHouseLogTTLExpression(0))
	assert.Equal(t, "", clickHouseLogTTLExpression(-5))
	assert.Equal(t, "toDateTime(created_at) + INTERVAL 30 DAY DELETE", clickHouseLogTTLExpression(30))
}

func TestClickHouseLogTTLClause(t *testing.T) {
	assert.Equal(t, "", clickHouseLogTTLClause(0))
	assert.Equal(t, "\nTTL toDateTime(created_at) + INTERVAL 7 DAY DELETE", clickHouseLogTTLClause(7))
}

func TestClickHouseLogCreateTableSQL(t *testing.T) {
	withoutTTL := clickHouseLogCreateTableSQL(0)
	assert.Contains(t, withoutTTL, "CREATE TABLE IF NOT EXISTS logs")
	assert.Contains(t, withoutTTL, "ENGINE = MergeTree()")
	assert.Contains(t, withoutTTL, "PARTITION BY toYYYYMM(toDateTime(created_at))")
	assert.Contains(t, withoutTTL, "race_result String DEFAULT ''")
	assert.Contains(t, withoutTTL, "ORDER BY (created_at, request_id)")
	assert.NotContains(t, withoutTTL, "TTL ")

	withTTL := clickHouseLogCreateTableSQL(30)
	assert.Contains(t, withTTL, "ORDER BY (created_at, request_id)")
	assert.Contains(t, withTTL, "TTL toDateTime(created_at) + INTERVAL 30 DAY DELETE")
}

func TestClickHouseCreateTableHasTTL(t *testing.T) {
	assert.True(t, clickHouseCreateTableHasTTL("CREATE TABLE logs (...)\nTTL toDateTime(created_at) + INTERVAL 30 DAY DELETE"))
	assert.True(t, clickHouseCreateTableHasTTL("CREATE TABLE logs (...) TTL toDateTime(created_at)"))
	assert.False(t, clickHouseCreateTableHasTTL("CREATE TABLE logs (...)\nORDER BY (created_at, request_id)"))
}

func TestClickHouseLogOrder(t *testing.T) {
	assert.Equal(t, "created_at desc, request_id desc", clickHouseLogOrder(""))
	assert.Equal(t, "logs.created_at desc, logs.request_id desc", clickHouseLogOrder("logs."))
}

func TestBuildLogLikeConditionUsesStandardEscape(t *testing.T) {
	originalLogDatabaseType := common.LogDatabaseType()
	t.Cleanup(func() {
		common.SetLogDatabaseType(originalLogDatabaseType)
	})
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)

	condition, pattern, err := buildLogLikeCondition("logs.model_name", "gpt_4%")

	require.NoError(t, err)
	assert.Equal(t, "logs.model_name LIKE ? ESCAPE '!'", condition)
	assert.Equal(t, "gpt!_4%", pattern)
}

func TestBuildLogLikeConditionUsesClickHouseEscaping(t *testing.T) {
	originalLogDatabaseType := common.LogDatabaseType()
	t.Cleanup(func() {
		common.SetLogDatabaseType(originalLogDatabaseType)
	})
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)

	condition, pattern, err := buildLogLikeCondition("logs.model_name", `gpt_4\mini%`)

	require.NoError(t, err)
	assert.Equal(t, "logs.model_name LIKE ?", condition)
	assert.Equal(t, `gpt\_4\\mini%`, pattern)
}

func TestEnsureLogRequestId(t *testing.T) {
	empty := &Log{}
	ensureLogRequestId(empty)
	assert.NotEmpty(t, empty.RequestId, "empty request id should be backfilled")

	existing := &Log{RequestId: "fixed-request-id"}
	ensureLogRequestId(existing)
	assert.Equal(t, "fixed-request-id", existing.RequestId, "existing request id must be preserved")

	assert.NotPanics(t, func() { ensureLogRequestId(nil) })
}

func TestAssignDisplayLogIds(t *testing.T) {
	logs := []*Log{{}, {}, {}}

	assignDisplayLogIds(logs, 0)
	assert.Equal(t, []int{1, 2, 3}, []int{logs[0].Id, logs[1].Id, logs[2].Id})

	assignDisplayLogIds(logs, 20)
	assert.Equal(t, []int{21, 22, 23}, []int{logs[0].Id, logs[1].Id, logs[2].Id})

	assert.NotPanics(t, func() { assignDisplayLogIds(nil, 0) })
}

// ClickHouse deployments already need an operational error_logs table. Verify
// the additive migration on that table without changing its existing engine.
func TestClickHouseErrorTimingMigration(t *testing.T) {
	dsn := os.Getenv("TEST_CLICKHOUSE_DSN")
	if dsn == "" {
		t.Skip("TEST_CLICKHOUSE_DSN not configured")
	}
	db, err := gorm.Open(clickhouse.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	connection, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	require.False(t, db.Migrator().HasTable(&ErrorLog{}), "use an empty disposable database")
	require.False(t, db.Migrator().HasTable(&Log{}), "use an empty disposable database")
	previous := LOG_DB
	LOG_DB = db
	t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(&ErrorLog{}, &Log{})); LOG_DB = previous })
	var version string
	require.NoError(t, db.Raw("SELECT version()").Scan(&version).Error)
	t.Logf("ClickHouse version: %s", version)
	require.NoError(t, db.Set("gorm:table_options", "ENGINE = MergeTree() ORDER BY id").AutoMigrate(&ErrorLog{}))
	require.NoError(t, db.Exec("ALTER TABLE error_logs DROP COLUMN timing").Error)
	require.NoError(t, db.Exec("ALTER TABLE error_logs DROP COLUMN upstream_request_id").Error)
	for _, field := range []string{"message_id", "upstream_message_id"} {
		require.NoError(t, db.Exec("ALTER TABLE error_logs DROP INDEX IF EXISTS idx_error_logs_"+field).Error)
		require.NoError(t, db.Exec("ALTER TABLE error_logs DROP COLUMN "+field).Error)
	}
	require.NoError(t, db.Exec("ALTER TABLE error_logs DROP COLUMN request_path").Error)
	require.NoError(t, db.Exec("ALTER TABLE error_logs DROP COLUMN request_body_size").Error)
	require.NoError(t, db.Model(&ErrorLog{}).Create(map[string]any{"id": 1, "request_id": "legacy", "message": "legacy error"}).Error)
	for range 2 {
		require.NoError(t, migrateClickHouseLogDB())
	}
	var legacy ErrorLog
	require.NoError(t, db.Where("id = ?", 1).First(&legacy).Error)
	assert.Nil(t, legacy.Timing)
	assert.Equal(t, "legacy error", legacy.Message)
	assert.Empty(t, legacy.UpstreamRequestId)
	assert.Empty(t, legacy.MessageId)
	assert.Empty(t, legacy.UpstreamMessageId)
	for _, table := range []string{"logs", "error_logs"} {
		for _, column := range []string{"message_id", "upstream_message_id"} {
			var count int
			require.NoError(t, db.Raw("SELECT count() FROM system.data_skipping_indices WHERE database = currentDatabase() AND table = ? AND name = ? AND type = 'bloom_filter'", table, "idx_"+table+"_"+column).Scan(&count).Error)
			assert.Equal(t, 1, count, "%s.%s", table, column)
		}
	}
	assert.Empty(t, legacy.RequestPath)
	assert.Nil(t, legacy.RequestBodySize)
	row := ErrorLog{
		Id: 2, RequestId: "timed", RequestPath: "/v1/messages",
		RequestBodySize: new(int64(4096)), UpstreamRequestId: "clickhouse-upstream-id",
		MessageId: "chat-clickhouse", UpstreamMessageId: "msg-clickhouse",
		Timing: common.GetPointer(LogJSON(`{"schema_version":1,"phase":"error_log"}`)),
	}
	require.NoError(t, db.Create(&row).Error)
	text, err := GetErrorLogTiming(2)
	require.NoError(t, err)
	assert.JSONEq(t, string(*row.Timing), text)
	var stored ErrorLog
	require.NoError(t, db.Where("id = ?", 2).First(&stored).Error)
	assert.Equal(t, "clickhouse-upstream-id", stored.UpstreamRequestId)
	assert.Equal(t, row.MessageId, stored.MessageId)
	assert.Equal(t, row.UpstreamMessageId, stored.UpstreamMessageId)
	assert.Equal(t, "/v1/messages", stored.RequestPath)
	assert.Equal(t, row.RequestBodySize, stored.RequestBodySize)
}
