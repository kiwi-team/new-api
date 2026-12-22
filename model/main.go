package model

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"

	"github.com/glebarez/sqlite"

	"gorm.io/driver/clickhouse"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var commonGroupCol string
var commonKeyCol string
var commonTrueVal string
var commonFalseVal string

var logKeyCol string
var logGroupCol string

// jsonScanBytes 归一化 json 列的驱动返回值:不同驱动/协议模式下同一列可能
// 以 []byte 或 string 返回,静默丢弃 string 会导致字段被清零而不报错。
func jsonScanBytes(value any) []byte {
	switch v := value.(type) {
	case []byte:
		return v
	case string:
		return []byte(v)
	default:
		return nil
	}
}

func initCol() {
	// init common column names
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		commonGroupCol = `"group"`
		commonKeyCol = `"key"`
		commonTrueVal = "true"
		commonFalseVal = "false"
	} else {
		commonGroupCol = "`group`"
		commonKeyCol = "`key`"
		commonTrueVal = "1"
		commonFalseVal = "0"
	}
	switch common.LogDatabaseType() {
	case common.DatabaseTypePostgreSQL:
		logGroupCol = `"group"`
		logKeyCol = `"key"`
	default:
		logGroupCol = "`group`"
		logKeyCol = "`key`"
	}
}

var DB *gorm.DB

var LOG_DB *gorm.DB

func createRootAccountIfNeed() error {
	var user User
	//if user.Status != common.UserStatusEnabled {
	if err := DB.First(&user).Error; err != nil {
		common.SysLog(common.LogText("no user exists, create a root user for you: username is root, password is 123456"))
		hashedPassword, err := common.Password2Hash("123456")
		if err != nil {
			return err
		}
		rootUser := User{
			Username:    "root",
			Password:    hashedPassword,
			Role:        common.RoleRootUser,
			Status:      common.UserStatusEnabled,
			DisplayName: "Root User",
			AccessToken: nil,
			Quota:       100000000,
		}
		DB.Create(&rootUser)
	}
	return nil
}

func CheckSetup() {
	setup := GetSetup()
	if setup == nil {
		// No setup record exists, check if we have a root user
		if RootUserExists() {
			common.SysLog(common.LogText("system is not initialized, but root user exists"))
			// Create setup record
			newSetup := Setup{
				Version:       common.Version,
				InitializedAt: time.Now().Unix(),
			}
			err := DB.Create(&newSetup).Error
			if err != nil {
				common.SysLog(common.LogText("failed to create setup record: %s", err.Error()))
			}
			constant.Setup = true
		} else {
			common.SysLog(common.LogText("system is not initialized and no root user exists"))
			constant.Setup = false
		}
	} else {
		// Setup record exists, system is initialized
		common.SysLog(common.LogText("system is already initialized at: %s", time.Unix(setup.InitializedAt, 0).String()))
		constant.Setup = true
	}
}

//	func chooseDB(envName string, isLog bool) (*gorm.DB, error) {
//		defer func() {
//			initCol()
//		}()
//		dsn := os.Getenv(envName)
//		if dsn != "" {
//			if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
//				// Use PostgreSQL
//				common.SysLog("using PostgreSQL as database")
//				if !isLog {
//					common.UsingMainDatabase(common.DatabaseTypePostgreSQL) = true
//				} else {
//					common.LogSqlType = common.DatabaseTypePostgreSQL
//				}
//				// === 2️⃣ 创建 GORM Logger（只打印错误，不打印慢SQL）===
//				// === 1️⃣ 单独创建一个 GORM 日志文件 ===
//				gormLogFile, err := os.OpenFile("./logs/gorm-error.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
//				if err != nil {
//					panic("failed to open gorm log file: " + err.Error())
//				}
//				gormLogger := logger.New(
//					log.New(gormLogFile, "\r\n", log.LstdFlags), // 日志输出位置
//					logger.Config{
//						//SlowThreshold:             time.Second, // 慢SQL阈值（无效，因为 LogLevel=Error）
//						LogLevel:                  logger.Error, // ✅ 只打印错误日志
//						IgnoreRecordNotFoundError: true,         // 忽略 RecordNotFound 错误
//						Colorful:                  false,
//					},
//				)
//				return gorm.Open(postgres.New(postgres.Config{
func isClickHouseDSN(dsn string) bool {
	return strings.HasPrefix(dsn, "clickhouse://") ||
		strings.HasPrefix(dsn, "tcp://") ||
		strings.HasPrefix(dsn, "http://") ||
		strings.HasPrefix(dsn, "https://")
}

func normalizeClickHouseDSN(dsn string) string {
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Scheme != "https" {
		return dsn
	}
	query := parsed.Query()
	if _, ok := query["secure"]; !ok {
		query.Set("secure", "true")
		parsed.RawQuery = query.Encode()
	}
	return parsed.String()
}

func chooseDB(envName string, isLog bool) (*gorm.DB, common.DatabaseType, error) {
	dsn := os.Getenv(envName)
	if dsn != "" {
		if isClickHouseDSN(dsn) {
			if !isLog {
				return nil, "", fmt.Errorf("%s does not support ClickHouse; use SQLite, MySQL, or PostgreSQL for the primary database and LOG_SQL_DSN for ClickHouse logs", envName)
			}
			common.SysLog(common.LogText("using ClickHouse as log database"))
			dialect := clickHouseDialector{&clickhouse.Dialector{Config: &clickhouse.Config{DSN: normalizeClickHouseDSN(dsn)}}}
			db, err := openDatabase(dialect, false)
			return db, common.DatabaseTypeClickHouse, err
		}
		if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
			// Use PostgreSQL
			common.SysLog(common.LogText("using PostgreSQL as database"))
			// 同时关闭 pgx 隐式与 GORM 显式预处理语句:命名 prepared statement 与
			// 事务池代理(PgBouncer/Neon/Supabase)不兼容,会触发 FATAL 08P01/42P05。
			db, err := openDatabase(postgresMigrationDialector{postgres.Dialector{Config: &postgres.Config{
				DSN:                  dsn,
				PreferSimpleProtocol: true,
			}}}, false)
			return db, common.DatabaseTypePostgreSQL, err
		}
		if isLog && (strings.HasPrefix(dsn, "file:") || strings.HasPrefix(dsn, "sqlite://")) {
			db, err := openDatabase(sqliteDialector{sqlite.Dialector{DSN: strings.TrimPrefix(dsn, "sqlite://")}}, true)
			return db, common.DatabaseTypeSQLite, err
		}
		if strings.HasPrefix(dsn, "local") {
			common.SysLog(common.LogText("SQL_DSN not set, using SQLite as database"))
			db, err := openDatabase(sqliteDialector{sqlite.Dialector{DSN: common.SQLitePath}}, true)
			return db, common.DatabaseTypeSQLite, err
		}
		// Use MySQL
		common.SysLog(common.LogText("using MySQL as database"))
		// check parseTime
		if !strings.Contains(dsn, "parseTime") {
			if strings.Contains(dsn, "?") {
				dsn += "&parseTime=true"
			} else {
				dsn += "?parseTime=true"
			}
		}
		db, err := openDatabase(mysqlMigrationDialector{mysql.Dialector{Config: &mysql.Config{DSN: dsn}}}, true)
		return db, common.DatabaseTypeMySQL, err
	}
	// Use SQLite
	common.SysLog(common.LogText("SQL_DSN not set, using SQLite as database"))
	db, err := openDatabase(sqliteDialector{sqlite.Dialector{DSN: common.SQLitePath}}, true)
	return db, common.DatabaseTypeSQLite, err
}

func InitDB() (err error) {
	db, dbType, err := chooseDB("SQL_DSN", false)
	if err == nil {
		common.SetMainDatabaseType(dbType)
		if os.Getenv("LOG_SQL_DSN") == "" {
			common.SetLogDatabaseType(dbType)
		}
		initCol()
		if common.DebugEnabled {
			db = db.Debug()
		}
		DB = db
		defer func() {
			if err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := EnsureAlertSchema(ctx); err != nil {
				common.SysError(common.LogText("alert database initialization deferred: %s", err.Error()))
			}
		}()
		// MySQL charset/collation startup check: ensure Chinese-capable charset
		if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
			if err := checkMySQLChineseSupport(DB); err != nil {
				panic(err)
			}
		}
		if err := ensureUserQuotaColumns(DB, common.MainDatabaseType()); err != nil {
			return err
		}
		sqlDB, err := DB.DB()
		if err != nil {
			return err
		}
		sqlDB.SetMaxIdleConns(common.GetEnvOrDefault("SQL_MAX_IDLE_CONNS", 100))
		sqlDB.SetMaxOpenConns(common.GetEnvOrDefault("SQL_MAX_OPEN_CONNS", 1000))
		sqlDB.SetConnMaxLifetime(time.Second * time.Duration(common.GetEnvOrDefault("SQL_MAX_LIFETIME", 60)))

		if !common.IsMasterNode {
			// Only the master node migrates. A node that cannot read the deadline
			// keeps rejecting legacy access tokens instead of refusing to start.
			if err := EnsureLegacyAccessTokenRetireAt(common.GetTimestamp()); err != nil {
				common.SysError(common.LogText("initialize legacy access token deadline: %s", err.Error()))
			}
			return nil
		}
		if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
			//_, _ = sqlDB.Exec("ALTER TABLE channels MODIFY model_mapping TEXT;") // TODO: delete this line when most users have upgraded
		}
		common.SysLog(common.LogText("database migration started"))
		err = migrateDB()
		return err
	} else {
		common.FatalLog(err)
	}
	return err
}

func InitLogDB() (err error) {
	if os.Getenv("LOG_SQL_DSN") == "" {
		LOG_DB = DB
		common.SetLogDatabaseType(common.MainDatabaseType())
		initCol()
		if common.IsMasterNode {
			return MigrateAuditLogs()
		}
		return
	}
	db, dbType, err := chooseDB("LOG_SQL_DSN", true)
	if err == nil {
		common.SetLogDatabaseType(dbType)
		initCol()
		if common.DebugEnabled {
			db = db.Debug()
		}
		LOG_DB = db
		// If log DB is MySQL, also ensure Chinese-capable charset
		if common.UsingLogDatabase(common.DatabaseTypeMySQL) {
			if err := checkMySQLChineseSupport(LOG_DB); err != nil {
				panic(err)
			}
		}
		sqlDB, err := LOG_DB.DB()
		if err != nil {
			return err
		}
		sqlDB.SetMaxIdleConns(common.GetEnvOrDefault("SQL_MAX_IDLE_CONNS", 100))
		sqlDB.SetMaxOpenConns(common.GetEnvOrDefault("SQL_MAX_OPEN_CONNS", 1000))
		sqlDB.SetConnMaxLifetime(time.Second * time.Duration(common.GetEnvOrDefault("SQL_MAX_LIFETIME", 60)))

		if !common.IsMasterNode {
			return nil
		}
		common.SysLog(common.LogText("database migration started"))
		err = migrateLOGDB()
		return err
	} else {
		common.FatalLog(err)
	}
	return err
}

var userQuotaColumns = []string{"quota", "used_quota", "aff_quota", "aff_history"}

// ensureUserQuotaColumns rejects a legacy 32-bit wallet schema before any
// migrations run. The 64-bit-only build intentionally does not auto-upgrade
// an existing wallet; operators must migrate it explicitly before starting.
func ensureUserQuotaColumns(db *gorm.DB, dbType common.DatabaseType) error {
	if common.GetEnvOrDefaultBool("SKIP_64BIT_QUOTA_SCHEMA_CHECK", false) {
		common.SysLog(common.LogText("SKIP_64BIT_QUOTA_SCHEMA_CHECK=true; skipping user quota schema check"))
		return nil
	}
	if db == nil || dbType == common.DatabaseTypeSQLite {
		return nil
	}
	if !db.Migrator().HasTable(&User{}) {
		return nil
	}
	columnTypes, err := db.Migrator().ColumnTypes(&User{})
	if err != nil {
		return fmt.Errorf("failed to inspect users schema: %w", err)
	}
	for _, expected := range userQuotaColumns {
		for _, actual := range columnTypes {
			if !strings.EqualFold(actual.Name(), expected) {
				continue
			}
			dataType := actual.DatabaseTypeName()
			if !is64BitIntegerType(dbType, dataType) {
				return fmt.Errorf("users.%s uses %s; 32-bit is not supported", expected, dataType)
			}
		}
	}
	return nil
}

func is64BitIntegerType(dbType common.DatabaseType, dataType string) bool {
	normalized := strings.ToLower(strings.TrimSpace(dataType))
	switch dbType {
	case common.DatabaseTypeMySQL:
		return normalized == "bigint" || normalized == "unsigned bigint" || normalized == "bigint unsigned"
	case common.DatabaseTypePostgreSQL:
		return normalized == "bigint" || normalized == "int8"
	default:
		return false
	}
}

func migrateQuotaDataSchema(db *gorm.DB) error {
	if err := migrateQuotaDataBuckets(db); err != nil {
		return err
	}
	if !quotaRedisConfigured() {
		if err := db.AutoMigrate(&QuotaDataEventRecord{}); err != nil {
			return err
		}
	}
	return db.AutoMigrate(&QuotaData{}, &QuotaDataBatchCheckpoint{})
}

func migrateDB() error {
	if err := migrateTokenKeyUniqueness(DB); err != nil {
		return err
	}
	if err := migratePrefillGroupUniqueness(DB); err != nil {
		return err
	}
	// Migrate price_amount column from float/double to decimal for existing tables
	migrateSubscriptionPlanPriceAmount()
	// Migrate model_limits column from varchar to text for existing tables
	if err := migrateTokenModelLimitsToText(); err != nil {
		return err
	}
	if err := migrateOptionPrimaryKey(DB); err != nil {
		common.SysError(common.LogText("failed to migrate options primary key: %s", err.Error()))
	}

	err := DB.AutoMigrate(
		&Channel{},
		&Token{},
		&User{},
		&UserSession{},
		&AuthFlow{},
		&ExternalIdentityClaim{},
		&PasskeyCredential{},
		&Option{},
		&LoginEncryptionKey{},
		&Redemption{},
		&Ability{},
		&Log{},
		&Midjourney{},
		&TopUp{},
		&RateLimitBucket{},
		&UsageAdjustment{},
		&UIDConsumptionRefund{},
		&Task{},
		&TaskPlugin{},
		&HappyOysterWorld{},
		&HappyOysterTicket{},
		&HappyOysterTravel{},
		&HappyOysterClientToken{},
		&HappyOysterInstruction{},
		&Model{},
		&Vendor{},
		&PrefillGroup{},
		&Setup{},
		&ErrorLog{},
		&AiSearchLog{},
		&TwoFA{},
		&TwoFABackupCode{},
		&DeletedData{},
		&Checkin{},
		&CliendUserQuota{},
		&CliendUserQuotaLog{},
		&ModelRouteConfig{},
		// Debug module tables
		&DebugRequestTemplate{},
		&DebugTestSuite{},
		&DebugConfiguration{},
		&DebugRequestLog{},
		// Sync module tables
		&SyncEnvironment{},
		&PricingPublication{}, &PricingDelivery{}, &PricingReceipt{},
		&SyncLog{},
		&SubscriptionOrder{},
		&UserSubscription{},
		&SubscriptionPreConsumeRecord{},
		&CustomOAuthProvider{},
		&UserOAuthBinding{},
		// Project budget management tables
		&Project{},
		&ProjectAllocationPlan{},
		&ProjectAllocation{},
		&PerfMetric{},
		&SystemInstance{},
		&SystemTask{},
		&SystemTaskLock{},
		&CasbinRule{},
		&AuthzRole{},
		&UserAccessToken{},
	)
	if err != nil {
		return err
	}
	if err := MigrateStorageOption(DB); err != nil {
		return err
	}
	if err := MigrateHappyOysterModels(DB); err != nil {
		return err
	}
	if err := createProjectAllocationUniqueIndex(); err != nil {
		common.SysLog("Warning: failed to create project allocation unique index: " + err.Error())
	}
	// A statistics schema error must not abort the primary database startup.
	// Keep the usual synchronous migration for fresh installations. Only the
	// master retries DDL, and no queue can accept events until it succeeds.
	quotaCtx, cancelQuota := context.WithTimeout(context.Background(), 10*time.Second)
	quotaErr := migrateQuotaDataSchema(DB.WithContext(quotaCtx))
	quotaSchemaRetry = quotaErr != nil
	if quotaErr != nil {
		common.SysError(common.LogText("Quota data migration deferred: %v", quotaErr))
	} else if err := createQuotaDataClientUserCreatedAtIndex(DB.WithContext(quotaCtx)); err != nil {
		common.SysError(common.LogText("Failed to create quota data client user index: %v", err))
	}
	cancelQuota()
	if err := InitializeUserAuthVersions(); err != nil {
		return err
	}
	if err := EnsureLegacyAccessTokenRetireAt(common.GetTimestamp()); err != nil {
		return fmt.Errorf("initialize legacy access token deadline: %w", err)
	}
	if err := InitializeExternalIdentityClaims(); err != nil {
		return err
	}
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		if err := ensureSubscriptionPlanTableSQLite(); err != nil {
			return err
		}
	} else {
		if err := DB.AutoMigrate(&SubscriptionPlan{}); err != nil {
			return err
		}
	}
	return nil
}

func migrateLOGDB() error {
	if err := MigrateAuditLogs(); err != nil {
		return err
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return migrateClickHouseLogDB()
	}
	return LOG_DB.AutoMigrate(&Log{},
		&ErrorLog{},
		&AiSearchLog{})
}

func migrateClickHouseLogDB() error {
	hasErrorLogs := LOG_DB.Migrator().HasTable(&ErrorLog{})
	if hasErrorLogs {
		for _, column := range []string{
			"timing Nullable(String)",
			"upstream_request_id String DEFAULT ''",
			"request_path String DEFAULT ''",
			"request_body_size Nullable(Int64)",
		} {
			if err := LOG_DB.Exec("ALTER TABLE error_logs ADD COLUMN IF NOT EXISTS " + column).Error; err != nil {
				return err
			}
		}
	}
	ttlDays := clickHouseLogTTLDays()
	if err := LOG_DB.Exec(clickHouseLogCreateTableSQL(ttlDays)).Error; err != nil {
		return err
	}
	// A separately configured log store must retain the same diagnostic fields
	// as SQLite/MySQL/PostgreSQL, including when upgrading an existing table.
	for _, column := range []string{
		"race_result String DEFAULT ''",
		"first_token_ms Int64 DEFAULT 0",
		"request_body_size Nullable(Int64)",
		"request String DEFAULT ''",
		"response String DEFAULT ''",
		"client_user_id String DEFAULT ''",
		"client_scenairo String DEFAULT ''",
		"session_id String DEFAULT ''",
		"project_name String DEFAULT ''",
		"plan_id Int64 DEFAULT 0",
		"usage String DEFAULT ''",
		"extra Nullable(String)",
		"header Nullable(String)",
	} {
		if err := LOG_DB.Exec("ALTER TABLE logs ADD COLUMN IF NOT EXISTS " + column).Error; err != nil {
			return err
		}
	}
	tables := []string{"logs"}
	if hasErrorLogs {
		tables = append(tables, "error_logs")
	}
	for _, table := range tables {
		for _, column := range []string{"message_id", "upstream_message_id"} {
			if err := LOG_DB.Exec("ALTER TABLE " + table + " ADD COLUMN IF NOT EXISTS " + column + " String DEFAULT ''").Error; err != nil {
				return err
			}
			if err := LOG_DB.Exec("ALTER TABLE " + table + " ADD INDEX IF NOT EXISTS idx_" + table + "_" + column + " " + column + " TYPE bloom_filter GRANULARITY 1").Error; err != nil {
				return err
			}
		}
	}
	return syncClickHouseLogTTL(ttlDays)
}

func clickHouseLogTTLDays() int {
	ttlDays := common.GetEnvOrDefault("LOG_SQL_CLICKHOUSE_TTL_DAYS", 0)
	if ttlDays < 0 {
		return 0
	}
	return ttlDays
}

func clickHouseLogTTLExpression(ttlDays int) string {
	if ttlDays <= 0 {
		return ""
	}
	return fmt.Sprintf("toDateTime(created_at) + INTERVAL %d DAY DELETE", ttlDays)
}

func clickHouseLogTTLClause(ttlDays int) string {
	expression := clickHouseLogTTLExpression(ttlDays)
	if expression == "" {
		return ""
	}
	return "\nTTL " + expression
}

func clickHouseLogCreateTableSQL(ttlDays int) string {
	return fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS logs (
	id Int64 DEFAULT 0,
	user_id Int32 DEFAULT 0,
	created_at Int64 DEFAULT 0,
	type Int32 DEFAULT 0,
	content String DEFAULT '',
	username String DEFAULT '',
	token_name String DEFAULT '',
	model_name String DEFAULT '',
	quota Int32 DEFAULT 0,
	prompt_tokens Int32 DEFAULT 0,
	completion_tokens Int32 DEFAULT 0,
	use_time Int32 DEFAULT 0,
	is_stream UInt8 DEFAULT 0,
	channel_id Int32 DEFAULT 0,
	token_id Int32 DEFAULT 0,
	`+"`group`"+` String DEFAULT '',
	ip String DEFAULT '',
	request_id String DEFAULT '',
	race_result String DEFAULT '',
	upstream_request_id String DEFAULT '',
	other String DEFAULT ''
)
ENGINE = MergeTree()
PARTITION BY toYYYYMM(toDateTime(created_at))
ORDER BY (created_at, request_id)%s`, clickHouseLogTTLClause(ttlDays))
}

func syncClickHouseLogTTL(ttlDays int) error {
	expression := clickHouseLogTTLExpression(ttlDays)
	if expression != "" {
		return LOG_DB.Exec("ALTER TABLE logs MODIFY TTL " + expression).Error
	}

	hasTTL, err := clickHouseLogTableHasTTL()
	if err != nil {
		return err
	}
	if !hasTTL {
		return nil
	}
	return LOG_DB.Exec("ALTER TABLE logs REMOVE TTL").Error
}

func clickHouseLogTableHasTTL() (bool, error) {
	var createTableSQL string
	if err := LOG_DB.Raw("SHOW CREATE TABLE logs").Scan(&createTableSQL).Error; err != nil {
		return false, err
	}
	return clickHouseCreateTableHasTTL(createTableSQL), nil
}

func clickHouseCreateTableHasTTL(createTableSQL string) bool {
	upperSQL := strings.ToUpper(createTableSQL)
	return strings.Contains(upperSQL, "\nTTL ") || strings.Contains(upperSQL, " TTL ")
}

type sqliteColumnDef struct {
	Name string
	DDL  string
}

func ensureSubscriptionPlanTableSQLite() error {
	if !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return nil
	}
	tableName := "subscription_plans"
	if !DB.Migrator().HasTable(tableName) {
		createSQL := `CREATE TABLE ` + "`" + tableName + "`" + ` (
` + "`id`" + ` integer,
` + "`title`" + ` varchar(128) NOT NULL,
` + "`subtitle`" + ` varchar(255) DEFAULT '',
` + "`price_amount`" + ` decimal(10,6) NOT NULL,
` + "`currency`" + ` varchar(8) NOT NULL DEFAULT 'USD',
` + "`duration_unit`" + ` varchar(16) NOT NULL DEFAULT 'month',
` + "`duration_value`" + ` integer NOT NULL DEFAULT 1,
` + "`custom_seconds`" + ` bigint NOT NULL DEFAULT 0,
` + "`enabled`" + ` numeric DEFAULT 1,
` + "`sort_order`" + ` integer DEFAULT 0,
` + "`allow_balance_pay`" + ` numeric DEFAULT 1,
` + "`allow_wallet_overflow`" + ` numeric DEFAULT 1,
` + "`stripe_price_id`" + ` varchar(128) DEFAULT '',
` + "`creem_product_id`" + ` varchar(128) DEFAULT '',
` + "`waffo_pancake_product_id`" + ` varchar(128) DEFAULT '',
` + "`max_purchase_per_user`" + ` integer DEFAULT 0,
` + "`upgrade_group`" + ` varchar(64) DEFAULT '',
` + "`downgrade_group`" + ` varchar(64) DEFAULT '',
` + "`total_amount`" + ` bigint NOT NULL DEFAULT 0,
` + "`quota_reset_period`" + ` varchar(16) DEFAULT 'never',
` + "`quota_reset_custom_seconds`" + ` bigint DEFAULT 0,
` + "`created_at`" + ` bigint,
` + "`updated_at`" + ` bigint,
PRIMARY KEY (` + "`id`" + `)
)`
		return DB.Exec(createSQL).Error
	}
	var cols []struct {
		Name string `gorm:"column:name"`
	}
	if err := DB.Raw("PRAGMA table_info(`" + tableName + "`)").Scan(&cols).Error; err != nil {
		return err
	}
	existing := make(map[string]struct{}, len(cols))
	for _, c := range cols {
		existing[c.Name] = struct{}{}
	}
	required := []sqliteColumnDef{
		{Name: "title", DDL: "`title` varchar(128) NOT NULL"},
		{Name: "subtitle", DDL: "`subtitle` varchar(255) DEFAULT ''"},
		{Name: "price_amount", DDL: "`price_amount` decimal(10,6) NOT NULL"},
		{Name: "currency", DDL: "`currency` varchar(8) NOT NULL DEFAULT 'USD'"},
		{Name: "duration_unit", DDL: "`duration_unit` varchar(16) NOT NULL DEFAULT 'month'"},
		{Name: "duration_value", DDL: "`duration_value` integer NOT NULL DEFAULT 1"},
		{Name: "custom_seconds", DDL: "`custom_seconds` bigint NOT NULL DEFAULT 0"},
		{Name: "enabled", DDL: "`enabled` numeric DEFAULT 1"},
		{Name: "sort_order", DDL: "`sort_order` integer DEFAULT 0"},
		{Name: "allow_balance_pay", DDL: "`allow_balance_pay` numeric DEFAULT 1"},
		{Name: "allow_wallet_overflow", DDL: "`allow_wallet_overflow` numeric DEFAULT 1"},
		{Name: "stripe_price_id", DDL: "`stripe_price_id` varchar(128) DEFAULT ''"},
		{Name: "creem_product_id", DDL: "`creem_product_id` varchar(128) DEFAULT ''"},
		{Name: "waffo_pancake_product_id", DDL: "`waffo_pancake_product_id` varchar(128) DEFAULT ''"},
		{Name: "max_purchase_per_user", DDL: "`max_purchase_per_user` integer DEFAULT 0"},
		{Name: "upgrade_group", DDL: "`upgrade_group` varchar(64) DEFAULT ''"},
		{Name: "downgrade_group", DDL: "`downgrade_group` varchar(64) DEFAULT ''"},
		{Name: "total_amount", DDL: "`total_amount` bigint NOT NULL DEFAULT 0"},
		{Name: "quota_reset_period", DDL: "`quota_reset_period` varchar(16) DEFAULT 'never'"},
		{Name: "quota_reset_custom_seconds", DDL: "`quota_reset_custom_seconds` bigint DEFAULT 0"},
		{Name: "created_at", DDL: "`created_at` bigint"},
		{Name: "updated_at", DDL: "`updated_at` bigint"},
	}
	for _, col := range required {
		if _, ok := existing[col.Name]; ok {
			continue
		}
		if err := DB.Exec("ALTER TABLE `" + tableName + "` ADD COLUMN " + col.DDL).Error; err != nil {
			return err
		}
	}
	return nil
}

// ensureSettlementConfigTableSQLite 在 SQLite 下用原生 SQL 建表/补列，避免 GORM AutoMigrate
// 解析 decimal(20,10) 列导致的 "invalid DDL, unbalanced brackets"（首次建表成功、每次重启必挂）。
// 与 ensureSubscriptionPlanTableSQLite 同一套路。幂等，可重复执行。
func ensureSettlementConfigTableSQLite() error {
	if !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return nil
	}
	tableName := "settlement_configs"
	if !DB.Migrator().HasTable(tableName) {
		createSQL := `CREATE TABLE ` + "`" + tableName + "`" + ` (
` + "`id`" + ` integer,
` + "`user_id`" + ` integer NOT NULL,
` + "`model_name`" + ` text NOT NULL,
` + "`input_price`" + ` decimal(20,10) NOT NULL DEFAULT 0,
` + "`output_price`" + ` decimal(20,10) NOT NULL DEFAULT 0,
` + "`request_price`" + ` decimal(20,10) NOT NULL DEFAULT 0,
` + "`discount`" + ` decimal(20,10) NOT NULL DEFAULT 1,
` + "`created_at`" + ` bigint,
` + "`updated_at`" + ` bigint,
PRIMARY KEY (` + "`id`" + `)
)`
		if err := DB.Exec(createSQL).Error; err != nil {
			return err
		}
		if err := DB.Exec("CREATE UNIQUE INDEX IF NOT EXISTS `idx_settlement_user_model` ON `" + tableName + "`(`user_id`,`model_name`)").Error; err != nil {
			return err
		}
		if err := DB.Exec("CREATE INDEX IF NOT EXISTS `idx_settlement_configs_user_id` ON `" + tableName + "`(`user_id`)").Error; err != nil {
			return err
		}
		return nil
	}
	// 表已存在（可能由旧版 AutoMigrate 建立）：仅补齐缺失列，绝不重建（重建会再次触发解析 bug）。
	var cols []struct {
		Name string `gorm:"column:name"`
	}
	if err := DB.Raw("PRAGMA table_info(`" + tableName + "`)").Scan(&cols).Error; err != nil {
		return err
	}
	existing := make(map[string]struct{}, len(cols))
	for _, c := range cols {
		existing[c.Name] = struct{}{}
	}
	required := []sqliteColumnDef{
		{Name: "user_id", DDL: "`user_id` integer NOT NULL DEFAULT 0"},
		{Name: "model_name", DDL: "`model_name` text NOT NULL DEFAULT ''"},
		{Name: "input_price", DDL: "`input_price` decimal(20,10) NOT NULL DEFAULT 0"},
		{Name: "output_price", DDL: "`output_price` decimal(20,10) NOT NULL DEFAULT 0"},
		{Name: "request_price", DDL: "`request_price` decimal(20,10) NOT NULL DEFAULT 0"},
		{Name: "discount", DDL: "`discount` decimal(20,10) NOT NULL DEFAULT 1"},
		{Name: "created_at", DDL: "`created_at` bigint"},
		{Name: "updated_at", DDL: "`updated_at` bigint"},
	}
	for _, col := range required {
		if _, ok := existing[col.Name]; ok {
			continue
		}
		if err := DB.Exec("ALTER TABLE `" + tableName + "` ADD COLUMN " + col.DDL).Error; err != nil {
			return err
		}
	}
	// 补齐唯一索引（幂等）
	if err := DB.Exec("CREATE UNIQUE INDEX IF NOT EXISTS `idx_settlement_user_model` ON `" + tableName + "`(`user_id`,`model_name`)").Error; err != nil {
		return err
	}
	return nil
}

// migrateTokenModelLimitsToText migrates model_limits column from varchar(1024) to text
// This is safe to run multiple times - it checks the column type first
func migrateTokenModelLimitsToText() error {
	// SQLite uses type affinity, so TEXT and VARCHAR are effectively the same — no migration needed
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return nil
	}

	tableName := "tokens"
	columnName := "model_limits"

	if !DB.Migrator().HasTable(tableName) {
		return nil
	}

	if !DB.Migrator().HasColumn(&Token{}, columnName) {
		return nil
	}

	var alterSQL string
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		var dataType string
		if err := DB.Raw(`SELECT data_type FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?`,
			tableName, columnName).Scan(&dataType).Error; err != nil {
			common.SysLog(common.LogText("Warning: failed to query metadata for %s.%s: %v", tableName, columnName, err))
		} else if dataType == "text" {
			return nil
		}
		alterSQL = fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s TYPE text`, tableName, columnName)
	} else if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		var columnType string
		if err := DB.Raw(`SELECT COLUMN_TYPE FROM information_schema.columns
				WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
			tableName, columnName).Scan(&columnType).Error; err != nil {
			common.SysLog(common.LogText("Warning: failed to query metadata for %s.%s: %v", tableName, columnName, err))
		} else if strings.ToLower(columnType) == "text" {
			return nil
		}
		alterSQL = fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s text", tableName, columnName)
	} else {
		return nil
	}

	if alterSQL != "" {
		if err := DB.Exec(alterSQL).Error; err != nil {
			return fmt.Errorf("failed to migrate %s.%s to text: %w", tableName, columnName, err)
		}
		common.SysLog(common.LogText("Successfully migrated %s.%s to text", tableName, columnName))
	}
	return nil
}

// migrateSubscriptionPlanPriceAmount migrates price_amount column from float/double to decimal(10,6)
// This is safe to run multiple times - it checks the column type first
func migrateSubscriptionPlanPriceAmount() {
	// SQLite doesn't support ALTER COLUMN, and its type affinity handles this automatically
	// Skip early to avoid GORM parsing the existing table DDL which may cause issues
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return
	}

	tableName := "subscription_plans"
	columnName := "price_amount"

	// Check if table exists first
	if !DB.Migrator().HasTable(tableName) {
		return
	}

	// Check if column exists
	if !DB.Migrator().HasColumn(&SubscriptionPlan{}, columnName) {
		return
	}

	var alterSQL string
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		// PostgreSQL: Check if already decimal/numeric
		var dataType string
		if err := DB.Raw(`SELECT data_type FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?`,
			tableName, columnName).Scan(&dataType).Error; err != nil {
			common.SysLog(common.LogText("Warning: failed to query metadata for %s.%s: %v", tableName, columnName, err))
		} else if dataType == "numeric" {
			return // Already decimal/numeric
		}
		alterSQL = fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s TYPE decimal(10,6) USING %s::decimal(10,6)`,
			tableName, columnName, columnName)
	} else if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		// MySQL: Check if already decimal
		var columnType string
		if err := DB.Raw(`SELECT COLUMN_TYPE FROM information_schema.columns
				WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
			tableName, columnName).Scan(&columnType).Error; err != nil {
			common.SysLog(common.LogText("Warning: failed to query metadata for %s.%s: %v", tableName, columnName, err))
		} else if strings.HasPrefix(strings.ToLower(columnType), "decimal") {
			return // Already decimal
		}
		alterSQL = fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s decimal(10,6) NOT NULL DEFAULT 0",
			tableName, columnName)
	} else {
		return
	}

	if alterSQL != "" {
		if err := DB.Exec(alterSQL).Error; err != nil {
			common.SysLog(common.LogText("Warning: failed to migrate %s.%s to decimal: %v", tableName, columnName, err))
		} else {
			common.SysLog(common.LogText("Successfully migrated %s.%s to decimal(10,6)", tableName, columnName))
		}
	}
}

// createProjectAllocationUniqueIndex creates a composite unique index on project_allocations table
// for (plan_id, project_id, client_user_id) to ensure a user can only have one allocation per plan per project.
// This function is idempotent and handles cross-database compatibility (SQLite, MySQL, PostgreSQL).
func createProjectAllocationUniqueIndex() error {
	tableName := "project_allocations"
	oldIndexName := "idx_project_allocation_unique"
	newIndexName := "idx_project_allocation_plan_unique"

	// Check if table exists first
	if !DB.Migrator().HasTable(tableName) {
		return nil
	}

	// Drop the old index (project_id, client_user_id) if it exists
	if DB.Migrator().HasIndex(&ProjectAllocation{}, oldIndexName) {
		common.SysLog("Dropping old unique index " + oldIndexName + " to recreate with plan_id")
		if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
			DB.Exec(`DROP INDEX IF EXISTS ` + oldIndexName)
		} else if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
			DB.Exec("DROP INDEX `" + oldIndexName + "` ON `" + tableName + "`")
		} else {
			DB.Exec(`DROP INDEX IF EXISTS ` + oldIndexName)
		}
	}

	// Check if new index already exists
	if DB.Migrator().HasIndex(&ProjectAllocation{}, newIndexName) {
		return nil
	}

	// Create the new unique index with plan_id
	var createIndexSQL string
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		createIndexSQL = `CREATE UNIQUE INDEX IF NOT EXISTS ` + newIndexName + ` ON ` + tableName + `(plan_id, project_id, client_user_id)`
	} else if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		var count int64
		DB.Raw(`SELECT COUNT(*) FROM information_schema.statistics
			WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`,
			tableName, newIndexName).Scan(&count)
		if count > 0 {
			return nil
		}
		createIndexSQL = "CREATE UNIQUE INDEX `" + newIndexName + "` ON `" + tableName + "`(plan_id, project_id, client_user_id)"
	} else {
		createIndexSQL = `CREATE UNIQUE INDEX IF NOT EXISTS ` + newIndexName + ` ON ` + tableName + `(plan_id, project_id, client_user_id)`
	}

	if err := DB.Exec(createIndexSQL).Error; err != nil {
		return fmt.Errorf("failed to create unique index %s: %v", newIndexName, err)
	}

	common.SysLog("Successfully created unique index " + newIndexName + " on " + tableName)
	return nil
}

// createQuotaDataClientUserCreatedAtIndex creates a composite index on quota_data
// for (client_user_id, created_at). The UID budget gate aggregates a month of
// non-project spend on every request, and quota_data has no TTL or archiving, so
// without this index that aggregation degrades into a full table scan.
// This function is idempotent and handles cross-database compatibility (SQLite, MySQL, PostgreSQL).
func createQuotaDataClientUserCreatedAtIndex(db *gorm.DB) error {
	tableName := "quota_data"
	indexName := "idx_quota_data_client_user_created_at"

	if !db.Migrator().HasTable(tableName) {
		return nil
	}
	if db.Migrator().HasIndex(&QuotaData{}, indexName) {
		return nil
	}

	// Equality column first, range column second — matches the gate's query shape.
	var createIndexSQL string
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		createIndexSQL = `CREATE INDEX IF NOT EXISTS ` + indexName + ` ON ` + tableName + `(client_user_id, created_at)`
	} else if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		// MySQL 5.7 has no CREATE INDEX IF NOT EXISTS.
		var count int64
		db.Raw(`SELECT COUNT(*) FROM information_schema.statistics
			WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`,
			tableName, indexName).Scan(&count)
		if count > 0 {
			return nil
		}
		createIndexSQL = "CREATE INDEX `" + indexName + "` ON `" + tableName + "`(client_user_id, created_at)"
	} else {
		createIndexSQL = `CREATE INDEX IF NOT EXISTS ` + indexName + ` ON ` + tableName + `(client_user_id, created_at)`
	}

	if err := db.Exec(createIndexSQL).Error; err != nil {
		return fmt.Errorf("failed to create index %s: %v", indexName, err)
	}

	common.SysLog("Successfully created index " + indexName + " on " + tableName)
	return nil
}

// dropLegacyPrefillGroupNameUniqueConstraint 删除历史版本遗留在 prefill_groups.name 上的整表唯一约束。
// 当前模型使用带 `deleted_at IS NULL` 条件的部分唯一索引 uk_prefill_name，软删除后允许重新使用同名。
// 旧的整表唯一约束会让 PostgreSQL 把 name 判定为 unique 列，而模型上并没有 `unique` 标签，
// AutoMigrate 因此会尝试 `DROP CONSTRAINT uni_prefill_groups_name`（该名字的约束并不存在）并导致启动失败。
// 仅 PostgreSQL 会把唯一索引之外的唯一约束单独暴露出来，其他数据库无需处理。幂等，可重复执行。
func dropLegacyPrefillGroupNameUniqueConstraint() error {
	if !common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		return nil
	}
	tableName := "prefill_groups"
	if !DB.Migrator().HasTable(tableName) {
		return nil
	}

	var constraintNames []string
	if err := DB.Raw(`SELECT tc.constraint_name
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON kcu.constraint_schema = tc.constraint_schema AND kcu.constraint_name = tc.constraint_name
		WHERE tc.table_schema = current_schema() AND tc.table_name = ? AND tc.constraint_type = 'UNIQUE'
		GROUP BY tc.constraint_name
		HAVING COUNT(*) = 1 AND MIN(kcu.column_name) = 'name'`, tableName).Scan(&constraintNames).Error; err != nil {
		return fmt.Errorf("failed to query unique constraints on %s: %v", tableName, err)
	}
	if len(constraintNames) == 0 {
		return nil
	}

	// 先补齐部分唯一索引，避免删除旧约束后 name 的唯一性出现空窗；
	// deleted_at 列缺失说明是更老的表结构，交给随后的 AutoMigrate 建列建索引。
	if DB.Migrator().HasColumn(&PrefillGroup{}, "deleted_at") {
		if err := DB.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS uk_prefill_name ON ` + tableName + ` (name) WHERE deleted_at IS NULL`).Error; err != nil {
			return fmt.Errorf("failed to create unique index uk_prefill_name: %v", err)
		}
	}
	for _, constraintName := range constraintNames {
		if err := DB.Exec(`ALTER TABLE ` + tableName + ` DROP CONSTRAINT "` + constraintName + `"`).Error; err != nil {
			return fmt.Errorf("failed to drop legacy unique constraint %s on %s: %v", constraintName, tableName, err)
		}
		common.SysLog("Dropped legacy unique constraint " + constraintName + " on " + tableName)
	}
	return nil
}

func closeDB(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	err = sqlDB.Close()
	return err
}

func CloseDB() error {
	if err := CloseAlertLog(); err != nil {
		return err
	}
	if LOG_DB != DB {
		err := closeDB(LOG_DB)
		if err != nil {
			return err
		}
	}
	return closeDB(DB)
}

// checkMySQLChineseSupport ensures the MySQL connection and current schema
// default charset/collation can store Chinese characters. It allows common
// Chinese-capable charsets (utf8mb4, utf8, gbk, big5, gb18030) and panics otherwise.
func checkMySQLChineseSupport(db *gorm.DB) error {
	// 仅检测：当前库默认字符集/排序规则 + 各表的排序规则（隐含字符集）

	// Read current schema defaults
	var schemaCharset, schemaCollation string
	err := db.Raw("SELECT DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = DATABASE()").Row().Scan(&schemaCharset, &schemaCollation)
	if err != nil {
		return fmt.Errorf("Failed to read schema default charset/collation: %v", err)
	}

	toLower := func(s string) string { return strings.ToLower(s) }
	// Allowed charsets that can store Chinese text
	allowedCharsets := map[string]string{
		"utf8mb4": "utf8mb4_",
		"utf8":    "utf8_",
		"gbk":     "gbk_",
		"big5":    "big5_",
		"gb18030": "gb18030_",
	}
	isChineseCapable := func(cs, cl string) bool {
		csLower := toLower(cs)
		clLower := toLower(cl)
		if prefix, ok := allowedCharsets[csLower]; ok {
			if clLower == "" {
				return true
			}
			return strings.HasPrefix(clLower, prefix)
		}
		// 如果仅提供了排序规则，尝试按排序规则前缀判断
		for _, prefix := range allowedCharsets {
			if strings.HasPrefix(clLower, prefix) {
				return true
			}
		}
		return false
	}

	// 1) 当前库默认值必须支持中文
	if !isChineseCapable(schemaCharset, schemaCollation) {
		return fmt.Errorf("Schema default charset/collation is not Chinese-capable: schema(%s/%s). Please set to utf8mb4/utf8/gbk/big5/gb18030",
			schemaCharset, schemaCollation)
	}

	// 2) 所有物理表的排序规则（隐含字符集）必须支持中文
	type tableInfo struct {
		Name      string
		Collation *string
	}
	var tables []tableInfo
	if err := db.Raw("SELECT TABLE_NAME, TABLE_COLLATION FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE'").Scan(&tables).Error; err != nil {
		return fmt.Errorf("Failed to read table collations: %v", err)
	}

	var badTables []string
	for _, t := range tables {
		// NULL 或空表示继承库默认设置，已在上面校验库默认，视为通过
		if t.Collation == nil || *t.Collation == "" {
			continue
		}
		cl := *t.Collation
		// 仅凭排序规则判断是否中文可用
		ok := false
		lower := strings.ToLower(cl)
		for _, prefix := range allowedCharsets {
			if strings.HasPrefix(lower, prefix) {
				ok = true
				break
			}
		}
		if !ok {
			badTables = append(badTables, fmt.Sprintf("%s(%s)", t.Name, cl))
		}
	}

	if len(badTables) > 0 {
		// 限制输出数量以避免日志过长
		maxShow := 20
		shown := badTables
		if len(shown) > maxShow {
			shown = shown[:maxShow]
		}
		return fmt.Errorf(
			"Found tables not Chinese-capable. Please fix their collation/charset. Examples (showing up to %d): %v",
			maxShow, shown,
		)
	}
	return nil
}

var (
	lastPingTime time.Time
	pingMutex    sync.Mutex
)

func PingDB() error {
	pingMutex.Lock()
	defer pingMutex.Unlock()

	if time.Since(lastPingTime) < time.Second*10 {
		return nil
	}

	sqlDB, err := DB.DB()
	if err != nil {
		log.Print(common.LogText("Error getting sql.DB from GORM: %v", err))
		return protectDatabaseError(err)
	}

	err = sqlDB.Ping()
	if err != nil {
		log.Print(common.LogText("Error pinging DB: %v", err))
		return protectDatabaseError(err)
	}

	lastPingTime = time.Now()
	common.SysLog(common.LogText("Database pinged successfully"))
	return nil
}
