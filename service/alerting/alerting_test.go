package alerting_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/alerting"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/clickhouse"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Representative persisted user/token schemas shared by v1.0.0-rc.47 and v1.0.0-rc.51. The release uses
// the same GORM/driver versions as this branch; no release binary is executed.
type alertReleasedUser struct {
	Id                   int                        `json:"id"`
	Username             string                     `json:"username" gorm:"unique;index" validate:"max=20"`
	Password             string                     `json:"password" gorm:"not null;" validate:"min=8,max=128"`
	HasPassword          bool                       `json:"-" gorm:"-:all"`
	OriginalPassword     string                     `json:"original_password" gorm:"-:all"` // this field is only for Password change verification, don't save it to database!
	DisplayName          string                     `json:"display_name" gorm:"index" validate:"max=20"`
	Role                 int                        `json:"role" gorm:"type:int;default:1"`   // admin, common
	Status               int                        `json:"status" gorm:"type:int;default:1"` // enabled, disabled
	Email                string                     `json:"email" gorm:"index" validate:"max=50"`
	GitHubId             string                     `json:"github_id" gorm:"column:github_id;index"`
	DiscordId            string                     `json:"discord_id" gorm:"column:discord_id;index"`
	OidcId               string                     `json:"oidc_id" gorm:"column:oidc_id;index"`
	WeChatId             string                     `json:"wechat_id" gorm:"column:wechat_id;index"`
	TelegramId           string                     `json:"telegram_id" gorm:"column:telegram_id;index"`
	VerificationCode     string                     `json:"verification_code" gorm:"-:all"`                         // this field is only for Email verification, don't save it to database!
	AccessToken          *string                    `json:"-" gorm:"type:char(32);column:access_token;uniqueIndex"` // Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
	AccessTokenCreatedAt *int64                     `json:"-" gorm:"type:bigint;column:access_token_created_at"`    // Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
	Quota                int                        `json:"quota" gorm:"type:int;default:0"`
	UsedQuota            int                        `json:"used_quota" gorm:"type:int;default:0;column:used_quota"` // used quota
	RequestCount         int                        `json:"request_count" gorm:"type:int;default:0;"`               // request number
	Group                string                     `json:"group" gorm:"type:varchar(64);default:'default'"`
	AffCode              string                     `json:"aff_code" gorm:"type:varchar(32);column:aff_code;uniqueIndex"`
	AffCount             int                        `json:"aff_count" gorm:"type:int;default:0;column:aff_count"`
	AffQuota             int                        `json:"aff_quota" gorm:"type:int;default:0;column:aff_quota"`           // 邀请剩余额度
	AffHistoryQuota      int                        `json:"aff_history_quota" gorm:"type:int;default:0;column:aff_history"` // 邀请历史额度
	InviterId            int                        `json:"inviter_id" gorm:"type:int;column:inviter_id;index"`
	DeletedAt            gorm.DeletedAt             `gorm:"index"`
	LinuxDOId            string                     `json:"linux_do_id" gorm:"column:linux_do_id;index"`
	Setting              string                     `json:"setting" gorm:"type:text;column:setting"`
	Remark               string                     `json:"remark,omitempty" gorm:"type:varchar(255)" validate:"max=255"`
	StripeCustomer       string                     `json:"stripe_customer" gorm:"type:varchar(64);column:stripe_customer;index"`
	CreatedAt            int64                      `json:"created_at" gorm:"autoCreateTime;column:created_at"`
	LastLoginAt          int64                      `json:"last_login_at" gorm:"default:0;column:last_login_at"`
	AuthVersion          int64                      `json:"-" gorm:"type:bigint;not null;default:1;column:auth_version"`
	AdminPermissions     map[string]map[string]bool `json:"admin_permissions,omitempty" gorm:"-:all"`
}

func (alertReleasedUser) TableName() string { return "users" }

type alertReleasedToken struct {
	Id                 int            `json:"id"`
	UserId             int            `json:"user_id" gorm:"index"`
	Key                string         `json:"key" gorm:"type:varchar(128);uniqueIndex"`
	Status             int            `json:"status" gorm:"default:1"`
	Name               string         `json:"name" gorm:"index" `
	CreatedTime        int64          `json:"created_time" gorm:"bigint"`
	AccessedTime       int64          `json:"accessed_time" gorm:"bigint"`
	ExpiredTime        int64          `json:"expired_time" gorm:"bigint;default:-1"` // -1 means never expired
	RemainQuota        int            `json:"remain_quota" gorm:"default:0"`
	UnlimitedQuota     bool           `json:"unlimited_quota"`
	ModelLimitsEnabled bool           `json:"model_limits_enabled"`
	ModelLimits        string         `json:"model_limits" gorm:"type:text"`
	AllowIps           *string        `json:"allow_ips" gorm:"default:''"`
	UsedQuota          int            `json:"used_quota" gorm:"default:0"` // used quota
	Group              string         `json:"group" gorm:"default:''"`
	CrossGroupRetry    bool           `json:"cross_group_retry"` // 跨分组重试，仅auto分组有效
	AutoGroups         string         `json:"-" gorm:"type:text"`
	DeletedAt          gorm.DeletedAt `gorm:"index"`
	// 允许用此令牌查询所属用户的额度；新建令牌默认开启，已有令牌升级后保持关闭
	AllowUserQuotaQuery bool `json:"allow_user_quota_query"`
}

func (alertReleasedToken) TableName() string { return "tokens" }

func TestAlertingDatabaseMatrix(t *testing.T) {
	t.Setenv("ENV", "production")
	t.Setenv("QUOTA_DATA_SPOOL_DIR", t.TempDir())
	t.Setenv("ALERTING_SPOOL_DIR", t.TempDir())
	rdb := miniredis.RunT(t)
	enabledRedis := common.RedisEnabled
	common.RedisEnabled = true
	oldRDB := common.RDB
	client := redis.NewClient(&redis.Options{Addr: rdb.Addr()})
	common.RDB = client
	enabled, actions, shadow := common.AlertingEnabled, common.AlertingActionsEnabled, common.AlertingShadowMode
	common.AlertingEnabled, common.AlertingActionsEnabled, common.AlertingShadowMode = true, true, false
	priorExport := common.DataExportEnabled
	common.DataExportEnabled = true
	t.Cleanup(func() {
		common.DataExportEnabled = priorExport
		common.RedisEnabled = enabledRedis
		common.RDB = oldRDB
		_ = client.Close()

		common.AlertingEnabled, common.AlertingActionsEnabled, common.AlertingShadowMode = enabled, actions, shadow
	})
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			logDSN := "file:" + filepath.Join(t.TempDir(), "history.sqlite")
			var logDriver gorm.Dialector = sqlite.Open(logDSN)
			switch dialect {
			case "sqlite":
				if dsn := os.Getenv("ALERTING_TEST_CLICKHOUSE_LOG_DSN"); dsn != "" {
					logDSN, logDriver = dsn, clickhouse.Open(dsn)
				}
			case "mysql":
				if dsn := os.Getenv("ALERTING_TEST_MYSQL_LOG_DSN"); dsn != "" {
					logDSN, logDriver = dsn, mysql.Open(dsn)
				}
			case "postgres":
				if dsn := os.Getenv("ALERTING_TEST_POSTGRES_LOG_DSN"); dsn != "" {
					logDSN, logDriver = dsn, postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
				}
			}
			t.Setenv("LOG_SQL_DSN", logDSN)
			history, e := gorm.Open(logDriver, &gorm.Config{})
			require.NoError(t, e)
			for _, table := range model.AlertHistoryTables {
				require.False(t, history.Migrator().HasTable(table), "use an empty disposable log database")
			}
			origLog, origLogType := model.LOG_DB, common.LogDatabaseType()
			model.LOG_DB = history
			common.SetLogDatabaseType(common.DatabaseType(logDriver.Name()))
			t.Cleanup(func() {
				require.NoError(t, model.CloseAlertLog())
				pool, e := history.DB()
				require.NoError(t, e)
				require.NoError(t, pool.Close())
				model.LOG_DB = origLog
				common.SetLogDatabaseType(origLogType)
			})
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "alerts.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
			case "mysql":
				dsn := os.Getenv("ALERTING_TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("ALERTING_TEST_MYSQL_DSN not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("ALERTING_TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("ALERTING_TEST_POSTGRES_DSN not configured")
				}
				driver = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			connection, err := db.DB()
			require.NoError(t, err)
			connection.SetMaxOpenConns(4)
			old := model.DB
			oldType := common.MainDatabaseType()
			model.DB = db
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			t.Cleanup(func() { model.DB = old; common.SetMainDatabaseType(oldType); require.NoError(t, connection.Close()) })
			core := []any{&model.User{}, &model.Token{}, &model.Channel{}, &model.SystemTask{}, &model.SystemTaskLock{}, &model.Ability{}, &model.SystemInstance{}, &model.Project{}, &model.ProjectAllocationPlan{}, &model.ProjectAllocation{}, &model.CliendUserQuota{}, &model.QuotaData{}, &model.QuotaDataEventRecord{}, &model.QuotaDataAppliedEvent{}, &model.UserSubscription{}, &model.Option{}}
			for _, table := range append(core, model.AlertModels()...) {
				require.False(t, db.Migrator().HasTable(table), "use an empty disposable test database")
			}
			t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(append(model.AlertModels(), core...)...)) })
			coreDB := db
			// The released core UID index already requires large-prefix row
			// format with utf8mb4 on 5.7.8. Alert tables below deliberately use
			// the server default, exercising their own 767-byte index bounds.
			if dialect == "mysql" {
				coreDB = db.Set("gorm:table_options", "ROW_FORMAT=DYNAMIC")
			}
			require.NoError(t, coreDB.AutoMigrate(&alertReleasedUser{}, &alertReleasedToken{}))
			require.NoError(t, db.Create(&alertReleasedUser{Id: 77, Username: "released-owner", Password: "invalid-fixture-password", AffCode: "released-77", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Quota: 123456, UsedQuota: 234, RequestCount: 5}).Error)
			require.NoError(t, db.Create(&alertReleasedToken{Id: 78, UserId: 77, Key: "released-fixture-key", Name: "Released business key", Status: common.TokenStatusEnabled, RemainQuota: 98765, UsedQuota: 456}).Error)
			for range 2 {
				require.NoError(t, coreDB.AutoMigrate(core...))
			}
			var upgradedUser model.User
			var upgradedToken model.Token
			require.NoError(t, db.First(&upgradedUser, 77).Error)
			require.NoError(t, db.First(&upgradedToken, 78).Error)
			assert.EqualValues(t, 123456, upgradedUser.Quota)
			assert.EqualValues(t, 234, upgradedUser.UsedQuota)
			assert.EqualValues(t, 5, upgradedUser.RequestCount)
			assert.Equal(t, "Released business key", upgradedToken.Name)
			assert.EqualValues(t, 98765, upgradedToken.RemainQuota)
			assert.EqualValues(t, 456, upgradedToken.UsedQuota)
			assert.False(t, upgradedToken.AllowUserQuotaQuery)
			assert.EqualValues(t, 1, upgradedToken.AuthVersion)
			require.Error(t, db.Create(&model.Token{UserId: 77, Key: "released-fixture-key", Name: "Duplicate released key"}).Error, "upgrading must preserve credential uniqueness")
			// The previous released schema contains no alert tables. Preserve its
			// existing users/tokens while adding and repeatedly migrating alerts.
			require.NoError(t, db.Create(&model.User{Id: 1, Username: "alert-owner", AffCode: "alert-owner", Role: common.RoleCommonUser, Status: common.UserStatusEnabled}).Error)
			require.NoError(t, db.Create(&model.User{Id: 2, Username: "other-owner", AffCode: "other-owner", Role: common.RoleCommonUser, Status: common.UserStatusEnabled}).Error)
			require.NoError(t, db.Create(&model.User{Id: 3, Username: "alert-root", AffCode: "alert-root", Role: common.RoleRootUser, Status: common.UserStatusEnabled}).Error)
			require.NoError(t, db.Create(&model.Token{Id: 11, UserId: 1, Name: "business", Key: "alert-test-token", Status: common.TokenStatusEnabled}).Error)
			for range 2 {
				require.NoError(t, model.MigrateAlertModels(db))
			}
			require.False(t, db.Migrator().HasTable("alert_outboxes"))
			require.False(t, db.Migrator().HasTable("alert_lifecycles"))
			require.False(t, db.Migrator().HasTable("alert_migrations"))
			require.NoError(t, model.InitializeAlertNamespace(context.Background()))
			require.NoError(t, model.PrepareAlertLog(context.Background(), true, 72))
			now := time.Now()
			require.NoError(t, db.Create(&model.SystemInstance{NodeName: "alert-test-node", Info: `{"runtime":{"alerting_boot_id":"alert-test-boot"}}`, StartedAt: now.Add(-time.Minute).Unix(), LastSeenAt: now.Unix()}).Error)
			var token model.Token
			require.NoError(t, db.First(&token, 11).Error)
			assert.Equal(t, "business", token.Name)
			assert.Equal(t, 1, token.UserId)
			var version string
			query := "SELECT version()"
			if dialect == "sqlite" {
				query = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Logf("%s version: %s", dialect, version)
			t.Run("delivery queue recovery", func(t *testing.T) { testAlertDeliveryRecovery(t, rdb) })
			t.Run("manual history preserves active and cross-range references", testAlertManagementRange)
			t.Run("ownership and incident delivery", testAlertIncident)
			t.Run("withdrawn notification authorization", testAlertNotificationRevocation)
			t.Run("HTTP object isolation", testAlertHTTPIsolation)
			t.Run("rule list pagination and filters", testAlertRuleList)
			t.Run("rule preview requires a notification target or action", testAlertRuleDeliveryRequirement)
			t.Run("scoped isolation and alternative guard", testAlertChannelIsolation)
			t.Run("token holds and manual edit precedence", testAlertTokenHolds)
			t.Run("net spending and milestones", testAlertMilestones)
			t.Run("future key first charge and owner isolation", testAlertFutureKey)
			t.Run("budget pool and plan isolation", testAlertBudgetPools)
			t.Run("independent recovery latency and coverage", testAlertRecovery)
			t.Run("reports partial revision and backfill", testAlertReports)
			t.Run("bad rule cannot starve other rules", testAlertEvaluationIsolation)
			t.Run("reserved platform delivery and atomic limits", testAlertPriority)
			t.Run("milestone action freshness and historical preview", testAlertMilestoneActions)
			t.Run("high priority fallback preserves primary receipts", testAlertFallback)
			t.Run("target ownership rotation and private allowlist", testAlertTargetManagement)
			t.Run("independent watchdog deduplicates receipts", testAlertWatchdog)
			t.Run("slow channel distribution and threshold calibration", testAlertSlowChannelCalibration)
			t.Run("usage bridge with statistics and logs disabled", testAlertUsageBridge)
			t.Run("natural periods follow accepted input", testAlertPeriodWatermark)
			t.Run("recurrent incidents require fresh recovery", testAlertRecurrentRecovery)
			t.Run("short holds recheck only complete minutes", testAlertMinuteHold)
			t.Run("one-shot incidents retain acknowledgement escalation", testAlertOnceEscalation)
			t.Run("realtime custom endpoints retain metric coverage", testAlertRealtimeCoverage)
			t.Run("target tests distinguish cooldown from configuration changes", testAlertTargetTestCooldown)
			t.Run("traffic baselines and zero volume", testAlertTrafficBaselines)
			t.Run("presentation edits retain approved actions", testAlertActionPresentationEdits)
			t.Run("root selects targets across accounts", testAlertRootTargets)
			t.Run("future cleanup cutoff accepts live events", func(t *testing.T) {
				ctx := t.Context()
				require.NoError(t, common.RDB.Set(ctx, model.AlertRedisKey("history-leader"), common.AlertingBootID, time.Minute).Err())
				_, err := model.CleanAlertManagementHistory(ctx, "fast-node", 0, time.Now().Add(24*time.Hour).UnixMilli(), true)
				require.NoError(t, err)
				require.NoError(t, model.WithAlertEventTransaction(ctx, func(tx *gorm.DB) error {
					created, err := model.InsertAlertEventOnce(tx, &model.AlertEvent{DedupKey: "live-after-fast-node", CreatedAt: time.Now().UnixMilli()})
					assert.True(t, created)
					return err
				}))
			})
			t.Run("replicated daily window", testReplicatedAlertWindow)
			t.Run("upstream rejections trigger channel success rate", testUpstreamChannelSuccessRate)
			t.Run("streaming first output latency aggregations", testAlertFirstOutputAggregations)
		})
	}
}

func testAlertDeliveryRecovery(t *testing.T, cache *miniredis.Miniredis) {
	ctx := t.Context()
	now := time.Now()
	target := model.AlertTarget{OwnerUserID: 1, Name: "Recovery test robot", Type: "feishu", Enabled: true, Revision: 1}
	require.NoError(t, model.DB.Create(&target).Error)
	event := model.AlertEvent{OwnerUserID: 1, Kind: "test", DedupKey: "delivery-recovery", CreatedAt: now.UnixMilli()}
	require.NoError(t, model.DB.Create(&event).Error)
	job := model.AlertJob{EventID: event.ID, Kind: "notify", Status: "pending", Platform: true, Priority: 1, TargetID: target.ID, TargetRevision: target.Revision, DedupKey: "recovery-send", AvailableAt: now.UnixMilli(), ExpiresAt: now.Add(time.Hour).UnixMilli()}
	require.NoError(t, model.DB.Create(&job).Error)
	lane := model.AlertRedisKey("due:notify:true")
	t.Cleanup(func() {
		assert.NoError(t, model.DB.Where("event_id=?", event.ID).Delete(&model.AlertJob{}).Error)
		assert.NoError(t, model.DB.Unscoped().Delete(&event).Error)
		assert.NoError(t, model.DB.Unscoped().Delete(&target).Error)
		assert.NoError(t, common.RDB.Del(context.Background(), lane, model.AlertRedisKey("due:action:false"), model.AlertRedisKey("job-recovery"), model.AlertRedisKey("job-recovery-cursors"), model.AlertRedisKey("leader")).Err())
	})
	var calls int
	e := alerting.Engine{BootID: "dispatch-recovery", Deliver: func(context.Context, model.AlertTarget, model.AlertEvent) (int, error) { calls++; return 200, nil }}
	// A committed job can lose its first hint before Redis accepts it.
	occupied := make([]*redis.Z, 512)
	for i := range occupied {
		occupied[i] = &redis.Z{Member: fmt.Sprintf("prior-%d", i), Score: float64(now.Add(time.Hour).UnixMilli())}
	}
	require.NoError(t, common.RDB.ZAdd(ctx, lane, occupied...).Err())
	require.ErrorContains(t, alerting.QueueJob(ctx, job), "queue full")
	require.NoError(t, common.RDB.Del(ctx, lane).Err())
	testAlertLeader(t, "another-gateway")
	require.NoError(t, e.ReconcileJobs(ctx, now))
	assert.Zero(t, common.RDB.ZCard(ctx, lane).Val())
	testAlertLeader(t, e.BootID)
	require.NoError(t, e.ReconcileJobs(ctx, now))
	require.EqualValues(t, 1, common.RDB.ZCard(ctx, lane).Val())

	// Fail the SQL claim after the hint is popped, then interrupt a claimed
	// worker before it can send. Neither case schedules an external retry
	// until the next reconciliation pass proves it safe.
	failure := errors.New("injected database interruption")
	phase := "claim"
	require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("test_dispatch_interrupt", func(tx *gorm.DB) {
		fields, _ := tx.Statement.Dest.(map[string]any)
		if tx.Statement.Table == "alert_jobs" && (phase == "claim" && fields["status"] == "running" || phase == "finish" && fields["status"] == "succeeded") {
			tx.AddError(failure)
		}
	}))
	t.Cleanup(func() { assert.NoError(t, model.DB.Callback().Update().Remove("test_dispatch_interrupt")) })
	require.NoError(t, model.DB.Callback().Query().After("gorm:query").Register("test_dispatch_event_interrupt", func(tx *gorm.DB) {
		if phase == "event" && tx.Statement.Table == "alert_events" {
			tx.AddError(failure)
		}
	}))
	t.Cleanup(func() { assert.NoError(t, model.DB.Callback().Query().Remove("test_dispatch_event_interrupt")) })
	require.ErrorIs(t, e.RunUrgentJobs(ctx, "notify", now), failure)
	require.NoError(t, model.DB.Take(&job, job.ID).Error)
	assert.Equal(t, "pending", job.Status)
	require.NoError(t, e.ReconcileJobs(ctx, now))
	assert.Zero(t, common.RDB.ZCard(ctx, lane).Val(), "duplicate ticks do not repeat the repair scan")
	poll := func() {
		cache.FastForward(time.Minute)
		now = now.Add(time.Minute)
		testAlertLeader(t, e.BootID)
		require.NoError(t, e.ReconcileJobs(ctx, now))
	}
	poll()
	phase = "event"
	// A stale hint ahead of the recovered job cannot waste an entire worker tick.
	require.NoError(t, common.RDB.ZAdd(ctx, lane, &redis.Z{Score: 1, Member: "9223372036854775806"}).Err())
	require.ErrorIs(t, e.RunUrgentJobs(ctx, "notify", now), failure)
	require.NoError(t, model.DB.Take(&job, job.ID).Error)
	assert.Equal(t, "running", job.Status)
	assert.Zero(t, calls)
	phase = "finish"
	poll()
	require.ErrorIs(t, e.RunUrgentJobs(ctx, "notify", now), failure)
	require.Equal(t, 1, calls)
	phase = ""
	poll()
	require.NoError(t, model.DB.Take(&job, job.ID).Error)
	require.Equal(t, "unknown", job.Status, "Feishu may already have received the message")
	require.NoError(t, e.RunUrgentJobs(ctx, "notify", now))
	assert.Equal(t, 1, calls)

	var expired []model.AlertJob
	for i := range 17 {
		expired = append(expired, model.AlertJob{DedupKey: fmt.Sprintf("old-action-%d", i), EventID: event.ID, Kind: "action", Status: "retry_wait", AvailableAt: now.Add(time.Hour).UnixMilli(), ExpiresAt: now.Add(-time.Minute).UnixMilli()})
	}
	require.NoError(t, model.DB.Create(&expired).Error)
	old := model.AlertJob{DedupKey: "legacy-running", EventID: event.ID, Kind: "action", Status: "running", LockedUntil: now.Add(-time.Second).UnixMilli(), ExpiresAt: now.Add(time.Hour).UnixMilli()}
	require.NoError(t, model.DB.Create(&old).Error)
	fresh := model.AlertJob{DedupKey: "recover-action", EventID: event.ID, Kind: "action", Status: "pending", AvailableAt: now.UnixMilli(), ExpiresAt: now.Add(time.Hour).UnixMilli()}
	require.NoError(t, model.DB.Create(&fresh).Error)
	poll()
	var left int64
	require.NoError(t, model.DB.Model(&model.AlertJob{}).Where("event_id=? AND status=?", event.ID, "retry_wait").Count(&left).Error)
	assert.EqualValues(t, 1, left, "a reconciliation pass has a bounded page per kind and state")
	assert.EqualValues(t, 1, common.RDB.ZCard(ctx, model.AlertRedisKey("due:action:false")).Val())
	require.NoError(t, model.DB.Take(&old, old.ID).Error)
	assert.Equal(t, "unknown", old.Status, "pre-upgrade running records have no proof of non-dispatch")
	poll()
	require.NoError(t, model.DB.Model(&model.AlertJob{}).Where("event_id=? AND status=?", event.ID, "expired").Count(&left).Error)
	assert.EqualValues(t, len(expired), left)

	// An administrator can disable delivery while a worker is draining a
	// batch. Later jobs should keep their SQL state and Redis hint.
	follow := []model.AlertJob{{DedupKey: "stop-first"}, {DedupKey: "stop-next"}}
	for i := range follow {
		j := &follow[i]
		j.Kind, j.Status, j.Platform, j.Priority = "notify", "pending", true, 1
		j.EventID, j.TargetID, j.TargetRevision = event.ID, target.ID, target.Revision
		j.AvailableAt, j.ExpiresAt = now.Add(-time.Second).UnixMilli()+int64(i), now.Add(time.Hour).UnixMilli()
		require.NoError(t, model.DB.Create(j).Error)
		require.NoError(t, alerting.QueueJob(ctx, *j))
	}
	shadow := common.AlertingShadowMode
	t.Cleanup(func() { common.AlertingShadowMode = shadow })
	e.Deliver = func(context.Context, model.AlertTarget, model.AlertEvent) (int, error) {
		common.AlertingShadowMode = true
		return 200, nil
	}
	require.NoError(t, e.RunUrgentJobs(ctx, "notify", now))
	require.NoError(t, model.DB.Take(&follow[0], follow[0].ID).Error)
	require.NoError(t, model.DB.Take(&follow[1], follow[1].ID).Error)
	assert.Equal(t, "succeeded", follow[0].Status)
	assert.Equal(t, "pending", follow[1].Status)
	assert.EqualValues(t, 1, common.RDB.ZCard(ctx, lane).Val())
}

func testAlertManagementRange(t *testing.T) {
	ctx := context.Background()
	db := model.DB
	start := time.Date(2002, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	end := start + 60000
	active := model.AlertIncident{Status: "firing", Severity: "P0", OpenedAt: start}
	require.NoError(t, db.Create(&active).Error)
	referenced := model.AlertIncident{Status: "resolved", Severity: "P3", OpenedAt: start, ResolvedAt: start + 1}
	require.NoError(t, db.Create(&referenced).Error)
	objects := []model.AlertEvent{{DedupKey: "manual-purge-active", IncidentID: active.ID, CreatedAt: start}, {DedupKey: "manual-purge-outside", IncidentID: referenced.ID, CreatedAt: end}, {DedupKey: "manual-purge-delete", CreatedAt: start + 1}}
	require.NoError(t, db.Create(&objects).Error)
	jobs := make([]model.AlertJob, 257)
	for i := range jobs {
		jobs[i] = model.AlertJob{DedupKey: fmt.Sprintf("manual-purge-job-%d", i), EventID: objects[2].ID, Status: "succeeded", CreatedAt: start}
	}
	require.NoError(t, db.CreateInBatches(&jobs, 20).Error)
	lock := model.AlertRedisKey("history-leader")
	require.NoError(t, common.RDB.Set(ctx, lock, "other-worker", time.Minute).Err())
	_, err := model.CleanAlertManagementHistory(ctx, "manual", start, end, false)
	require.Error(t, err)
	require.NoError(t, common.RDB.Set(ctx, lock, common.AlertingBootID, time.Minute).Err())
	more, err := model.CleanAlertManagementHistory(ctx, "manual", start, end, false)
	require.NoError(t, err)
	assert.True(t, more)
	var remaining int64
	require.NoError(t, db.Model(&model.AlertJob{}).Where("event_id = ?", objects[2].ID).Count(&remaining).Error)
	assert.EqualValues(t, 1, remaining)
	for i := 0; more && i < 4; i++ {
		more, err = model.CleanAlertManagementHistory(ctx, "manual", start, end, false)
		require.NoError(t, err)
	}
	assert.False(t, more)
	require.NoError(t, db.Model(&model.AlertEvent{}).Where("id IN ?", []int64{objects[0].ID, objects[1].ID}).Count(&remaining).Error)
	assert.EqualValues(t, 2, remaining)
	var receipt model.AlertEventReceipt
	require.NoError(t, db.First(&receipt, "dedup_key = ?", objects[2].DedupKey).Error)
	assert.Equal(t, objects[2].ID, receipt.EventID)
	require.NoError(t, db.First(&referenced, referenced.ID).Error)

	replay := func(key string, at int64) bool {
		t.Helper()
		var inserted bool
		require.NoError(t, model.WithAlertEventTransaction(ctx, func(tx *gorm.DB) error {
			var err error
			inserted, err = model.InsertAlertEventOnce(tx, &model.AlertEvent{DedupKey: key, CreatedAt: at})
			return err
		}))
		return inserted
	}
	assert.False(t, replay(receipt.DedupKey, start+1), "manual deletion preserves immediate replay protection")
	rows := make([]model.AlertEventReceipt, 256)
	for i := range rows {
		rows[i] = model.AlertEventReceipt{DedupKey: fmt.Sprintf("old-receipt-%03d", i), EventID: int64(8000 + i), EventAt: start}
	}
	require.NoError(t, db.CreateInBatches(rows, 50).Error)
	require.NoError(t, db.Exec("INSERT INTO alert_event_receipts (dedup_key, event_id) VALUES (?, ?)", "unknown-old-receipt", 77).Error)
	cutoff := start + (5 * time.Minute).Milliseconds()
	more, err = model.CleanAlertManagementHistory(ctx, "expiry", 0, cutoff, true)
	require.NoError(t, err)
	assert.True(t, more)
	require.NoError(t, db.Model(&model.AlertEventReceipt{}).Where("event_at < ?", cutoff).Count(&remaining).Error)
	assert.EqualValues(t, 1, remaining, "one transaction removes at most 256")
	for i := 0; more && i < 8; i++ {
		more, err = model.CleanAlertManagementHistory(ctx, "expiry", 0, cutoff, true)
		require.NoError(t, err)
	}
	require.False(t, more)
	require.NoError(t, db.Model(&model.AlertEventReceipt{}).Count(&remaining).Error)
	assert.EqualValues(t, 1, remaining)
	receipt = model.AlertEventReceipt{}
	require.NoError(t, db.Where("dedup_key = ?", "unknown-old-receipt").Take(&receipt).Error)
	assert.Greater(t, receipt.EventAt, cutoff)
	assert.False(t, replay("unknown-old-receipt", time.Now().UnixMilli()), "an untimed receipt gets a full retention window")
	_, err = model.CleanAlertManagementHistory(ctx, "longer-retention", 0, start, true)
	require.NoError(t, err)
	assert.False(t, replay(objects[2].DedupKey, cutoff-1), "a delayed member of an expired watchdog bucket stays suppressed after extending retention")
	assert.True(t, replay("first-live-event", cutoff), "the first live bucket stays writable")
	require.NoError(t, db.First(&active, active.ID).Error)
	require.NoError(t, db.First(&objects[0], objects[0].ID).Error)
	row, spec, target := alertRuleFixture(t, "duration_ms")
	t.Cleanup(func() {
		require.NoError(t, db.Delete(&row).Error)
		require.NoError(t, db.Where("id IN ?", spec.Notify.TargetIDs).Delete(&model.AlertTarget{}).Error)
	})
	engine := alerting.Engine{BootID: "expired-evaluation"}
	err = engine.ApplyMeasurement(ctx, row, spec, target, alerting.Measurement{Status: "complete", Samples: 10, Value: 90000}, time.UnixMilli(start))
	require.ErrorIs(t, err, model.ErrAlertConflict)
	require.NoError(t, db.Model(&model.AlertIncident{}).Where("rule_id = ?", row.ID).Count(&remaining).Error)
	assert.Zero(t, remaining, "historical evaluation must not create an orphan incident")
	if db.Dialector.Name() != "sqlite" {
		// One worker starts before another creates and expires this event.
		// Its eventual replay must see the watermark even on MySQL, whose
		// default repeatable-read snapshot would otherwise predate all three.
		require.NoError(t, model.WithAlertEventTransaction(ctx, func(late *gorm.DB) error {
			key := "delayed-before-compaction"
			if err := late.Model(&model.AlertEvent{}).Where("dedup_key = ?", key).Count(&remaining).Error; err != nil {
				return err
			}
			require.Zero(t, remaining)
			require.True(t, replay(key, cutoff+1))
			for range 6 {
				more, err := model.CleanAlertManagementHistory(ctx, "expiry-next", 0, cutoff+(5*time.Minute).Milliseconds(), true)
				require.NoError(t, err)
				if !more {
					break
				}
			}
			inserted, err := model.InsertAlertEventOnce(late, &model.AlertEvent{DedupKey: key, CreatedAt: cutoff + 1})
			assert.False(t, inserted)
			return err
		}))
	}
}

func testAlertLeader(t *testing.T, boot string) {
	t.Helper()
	require.NoError(t, common.RDB.Set(context.Background(), model.AlertRedisKey("leader"), boot, time.Minute).Err())
}

func testAlertFeedMinutes(t *testing.T, start, end time.Time, facts []model.AlertObservation) {
	t.Helper()
	ctx := context.Background()
	start = start.Truncate(time.Minute)
	end = end.Truncate(time.Minute)
	db := model.AlertLogDB()
	require.NotNil(t, db)
	require.NoError(t, db.Where("1 = 1").Delete(&model.AlertMetricMinute{}).Error)
	require.NoError(t, db.Where("1 = 1").Delete(&model.AlertCoverageMinute{}).Error)
	require.NoError(t, model.DB.Model(&model.SystemInstance{}).Where("node_name = ?", "alert-test-node").Updates(map[string]any{"info": fmt.Sprintf(`{"runtime":{"alerting_boot_id":"%s"}}`, common.AlertingBootID), "started_at": start.Add(-time.Minute).Unix(), "last_seen_at": end.Add(36 * time.Second).Unix()}).Error)
	require.NoError(t, alerting.RefreshMinutePlan(ctx))
	p := model.DefaultAlertPolicy()
	var collector alerting.MinuteCollector
	model.AlertIngress.Discard()
	require.NoError(t, collector.Tick(ctx, p, start.Add(-time.Minute)))
	for at := start; at.Before(end); at = at.Add(time.Minute) {
		for _, f := range facts {
			if f.OccurredAt/60000 != at.UnixMilli()/60000 {
				continue
			}
			if f.Kind == "admission" {
				alerting.CountAdmission(f)
			} else {
				require.NoError(t, model.EnqueueAlertObservation(ctx, f))
			}
		}
		require.NoError(t, collector.Tick(ctx, p, at.Add(40*time.Second)))
	}
	require.NoError(t, collector.Tick(ctx, p, end.Add(36*time.Second)))
}

func testAlertRuleDeliveryRequirement(t *testing.T) {
	ctx := context.Background()
	channel := model.Channel{Id: 49, Name: "usapi-gemini", Type: 24, Status: common.ChannelStatusEnabled, Models: "gemini-3.8-flash", Group: "default"}
	require.NoError(t, model.DB.Create(&channel).Error)
	target := model.AlertTarget{OwnerUserID: 0, Name: "Platform Feishu", Type: "feishu", Enabled: true, Revision: 1}
	require.NoError(t, model.DB.Create(&target).Error)
	t.Cleanup(func() {
		require.NoError(t, model.DB.Delete(&target).Error)
		require.NoError(t, model.DB.Delete(&channel).Error)
	})
	var spec model.AlertRuleSpec
	require.NoError(t, common.UnmarshalJsonStr(`{"name":"usapi-gemini channel","category":"health","severity":"P1","enabled":true,"management_mode":"platform_enforced","scope":{"type":"channel","selector":"ids","entity_ids":[],"channel_ids":[49],"group_mode":"per_entity","model_selector":{"mode":"explicit","models":[]}},"condition":{"metric":"success_rate","aggregation":"p95","latency_basis":"channel_attempt","operator":"lt","threshold_bps":9500,"recovery_threshold_bps":9900,"slow_threshold_ms":30000,"min_samples":2,"hold_seconds":30,"recovery_seconds":30,"deadline_ms":30000,"window":{"type":"rolling","duration_seconds":60,"timezone":"Asia/Shanghai","send_at":"00:10"}},"trigger":{"mode":"incident","repeat_seconds":100},"notify":{"target_ids":[],"on_recovery":true},"actions":[],"action_guard":{"min_remaining_channels":1,"on_no_alternative":"notify_only"},"recovery":{"mode":"manual"},"acknowledgement":{"required":true,"remind_after_seconds":300,"escalate_after_seconds":600,"escalation_target_ids":[]}}`, &spec))
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("id", 3); c.Set("role", common.RoleRootUser); c.Next() })
	router.POST("/rules/preview", controller.PreviewAlertRule)
	router.POST("/rules/backtest", controller.PreviewAlertRule)
	router.POST("/rules", controller.SaveAlertRule)
	router.PATCH("/rules/:id", controller.SaveAlertRule)
	for _, configured := range []bool{false, true} {
		if configured {
			spec.Notify.TargetIDs = []int64{target.ID}
		}
		body, err := common.Marshal(map[string]any{"config": spec, "owner_user_id": 0, "rule_id": 0, "expected_revision": 0})
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodPost, "/rules/preview", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		var result struct {
			Success    bool   `json:"success"`
			MessageKey string `json:"message_key"`
			Field      string `json:"field"`
			Data       struct {
				Config model.AlertRuleSpec `json:"config"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
		if !configured {
			assert.Equal(t, http.StatusBadRequest, response.Code)
			assert.False(t, result.Success)
			assert.Equal(t, "Select at least one notification target or automatic action.", result.MessageKey)
			assert.Equal(t, "notify.target_ids", result.Field)
			continue
		}
		assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
		assert.True(t, result.Success)
		assert.Equal(t, []int64{target.ID}, result.Data.Config.Notify.TargetIDs)
		assert.EqualValues(t, 9500, result.Data.Config.Condition.ThresholdBPS)
		assert.EqualValues(t, 9900, result.Data.Config.Condition.RecoveryThresholdBPS)
	}
	t.Run("maximum rolling preview reads a full accepted window without writes", func(t *testing.T) {
		candidate := spec
		candidate.Condition.Metric = "request_started_count"
		candidate.Condition.Window.DurationSeconds = 86400
		candidate.Condition.MinSamples = 0
		candidate.Condition.Operator = "lt"
		candidate.Condition.ThresholdCount, candidate.Condition.RecoveryThresholdCount = 1, 1
		body, err := common.Marshal(map[string]any{"config": candidate, "owner_user_id": 0})
		require.NoError(t, err)
		var before, after int64
		require.NoError(t, model.DB.Model(&model.AlertRule{}).Count(&before).Error)
		request := httptest.NewRequest(http.MethodPost, "/rules/preview", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var result struct {
			Success bool `json:"success"`
			Data    struct {
				Targets []struct {
					Measurement alerting.Measurement `json:"measurement"`
				} `json:"targets"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
		require.True(t, result.Success)
		require.Len(t, result.Data.Targets, 1)
		measured := result.Data.Targets[0].Measurement
		assert.Equal(t, "partial", measured.Status, "a preview cannot infer a full day from an empty log")
		assert.EqualValues(t, 86400000, measured.WindowEnd-measured.WindowStart)
		require.NoError(t, model.DB.Model(&model.AlertRule{}).Count(&after).Error)
		assert.Equal(t, before, after)
	})
	t.Run("target ownership across preview replay create and edit", func(t *testing.T) {
		personal := model.AlertTarget{OwnerUserID: 3, Name: "Root personal destination", Type: "feishu", Enabled: true, Revision: 1}
		foreign := model.AlertTarget{OwnerUserID: 1, Name: "Other user destination", Type: "feishu", Enabled: true, Revision: 1}
		disabled := model.AlertTarget{OwnerUserID: 0, Name: "Disabled platform destination", Type: "feishu", Enabled: false, Revision: 1}
		for _, destination := range []*model.AlertTarget{&personal, &foreign, &disabled} {
			require.NoError(t, model.DB.Create(destination).Error)
		}
		spec.Condition.ThresholdBPS = 9000
		seed, err := alerting.SaveRule(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 0, 0, 0, spec)
		require.NoError(t, err)
		created := []int64{seed.ID}
		t.Cleanup(func() {
			require.NoError(t, model.DB.Where("id IN ?", created).Delete(&model.AlertRule{}).Error)
			for _, destination := range []*model.AlertTarget{&personal, &foreign, &disabled} {
				require.NoError(t, model.DB.Delete(destination).Error)
			}
		})
		for _, endpoint := range []struct{ method, path string }{{http.MethodPost, "/rules/preview"}, {http.MethodPost, "/rules/backtest"}, {http.MethodPost, "/rules"}, {http.MethodPatch, fmt.Sprintf("/rules/%d", seed.ID)}} {
			for _, tc := range []struct {
				name, field            string
				targetID, escalationID int64
				status                 int
				message                string
			}{
				{"root personal", "", personal.ID, 0, http.StatusOK, ""},
				{"other user", "", foreign.ID, 0, http.StatusOK, ""},
				{"missing", "notify.target_ids", 1000000000, 0, http.StatusForbidden, "Select notification targets available to this rule."},
				{"disabled", "notify.target_ids", disabled.ID, 0, http.StatusBadRequest, "Enable the selected notification target before enabling this rule."},
				{"escalation other user", "", target.ID, foreign.ID, http.StatusOK, ""},
				{"escalation missing", "acknowledgement.escalation_target_ids", target.ID, 1000000000, http.StatusForbidden, "Select notification targets available to this rule."},
				{"escalation disabled", "acknowledgement.escalation_target_ids", target.ID, disabled.ID, http.StatusBadRequest, "Enable the selected notification target before enabling this rule."},
				{"platform", "", target.ID, target.ID, http.StatusOK, ""},
			} {
				t.Run(endpoint.method+endpoint.path+tc.name, func(t *testing.T) {
					candidate := spec
					candidate.Notify.TargetIDs = []int64{tc.targetID}
					candidate.Acknowledgement.EscalationTargetIDs = nil
					if tc.escalationID > 0 {
						candidate.Acknowledgement.EscalationTargetIDs = []int64{tc.escalationID}
					}
					revision := int64(0)
					if endpoint.method == http.MethodPatch {
						revision = seed.Revision
					}
					body, err := common.Marshal(map[string]any{"config": candidate, "owner_user_id": 0, "rule_id": 0, "expected_revision": revision})
					require.NoError(t, err)
					response := httptest.NewRecorder()
					request := httptest.NewRequest(endpoint.method, endpoint.path, bytes.NewReader(body))
					request.Header.Set("Content-Type", "application/json")
					router.ServeHTTP(response, request)
					var result struct {
						Success    bool   `json:"success"`
						MessageKey string `json:"message_key"`
						Field      string `json:"field"`
						Data       any    `json:"data"`
					}
					require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
					assert.Equal(t, tc.status, response.Code, response.Body.String())
					assert.Equal(t, tc.status == http.StatusOK, result.Success)
					if tc.status != http.StatusOK {
						assert.Equal(t, tc.message, result.MessageKey)
						assert.Equal(t, tc.field, result.Field)
						assert.Nil(t, result.Data)
					} else if endpoint.path == "/rules" {
						data, ok := result.Data.(map[string]any)
						require.True(t, ok)
						created = append(created, int64(data["id"].(float64)))
					} else if endpoint.method == http.MethodPatch {
						data, ok := result.Data.(map[string]any)
						require.True(t, ok)
						seed.Revision = int64(data["revision"].(float64))
					}
				})
			}
		}
	})
	spec.Notify.TargetIDs = nil
	assert.ErrorIs(t, alerting.Validate(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 0, &spec), alerting.ErrInvalid)
	spec.Actions = []model.AlertAction{{Type: "disable_channel", Target: "matched_entity"}}
	assert.NoError(t, alerting.Validate(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 0, &spec), "action-only rules remain valid")
}

func testAlertNotificationRevocation(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	oldShadow := common.AlertingShadowMode
	common.AlertingShadowMode = false
	t.Cleanup(func() { common.AlertingShadowMode = oldShadow })
	row, spec, target := alertRuleFixture(t, "request_count")
	spec.Condition.Operator, spec.Condition.ThresholdCount, spec.Condition.RecoveryThresholdCount, spec.Condition.MinSamples = "gte", 1, 0, 1
	actor := alerting.Actor{ID: 3, Role: common.RoleRootUser}
	updated, err := alerting.SaveRule(ctx, actor, 1, row.ID, row.Revision, spec)
	require.NoError(t, err)
	row = *updated
	spec, err = model.AlertRuleConfig(row)
	require.NoError(t, err)
	engine := alerting.Engine{BootID: "notification-authorization"}
	testAlertLeader(t, engine.BootID)
	require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, alerting.Measurement{Status: "complete", Value: 1, Samples: 1}, now))
	var job model.AlertJob
	require.NoError(t, model.DB.Where("rule_id = ? AND kind = ?", row.ID, "notify").First(&job).Error)
	replacement := model.AlertTarget{OwnerUserID: 1, Name: "Replacement operations destination", Type: "email", Enabled: true, Revision: 1}
	require.NoError(t, model.DB.Create(&replacement).Error)
	spec.Notify.TargetIDs = []int64{replacement.ID}
	_, err = alerting.SaveRule(ctx, actor, 1, row.ID, row.Revision, spec)
	require.NoError(t, err)
	require.NoError(t, model.DB.First(&job, job.ID).Error)
	assert.Equal(t, "canceled", job.Status)
	assert.Equal(t, "authorization_revoked", job.LastError)
	// Replaying stale ready work cannot restore a withdrawn subscription.
	require.NoError(t, model.DB.Model(&job).Updates(map[string]any{"status": "pending", "available_at": time.Now().Add(-time.Second).UnixMilli()}).Error)
	delivered := 0
	engine.Deliver = func(_ context.Context, _ model.AlertTarget, event model.AlertEvent) (int, error) {
		if event.RuleID == row.ID {
			delivered++
		}
		return 200, nil
	}
	require.NoError(t, engine.RunJobs(ctx, "notify", time.Now()))
	assert.Zero(t, delivered)
	require.NoError(t, model.DB.First(&job, job.ID).Error)
	assert.Equal(t, "canceled", job.Status)
	require.NoError(t, model.DB.Model(&job).Update("status", "failed").Error)
	api := gin.New()
	api.Use(func(c *gin.Context) { c.Set("id", 1); c.Set("role", common.RoleCommonUser); c.Next() })
	api.POST("/jobs/:id/retry", controller.RetryAlertJob)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/jobs/%d/retry", job.ID), strings.NewReader(`{}`))
	request.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(response, request)
	assert.Equal(t, http.StatusForbidden, response.Code, "a manual retry needs a destination in the current rule configuration")

	paused, pausedSpec, pausedTarget := alertRuleFixture(t, "request_count")
	pausedSpec.Condition.Operator, pausedSpec.Condition.ThresholdCount, pausedSpec.Condition.MinSamples = "gte", 1, 1
	updated, err = alerting.SaveRule(ctx, actor, 1, paused.ID, paused.Revision, pausedSpec)
	require.NoError(t, err)
	paused = *updated
	pausedSpec, err = model.AlertRuleConfig(paused)
	require.NoError(t, err)
	require.NoError(t, engine.ApplyMeasurement(ctx, paused, pausedSpec, pausedTarget, alerting.Measurement{Status: "complete", Value: 1, Samples: 1}, time.Now()))
	pausedSpec.Enabled = false
	_, err = alerting.SaveRule(ctx, actor, 1, paused.ID, paused.Revision, pausedSpec)
	require.NoError(t, err)
	pausedDeliveries := 0
	engine.Deliver = func(_ context.Context, _ model.AlertTarget, event model.AlertEvent) (int, error) {
		if event.RuleID == paused.ID {
			pausedDeliveries++
		}
		return 200, nil
	}
	require.NoError(t, engine.RunJobs(ctx, "notify", time.Now()))
	assert.Equal(t, 1, pausedDeliveries, "pause retains already generated notices when their destination remains authorized")
}

func testAlertFutureKey(t *testing.T) {
	ctx := context.Background()
	_, spec, _ := alertRuleFixture(t, "spend_net")
	spec.Scope = model.AlertScope{Type: "api_key", Selector: "all_owned", IncludeFuture: true, GroupMode: "per_entity"}
	spec.Condition.ThresholdUSD, spec.Condition.RecoveryThresholdUSD = "100", "0"
	spec.Condition.Window.Type = "cumulative"
	spec.Condition.MinSamples = 0
	spec.Trigger.Mode, spec.Trigger.StepUSD = "milestone", "100"
	rule, err := alerting.SaveRule(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 1, 0, 0, spec)
	require.NoError(t, err)
	spec, err = model.AlertRuleConfig(*rule)
	require.NoError(t, err)
	require.NoError(t, model.DB.Create(&model.Token{Id: 6013, UserId: 1, Key: "future-first-charge", Name: "Future business key", CreatedTime: rule.EffectiveAt / 1000, Status: common.TokenStatusEnabled}).Error)
	for _, owner := range []int{1, 2} {
		require.NoError(t, model.DB.Create(&model.QuotaData{UserID: owner, TokenId: 6013, CreatedAt: time.Now().Truncate(time.Hour).Unix(), Quota: 75000000, Count: 1}).Error)
	}
	targets, err := alerting.ResolveTargets(ctx, *rule, spec)
	require.NoError(t, err)
	var target alerting.MonitoredTarget
	for _, candidate := range targets {
		if candidate.ID == 6013 {
			target = candidate
			break
		}
	}
	require.Equal(t, 6013, target.ID)
	now := time.UnixMilli(rule.EffectiveAt + 10000)
	m, err := alerting.Measure(ctx, *rule, spec, target, now)
	require.NoError(t, err)
	require.Equal(t, "complete", m.Status, m.Reason)
	assert.EqualValues(t, 75000000, m.Value, "retain the first $150 charge before discovery and exclude a different owner's historical attribution")
}

func testAlertBudgetPools(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	date := now.AddDate(0, 0, 1).Format("20060102")
	project := model.Project{Id: 71, ProjectName: "Research", ActivePlanId: 81, Status: model.ProjectStatusEnabled}
	require.NoError(t, model.DB.Create(&project).Error)
	for _, id := range []int{81, 82} {
		require.NoError(t, model.DB.Create(&model.ProjectAllocationPlan{Id: id, ProjectId: 71, PlanName: fmt.Sprintf("Plan %d", id), EndDate: date}).Error)
	}
	for _, allocation := range []model.ProjectAllocation{{Id: 91, ProjectId: 71, PlanId: 81, ClientUserId: "business-uid", AllocatedQuota: 100, UsedQuota: 40000000}, {Id: 92, ProjectId: 71, PlanId: 82, ClientUserId: "business-uid", AllocatedQuota: 500, UsedQuota: 1}} {
		require.NoError(t, model.DB.Create(&allocation).Error)
	}
	spec := model.AlertRuleSpec{Scope: model.AlertScope{Type: "project_budget", EntityIDs: []int{91}}, Condition: model.AlertCondition{Metric: "budget_remaining_ratio"}}
	row := model.AlertRule{OwnerUserID: 0, EffectiveAt: now.UnixMilli()}
	targets, err := alerting.ResolveTargets(ctx, row, spec)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	assert.Equal(t, 81, targets[0].PlanID)
	assert.Contains(t, targets[0].Name, "Research")
	m, err := alerting.Measure(ctx, row, spec, targets[0], now)
	require.NoError(t, err)
	assert.Equal(t, "complete", m.Status)
	assert.EqualValues(t, 2000, m.Value, "$80 used out of $100 leaves 20%, independent of the other plan")
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 1).Update("quota", 750000).Error)
	spec.Scope.Type = "account"
	spec.Condition.Metric = "balance_remaining"
	m, err = alerting.Measure(ctx, model.AlertRule{OwnerUserID: 1}, spec, alerting.MonitoredTarget{Type: "account", ID: 1}, now)
	require.NoError(t, err)
	assert.EqualValues(t, 750000, m.Value, "wallet values remain internal quota units")
}

type alertHTTPTransport struct {
	send func(*http.Request) (*http.Response, error)
}

func (t alertHTTPTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return t.send(request)
}

func alertNotificationFixture(t *testing.T, condition model.AlertCondition, value int64, kind string) model.AlertEvent {
	t.Helper()
	start := time.Date(2026, 11, 15, 13, 6, 28, 0, time.UTC)
	config, err := common.Marshal(model.AlertRuleSpec{Name: "usapi-gemini", Severity: "P1", Condition: condition})
	require.NoError(t, err)
	evidence, err := common.Marshal(map[string]any{"measurement": alerting.Measurement{Value: value, Samples: 16, Status: "complete", WindowStart: start.UnixMilli(), WindowEnd: start.Add(time.Minute).UnixMilli()}})
	require.NoError(t, err)
	return model.AlertEvent{ID: 29, Kind: kind, TargetName: "usapi-gemini", RuleConfig: string(config), Evidence: string(evidence)}
}

func TestAlertNotificationPercentageAndTimezone(t *testing.T) {
	condition := model.AlertCondition{Metric: "success_rate", ThresholdBPS: 9500, RecoveryThresholdBPS: 9900, Window: model.AlertWindow{Timezone: "Asia/Shanghai"}}
	event := alertNotificationFixture(t, condition, 0, "trigger")
	for _, tc := range []struct{ language, line, basisPoints string }{
		{"en", "Success rate: 0%; threshold: 95%", "basis points"},
		{"zh-CN", "成功率：0%；阈值：95%", "基点"},
		{"zh-TW", "成功率：0%；閾值：95%", "基點"},
	} {
		t.Run(tc.language, func(t *testing.T) {
			message := alerting.RenderNotification(tc.language, event)
			assert.Contains(t, message, tc.line)
			assert.NotContains(t, message, tc.basisPoints)
			assert.Contains(t, message, "2026-11-15T21:06:28+08:00")
			assert.Contains(t, message, "2026-11-15T21:07:28+08:00")
			assert.Contains(t, message, "Asia/Shanghai")
			assert.Contains(t, message, "/alerts?event_id=29")
		})
	}
	for _, tc := range []struct {
		metric, kind               string
		value, threshold, recovery int64
		want                       string
	}{
		{"success_rate", "trigger", 10000, 10000, 10000, "100%; threshold: 100%"},
		{"failure_rate", "trigger", 1234, 500, 200, "12.34%; threshold: 5%"},
		{"timeout_rate", "trigger", 1, 10, 0, "0.01%; threshold: 0.1%"},
		{"slow_request_rate", "trigger", 8001, 8000, 7000, "80.01%; threshold: 80%"},
		{"budget_remaining_ratio", "trigger", 1999, 2000, 3000, "19.99%; threshold: 20%"},
		{"success_rate", "recovery", 9900, 9500, 9900, "99%; threshold: 99%"},
	} {
		t.Run(tc.metric+"/"+tc.kind, func(t *testing.T) {
			event := alertNotificationFixture(t, model.AlertCondition{Metric: tc.metric, ThresholdBPS: tc.threshold, RecoveryThresholdBPS: tc.recovery}, tc.value, tc.kind)
			assert.Contains(t, alerting.RenderNotification("en", event), tc.want)
		})
	}
	for _, tc := range []struct{ metric, want string }{
		{"request_count", "Requests: 16; threshold: 20"},
		{"duration_ms", "Request duration: 16 ms; threshold: 200 ms"},
	} {
		t.Run(tc.metric, func(t *testing.T) {
			event := alertNotificationFixture(t, model.AlertCondition{Metric: tc.metric, ThresholdCount: 20, ThresholdMS: 200}, 16, "trigger")
			message := alerting.RenderNotification("en", event)
			assert.Contains(t, message, tc.want)
			assert.NotContains(t, message, "%")
		})
	}
}

func TestAlertDeliveryProtocolsAndBusinessErrors(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	vault, err := alerting.NewTargetVault("test-key", map[string]string{"test-key": key})
	require.NoError(t, err)
	for _, kind := range []string{"feishu", "wecom", "webhook_v1", "webhook_v2", "bark", "gotify"} {
		t.Run(kind, func(t *testing.T) {
			secret := alerting.TargetSecret{Address: "https://1.1.1.1/notify?key=private", Secret: "signature-secret", Token: "application-secret"}
			sealed, err := vault.Seal(1, kind, secret)
			require.NoError(t, err)
			target := model.AlertTarget{ID: 17, OwnerUserID: 1, Type: kind, Revision: 3, KeyID: "test-key", Ciphertext: sealed, Language: "en"}
			var deliveryID string
			businessFailure := false
			vault.Client = &http.Client{Transport: alertHTTPTransport{send: func(request *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(request.Body)
				require.NoError(t, err)
				var payload map[string]any
				require.NoError(t, common.Unmarshal(body, &payload))
				switch kind {
				case "feishu":
					assert.Equal(t, "interactive", payload["msg_type"])
					assert.NotNil(t, payload["card"])
					stamp, ok := payload["timestamp"].(string)
					require.True(t, ok)
					mac := hmac.New(sha256.New, []byte(stamp+"\n"+secret.Secret))
					assert.Equal(t, base64.StdEncoding.EncodeToString(mac.Sum(nil)), payload["sign"])
				case "wecom":
					assert.Equal(t, "text", payload["msgtype"])
				case "gotify":
					assert.Equal(t, secret.Token, request.Header.Get("X-Gotify-Key"))
				case "webhook_v2":
					current := request.Header.Get("X-NewAPI-Delivery-ID")
					require.NotEmpty(t, current)
					if deliveryID != "" {
						assert.Equal(t, deliveryID, current)
					}
					deliveryID = current
					mac := hmac.New(sha256.New, []byte(secret.Secret))
					_, err = mac.Write([]byte(request.Header.Get("X-NewAPI-Timestamp") + "." + current + "."))
					require.NoError(t, err)
					_, err = mac.Write(body)
					require.NoError(t, err)
					assert.Equal(t, hex.EncodeToString(mac.Sum(nil)), request.Header.Get("X-NewAPI-Signature"))
				}
				response := `{"code":0,"errcode":0}`
				if kind == "bark" {
					response = `{"code":200}`
				}
				if businessFailure {
					response = `{"code":1,"errcode":1}`
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response))}, nil
			}}}
			event := model.AlertEvent{ID: 91, Kind: "test", Summary: "Test alert"}
			for range 2 {
				status, err := vault.Deliver(context.Background(), target, event)
				require.NoError(t, err)
				assert.Equal(t, 200, status)
			}
			if kind == "feishu" || kind == "wecom" || kind == "bark" {
				businessFailure = true
				_, err := vault.Deliver(context.Background(), target, event)
				require.Error(t, err, "HTTP 200 with a platform error is not successful delivery")
				assert.NotContains(t, err.Error(), "private")
			}
		})
	}
}

func feishuCardContents(value any) string {
	var text strings.Builder
	switch item := value.(type) {
	case map[string]any:
		if content, ok := item["content"].(string); ok {
			text.WriteString(content + "\n")
		}
		for key, child := range item {
			if key != "content" {
				text.WriteString(feishuCardContents(child))
			}
		}
	case []any:
		for _, child := range item {
			text.WriteString(feishuCardContents(child))
		}
	}
	return text.String()
}

func TestAlertFeishuCards(t *testing.T) {
	vault, err := alerting.NewTargetVault("cards", map[string]string{"cards": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("c", 32)))})
	require.NoError(t, err)
	secret := alerting.TargetSecret{Address: "https://1.1.1.1/fixture"}
	sealed, err := vault.Seal(1, "feishu", secret)
	require.NoError(t, err)
	previous := system_setting.ServerAddress
	system_setting.ServerAddress = "https://console.example"
	t.Cleanup(func() { system_setting.ServerAddress = previous })
	for _, tc := range []struct{ kind, severity, color, emoji, title string }{
		{"trigger", "P0", "red", "🚨", "异常触发"},
		{"trigger", "P1", "red", "🚨", "异常触发"},
		{"trigger", "P2", "orange", "🚨", "异常触发"},
		{"trigger", "P3", "blue", "🚨", "异常触发"},
		{"repeat", "P1", "red", "⏳", "异常持续"},
		{"recovery", "P1", "green", "✅", "条件恢复"},
		{"recovery_probe", "P1", "green", "🧪", "恢复探测合格"},
		{"escalation", "P1", "purple", "📣", "未确认升级"},
		{"unacknowledged", "P2", "orange", "⏰", "待人工确认"},
		{"milestone", "P2", "orange", "💰", "消费档位"},
		{"report", "P3", "blue", "📊", "使用汇总"},
		{"report_revision", "P3", "blue", "📝", "使用汇总修订"},
		{"report_data_gap", "P3", "yellow", "⚠️", "汇总数据覆盖不完整"},
		{"test", "P3", "blue", "🔔", "通知测试"},
		{"engine_health", "P1", "red", "🛠️", "告警服务异常"},
	} {
		t.Run(tc.kind+tc.severity, func(t *testing.T) {
			event := alertNotificationFixture(t, model.AlertCondition{Metric: "success_rate", Operator: "lt", ThresholdBPS: 9500, RecoveryThresholdBPS: 9900, Window: model.AlertWindow{Timezone: "Asia/Shanghai"}}, 0, tc.kind)
			event.Severity = tc.severity
			event.CreatedAt = time.Date(2026, 11, 15, 13, 7, 28, 0, time.UTC).UnixMilli()
			if tc.kind == "engine_health" {
				event.Summary = "delivery_backlog"
			}
			vault.Client = &http.Client{Transport: alertHTTPTransport{send: func(request *http.Request) (*http.Response, error) {
				var payload map[string]any
				require.NoError(t, common.DecodeJson(request.Body, &payload))
				assert.Equal(t, "interactive", payload["msg_type"])
				card, ok := payload["card"].(map[string]any)
				require.True(t, ok)
				header, ok := card["header"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, tc.color, header["template"])
				title, ok := header["title"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, "plain_text", title["tag"])
				assert.Contains(t, title["content"], tc.emoji)
				assert.Contains(t, title["content"], tc.severity)
				assert.Contains(t, title["content"], tc.title)
				body, err := common.Marshal(card)
				require.NoError(t, err)
				assert.Contains(t, string(body), "https://console.example/alerts?event_id=29")
				assert.NotContains(t, feishuCardContents(card), "alert.")
				if tc.kind == "engine_health" {
					assert.Contains(t, feishuCardContents(card), "通知投递积压")
				}
				assert.NotContains(t, feishuCardContents(card), "1970-")
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"code":0}`))}, nil
			}}}
			_, err := vault.Deliver(context.Background(), model.AlertTarget{OwnerUserID: 1, Type: "feishu", KeyID: "cards", Ciphertext: sealed, Language: "zh-CN"}, event)
			require.NoError(t, err)
		})
	}
}

func TestAlertFeishuCardUnitsAndObjects(t *testing.T) {
	vault, err := alerting.NewTargetVault("cards", map[string]string{"cards": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("c", 32)))})
	require.NoError(t, err)
	sealed, err := vault.Seal(1, "feishu", alerting.TargetSecret{Address: "https://1.1.1.1/fixture"})
	require.NoError(t, err)
	for _, tc := range []struct {
		name, language, kind, metric, object, want, threshold, icon string
		value                                                       int64
	}{
		{"model failure", "zh-CN", "trigger", "failure_rate", "channel_model", "12.34%", "5%", "🧩", 1234},
		{"channel recovery", "en", "recovery", "success_rate", "channel", "100%", "99%", "🌐", 10000},
		{"model recovery", "zh-TW", "recovery", "duration_ms", "model", "100 ms", "10000 ms", "🧩", 100},
		{"key spending", "zh-CN", "trigger", "spend_net", "api_key", "157.34 USD", "150 USD", "🔑", 157340000},
		{"account spending", "en", "recovery", "spend_net", "account", "10 USD", "20 USD", "👤", 10000000},
		{"system count", "en", "trigger", "request_count", "system", "16", "20", "⚙️", 16},
		{"traffic change", "zh-CN", "trigger", "request_volume_change", "channel_model", "500%", "50%", "🧩", 50000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			condition := model.AlertCondition{Metric: tc.metric, Operator: "gt", ThresholdBPS: 500, RecoveryThresholdBPS: 9900, ThresholdMS: 30000, RecoveryThresholdMS: 10000, ThresholdUSD: "150", RecoveryThresholdUSD: "20", ThresholdCount: 20, Window: model.AlertWindow{Timezone: "Asia/Shanghai"}}
			if tc.metric == "success_rate" {
				condition.Operator = "lt"
			}
			if tc.metric == "request_volume_change" {
				condition.ChangeDirection = "increase"
				condition.ThresholdBPS = 5000
			}
			event := alertNotificationFixture(t, condition, tc.value, tc.kind)
			spec := model.AlertRuleSpec{Name: "usapi-gemini model test", Severity: "P1", QuotaUnit: 1000000, Condition: condition}
			config, err := common.Marshal(spec)
			require.NoError(t, err)
			event.RuleConfig = string(config)
			target := alerting.MonitoredTarget{Type: tc.object, ID: 49, Name: "usapi-gemini", Model: "gemini-3.8-flash", OwnerUserID: 1}
			if tc.object == "channel_model" {
				target.Name += " / " + target.Model
			}
			measurement := alerting.Measurement{Value: tc.value, Samples: 16, Status: "complete", WindowStart: 1794741600000, WindowEnd: 1794741660000}
			encoded, err := common.Marshal(map[string]any{"target": target, "measurement": measurement})
			require.NoError(t, err)
			event.Evidence = string(encoded)
			vault.Client = &http.Client{Transport: alertHTTPTransport{send: func(request *http.Request) (*http.Response, error) {
				var payload map[string]any
				require.NoError(t, common.DecodeJson(request.Body, &payload))
				text := feishuCardContents(payload["card"])
				assert.Contains(t, text, tc.want)
				assert.Contains(t, text, tc.threshold)
				assert.Contains(t, text, tc.icon)
				assert.NotContains(t, text, "alert.")
				if tc.object == "channel_model" || tc.object == "model" {
					assert.Contains(t, text, "gemini-3.8-flash")
				}
				if tc.metric == "success_rate" && tc.kind == "recovery" {
					assert.Contains(t, text, "≥ 99%")
				}
				if tc.kind == "recovery" && tc.metric == "duration_ms" {
					assert.Contains(t, text, "≤ 10000 ms")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"code":0}`))}, nil
			}}}
			_, err = vault.Deliver(context.Background(), model.AlertTarget{OwnerUserID: 1, Type: "feishu", KeyID: "cards", Ciphertext: sealed, Language: tc.language}, event)
			require.NoError(t, err)
		})
	}
}

func TestAlertFeishuCardRuleConditions(t *testing.T) {
	vault, err := alerting.NewTargetVault("cards", map[string]string{"cards": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("c", 32)))})
	require.NoError(t, err)
	sealed, err := vault.Seal(1, "feishu", alerting.TargetSecret{Address: "https://1.1.1.1/fixture"})
	require.NoError(t, err)
	for _, tc := range []struct {
		name, kind, mode, language string
		condition                  model.AlertCondition
		value                      int64
		want, omit                 []string
	}{
		{
			"slow count below trigger on reminder", "unacknowledged", "incident", "zh-CN",
			model.AlertCondition{Metric: "slow_request_count", Operator: "gt", ThresholdCount: 5, SlowThresholdMS: 3000, RecoveryThresholdCount: 0}, 5,
			[]string{"慢请求数量\n5", "告警阈值\n> 5", "恢复条件\n≤ 0", "单次慢请求耗时门槛\n> 3 秒", "本次提醒时的评估值"}, nil,
		},
		{
			"first output between thresholds", "repeat", "incident", "zh-CN",
			model.AlertCondition{Metric: "ttft_ms", Operator: "gte", ThresholdMS: 10000, RecoveryThresholdMS: 5000, RecoverySeconds: 30}, 8275,
			[]string{"首个有效输出延迟\n8275 ms", "告警阈值\n≥ 10000 ms", "恢复条件\n≤ 5000 ms，持续 30 秒"}, []string{"单次慢请求耗时门槛"},
		},
		{
			"slow ratio recovery", "recovery", "incident", "zh-TW",
			model.AlertCondition{Metric: "slow_request_rate", Operator: "gt", SlowThresholdMS: 3125, ThresholdBPS: 2000, HoldSeconds: 15, RecoveryThresholdBPS: 250}, 200,
			[]string{"告警閾值\n> 20%，持續 15 秒", "恢復條件\n≤ 2.5%", "單次慢請求耗時門檻\n> 3.125 秒"}, nil,
		},
		{
			"lower-bound incident", "trigger", "incident", "en",
			model.AlertCondition{Metric: "success_rate", Operator: "lte", ThresholdBPS: 9500, RecoveryThresholdBPS: 9900, RecoverySeconds: 60}, 9000,
			[]string{"Alert threshold\n≤ 95%", "Recovery condition\n≥ 99% for 60 s"}, nil,
		},
		{
			"one-shot overdue tasks", "escalation", "once", "en",
			model.AlertCondition{Metric: "task_overdue", Operator: "gte", ThresholdCount: 1, DeadlineMS: 60000}, 1,
			[]string{"Alert threshold\n≥ 1", "Age of an unfinished task\n≥ 60 s"}, []string{"Recovery condition", "Duration of a single slow request"},
		},
		{
			"milestone ignores incident timers", "milestone", "milestone", "en",
			model.AlertCondition{Metric: "spend_net", Operator: "gte", ThresholdUSD: "100", HoldSeconds: 30}, 0,
			[]string{"Alert threshold\n≥ 100 USD"}, []string{"Recovery condition", "for 30 s"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, err := common.Marshal(model.AlertRuleSpec{Condition: tc.condition, Trigger: model.AlertTrigger{Mode: tc.mode}})
			require.NoError(t, err)
			evidence, err := common.Marshal(map[string]any{"measurement": alerting.Measurement{Value: tc.value, Samples: 35, Status: "complete"}})
			require.NoError(t, err)
			event := model.AlertEvent{Kind: tc.kind, RuleConfig: string(config), Evidence: string(evidence)}
			vault.Client = &http.Client{Transport: alertHTTPTransport{send: func(request *http.Request) (*http.Response, error) {
				var payload map[string]any
				require.NoError(t, common.DecodeJson(request.Body, &payload))
				text := feishuCardContents(payload["card"])
				for _, want := range tc.want {
					assert.Contains(t, text, want)
				}
				for _, omit := range tc.omit {
					assert.NotContains(t, text, omit)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"code":0}`))}, nil
			}}}
			_, err = vault.Deliver(t.Context(), model.AlertTarget{OwnerUserID: 1, Type: "feishu", KeyID: "cards", Ciphertext: sealed, Language: tc.language}, event)
			require.NoError(t, err)
		})
	}
}

func TestAlertFeishuCardDetailsAndBounds(t *testing.T) {
	vault, err := alerting.NewTargetVault("cards", map[string]string{"cards": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("c", 32)))})
	require.NoError(t, err)
	sealed, err := vault.Seal(1, "feishu", alerting.TargetSecret{Address: "https://1.1.1.1/fixture"})
	require.NoError(t, err)
	previous := system_setting.ServerAddress
	system_setting.ServerAddress = "https://console.example"
	t.Cleanup(func() { system_setting.ServerAddress = previous })
	for _, kind := range []string{"report", "report_revision", "trigger", "recovery_probe", "malformed"} {
		t.Run(kind, func(t *testing.T) {
			name := `<at id=all></at> **literal** [name](https://attacker.example)`
			spec := model.AlertRuleSpec{Name: name, Severity: "P2", QuotaUnit: 1000000, Condition: model.AlertCondition{Metric: "spend_net", ThresholdUSD: "150", Window: model.AlertWindow{Timezone: "Asia/Shanghai"}}}
			measurement := alerting.Measurement{Value: 744720000, Samples: 120, Status: "complete"}
			switch kind {
			case "report", "report_revision":
				measurement.Report = &alerting.ReportSummary{Totals: alerting.ReportUsage{Requests: 120, InputTokens: 12345}, Keys: []alerting.ReportUsage{{TokenName: "key2", TokenID: 2, Quota: 744720000, Requests: 120}}, Backfill: true}
			case "trigger":
				spec.Condition.Metric, spec.Condition.ChangeDirection = "request_volume_change", "increase"
				measurement.Value = 50000
				measurement.Traffic = &alerting.TrafficMeasurement{Count: 6, BaselineScaled: 10000, ChangeBPS: 50000}
			}
			config, err := common.Marshal(spec)
			require.NoError(t, err)
			evidence, err := common.Marshal(map[string]any{"target": alerting.MonitoredTarget{Type: "api_key", ID: 2, OwnerUserID: 1, Name: name}, "measurement": measurement})
			require.NoError(t, err)
			event := model.AlertEvent{ID: 29, Kind: kind, Severity: "P2", RuleConfig: string(config), Evidence: string(evidence), Summary: "Fallback notification"}
			if kind == "malformed" {
				event.RuleConfig, event.Evidence = "invalid", "invalid"
				event.Summary += strings.Repeat("模型💡", 10000)
			}
			vault.Client = &http.Client{Transport: alertHTTPTransport{send: func(request *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(request.Body)
				require.NoError(t, err)
				assert.LessOrEqual(t, len(body), 20*1024)
				var payload map[string]any
				require.NoError(t, common.Unmarshal(body, &payload))
				card, ok := payload["card"].(map[string]any)
				require.True(t, ok)
				text := feishuCardContents(card)
				assert.NotContains(t, string(body), "lark_md", "untrusted text must not become card markup or @all mentions")
				assert.NotContains(t, text, "\ufffd", "truncation must preserve Unicode")
				assert.NotContains(t, text, "alert.card.")
				switch kind {
				case "report", "report_revision":
					assert.Contains(t, text, "744.72 USD")
					assert.Contains(t, text, "key2")
					assert.Contains(t, text, "12345")
					assert.Contains(t, text, "补发报告")
					assert.NotContains(t, text, "告警阈值")
					assert.Contains(t, text, name)
				case "trigger":
					assert.Contains(t, text, "500%")
					assert.Contains(t, text, "当前调用：6 次")
					assert.Contains(t, text, "基线：1 次")
				case "recovery_probe":
					assert.Contains(t, text, "恢复探测合格")
					assert.NotContains(t, text, "告警阈值")
				case "malformed":
					assert.Contains(t, text, "Fallback notification")
					assert.Contains(t, text, "…")
				}
				assert.Contains(t, string(body), "https://console.example/alerts?event_id=29")
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"code":0}`))}, nil
			}}}
			_, err = vault.Deliver(context.Background(), model.AlertTarget{OwnerUserID: 1, Type: "feishu", KeyID: "cards", Ciphertext: sealed, Language: "zh-CN"}, event)
			require.NoError(t, err)
		})
	}
}

func TestLegacyFeishuDeliveryProtocolsAndBusinessErrors(t *testing.T) {
	if service.GetHttpClient() == nil {
		service.InitHttpClient()
	}
	client := service.GetHttpClient()
	previousTransport := client.Transport
	t.Cleanup(func() { client.Transport = previousTransport })
	for _, tc := range []struct {
		name, secret, body string
		status             int
		wantError          bool
	}{
		{name: "unsigned success", body: `{"code":0}`, status: 200},
		{name: "signed success", secret: "test-signing-secret", body: `{"code":0}`, status: 200},
		{name: "legacy response", body: `{"StatusCode":0}`, status: 200},
		{name: "business rejection", body: `{"code":19021,"msg":"private-response"}`, status: 200, wantError: true},
		{name: "legacy rejection", body: `{"StatusCode":19021}`, status: 200, wantError: true},
		{name: "missing code", body: `{}`, status: 200, wantError: true},
		{name: "empty body", status: 204, wantError: true},
		{name: "invalid JSON", body: `invalid-private-response`, status: 200, wantError: true},
		{name: "oversized body", body: `{"code":0}` + strings.Repeat(" ", 65536), status: 200, wantError: true},
		{name: "HTTP rejection", body: `{"code":0}`, status: 503, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.Transport = alertHTTPTransport{send: func(request *http.Request) (*http.Response, error) {
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
				assert.Empty(t, request.Header.Get("X-Webhook-Signature"))
				var payload map[string]any
				require.NoError(t, common.DecodeJson(request.Body, &payload))
				assert.Equal(t, "text", payload["msg_type"])
				assert.Equal(t, map[string]any{"text": "Test alert"}, payload["content"])
				if tc.secret == "" {
					assert.NotContains(t, payload, "timestamp")
					assert.NotContains(t, payload, "sign")
				} else {
					stamp, ok := payload["timestamp"].(string)
					require.True(t, ok)
					seconds, err := strconv.ParseInt(stamp, 10, 64)
					require.NoError(t, err)
					assert.Positive(t, seconds)
					mac := hmac.New(sha256.New, []byte(stamp+"\n"+tc.secret))
					assert.Equal(t, base64.StdEncoding.EncodeToString(mac.Sum(nil)), payload["sign"])
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			}}
			err := service.SendFeishuNotifyContext(context.Background(), "https://notify.example/hook/private-token", tc.secret, dto.FeishuNotify{MsgType: "text", Content: dto.FeishuContent{Text: "Test alert"}})
			if tc.wantError {
				require.Error(t, err)
				assert.NotContains(t, err.Error(), "private-response")
				assert.NotContains(t, err.Error(), "private-token")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func testAlertRunningAction(t *testing.T, rule model.AlertRule, action, key, worker string) model.AlertJob {
	t.Helper()
	now := time.Now()
	job := model.AlertJob{RuleID: rule.ID, RuleRevision: rule.Revision, Kind: "action", Action: action, DedupKey: key, Status: "running", LastError: "claimed_before_dispatch", Attempts: 1, LockedBy: worker, LockedUntil: now.Add(time.Minute).UnixMilli(), ExpiresAt: now.Add(5 * time.Minute).UnixMilli()}
	require.NoError(t, model.DB.Create(&job).Error)
	t.Cleanup(func() { assert.NoError(t, model.DB.Delete(&job).Error) })
	return job
}

// Advance only a confirmed ticket for this job. Keep actual worker leases,
// queue timestamps and all rule/condition checks on the normal code path.
func testMatureAlertAction(t *testing.T, job model.AlertJob, channelID, tokenID int) {
	t.Helper()
	subject := fmt.Sprintf("channel/%d#job/%d", channelID, job.ID)
	if tokenID > 0 {
		subject = fmt.Sprintf("token/%d#job/%d", tokenID, job.ID)
	}
	result := model.DB.Model(&model.AlertAdmissionGuard{}).Where("subject = ? AND revision > 0", subject).UpdateColumn("revision", 1)
	require.NoError(t, result.Error)
	require.EqualValues(t, 1, result.RowsAffected)
}

func testCommitAlertHold(t *testing.T, hold *model.AlertDisableHold, rule model.AlertRule) {
	t.Helper()
	job := testAlertRunningAction(t, rule, "disable_"+hold.TargetType, model.AlertIdentity("fixture", hold.DedupKey), "hold-fixture")
	wait, err := model.PrepareAlertActionTicket(t.Context(), job, hold.ChannelID, hold.TokenID)
	require.NoError(t, err)
	require.Positive(t, wait)
	testMatureAlertAction(t, job, hold.ChannelID, hold.TokenID)
	require.NoError(t, model.DB.Model(&job).UpdateColumn("last_error", "dispatch_started").Error)
	require.NoError(t, model.CommitPreparedAlertHold(t.Context(), job, hold, rule, nil))
}

func testAlertChannelIsolation(t *testing.T) {
	ctx := context.Background()
	previous := common.AlertingControlsEnabled
	common.AlertingControlsEnabled = true
	t.Cleanup(func() { common.AlertingControlsEnabled = previous })
	autoBan := 1
	channels := []model.Channel{{Id: 41, Name: "Primary channel", Type: 1, Status: common.ChannelStatusEnabled, Models: "model-a,model-b", Group: "default", AutoBan: &autoBan}, {Id: 42, Name: "Backup channel", Type: 1, Status: common.ChannelStatusEnabled, Models: "model-a,model-b", Group: "default", AutoBan: &autoBan}}
	for _, channel := range channels {
		require.NoError(t, model.DB.Create(&channel).Error)
		for _, name := range []string{"model-a", "model-b"} {
			require.NoError(t, model.DB.Create(&model.Ability{ChannelId: channel.Id, Group: "default", Model: name, Enabled: true}).Error)
		}
		require.NoError(t, model.SetAlertChannelPolicy(ctx, channel.Id, 3, "scoped", 0))
	}
	row := model.AlertRule{OwnerUserID: 0, CreatedBy: 3, UpdatedBy: 3, Name: "Local protection", Enabled: true, Revision: 1, Generation: 1, EffectiveAt: time.Now().Add(-time.Hour).UnixMilli()}
	spec := model.AlertRuleSpec{ManagementMode: "platform_enforced", Scope: model.AlertScope{Type: "channel_model", ChannelIDs: []int{41, 42}, ModelSelector: model.AlertModelSelector{Models: []string{"model-a"}}}, Actions: []model.AlertAction{{Type: "disable_channel_model", Target: "matched_entity"}}, ActionGuard: &model.AlertActionGuard{MinRemainingChannels: 1, OnNoAlternative: "notify_only"}, Recovery: model.AlertRecovery{Mode: "manual"}}
	encoded, err := common.Marshal(spec)
	require.NoError(t, err)
	row.Config = string(encoded)
	require.NoError(t, model.DB.Create(&row).Error)
	_, _, version := model.ResolveChannelModelIdentity(&channels[0], "model-a")
	target := alerting.MonitoredTarget{Type: "channel_model", ID: 41, Model: "model-a", Name: "Primary channel / model-a", ConfigVersion: version}
	engine := alerting.Engine{BootID: "action-test"}
	testAlertLeader(t, engine.BootID)
	backup := target
	backup.ID = 42
	backup.Name = "Backup channel / model-a"
	_, _, backup.ConfigVersion = model.ResolveChannelModelIdentity(&channels[1], "model-a")
	// Both channels are available when the backup action is approved. The
	// final guard must observe the competing hold committed during its wait.
	pendingBackup := testAlertRunningAction(t, row, "disable_channel_model", "action-b", engine.BootID)
	backupEvent := model.AlertEvent{ID: 1002}
	wait, err := engine.ExecuteAction(ctx, pendingBackup, row, spec, backup, backupEvent)
	require.NoError(t, err)
	require.Positive(t, wait)
	execute := func(key string, obj alerting.MonitoredTarget, eventID int64) error {
		job := testAlertRunningAction(t, row, "disable_channel_model", key, engine.BootID)
		event := model.AlertEvent{ID: eventID}
		wait, err := engine.ExecuteAction(ctx, job, row, spec, obj, event)
		require.NoError(t, err)
		require.Positive(t, wait)
		testMatureAlertAction(t, job, obj.ID, 0)
		_, err = engine.ExecuteAction(ctx, job, row, spec, obj, event)
		return err
	}
	require.NoError(t, execute("action-a", target, 1001))
	require.NoError(t, execute("action-a-replay", target, 1001))
	assert.Error(t, model.CheckChannelModelAvailability(ctx, 41, "model-a"))
	available, filterErr := model.FilterAlertAvailableChannels(ctx, []int{41, 42}, "model-a")
	require.NoError(t, filterErr)
	assert.Equal(t, []int{42}, available)
	require.NoError(t, model.CheckChannelModelAvailability(ctx, 41, "model-b"))
	require.NoError(t, model.CheckChannelModelAvailability(ctx, 42, "model-a"))
	var primary model.Channel
	require.NoError(t, model.DB.First(&primary, 41).Error)
	assert.Equal(t, common.ChannelStatusEnabled, primary.Status)
	assert.False(t, model.DisableLegacyAlertChannel(ctx, 41, "", "legacy error"), "a callback cannot widen scoped protection")
	require.NoError(t, model.CheckChannelModelAvailability(ctx, 41, "model-b"))
	testMatureAlertAction(t, pendingBackup, backup.ID, 0)
	_, err = engine.ExecuteAction(ctx, pendingBackup, row, spec, backup, backupEvent)
	var blocked *alerting.BlockedAction
	require.ErrorAs(t, err, &blocked)
	assert.Equal(t, "no_alternative", blocked.Code)
	var holds []model.AlertDisableHold
	require.NoError(t, model.DB.Where("channel_id = ? AND active = ?", 41, true).Find(&holds).Error)
	require.Len(t, holds, 1)
	// Rebuilding declared abilities cannot delete the independent hold.
	require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = ?", 41).Update("enabled", true).Error)
	assert.Error(t, model.CheckChannelModelAvailability(ctx, 41, "model-a"))
	_, err = model.ReleaseAlertHold(ctx, holds[0].ID, 1, false)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	_, err = model.ReleaseAlertHold(ctx, holds[0].ID, 3, true)
	require.NoError(t, err)
	require.NoError(t, model.CheckChannelModelAvailability(ctx, 41, "model-a"))
	// Keep this fixture out of subsequent tests' target namespaces.
	require.NoError(t, model.DB.Delete(&model.Ability{}, "channel_id IN ?", []int{41, 42}).Error)
	require.NoError(t, model.DB.Delete(&model.Channel{}, "id IN ?", []int{41, 42}).Error)
}

func testAlertTokenHolds(t *testing.T) {
	ctx := context.Background()
	previous := common.AlertingControlsEnabled
	common.AlertingControlsEnabled = true
	t.Cleanup(func() { common.AlertingControlsEnabled = previous })
	rule := model.AlertRule{Name: "Token protection", OwnerUserID: 1, CreatedBy: 1, UpdatedBy: 1, Enabled: true, Revision: 1, Generation: 1}
	require.NoError(t, model.DB.Create(&rule).Error)
	holds := []model.AlertDisableHold{{DedupKey: model.AlertIdentity("token-hold-a"), TargetKey: model.AlertIdentity("api_key", 11), TargetType: "api_key", TokenID: 11, OwnerUserID: 1, RuleID: rule.ID}, {DedupKey: model.AlertIdentity("token-hold-b"), TargetKey: model.AlertIdentity("api_key", 11), TargetType: "api_key", TokenID: 11, OwnerUserID: 1, RuleID: rule.ID}}
	for i := range holds {
		testCommitAlertHold(t, &holds[i], rule)
	}
	_, err := model.ValidateUserToken("alert-test-token")
	assert.ErrorIs(t, err, model.ErrTokenInvalid)
	_, err = model.ReleaseAlertHold(ctx, holds[0].ID, 1, false)
	require.NoError(t, err)
	held, err := model.AlertTokenHeld(ctx, 11)
	require.NoError(t, err)
	assert.True(t, held)
	// A user edits the disabled token before the final source is released.
	token, err := model.GetTokenById(11)
	require.NoError(t, err)
	version := token.AuthVersion
	require.NoError(t, token.SelectUpdate())
	_, err = model.ReleaseAlertHold(ctx, holds[1].ID, 1, false)
	require.NoError(t, err)
	token, err = model.GetTokenById(11)
	require.NoError(t, err)
	assert.Equal(t, common.TokenStatusDisabled, token.Status)
	assert.Greater(t, token.AuthVersion, version)
}

func testAlertMilestones(t *testing.T) {
	ctx := context.Background()
	row, spec, target := alertRuleFixture(t, "spend_net")
	spec.Condition.ThresholdUSD = "100"
	spec.Condition.RecoveryThresholdUSD = "0"
	spec.Condition.Window.Type = "cumulative"
	spec.Trigger.Mode = "milestone"
	spec.Trigger.StepUSD = "100"
	encoded, err := common.Marshal(spec)
	require.NoError(t, err)
	row.Config = string(encoded)
	require.NoError(t, model.DB.Model(&row).Update("config", row.Config).Error)
	engine := alerting.Engine{BootID: "milestone-worker"}
	now := time.Now()
	for i, usd := range []string{"350", "400", "250", "400", "500"} {
		quota, err := alerting.USDQuota(usd)
		require.NoError(t, err)
		m := alerting.Measurement{Status: "complete", Samples: 1, Value: quota}
		require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, m, now.Add(time.Duration(i)*time.Second)))
	}
	var events []model.AlertEvent
	require.NoError(t, model.DB.Where("rule_id = ? AND kind = ?", row.ID, "milestone").Find(&events).Error)
	require.Len(t, events, 3, "refunds must not replay already published tiers")
	// Expire these three summaries and their jobs without touching current data.
	past := time.Date(2003, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, model.DB.Model(&model.AlertEvent{}).Where("rule_id = ?", row.ID).Update("created_at", past.UnixMilli()).Error)
	require.NoError(t, model.DB.Model(&model.AlertJob{}).Where("rule_id = ?", row.ID).Updates(map[string]any{"created_at": past.UnixMilli(), "status": "succeeded"}).Error)
	require.NoError(t, common.RDB.Set(ctx, model.AlertRedisKey("history-leader"), common.AlertingBootID, time.Minute).Err())
	for range 10 {
		more, err := model.CleanAlertManagementHistory(ctx, "milestones-expire", 0, past.Add(time.Hour).UnixMilli(), true)
		require.NoError(t, err)
		if !more {
			break
		}
	}
	for _, deleted := range events {
		var receipts int64
		require.NoError(t, model.DB.Model(&model.AlertEventReceipt{}).Where("dedup_key = ?", deleted.DedupKey).Count(&receipts).Error)
		assert.Zero(t, receipts, "the compacted milestone needs no permanent receipt")
	}
	for _, usd := range []string{"400", "500", "600"} {
		quota, err := alerting.USDQuota(usd)
		require.NoError(t, err)
		require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, alerting.Measurement{Status: "complete", Samples: 1, Value: quota}, now.Add(time.Minute)))
	}
	var after []model.AlertEvent
	require.NoError(t, model.DB.Where("rule_id = ?", row.ID).Find(&after).Error)
	require.Len(t, after, 1)
	assert.EqualValues(t, 6, after[0].MilestoneFirst)
	assert.EqualValues(t, 6, after[0].MilestoneLast)
	// Authoritative committed buckets include refunds and preserve the monitored owner.
	row.EffectiveAt = now.Add(-time.Hour).Truncate(time.Hour).UnixMilli()
	target.ID, target.OwnerUserID = 421, 1
	for i, quota := range []int{175000000, -50000000, 25000000} {
		require.NoError(t, model.DB.Create(&model.QuotaData{UserID: 1, TokenId: 421, ChannelId: i + 1, CreatedAt: row.EffectiveAt / 1000, Quota: quota}).Error)
	}
	m, err := alerting.Measure(ctx, row, spec, target, now)
	require.NoError(t, err)
	assert.EqualValues(t, 150000000, m.Value)
}

func TestAlertLifecycleWithoutDebugTiming(t *testing.T) {
	oldEnabled, oldTiming := common.AlertingEnabled, common.RequestTimingEnabled
	common.AlertingEnabled = true
	common.RequestTimingEnabled = false
	t.Cleanup(func() {
		common.AlertingEnabled, common.RequestTimingEnabled = oldEnabled, oldTiming
		common.SetAlertHealthSink(nil)
	})
	var events []common.AlertHealthEvent
	common.SetAlertHealthSink(func(_ context.Context, event common.AlertHealthEvent) error {
		events = append(events, event)
		return nil
	})
	ctx, span := common.BeginAlertSpan(context.Background(), common.AlertHealthEvent{Layer: "channel_attempt", Model: "model-a", OutputCovered: true})
	common.ObserveTimingProtocol(ctx, "first_text_at_ms", true, false)
	common.ObserveTimingProtocol(ctx, "first_text_at_ms", true, false)
	assert.Empty(t, events)
	span.End(ctx, "success")
	span.End(ctx, "failure")
	require.Len(t, events, 1)
	assert.Equal(t, "finished", events[0].Kind)
	assert.NotNil(t, events[0].TTFTMS)
}

func TestAlertUpstreamErrors(t *testing.T) {
	ctx := t.Context()
	disconnected, cancel := context.WithCancel(ctx)
	cancel()
	info := &relaycommon.RelayInfo{}
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{400, `{"error":{"type":"invalid_request_error"}}`, "failure"},
		{402, `{"error":{"code":"insufficient_balance"}}`, "failure"},
		{422, `{"error":{"type":"invalid_request_error","message":"invalid thinking.type"}}`, "failure"},
		{429, `{"error":{"code":"rate_limit_exceeded"}}`, "failure"},
		{502, "Bad Gateway", "failure"},
		{504, "Gateway Timeout", "timeout"},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}
			apiErr := service.RelayErrorHandler(ctx, resp, false)
			service.ResetStatusCode(apiErr, fmt.Sprintf(`{"%d":400}`, tc.status))
			wrapped := types.NewErrorWithStatusCode(apiErr, types.ErrorCodeInvalidRequest, 400)
			assert.Equal(t, tc.want, service.AlertRelayOutcome(ctx, info, wrapped))
			assert.Equal(t, tc.want, service.AlertRelayOutcome(disconnected, info, wrapped))
		})
	}
	for _, code := range []types.ErrorCode{types.ErrorCodeInvalidRequest, types.ErrorCodeInsufficientUserQuota} {
		local := types.NewErrorWithStatusCode(errors.New("rejected before upstream"), code, 400)
		assert.Equal(t, "ignored", service.AlertRelayOutcome(ctx, info, local))
	}
	override := relaycommon.NewAPIErrorFromParamOverride(&relaycommon.ParamOverrideReturnError{StatusCode: 422})
	assert.Equal(t, "ignored", service.AlertRelayOutcome(ctx, info, override))
	assert.Equal(t, "ignored", service.AlertRelayOutcome(disconnected, info, types.NewError(context.Canceled, types.ErrorCodeDoRequestFailed)))

	t.Run("Responses JSON with HTTP 200", func(t *testing.T) {
		for _, tc := range []struct{ body, outcome string }{
			{`{"status":"failed","error":{"code":"insufficient_quota"}}`, "failure"},
			{`{"status":"failed","error":null}`, "failure"},
			{`{"status":"completed","error":null}`, "success"},
		} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "deepseek-flash"}}
			resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
			_, apiErr := openai.OaiResponsesHandler(c, info, resp)
			assert.Equal(t, tc.outcome, service.AlertRelayOutcome(ctx, info, apiErr))
		}
	})

	t.Run("stream terminal reason", func(t *testing.T) {
		for reason, outcome := range map[string]string{"content_filter": "failure", "max_output_tokens": "success"} {
			stream := relaycommon.NewStreamStatus()
			stream.MarkIncomplete(reason)
			assert.Equal(t, outcome, service.AlertRelayOutcome(ctx, &relaycommon.RelayInfo{StreamStatus: stream}, nil))
		}
	})

	t.Run("error frame followed by DONE", func(t *testing.T) {
		old := constant.StreamingTimeout
		constant.StreamingTimeout = 30
		t.Cleanup(func() { constant.StreamingTimeout = old })
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{IsStream: true, StartTime: time.Now(), ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "deepseek-flash"}, RelayFormat: types.RelayFormatOpenAI}
		resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {\"error\":{\"type\":\"invalid_request_error\"}}\n\ndata: [DONE]\n\n"))}
		_, apiErr := openai.OaiStreamHandler(c, info, resp)
		assert.Equal(t, "failure", service.AlertRelayOutcome(ctx, info, apiErr))
	})

	t.Run("disconnect after provider rejection", func(t *testing.T) {
		old := common.AlertingEnabled
		common.AlertingEnabled = true
		t.Cleanup(func() { common.AlertingEnabled = old; common.SetAlertHealthSink(nil) })
		var outcome string
		common.SetAlertHealthSink(func(_ context.Context, event common.AlertHealthEvent) error {
			if event.Kind == "finished" {
				outcome = event.Outcome
			}
			return nil
		})
		router := gin.New()
		router.POST("/", middleware.AlertLifecycle(), func(c *gin.Context) {
			c.Set("id", 1)
			resp := &http.Response{StatusCode: 422, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error"}}`))}
			apiErr := service.RelayErrorHandler(c.Request.Context(), resp, false)
			c.Set("alert_outcome", service.AlertRelayOutcome(c.Request.Context(), info, apiErr))
		})
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(disconnected, http.MethodPost, "/", nil))
		assert.Equal(t, "failure", outcome)
	})

	t.Run("task rejection", func(t *testing.T) {
		assert.Equal(t, "ignored", service.AlertTaskOutcome(info, &taskdto.TaskError{LocalError: true, StatusCode: 422}))
		assert.Equal(t, "failure", service.AlertTaskOutcome(info, &taskdto.TaskError{StatusCode: 422}))
		assert.Equal(t, "timeout", service.AlertTaskOutcome(info, &taskdto.TaskError{StatusCode: 504}))
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		for _, status := range []int{200, 422, 502} {
			response := &taskdto.MidjourneyResponseWithStatusCode{StatusCode: status, Response: taskdto.MidjourneyResponse{Code: 4}}
			assert.False(t, service.FinishMidjourneyAttempt(c, nil, response, nil))
			assert.Equal(t, "failure", c.GetString("alert_outcome"))
		}
	})
}

func testUpstreamChannelSuccessRate(t *testing.T) {
	ctx := t.Context()
	channel := model.Channel{Id: 60, Name: "DeepSeek", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeDeepSeek, Models: "deepseek-flash", Group: "default"}
	require.NoError(t, model.DB.Create(&channel).Error)
	target := model.AlertTarget{Name: "Test destination", Type: "email", Enabled: true, Revision: 1}
	require.NoError(t, model.DB.Create(&target).Error)
	spec := model.AlertRuleSpec{
		Name: "Channel success rate", Category: "health", Severity: "P1", Enabled: true, ManagementMode: "platform_enforced",
		Scope:     model.AlertScope{Type: "channel", Selector: "ids", ChannelIDs: []int{60}, GroupMode: "per_entity"},
		Condition: model.AlertCondition{Metric: "success_rate", Operator: "lt", ThresholdBPS: 9500, RecoveryThresholdBPS: 9900, MinSamples: 5, HoldSeconds: 30, Window: model.AlertWindow{Type: "rolling", DurationSeconds: 300}},
		Trigger:   model.AlertTrigger{Mode: "incident", RepeatSeconds: 1800}, Notify: model.AlertNotify{TargetIDs: []int64{target.ID}}, Recovery: model.AlertRecovery{Mode: "manual"},
	}
	rule, err := alerting.SaveRule(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 0, 0, 0, spec)
	require.NoError(t, err)
	spec, err = model.AlertRuleConfig(*rule)
	require.NoError(t, err)
	end := time.Now().Truncate(time.Minute)
	rule.EffectiveAt = end.Add(-10 * time.Minute).UnixMilli()
	require.NoError(t, model.DB.Model(rule).Update("effective_at", rule.EffectiveAt).Error)
	monitored, err := alerting.ResolveTargets(ctx, *rule, spec)
	require.NoError(t, err)
	require.Len(t, monitored, 1)
	key, _, version := model.ResolveChannelModelIdentity(&channel, "deepseek-flash")
	var facts []model.AlertObservation
	for i := range 5 {
		resp := &http.Response{StatusCode: 422, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"Invalid thinking.type","type":"invalid_request_error"}}`))}
		outcome := service.AlertRelayOutcome(ctx, &relaycommon.RelayInfo{}, service.RelayErrorHandler(ctx, resp, false))
		at := end.Add(-time.Duration(i+1) * time.Second).UnixMilli()
		facts = append(facts, model.AlertObservation{ID: model.AlertIdentity("deepseek-422", i), SourceID: model.AlertIdentity("deepseek-attempt", i), Namespace: "health", Kind: "finished", Layer: "channel_attempt", Sequence: 1, OccurredAt: at, StartedAt: at - 10, ChannelID: channel.Id, ModelKey: key, ConfigVersion: version, UserID: 1, TokenID: 11, SampleClass: "production", Outcome: outcome, AttributionCovered: true})
	}
	testAlertFeedMinutes(t, end.Add(-5*time.Minute), end, facts)
	now := end.Add(36 * time.Second)
	m, err := alerting.Measure(ctx, *rule, spec, monitored[0], now)
	require.NoError(t, err)
	require.Equal(t, "complete", m.Status)
	assert.EqualValues(t, 5, m.Samples)
	assert.Zero(t, m.Value)
	engine := alerting.Engine{}
	require.NoError(t, engine.ApplyMeasurement(ctx, *rule, spec, monitored[0], m, now))
	var state model.AlertRuleState
	require.NoError(t, model.DB.Where("rule_id = ?", rule.ID).First(&state).Error)
	assert.Equal(t, "pending", state.Status)
	require.NoError(t, engine.ApplyMeasurement(ctx, *rule, spec, monitored[0], m, now.Add(30*time.Second)))
	var event model.AlertEvent
	require.NoError(t, model.DB.Where("rule_id = ? AND kind = ?", rule.ID, "trigger").First(&event).Error)
	assert.Equal(t, now.Add(30*time.Second).UnixMilli(), event.ConditionSatisfiedAt)
}

func alertRuleFixture(t *testing.T, metric string) (model.AlertRule, model.AlertRuleSpec, alerting.MonitoredTarget) {
	t.Helper()
	now := time.Now()
	target := model.AlertTarget{OwnerUserID: 1, Name: "Operations", Type: "email", Enabled: true, Revision: 1}
	require.NoError(t, model.DB.Create(&target).Error)
	spec := model.AlertRuleSpec{Name: "Business latency", Category: "health", Severity: "P1", Enabled: true, ManagementMode: "user_managed", Scope: model.AlertScope{Type: "api_key", Selector: "ids", EntityIDs: []int{11}, GroupMode: "per_entity"}, Condition: model.AlertCondition{Metric: metric, Aggregation: "p95", LatencyBasis: "gateway_request", Operator: "gt", ThresholdMS: 30000, RecoveryThresholdMS: 10000, SlowThresholdMS: 30000, ThresholdBPS: 500, RecoveryThresholdBPS: 200, MinSamples: 2, Window: model.AlertWindow{Type: "rolling", DurationSeconds: 300, Timezone: "Asia/Shanghai"}}, Trigger: model.AlertTrigger{Mode: "incident", RepeatSeconds: 1800}, Notify: model.AlertNotify{TargetIDs: []int64{target.ID}, OnRecovery: true}, Recovery: model.AlertRecovery{Mode: "manual"}}
	if metric == "spend_net" {
		spec.Condition.ThresholdUSD = "100"
		spec.Condition.RecoveryThresholdUSD = "0"
	}
	row, err := alerting.SaveRule(context.Background(), alerting.Actor{ID: 3, Role: common.RoleRootUser}, 1, 0, 0, spec)
	require.NoError(t, err)
	row.EffectiveAt = now.Add(-10 * time.Minute).UnixMilli()
	require.NoError(t, model.DB.Model(row).Update("effective_at", row.EffectiveAt).Error)
	spec, err = model.AlertRuleConfig(*row)
	require.NoError(t, err)
	return *row, spec, alerting.MonitoredTarget{Type: "api_key", ID: 11, OwnerUserID: 1, Name: "business"}
}

func testAlertIncident(t *testing.T) {
	ctx := context.Background()
	row, spec, target := alertRuleFixture(t, "duration_ms")
	end := time.Now().Truncate(time.Minute)
	now := end.Add(36 * time.Second)
	var facts []model.AlertObservation
	for i, duration := range []int64{3000, 4000, 90000, 100000} {
		o := model.AlertObservation{ID: model.AlertIdentity("latency", i), Namespace: "health", SourceID: model.AlertIdentity("latency-life", i), Kind: "finished", Layer: "request", Sequence: 1, OccurredAt: now.Add(-time.Minute).UnixMilli() + int64(i), StartedAt: now.Add(-3 * time.Minute).UnixMilli(), UserID: 1, TokenID: 11, RequestID: fmt.Sprintf("request-%d", i), SampleClass: "production", Outcome: "success", DurationMS: &duration, AttributionCovered: true}
		facts = append(facts, o)
	}
	testAlertFeedMinutes(t, end.Add(-5*time.Minute), end, facts)
	m, err := alerting.Measure(ctx, row, spec, target, now)
	require.NoError(t, err)
	assert.Equal(t, "complete", m.Status)
	assert.EqualValues(t, 100000, m.Value)
	engine := alerting.Engine{BootID: "test-worker"}
	for range 2 {
		require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, m, now))
	}
	var events []model.AlertEvent
	require.NoError(t, model.DB.Where("rule_id = ?", row.ID).Find(&events).Error)
	require.Len(t, events, 1)
	assert.Equal(t, "business", events[0].TargetName)
	var jobs []model.AlertJob
	require.NoError(t, model.DB.Where("rule_id = ?", row.ID).Find(&jobs).Error)
	require.Len(t, jobs, 1)
	testAlertLeader(t, engine.BootID)
	engine.Deliver = func(context.Context, model.AlertTarget, model.AlertEvent) (int, error) {
		return 0, errors.New("https://secret.example/hook?token=usable-secret")
	}
	require.NoError(t, engine.RunJobs(ctx, "notify", now))
	require.NoError(t, model.DB.First(&jobs[0], jobs[0].ID).Error)
	assert.Equal(t, "unknown", jobs[0].Status)
	assert.NotContains(t, jobs[0].LastError, "usable-secret")
	m.Value = 3000
	require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, m, now.Add(time.Second)))
	var incident model.AlertIncident
	require.NoError(t, model.DB.First(&incident, events[0].IncidentID).Error)
	assert.Equal(t, "resolved", incident.Status)
	changed := spec
	changed.Scope.EntityIDs = []int{9999}
	_, err = alerting.SaveRule(ctx, alerting.Actor{ID: 1, Role: 1}, 1, 0, 0, changed)
	assert.Error(t, err)
	_, err = alerting.SaveRule(ctx, alerting.Actor{ID: 2, Role: 1}, 1, row.ID, row.Revision, spec)
	assert.ErrorIs(t, err, alerting.ErrForbidden)
	_, err = alerting.SaveRule(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 1, row.ID, row.Revision+1, spec)
	assert.ErrorIs(t, err, model.ErrAlertConflict)
}

func testAlertPeriodWatermark(t *testing.T) {
	ctx := context.Background()
	loc, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	for _, period := range []string{"hour", "day", "month"} {
		t.Run(period, func(t *testing.T) {
			boundary := time.Date(2026, 11, 1, 0, 0, 0, 0, loc)
			now := boundary.Add(2 * time.Second)
			row, spec, target := alertRuleFixture(t, "spend_net")
			token := model.Token{UserId: 1, Name: "Period " + period, Key: "period-" + period, Status: common.TokenStatusEnabled}
			require.NoError(t, model.DB.Create(&token).Error)
			target.ID, spec.Scope.EntityIDs = token.Id, []int{token.Id}
			spec.Condition.Window = model.AlertWindow{Type: period, Timezone: "Asia/Shanghai"}
			spec.Condition.MinSamples = 0
			spec.Trigger.Mode = "once_per_period"
			row.EffectiveAt = boundary.AddDate(0, -2, 0).UnixMilli()
			encoded, err := common.Marshal(spec)
			require.NoError(t, err)
			require.NoError(t, model.DB.Model(&row).Updates(map[string]any{"effective_at": row.EffectiveAt, "config": string(encoded)}).Error)
			quota, err := alerting.USDQuota("200")
			require.NoError(t, err)
			engine := alerting.Engine{BootID: "period-test"}
			// Use the committed measurement window for dedup even if the
			// evaluator runs on the opposite side of a civil-period boundary.
			for _, at := range []time.Time{boundary.Add(-time.Minute), boundary.Add(-time.Minute), boundary.Add(time.Minute), boundary.Add(-time.Minute), boundary.Add(time.Minute)} {
				start, end, _, err := alerting.WindowBounds(row, spec.Condition, at)
				require.NoError(t, err)
				require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, alerting.Measurement{Status: "complete", Value: quota, Samples: 1, WindowStart: start, WindowEnd: end}, now))
			}
			var events []model.AlertEvent
			require.NoError(t, model.DB.Where("rule_id = ? AND kind = ?", row.ID, "trigger").Find(&events).Error)
			require.Len(t, events, 2)

		})
	}
}

func testAlertRecurrentRecovery(t *testing.T) {
	ctx := context.Background()
	row, spec, target := alertRuleFixture(t, "duration_ms")
	spec.Condition.RecoverySeconds = 60
	engine := alerting.Engine{BootID: "recurrent-worker"}
	now := time.Now()
	for _, step := range []struct {
		seconds int
		value   int64
		status  string
	}{
		{0, 90000, "firing"},
		{15, 1000, "firing"},
		{75, 1000, "resolved"},
		{90, 90000, "firing"},
		{105, 1000, "firing"},
		{164, 1000, "firing"},
		{165, 1000, "resolved"},
	} {
		require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, alerting.Measurement{Status: "complete", Value: step.value, Samples: 10}, now.Add(time.Duration(step.seconds)*time.Second)))
		var state model.AlertRuleState
		require.NoError(t, model.DB.Where("rule_id = ?", row.ID).First(&state).Error)
		assert.Equal(t, step.status, state.Status, "at %d seconds", step.seconds)
		if step.status == "resolved" {
			assert.Zero(t, state.RecoveryAt)
		}
	}
	var incidents []model.AlertIncident
	require.NoError(t, model.DB.Where("rule_id = ?", row.ID).Find(&incidents).Error)
	require.Len(t, incidents, 2)
	for _, incident := range incidents {
		assert.Equal(t, "resolved", incident.Status)
		assert.Positive(t, incident.ResolvedAt)
	}
}

func testAlertMinuteHold(t *testing.T) {
	ctx := context.Background()
	row, spec, target := alertRuleFixture(t, "failure_rate")
	t.Cleanup(func() { require.NoError(t, model.DB.Model(&row).Update("enabled", false).Error) })
	spec.Condition.Window.DurationSeconds = 60
	spec.Condition.MinSamples = 1
	spec.Condition.HoldSeconds, spec.Condition.RecoverySeconds = 3, 3
	saved, err := alerting.SaveRule(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 1, row.ID, row.Revision, spec)
	require.NoError(t, err)
	end := time.Now().Truncate(time.Minute)
	require.NoError(t, model.DB.Model(saved).Updates(map[string]any{"effective_at": end.Add(-time.Hour).UnixMilli(), "next_evaluation_at": 0}).Error)
	engine := alerting.Engine{BootID: "short-hold"}
	for i, outcome := range []string{"failure", "success", "success"} {
		until := end.Add(time.Duration(i) * time.Minute)
		now := until.Add(36 * time.Second)
		fact := model.AlertObservation{ID: model.AlertIdentity("short-hold", i), SourceID: model.AlertIdentity("short-hold-source", i), Namespace: "health", Kind: "finished", Layer: "request", Sequence: 1, OccurredAt: until.Add(-time.Second).UnixMilli(), UserID: 1, TokenID: target.ID, SampleClass: "production", Outcome: outcome, AttributionCovered: true}
		testAlertFeedMinutes(t, until.Add(-time.Minute), until, []model.AlertObservation{fact})
		require.NoError(t, engine.Evaluate(ctx, now))
		require.NoError(t, model.DB.First(saved, saved.ID).Error)
		assert.Equal(t, now.Add(3*time.Second).UnixMilli(), saved.NextEvaluationAt)
		require.NoError(t, engine.Evaluate(ctx, now.Add(2*time.Second)))
		var count int64
		require.NoError(t, model.DB.Model(&model.AlertEvent{}).Where("rule_id = ?", row.ID).Count(&count).Error)
		assert.EqualValues(t, min(i, 1), count)
		if i == 1 {
			// A lost input discovered between the two checks blocks recovery.
			require.NoError(t, model.AlertLogDB().Model(&model.AlertCoverageMinute{}).Where("occurred_at = ?", until.Add(-time.Minute).UnixMilli()).Update("complete", false).Error)
		}
		require.NoError(t, engine.Evaluate(ctx, now.Add(15*time.Second)))
		var events []model.AlertEvent
		require.NoError(t, model.DB.Where("rule_id = ?", row.ID).Order("id").Find(&events).Error)
		if i == 1 {
			require.Len(t, events, 1)
			continue
		}
		require.Len(t, events, 1+i/2)
		event := events[len(events)-1]
		assert.Equal(t, now.UnixMilli(), event.ThresholdCrossedAt)
		assert.Equal(t, now.Add(3*time.Second).UnixMilli(), event.ConditionSatisfiedAt)
		assert.Equal(t, now.Add(15*time.Second).UnixMilli(), event.CreatedAt)
	}
	// A worker outage cannot satisfy a fresh timer for the next incident.
	late := end.Add(5 * time.Minute)
	bad := alerting.Measurement{Status: "complete", Samples: 3, Value: 10000}
	require.NoError(t, engine.ApplyMeasurement(ctx, *saved, spec, target, bad, late))
	require.NoError(t, engine.ApplyMeasurement(ctx, *saved, spec, target, bad, late.Add(3*time.Minute)))
	var state model.AlertRuleState
	require.NoError(t, model.DB.Where("rule_id = ?", row.ID).First(&state).Error)
	assert.Equal(t, "pending", state.Status)
	assert.Equal(t, late.Add(3*time.Minute).UnixMilli(), state.PendingAt)
	// After a backwards clock step even a future-dated next evaluation must
	// be picked up, without credit for the previously pending interval.
	require.NoError(t, model.DB.Model(saved).Updates(map[string]any{"last_evaluated_at": late.Add(3 * time.Minute).UnixMilli(), "next_evaluation_at": late.Add(4 * time.Minute).UnixMilli()}).Error)
	at := late.Add(-time.Minute)
	failure := model.AlertObservation{ID: "after-clock-step", SourceID: "after-clock-step", Namespace: "health", Kind: "finished", Layer: "request", Sequence: 1, OccurredAt: at.Add(-time.Second).UnixMilli(), UserID: 1, TokenID: target.ID, SampleClass: "production", Outcome: "failure", AttributionCovered: true}
	testAlertFeedMinutes(t, at.Add(-time.Minute), at, []model.AlertObservation{failure})
	now := at.Add(36 * time.Second)
	require.NoError(t, engine.EvaluateSince(ctx, now, at.Add(-time.Minute)))
	require.NoError(t, model.DB.First(&state, "id = ?", state.ID).Error)
	assert.Equal(t, "pending", state.Status)
	assert.Equal(t, now.UnixMilli(), state.PendingAt)
	require.NoError(t, engine.EvaluateSince(ctx, now.Add(3*time.Second), at))
	require.NoError(t, model.DB.First(&state, "id = ?", state.ID).Error)
	assert.Equal(t, "warming_up", state.DataStatus)
	assert.Zero(t, state.PendingAt)

	// A system query really can change within a minute. The sole failure
	// ages out of this exact 90-second window before its 3-second recheck.
	spec.Scope = model.AlertScope{Type: "system"}
	spec.ManagementMode, spec.Category = "platform_enforced", "system"
	spec.Condition.Metric, spec.Condition.TaskType = "task_failure_count", model.SystemTaskTypeModelUpdate
	spec.Condition.Window.DurationSeconds = 90
	spec.Condition.Operator, spec.Condition.ThresholdCount = "gt", 0
	system, err := alerting.SaveRule(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 0, 0, 0, spec)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, model.DB.Model(system).Update("enabled", false).Error) })
	first := end.Add(15 * time.Minute)
	taskAt := first.Add(-89 * time.Second).Unix()
	require.NoError(t, model.DB.Create(&model.SystemTask{TaskID: "alert-second-window", Type: spec.Condition.TaskType, Status: model.SystemTaskStatusFailed, CreatedAt: taskAt, UpdatedAt: taskAt}).Error)
	require.NoError(t, engine.Evaluate(ctx, first))
	var systemState model.AlertRuleState
	require.NoError(t, model.DB.Where("rule_id = ?", system.ID).First(&systemState).Error)
	assert.Equal(t, "pending", systemState.Status)
	require.NoError(t, engine.Evaluate(ctx, first.Add(3*time.Second)))
	require.NoError(t, model.DB.First(&systemState, "id = ?", systemState.ID).Error)
	assert.Equal(t, "normal", systemState.Status)
	assert.Zero(t, systemState.IncidentID)
}

func testAlertOnceEscalation(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ mode, stop string }{{"once", ""}, {"once_per_period", ""}, {"once", "acknowledged_at"}, {"once", "closed_at"}} {
		t.Run(tc.mode+"/"+tc.stop, func(t *testing.T) {
			row, spec, target := alertRuleFixture(t, "duration_ms")
			spec.Trigger.Mode, spec.Acknowledgement.Required = tc.mode, true
			spec.Condition.Window = model.AlertWindow{Type: "day", Timezone: "Asia/Shanghai"}
			now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
			engine := alerting.Engine{BootID: "once-worker"}
			m := alerting.Measurement{Status: "complete", Value: 90000, Samples: 10}
			for _, seconds := range []int{0, 301, 302} {
				require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, m, now.Add(time.Duration(seconds)*time.Second)))
			}
			if tc.stop != "" {
				require.NoError(t, model.DB.Model(&model.AlertIncident{}).Where("rule_id = ?", row.ID).Update(tc.stop, now.Add(303*time.Second).UnixMilli()).Error)
			}
			for _, seconds := range []int{601, 602} {
				require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, m, now.Add(time.Duration(seconds)*time.Second)))
			}
			for kind, want := range map[string]int64{"trigger": 1, "unacknowledged": 1, "escalation": 1} {
				if kind == "escalation" && tc.stop != "" {
					want = 0
				}
				var count int64
				require.NoError(t, model.DB.Model(&model.AlertEvent{}).Where("rule_id = ? AND kind = ?", row.ID, kind).Count(&count).Error)
				assert.Equal(t, want, count, kind)
			}
		})
	}
}

func testAlertRealtimeCoverage(t *testing.T) {
	ctx := context.Background()
	oldEnabled, oldControls := common.AlertingEnabled, common.AlertingControlsEnabled
	common.AlertingEnabled, common.AlertingControlsEnabled = true, true
	t.Cleanup(func() {
		common.AlertingEnabled, common.AlertingControlsEnabled = oldEnabled, oldControls
		common.SetAlertHealthSink(nil)
	})
	baseURL := "https://custom-upstream.example.com"
	channel := model.Channel{Name: "Realtime custom endpoint", Type: 1, Status: common.ChannelStatusEnabled, Models: "gpt-realtime", BaseURL: &baseURL, Group: "default", OtherSettings: "{}"}
	require.NoError(t, model.DB.Create(&channel).Error)
	token := model.Token{UserId: 1, Name: "Realtime coverage", Key: "realtime-coverage-key", Status: common.TokenStatusEnabled}
	require.NoError(t, model.DB.Create(&token).Error)
	var terminal common.AlertHealthEvent
	common.SetAlertHealthSink(func(_ context.Context, event common.AlertHealthEvent) error {
		if event.Kind == "finished" && event.Layer == "channel_attempt" {
			terminal = event
		}
		return nil
	})
	tracker := service.NewRealtimeAlertTracker(common.AlertHealthEvent{UserID: 1, TokenID: token.Id, ChannelID: channel.Id, Model: "gpt-realtime"})
	require.NoError(t, tracker.Admit(ctx, "response.create"))
	tracker.Observe(ctx, "response.done", "completed", false)
	assert.Equal(t, "finished", terminal.Kind)
	assert.Equal(t, "success", terminal.Outcome)
	assert.Equal(t, channel.Id, terminal.ChannelID)
	assert.Equal(t, token.Id, terminal.TokenID)
	require.NoError(t, tracker.AdmitEvent(ctx, "response.create", "inference-2"))
	tracker.ObserveError(ctx, "session-update")
	assert.Equal(t, "success", terminal.Outcome)
	tracker.ObserveError(ctx, "inference-2")
	assert.Equal(t, "failure", terminal.Outcome)
	tracker.Observe(ctx, "response.done", "completed", false)
	assert.Equal(t, "failure", terminal.Outcome)
	_, _, initialVersion := model.ResolveChannelModelIdentity(&channel, "gpt-realtime")
	require.NoError(t, model.DB.Model(&channel).Update("base_url", "https://replacement.example.com").Error)
	assert.ErrorContains(t, tracker.Admit(ctx, "response.create"), "reconnect")
	handshake := service.NewRealtimeAlertTracker(common.AlertHealthEvent{ChannelID: channel.Id, Model: "gpt-realtime", ConfigVersion: initialVersion})
	assert.ErrorContains(t, handshake.Admit(ctx, "response.create"), "reconnect")
	require.NoError(t, model.DB.Model(&channel).Update("status", common.ChannelStatusManuallyDisabled).Error)
	assert.ErrorContains(t, tracker.Admit(ctx, "response.create"), "unavailable")
}

func testAlertRootTargets(t *testing.T) {
	ctx := context.Background()
	row, spec, _ := alertRuleFixture(t, "duration_ms")
	ownTargetID := spec.Notify.TargetIDs[0]
	var targets []model.AlertTarget
	for i := range 205 {
		targets = append(targets, model.AlertTarget{OwnerUserID: 2, Name: fmt.Sprintf("root-picker-%03d", i), Type: "email", Enabled: true, Revision: 1, Ciphertext: "private-fixture-ciphertext"})
	}
	require.NoError(t, model.DB.Create(&targets).Error)
	t.Cleanup(func() {
		require.NoError(t, model.DB.Where("name LIKE ?", "root-picker-%").Delete(&model.AlertTarget{}).Error)
	})
	actorID, actorRole := 3, common.RoleRootUser
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("id", actorID); c.Set("role", actorRole); c.Next() })
	router.GET("/targets", controller.ListAlertTargets)
	list := func(path string, expected int) []model.AlertTarget {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, expected, response.Code, response.Body.String())
		assert.NotContains(t, response.Body.String(), "private-fixture-ciphertext")
		if expected != http.StatusOK {
			return nil
		}
		var result struct {
			Data []model.AlertTarget `json:"data"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
		return result.Data
	}
	first := list("/targets?scope=all&q=root-picker&limit=200", http.StatusOK)
	require.Len(t, first, 200)
	second := list(fmt.Sprintf("/targets?scope=all&q=root-picker&limit=200&before_id=%d", first[len(first)-1].ID), http.StatusOK)
	require.Len(t, second, 5)
	assert.Equal(t, targets[0].ID, second[len(second)-1].ID)
	matched := list(fmt.Sprintf("/targets?scope=all&q=%d", targets[0].ID), http.StatusOK)
	matchedIDs := make([]int64, len(matched))
	for i := range matched {
		matchedIDs[i] = matched[i].ID
	}
	assert.Contains(t, matchedIDs, targets[0].ID)
	assert.Len(t, list(fmt.Sprintf("/targets?scope=all&ids=%d,%d", targets[0].ID, targets[204].ID), http.StatusOK), 2)
	list("/targets?scope=all&ids=invalid", http.StatusBadRequest)
	list("/targets?scope=all&ids="+strings.TrimSuffix(strings.Repeat("1,", 21), ","), http.StatusBadRequest)
	spec.Notify.TargetIDs = []int64{targets[0].ID}
	spec.Acknowledgement.EscalationTargetIDs = []int64{targets[204].ID}
	spec.ManagementMode = "user_managed"
	saved, err := alerting.SaveRule(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 1, row.ID, row.Revision, spec)
	require.NoError(t, err)
	stored, err := model.AlertRuleConfig(*saved)
	require.NoError(t, err)
	assert.Equal(t, "platform_enforced", stored.ManagementMode)
	assert.False(t, alerting.CanManage(alerting.Actor{ID: 1, Role: common.RoleCommonUser}, *saved))
	actorID, actorRole = 1, common.RoleCommonUser
	list("/targets?scope=all", http.StatusForbidden)
	assert.Empty(t, list(fmt.Sprintf("/targets?ids=%d", targets[0].ID), http.StatusOK))
	assert.Empty(t, list(fmt.Sprintf("/targets?q=%d", targets[0].ID), http.StatusOK))
	for _, escalation := range []bool{false, true} {
		candidate := spec
		if escalation {
			candidate.Notify.TargetIDs = []int64{ownTargetID}
		}
		err := alerting.Validate(ctx, alerting.Actor{ID: 1, Role: common.RoleCommonUser}, 1, &candidate)
		require.ErrorIs(t, err, alerting.ErrForbidden)
		var field *alerting.RuleTargetValidationError
		require.ErrorAs(t, err, &field)
		if escalation {
			assert.Equal(t, "acknowledgement.escalation_target_ids", field.Field)
		} else {
			assert.Equal(t, "notify.target_ids", field.Field)
		}
	}
}

func testAlertHTTPIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	row, _, _ := alertRuleFixture(t, "duration_ms")
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("id", 2); c.Set("role", common.RoleCommonUser); c.Next() })
	router.GET("/rules/:id", controller.GetAlertRule)
	router.GET("/rules", controller.ListAlertRules)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/rules/%d", row.ID), nil))
	assert.Equal(t, http.StatusNotFound, response.Code)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/rules?token_id=11", nil))
	assert.Equal(t, http.StatusNotFound, response.Code, "an object link cannot reveal another user's Key or rules")
	require.NoError(t, model.DB.Create(&model.Token{Id: 24, UserId: 2, Name: "Own linked Key", Key: "own-linked-key"}).Error)
	spec, err := model.AlertRuleConfig(row)
	require.NoError(t, err)
	spec.Scope.EntityIDs = []int{24}
	encoded, err := common.Marshal(spec)
	require.NoError(t, err)
	own := model.AlertRule{OwnerUserID: 2, Name: "Own related rule", Revision: 1, Generation: 1, Config: string(encoded)}
	require.NoError(t, model.DB.Create(&own).Error)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/rules?token_id=24", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var related struct {
		Data []struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &related))
	require.Len(t, related.Data, 1)
	assert.Equal(t, own.ID, related.Data[0].ID)
}

func testAlertRuleList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var rows []model.AlertRule
	for i := range 205 {
		spec := model.AlertRuleSpec{Name: fmt.Sprintf("list-fixture-%03d", i), Severity: "P1", Enabled: true, ManagementMode: "platform_enforced", Scope: model.AlertScope{Type: "channel"}, Condition: model.AlertCondition{Metric: "success_rate"}}
		if i > 0 {
			spec.Severity, spec.Scope.Type, spec.Condition.Metric = "P2", "account", "request_count"
		}
		encoded, err := common.Marshal(spec)
		require.NoError(t, err)
		rows = append(rows, model.AlertRule{OwnerUserID: 1, Name: spec.Name, Enabled: true, Revision: 1, Generation: 1, Config: string(encoded)})
	}
	require.NoError(t, model.DB.Create(&rows).Error)
	paused := model.AlertRule{OwnerUserID: 1, Name: "list-fixture-paused", Config: rows[0].Config}
	foreign := model.AlertRule{OwnerUserID: 2, Name: "list-fixture-foreign", Enabled: true, Config: rows[0].Config}
	corrupt := model.AlertRule{OwnerUserID: 1, Name: "list-fixture-corrupt", Config: "invalid-json"}
	require.NoError(t, model.DB.Create(&paused).Error)
	require.NoError(t, model.DB.Create(&foreign).Error)
	require.NoError(t, model.DB.Create(&corrupt).Error)
	t.Cleanup(func() {
		require.NoError(t, model.DB.Unscoped().Where("name LIKE ?", "list-fixture-%").Delete(&model.AlertRule{}).Error)
	})
	actorID, actorRole := 1, common.RoleCommonUser
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("id", actorID); c.Set("role", actorRole); c.Next() })
	router.GET("/rules", controller.ListAlertRules)
	type page struct {
		Success bool `json:"success"`
		Data    struct {
			Items []struct {
				ID int64 `json:"id"`
			} `json:"items"`
			Total    int `json:"total"`
			Page     int `json:"page"`
			PageSize int `json:"page_size"`
		} `json:"data"`
	}
	seen := map[int64]bool{}
	for number := 1; number <= 5; number++ {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/rules?page=%d&limit=50&q=LIST-FIXTURE&status=enabled", number), nil))
		require.Equal(t, http.StatusOK, response.Code)
		var result page
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
		require.True(t, result.Success)
		assert.Equal(t, 205, result.Data.Total)
		assert.Equal(t, number, result.Data.Page)
		assert.Equal(t, 50, result.Data.PageSize)
		previous := int64(1 << 62)
		for _, row := range result.Data.Items {
			assert.False(t, seen[row.ID], "pages must not repeat rules")
			assert.Less(t, row.ID, previous)
			seen[row.ID], previous = true, row.ID
		}
	}
	assert.Len(t, seen, 205, "all rows beyond the old 200 limit must be reachable")
	for _, test := range []struct {
		query string
		total int
		id    int64
	}{
		{"q=list-fixture&status=enabled&scope_type=channel&metric=success_rate&severity=P1&management_mode=platform_enforced", 1, rows[0].ID},
		{"q=list-fixture&status=paused&scope_type=channel", 1, paused.ID},
		{fmt.Sprintf("q=%d", corrupt.ID), 1, corrupt.ID},
		{"q=missing", 0, 0},
		{"q=list-fixture-%25", 0, 0},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/rules?page=9&limit=50&"+test.query, nil))
		require.Equal(t, http.StatusOK, response.Code)
		var result page
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
		assert.Equal(t, test.total, result.Data.Total)
		assert.Equal(t, 1, result.Data.Page)
		if test.total > 0 {
			require.Len(t, result.Data.Items, test.total)
			assert.Equal(t, test.id, result.Data.Items[0].ID)
		}
	}
	for _, query := range []string{"page=0", "page=bad", "page=1000001", "page=1&before_id=2", "page=1&limit=201", "page=1&status=bad", "page=1&scope_type=bad", "page=1&metric=bad", "page=1&severity=bad", "page=1&management_mode=bad"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/rules?"+query, nil))
		assert.Equal(t, http.StatusBadRequest, response.Code, query)
	}
	for _, query := range []string{"scope=all", "owner_user_id=2"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/rules?page=1&"+query, nil))
		assert.Equal(t, http.StatusForbidden, response.Code)
	}
	actorID, actorRole = 3, common.RoleRootUser
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/rules?page=1&scope=all&q=list-fixture&status=enabled", nil))
	var all page
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &all))
	assert.Equal(t, 206, all.Data.Total)
	actorID, actorRole = 1, common.RoleCommonUser
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/rules?limit=2&before_id=%d&q=list-fixture&status=enabled", rows[204].ID), nil))
	var legacy struct {
		Data []struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &legacy))
	require.Len(t, legacy.Data, 2)
	assert.Equal(t, rows[203].ID, legacy.Data[0].ID)
}

func TestAlertTargetDevelopmentNetworkValidation(t *testing.T) {
	for _, environment := range []string{"dev", "", "production", "DEV", "development"} {
		t.Run(fmt.Sprintf("ENV=%q", environment), func(t *testing.T) {
			t.Setenv("ENV", environment)
			client := alerting.NewTargetHTTPClient()
			t.Cleanup(client.CloseIdleConnections)
			transport := client.Transport.(*http.Transport)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			for _, host := range []string{"127.0.0.1", "10.0.0.7", "169.254.169.254", "198.18.0.38", "::1", "2001:2::26"} {
				address := "https://" + net.JoinHostPort(host, "443") + "/hook"
				_, err := alerting.ValidateTargetAddress(context.Background(), "feishu", alerting.TargetSecret{Address: address})
				if environment == "dev" {
					assert.NoError(t, err, address)
				} else {
					assert.ErrorIs(t, err, alerting.ErrTargetRejected, address)
				}
				// A cancelled context lets us verify the actual connection policy
				// without connecting to a private service or requiring port 443.
				connection, err := transport.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
				if connection != nil {
					_ = connection.Close()
				}
				if environment == "dev" {
					assert.ErrorIs(t, err, context.Canceled, address)
				} else {
					assert.ErrorIs(t, err, alerting.ErrTargetRejected, address)
				}
			}
		})
	}

	t.Run("dev validates and delivers without a DNS preflight", func(t *testing.T) {
		t.Setenv("ENV", "dev")
		var lookups atomic.Int64
		previousResolver := net.DefaultResolver
		net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
			lookups.Add(1)
			return nil, errors.New("DNS is unavailable")
		}}
		t.Cleanup(func() { net.DefaultResolver = previousResolver })
		secret := alerting.TargetSecret{Address: "https://unresolvable-target.invalid/hook?key=do-not-echo"}
		hint, err := alerting.ValidateTargetAddress(context.Background(), "feishu", secret)
		require.NoError(t, err)
		assert.Equal(t, "https://unresolvable-target.invalid/…", hint)
		vault, err := alerting.NewTargetVault("test-key", map[string]string{"test-key": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))})
		require.NoError(t, err)
		sealed, err := vault.Seal(1, "feishu", secret)
		require.NoError(t, err)
		target := model.AlertTarget{ID: 17, OwnerUserID: 1, Type: "feishu", Revision: 1, KeyID: "test-key", Ciphertext: sealed, Language: "en"}
		var requests int
		vault.Client = &http.Client{Transport: alertHTTPTransport{send: func(request *http.Request) (*http.Response, error) {
			requests++
			assert.Equal(t, secret.Address, request.URL.String())
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"code":0}`))}, nil
		}}}
		status, err := vault.Deliver(context.Background(), target, model.AlertEvent{ID: 1, Kind: "test", Summary: "Local delivery test"})
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, 1, requests)
		assert.Zero(t, lookups.Load())
	})

	t.Run("dev retains URL format and required credential validation", func(t *testing.T) {
		t.Setenv("ENV", "dev")
		for _, test := range []struct{ kind, address string }{
			{"feishu", "http://127.0.0.1/hook"},
			{"feishu", "https://127.0.0.1:8443/hook"},
			{"feishu", "https://user:password@127.0.0.1/hook"},
			{"feishu", "https://127.0.0.1/hook#fragment"},
			{"unknown", "https://127.0.0.1/hook"},
			{"gotify", "https://127.0.0.1/hook"},
			{"email", "invalid-email"},
		} {
			_, err := alerting.ValidateTargetAddress(context.Background(), test.kind, alerting.TargetSecret{Address: test.address})
			assert.ErrorIs(t, err, alerting.ErrTargetRejected, test.address)
		}
	})
}

func TestAlertTargetCredentialBinding(t *testing.T) {
	t.Setenv("ENV", "production")
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	vault, err := alerting.NewTargetVault("key-1", map[string]string{"key-1": key})
	require.NoError(t, err)
	secret := alerting.TargetSecret{Address: "https://example.com/private-hook?key=secret", Secret: "signing-secret"}
	sealed, err := vault.Seal(1, "feishu", secret)
	require.NoError(t, err)
	assert.NotContains(t, sealed, "secret")
	target := model.AlertTarget{OwnerUserID: 1, Type: "feishu", KeyID: "key-1", Ciphertext: sealed}
	actual, err := vault.Open(target)
	require.NoError(t, err)
	assert.Equal(t, secret, actual)
	target.OwnerUserID = 2
	_, err = vault.Open(target)
	assert.ErrorIs(t, err, alerting.ErrTargetKeyUnavailable)
	for _, address := range []string{"http://example.com", "https://127.0.0.1/hook", "https://169.254.169.254/", "https://[::1]/", "https://user:secret@example.com", "https://example.com:8443/"} {
		_, err = alerting.ValidateTargetAddress(context.Background(), "feishu", alerting.TargetSecret{Address: address})
		assert.ErrorIs(t, err, alerting.ErrTargetRejected, address)
	}
}

func TestAlertTargetValidationResponse(t *testing.T) {
	t.Setenv("ENV", "production")
	vault, err := alerting.NewTargetVault("test", map[string]string{"test": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("v", 32)))})
	require.NoError(t, err)
	previous := service.AlertTargetVault
	service.AlertTargetVault = vault
	t.Cleanup(func() { service.AlertTargetVault = previous })
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("id", 3); c.Set("role", common.RoleRootUser); c.Next() })
	router.POST("/targets", controller.SaveAlertTarget)
	for _, tc := range []struct{ name, kind, address, message, field string }{
		{"http URL", "feishu", "http://example.com/hook?secret=do-not-echo", "Notification URL must use HTTPS on port 443 without a username, password or fragment.", "credentials.address"},
		{"custom port", "feishu", "https://example.com:8443/hook?secret=do-not-echo", "Notification URL must use HTTPS on port 443 without a username, password or fragment.", "credentials.address"},
		{"invalid email", "email", "invalid-email-do-not-echo", "Enter a valid notification email address.", "credentials.address"},
		{"blocked destination", "feishu", "https://127.0.0.1/hook?secret=do-not-echo", "Notification destination is blocked by network access rules.", "credentials.address"},
		{"missing Gotify token", "gotify", "https://1.1.1.1/notify", "Gotify requires an application token.", "credentials.token"},
		{"unsupported type", "unknown", "https://1.1.1.1/notify", "Unsupported notification target type.", "type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := common.Marshal(alerting.TargetInput{Name: "Operations", Type: tc.kind, Enabled: true, Language: "en", Credentials: &alerting.TargetSecret{Address: tc.address, Secret: "signing-secret-do-not-echo"}})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/targets", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, http.StatusBadRequest, response.Code)
			var result struct {
				Success    bool   `json:"success"`
				Message    string `json:"message"`
				MessageKey string `json:"message_key"`
				Field      string `json:"field"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			assert.False(t, result.Success)
			assert.Equal(t, tc.message, result.Message)
			assert.Equal(t, tc.message, result.MessageKey)
			assert.Equal(t, tc.field, result.Field)
			assert.NotContains(t, response.Body.String(), "do-not-echo")
		})
	}
}

func testAlertTargetTestCooldown(t *testing.T) {
	previousEnabled, previousVault := common.AlertingEnabled, service.AlertTargetVault
	common.AlertingEnabled = true
	t.Cleanup(func() {
		common.AlertingEnabled, service.AlertTargetVault = previousEnabled, previousVault
	})
	vault, err := alerting.NewTargetVault("test-key", map[string]string{"test-key": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))})
	require.NoError(t, err)
	service.AlertTargetVault = vault
	sealed, err := vault.Seal(1, "email", alerting.TargetSecret{Address: "test@example.com"})
	require.NoError(t, err)
	target := model.AlertTarget{OwnerUserID: 1, Name: "Test cooldown", Type: "email", Enabled: true, Revision: 1, Ciphertext: sealed, KeyID: "test-key", Language: "en", LastTestAt: time.Now().Add(-61 * time.Second).UnixMilli()}
	require.NoError(t, model.DB.Create(&target).Error)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("id", 3); c.Set("role", common.RoleRootUser); c.Next() })
	router.POST("/targets/:id/test", controller.TestAlertTarget)
	testTarget := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/targets/%d/test", target.ID), nil))
		return response
	}

	// The administrative request has already committed once its Redis hint
	// is attempted. A transient queue outage cannot reject that accepted job.
	first := func() *httptest.ResponseRecorder {
		client := common.RDB
		common.RDB = nil
		defer func() { common.RDB = client }()
		return testTarget()
	}()
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var queued model.AlertJob
	require.NoError(t, model.DB.Take(&queued, "target_id=?", target.ID).Error)
	assert.Equal(t, "pending", queued.Status)
	var accepted model.AlertTarget
	require.NoError(t, model.DB.First(&accepted, target.ID).Error)
	second := testTarget()
	require.Equal(t, http.StatusTooManyRequests, second.Code, second.Body.String())
	var result struct {
		Success    bool   `json:"success"`
		MessageKey string `json:"message_key"`
	}
	require.NoError(t, common.Unmarshal(second.Body.Bytes(), &result))
	assert.False(t, result.Success)
	assert.Equal(t, "Please wait 60 seconds between notification tests.", result.MessageKey)
	retryAfter, err := strconv.Atoi(second.Header().Get("Retry-After"))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, retryAfter, 1)
	assert.LessOrEqual(t, retryAfter, 60)
	var current model.AlertTarget
	require.NoError(t, model.DB.First(&current, target.ID).Error)
	assert.Equal(t, accepted.LastTestAt, current.LastTestAt, "rejected requests must not extend the cooldown")
	assert.Equal(t, accepted.Revision, current.Revision)
	var jobs, audits int64
	require.NoError(t, model.DB.Model(&model.AlertJob{}).Where("target_id = ?", target.ID).Count(&jobs).Error)
	require.NoError(t, model.DB.Model(&model.AlertAudit{}).Where("object_id = ? AND operation = ?", target.ID, "target.test").Count(&audits).Error)
	assert.EqualValues(t, 1, jobs)
	assert.EqualValues(t, 1, audits)

	for _, test := range []struct {
		name, column, message string
		value                 any
		status                int
	}{
		{"concurrent test", "last_test_at", "Please wait 60 seconds between notification tests.", time.Now().UnixMilli(), http.StatusTooManyRequests},
		{"concurrent edit", "revision", "Alert configuration changed. Please reload.", gorm.Expr("revision + 1"), http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, model.DB.Model(&target).Update("last_test_at", time.Now().Add(-61*time.Second).UnixMilli()).Error)
			var changed atomic.Bool
			require.NoError(t, model.DB.Callback().Query().After("gorm:query").Register("alert_target_concurrent_change", func(tx *gorm.DB) {
				row, ok := tx.Statement.Dest.(*model.AlertTarget)
				if !ok || row.ID != target.ID || !changed.CompareAndSwap(false, true) {
					return
				}
				require.NoError(t, model.DB.Model(&target).UpdateColumn(test.column, test.value).Error)
			}))
			t.Cleanup(func() { require.NoError(t, model.DB.Callback().Query().Remove("alert_target_concurrent_change")) })
			response := testTarget()
			assert.True(t, changed.Load())
			require.Equal(t, test.status, response.Code, response.Body.String())
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			assert.Equal(t, test.message, result.MessageKey)
			if test.status == http.StatusTooManyRequests {
				assert.NotEmpty(t, response.Header().Get("Retry-After"))
			} else {
				assert.Empty(t, response.Header().Get("Retry-After"))
			}
			require.NoError(t, model.DB.Model(&model.AlertJob{}).Where("target_id = ?", target.ID).Count(&jobs).Error)
			assert.EqualValues(t, 1, jobs, "conflicting requests must not enqueue another test")
		})
	}
}

func testAlertRecovery(t *testing.T) {
	ctx := context.Background()
	oldActions, oldShadow, oldControls := common.AlertingActionsEnabled, common.AlertingShadowMode, common.AlertingControlsEnabled
	common.AlertingActionsEnabled, common.AlertingShadowMode, common.AlertingControlsEnabled = true, false, true
	t.Cleanup(func() {
		common.AlertingActionsEnabled, common.AlertingShadowMode, common.AlertingControlsEnabled = oldActions, oldShadow, oldControls
	})
	now := time.Now().Truncate(time.Minute).Add(36 * time.Second)
	ban := 1
	channel := model.Channel{Id: 61, Name: "Recovery channel", Type: 1, Models: "model-a,model-b", Group: "default", Status: common.ChannelStatusEnabled, AutoBan: &ban}
	require.NoError(t, model.DB.Create(&channel).Error)
	_, _, version := model.ResolveChannelModelIdentity(&channel, "model-a")
	spec := model.AlertRuleSpec{Name: "Recovery latency", ManagementMode: "platform_enforced", Scope: model.AlertScope{Type: "channel_model", ChannelIDs: []int{61}}, Condition: model.AlertCondition{Metric: "duration_ms", LatencyBasis: "channel_attempt"}, Recovery: model.AlertRecovery{Mode: "probe", Protocol: "openai", DurationLimitMS: 15000, TTFTLimitMS: 5000, Successes: 3, ObserveSeconds: 120}}
	encoded, err := common.Marshal(spec)
	require.NoError(t, err)
	row := model.AlertRule{OwnerUserID: 0, CreatedBy: 3, UpdatedBy: 3, Name: spec.Name, Enabled: true, Revision: 1, Generation: 1, EffectiveAt: now.Add(-time.Hour).UnixMilli(), Config: string(encoded)}
	require.NoError(t, model.DB.Create(&row).Error)
	recovery, err := common.Marshal(spec.Recovery)
	require.NoError(t, err)
	incident := model.AlertIncident{RuleID: row.ID, Status: "firing", OpenedAt: now.UnixMilli()}
	require.NoError(t, model.DB.Create(&incident).Error)
	hold := model.AlertDisableHold{DedupKey: model.AlertIdentity("recovery-test"), TargetKey: model.AlertIdentity("channel_model", 61, "routing", "model-a"), TargetType: "channel_model", ChannelID: 61, ModelKey: "model-a", RuleID: row.ID, IncidentID: incident.ID, Platform: true, ConfigVersion: version, Recovery: string(recovery), IndependentProbe: true, NextProbeAt: now.UnixMilli()}
	testCommitAlertHold(t, &hold, row)
	parent := model.AlertDisableHold{DedupKey: model.AlertIdentity("recovery-parent"), TargetKey: model.AlertIdentity("channel", 61), TargetType: "channel", ChannelID: 61, RuleID: row.ID, Platform: true, ConfigVersion: version}
	testCommitAlertHold(t, &parent, row)
	duration, ttft := int64(1000), int64(100)
	probeVersion := version
	calls := 0
	rotateDuringProbe := false
	engine := alerting.Engine{BootID: "recovery-test", Probe: func(_ context.Context, h model.AlertDisableHold) alerting.ProbeResult {
		calls++
		assert.Equal(t, "model-a", h.ModelKey)
		if rotateDuringProbe {
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", h.ChannelID).Update("key", "second-rotated-test-key").Error)
		}
		return alerting.ProbeResult{Success: true, DurationMS: &duration, TTFTMS: &ttft, ConfigVersion: probeVersion}
	}}
	reload := func() { require.NoError(t, model.DB.First(&hold, hold.ID).Error) }
	tick := func(offset int) {
		at := now.Add(time.Duration(offset) * time.Second)
		end := at.Add(-36 * time.Second).Truncate(time.Minute)
		testAlertFeedMinutes(t, end.Add(-time.Minute), end, nil)
		_, coverage, reason, err := alerting.SourceWatermark(ctx, at)
		require.NoError(t, err)
		require.Equal(t, "complete", coverage, reason)
		require.NoError(t, engine.RecoverHolds(ctx, end.Add(36*time.Second)))
		reload()
	}
	tick(0)
	assert.Equal(t, 1, hold.ProbeCount)
	assert.True(t, hold.Active)
	duration = 16000
	tick(60)
	assert.Zero(t, hold.ProbeCount, "HTTP success above the latency limit resets recovery")
	duration = 1000
	probeVersion = "obsolete"
	tick(120)
	assert.Zero(t, hold.ProbeCount, "old configuration cannot qualify")
	probeVersion = version
	tick(180)
	tick(240)
	assert.True(t, hold.Active, "two successes cannot release")
	// Three good probes still cannot release while production input is incomplete.
	at := now.Add(300 * time.Second)
	require.NoError(t, engine.RecoverHolds(ctx, at))
	reload()
	assert.True(t, hold.Active)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", hold.ChannelID).Update("key", "first-rotated-test-key").Error)
	tick(360)
	assert.True(t, hold.Active, "credentials changed after earlier successful probes")
	assert.Equal(t, 1, hold.ProbeCount)
	rotateDuringProbe = true
	tick(420)
	assert.True(t, hold.Active)
	assert.Zero(t, hold.ProbeCount, "a key change during a probe invalidates its result")
	rotateDuringProbe = false
	tick(480)
	tick(540)
	assert.True(t, hold.Active)
	tick(600)
	assert.False(t, hold.Active)
	assert.GreaterOrEqual(t, calls, 6)
	var liveParent model.AlertDisableHold
	require.NoError(t, model.DB.First(&liveParent, parent.ID).Error)
	assert.True(t, liveParent.Active, "recovery only releases its own source")
	assert.Error(t, model.CheckChannelModelAvailability(ctx, 61, "model-a"), "parent hold remains effective")
	require.NoError(t, model.DB.First(&incident, incident.ID).Error)
	assert.Equal(t, "resolved", incident.Status)
	// Restore the source clock for other matrix subtests.
	require.NoError(t, model.DB.Model(&model.SystemInstance{}).Where("node_name = ?", "alert-test-node").Update("last_seen_at", now.Unix()).Error)
}

func testAlertReports(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	loc, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	local := now.In(loc)
	end := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	now = end.Add(40 * time.Minute)
	require.NoError(t, model.DB.Model(&model.SystemInstance{}).Where("node_name = ?", "alert-test-node").Update("started_at", end.Add(-48*time.Hour).Unix()).Error)
	start := end.AddDate(0, 0, -1)
	spec := model.AlertRuleSpec{Name: "Account daily", Scope: model.AlertScope{Type: "account", GroupMode: "aggregate"}, Condition: model.AlertCondition{Metric: "spend_net", Operator: "gt", ThresholdUSD: "0", Window: model.AlertWindow{Type: "day", Timezone: "Asia/Shanghai", SendAt: "00:10"}}, Trigger: model.AlertTrigger{Mode: "schedule_report", Report: model.AlertReportOptions{BackfillPeriods: 7, PartialAfterSeconds: 1800, SendRevision: true}}}
	encoded, err := common.Marshal(spec)
	require.NoError(t, err)
	rule := model.AlertRule{OwnerUserID: 2, Name: spec.Name, Enabled: true, Revision: 1, Generation: 1, EffectiveAt: start.Add(-time.Hour).UnixMilli(), Config: string(encoded)}
	require.NoError(t, model.DB.Create(&rule).Error)
	prevExport := common.DataExportEnabled
	t.Cleanup(func() { common.DataExportEnabled = prevExport })
	common.DataExportEnabled = false
	require.NoError(t, model.DB.Create(&model.QuotaData{UserID: 2, CreatedAt: start.Add(time.Hour).Unix(), ModelName: "report", Count: 1, Quota: 400, PromptTokens: 10, CompletionTokens: 20}).Error)
	engine := alerting.Engine{BootID: "reports-test"}
	target := alerting.MonitoredTarget{Type: "account", ID: 2, Name: "Other account"}
	for range 2 {
		require.NoError(t, engine.EvaluateReports(ctx, rule, spec, target, now))
	}
	var events []model.AlertEvent
	require.NoError(t, model.DB.Where("rule_id = ?", rule.ID).Order("id asc").Find(&events).Error)
	require.Len(t, events, 2, "one immutable partial report and one data-gap event")
	partial, err := alerting.MeasureReport(ctx, rule, spec, target, start.UnixMilli(), end.UnixMilli(), now)
	require.NoError(t, err)
	assert.NotEqual(t, "complete", partial.Status)
	common.DataExportEnabled = true
	complete, err := alerting.MeasureReport(ctx, rule, spec, target, start.UnixMilli(), end.UnixMilli(), now)
	require.NoError(t, err)
	require.NotNil(t, complete.Report)
	assert.EqualValues(t, 400, complete.Report.Totals.Quota)
	assert.EqualValues(t, 1, complete.Report.Totals.Requests)
	assert.EqualValues(t, 20, complete.Report.Totals.OutputTokens)
	for range 2 {
		require.NoError(t, engine.EvaluateReports(ctx, rule, spec, target, now))
	}
	require.NoError(t, model.DB.Where("rule_id = ?", rule.ID).Order("id").Find(&events).Error)
	require.Len(t, events, 3, "exactly one complete revision")
	assert.Equal(t, "report_revision", events[2].Kind)
	for i, name := range []string{"=SUM(1,1)", "Second business key"} {
		tokenID := 5011 + i
		require.NoError(t, model.DB.Create(&model.Token{Id: tokenID, UserId: 2, Key: fmt.Sprintf("report-page-%d", tokenID), Name: name}).Error)
		require.NoError(t, model.DB.Create(&model.QuotaData{UserID: 2, TokenId: tokenID, CreatedAt: start.Add(time.Hour).Unix(), ModelName: "report", Count: 1, Quota: 10 * (i + 1)}).Error)
	}
	first, err := alerting.MeasureReport(ctx, rule, spec, target, start.UnixMilli(), end.UnixMilli(), now, alerting.ReportKeyPage{AfterTokenID: -1, Limit: 1})
	require.NoError(t, err)
	assert.EqualValues(t, 430, first.Report.Totals.Quota)
	assert.True(t, first.Report.HasMoreKeys)
	assert.Zero(t, first.Report.NextTokenID)
	second, err := alerting.MeasureReport(ctx, rule, spec, target, start.UnixMilli(), end.UnixMilli(), now, alerting.ReportKeyPage{AfterTokenID: first.Report.NextTokenID, Limit: 1})
	require.NoError(t, err)
	assert.EqualValues(t, 430, second.Report.Totals.Quota, "cursor only narrows key details, never totals")
	assert.Equal(t, "=SUM(1,1)", second.Report.Keys[0].TokenName)
	api := gin.New()
	actorID := 2
	api.Use(func(c *gin.Context) { c.Set("id", actorID); c.Set("role", common.RoleCommonUser); c.Next() })
	api.GET("/rules/:id/report", controller.QueryAlertReport)
	path := fmt.Sprintf("/rules/%d/report?start=%d&end=%d&format=csv", rule.ID, start.UnixMilli(), end.UnixMilli())
	response := httptest.NewRecorder()
	api.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "'=SUM(1,1)", "CSV names cannot execute spreadsheet formulas")
	actorID = 1
	response = httptest.NewRecorder()
	api.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	assert.Equal(t, http.StatusNotFound, response.Code)
	var eventCount int64
	require.NoError(t, model.DB.Model(&model.AlertEvent{}).Where("rule_id = ?", rule.ID).Count(&eventCount).Error)
	assert.EqualValues(t, 3, eventCount, "historical query/export never creates delivery events")
	current := time.Now()
	require.NoError(t, model.DB.Model(&model.SystemInstance{}).Where("node_name = ?", "alert-test-node").Update("last_seen_at", current.Unix()).Error)
}

func testAlertEvaluationIsolation(t *testing.T) {
	ctx := context.Background()
	end := time.Now().Truncate(time.Minute)
	now := end.Add(36 * time.Second)
	row, spec, target := alertRuleFixture(t, "request_count")
	spec.Condition.Operator = "gte"
	spec.Condition.ThresholdCount = 1
	spec.Condition.MinSamples = 1
	spec.Condition.Window.DurationSeconds = 60
	encoded, err := common.Marshal(spec)
	require.NoError(t, err)
	row.Config = string(encoded)
	row.EffectiveAt = now.Add(-time.Hour).UnixMilli()
	row.NextEvaluationAt = 0
	require.NoError(t, model.DB.Model(&row).Select("config", "effective_at", "next_evaluation_at").Updates(&row).Error)
	fact := model.AlertObservation{ID: model.AlertIdentity("isolated-eval-fact"), Namespace: "health", SourceID: "isolated-eval", Kind: "finished", Layer: "request", Sequence: 1, StartedAt: now.Add(-time.Minute).UnixMilli(), OccurredAt: end.Add(-30 * time.Second).UnixMilli(), UserID: 1, TokenID: 11, SampleClass: "production", Outcome: "success", AttributionCovered: true}
	facts := []model.AlertObservation{fact}
	testAlertFeedMinutes(t, end.Add(-time.Minute), end, facts)
	broken := model.AlertRule{Name: "Malformed imported configuration", OwnerUserID: 1, Enabled: true, Revision: 1, Generation: 1, Config: "{"}
	require.NoError(t, model.DB.Create(&broken).Error)
	engine := alerting.Engine{BootID: "isolated-evaluator"}
	require.NoError(t, engine.Evaluate(ctx, now))
	require.NoError(t, model.DB.First(&broken, broken.ID).Error)
	assert.Equal(t, "invalid_configuration", broken.LastEvaluationError)
	var count int64
	require.NoError(t, model.DB.Model(&model.AlertEvent{}).Where("rule_id = ? AND kind = ?", row.ID, "trigger").Count(&count).Error)
	assert.EqualValues(t, 1, count)
	for _, tokenID := range []int{6011, 6012} {
		require.NoError(t, model.DB.Create(&model.Token{Id: tokenID, UserId: 1, Name: fmt.Sprintf("Sweep key %d", tokenID), Key: fmt.Sprintf("sweep-test-key-%d", tokenID)}).Error)
		queued := fact
		queued.ID, queued.SourceID, queued.TokenID = model.AlertIdentity("resume-fact", tokenID), fmt.Sprintf("resume-life-%d", tokenID), tokenID
		facts = append(facts, queued)
	}
	// A persisted interrupted sweep must resume on another evaluator boot.
	require.NoError(t, model.DB.Model(&broken).Update("enabled", false).Error)
	spec.Scope.EntityIDs = []int{6011, 6012}
	resumed, err := alerting.SaveRule(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 1, 0, 0, spec)
	require.NoError(t, err)
	groups, err := alerting.ResolveTargets(ctx, *resumed, spec)
	require.NoError(t, err)
	require.Len(t, groups, 2)
	if groups[0].Key() > groups[1].Key() {
		groups[0], groups[1] = groups[1], groups[0]
	}
	resumed.EffectiveAt, resumed.EvaluationCursor, resumed.NextEvaluationAt = now.Add(-time.Hour).UnixMilli(), groups[0].Key(), 0
	require.NoError(t, model.DB.Model(resumed).Select("effective_at", "evaluation_cursor", "next_evaluation_at").Updates(resumed).Error)
	require.NoError(t, engine.ApplyMeasurement(ctx, *resumed, spec, groups[0], alerting.Measurement{Status: "complete", Samples: 999, Value: 999}, now))
	testAlertFeedMinutes(t, end.Add(-time.Minute), end, facts)
	takeover := alerting.Engine{BootID: "takeover-evaluator"}
	require.NoError(t, takeover.Evaluate(ctx, now.Add(time.Second)))
	var resumedEvents []model.AlertEvent
	require.NoError(t, model.DB.Where("rule_id = ? AND kind = ?", resumed.ID, "trigger").Find(&resumedEvents).Error)
	assert.Len(t, resumedEvents, 2)
	var committed model.AlertRuleState
	require.NoError(t, model.DB.Where("id = ?", model.AlertIdentity("state", resumed.ID, resumed.Generation, groups[0].Type, groups[0].ID, groups[0].Model)).First(&committed).Error)
	assert.Equal(t, "999", committed.LastValue, "resume does not repeatedly evaluate the earlier group")
	require.NoError(t, model.DB.First(resumed, resumed.ID).Error)
	assert.Empty(t, resumed.EvaluationCursor, "completed sweeps start a fresh pass next time")
	require.NoError(t, model.AlertLogDB().Where("occurred_at = ?", end.Add(-time.Minute).UnixMilli()).Delete(&model.AlertCoverageMinute{}).Error)
	measurement, err := alerting.Measure(ctx, row, spec, target, now)
	require.NoError(t, err)
	assert.NotEqual(t, "complete", measurement.Status)
}

func testAlertPriority(t *testing.T) {
	redisEnabled := common.RedisEnabled
	common.RedisEnabled = true
	t.Cleanup(func() { common.RedisEnabled = redisEnabled })
	ctx := context.Background()
	now := time.Now()
	target := model.AlertTarget{OwnerUserID: 0, Name: "Platform on-call", Type: "email", Enabled: true, Revision: 1, Language: "en"}
	require.NoError(t, model.DB.Create(&target).Error)
	event := model.AlertEvent{DedupKey: model.AlertIdentity("priority-event"), OwnerUserID: 0, Kind: "test", Severity: "P1", CreatedAt: now.UnixMilli()}
	require.NoError(t, model.DB.Create(&event).Error)
	jobs := []model.AlertJob{
		{DedupKey: model.AlertIdentity("personal-P0"), Platform: false, Priority: 0},
		{DedupKey: model.AlertIdentity("platform-P1"), Platform: true, Priority: 1},
	}
	for i := range jobs {
		jobs[i].EventID = event.ID
		jobs[i].Kind = "notify"
		jobs[i].TargetID = target.ID
		jobs[i].TargetRevision = target.Revision
		jobs[i].Status = "pending"
		jobs[i].AvailableAt = now.UnixMilli()
		jobs[i].ExpiresAt = now.Add(time.Hour).UnixMilli()
		jobs[i].CreatedAt = now.UnixMilli()
		require.NoError(t, model.DB.Create(&jobs[i]).Error)
		require.NoError(t, alerting.QueueJob(ctx, jobs[i]))
	}
	deliveries := 0
	engine := alerting.Engine{BootID: "reserved-worker", Deliver: func(context.Context, model.AlertTarget, model.AlertEvent) (int, error) { deliveries++; return 200, nil }}
	testAlertLeader(t, "reserved-worker")
	require.NoError(t, engine.RunUrgentJobs(ctx, "notify", now))
	require.NoError(t, model.DB.First(&jobs[0], jobs[0].ID).Error)
	require.NoError(t, model.DB.First(&jobs[1], jobs[1].ID).Error)
	assert.Equal(t, 1, deliveries)
	assert.Equal(t, "pending", jobs[0].Status, "personal P0 cannot consume the reserved worker")
	assert.Equal(t, "succeeded", jobs[1].Status, "the urgent worker retains its own completion fence")
	destination := model.AlertTarget{Type: "feishu", RateKey: model.AlertIdentity("atomic-rate-test")}
	for _, tc := range []struct {
		priority int
		allowed  bool
	}{{3, true}, {3, true}, {3, false}, {0, true}, {0, true}, {0, true}, {0, false}} {
		allowed, err := model.ReserveAlertNotification(ctx, destination, tc.priority, now)
		require.NoError(t, err)
		assert.Equal(t, tc.allowed, allowed)
	}
}

func testAlertActionPresentationEdits(t *testing.T) {
	ctx := context.Background()
	oldActions, oldShadow, oldControls := common.AlertingActionsEnabled, common.AlertingShadowMode, common.AlertingControlsEnabled
	common.AlertingActionsEnabled, common.AlertingShadowMode, common.AlertingControlsEnabled = true, false, true
	t.Cleanup(func() {
		common.AlertingActionsEnabled, common.AlertingShadowMode, common.AlertingControlsEnabled = oldActions, oldShadow, oldControls
	})
	for i, tc := range []struct {
		name, status, edit, expected string
		reauthorize                  bool
	}{
		{"pending rename", "pending", "presentation", "succeeded", true},
		{"retry delivery edit", "retry_wait", "presentation", "succeeded", true},
		{"claimed action gets a fresh lease", "running", "presentation", "succeeded", true},
		{"expired work is not revived", "pending", "expired", "expired", false},
		{"canceled work stays terminal", "canceled", "presentation", "canceled", false},
		{"changed condition requires a new event", "pending", "condition", "canceled", false},
		{"changed action is not reauthorized", "pending", "action", "canceled", false},
		{"paused rule withdraws authorization", "pending", "pause", "canceled", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end := time.Now().Truncate(time.Minute).Add(time.Minute)
			now := end.Add(36 * time.Second)
			// Keep source coverage explicit even when the full database matrix
			// takes longer than a producer heartbeat lease on a slow machine.
			require.NoError(t, model.DB.Model(&model.SystemInstance{}).Where("node_name = ?", "alert-test-node").Update("last_seen_at", now.Unix()).Error)
			token := model.Token{Id: 55000 + i, UserId: 1, Name: tc.name, Key: fmt.Sprintf("presentation-action-%d", i), Status: common.TokenStatusEnabled}
			require.NoError(t, model.DB.Create(&token).Error)
			row, spec, target := alertRuleFixture(t, "request_count")
			target.ID, target.Name, target.OwnerUserID = token.Id, token.Name, 1
			spec.Scope.EntityIDs = []int{token.Id}
			spec.Condition.Operator, spec.Condition.ThresholdCount, spec.Condition.RecoveryThresholdCount = "gte", 1, 0
			spec.Condition.MinSamples = 1
			spec.Actions = []model.AlertAction{{Type: "disable_api_key", Target: "matched_entity"}}
			saved, err := alerting.SaveRule(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 1, row.ID, row.Revision, spec)
			require.NoError(t, err)
			saved.EffectiveAt = now.Add(-10 * time.Minute).UnixMilli()
			require.NoError(t, model.DB.Model(saved).Update("effective_at", saved.EffectiveAt).Error)
			spec, err = model.AlertRuleConfig(*saved)
			require.NoError(t, err)
			fact := model.AlertObservation{ID: model.AlertIdentity("presentation-action", i), SourceID: fmt.Sprintf("presentation-action-life-%d", i), Namespace: "health", Kind: "finished", Layer: "request", Sequence: 1, OccurredAt: now.Add(-time.Minute).UnixMilli(), StartedAt: now.Add(-2 * time.Minute).UnixMilli(), UserID: 1, TokenID: token.Id, SampleClass: "production", Outcome: "success", AttributionCovered: true}
			testAlertFeedMinutes(t, end.Add(-time.Duration(spec.Condition.Window.DurationSeconds)*time.Second), end, []model.AlertObservation{fact})
			measured, err := alerting.Measure(ctx, *saved, spec, target, now)
			require.NoError(t, err)
			require.Equal(t, "complete", measured.Status, measured.Reason)
			require.EqualValues(t, 1, measured.Value)
			engine := alerting.Engine{BootID: "presentation-actions"}
			testAlertLeader(t, "presentation-actions")
			require.NoError(t, engine.ApplyMeasurement(ctx, *saved, spec, target, measured, now))
			var job model.AlertJob
			require.NoError(t, model.DB.Where("rule_id = ? AND kind = ?", saved.ID, "action").First(&job).Error)
			if tc.status == "running" {
				job.Status, job.LockedBy, job.LockedUntil, job.Attempts = "running", "old-action-worker", now.Add(time.Minute).UnixMilli(), 1
				require.NoError(t, model.DB.Model(&job).Select("status", "locked_by", "locked_until", "attempts").Updates(job).Error)
			} else {
				job.Status, job.Attempts = tc.status, 2
				require.NoError(t, model.DB.Model(&job).Updates(map[string]any{"status": job.Status, "attempts": job.Attempts}).Error)
			}
			if tc.edit == "expired" {
				job.ExpiresAt = time.Now().Add(-time.Second).UnixMilli()
				require.NoError(t, model.DB.Model(&job).Update("expires_at", job.ExpiresAt).Error)
			}
			spec.Name = "Edited " + tc.name
			spec.Severity, spec.Notify.OnRecovery, spec.Acknowledgement.RemindAfterSeconds = "P2", false, 60
			switch tc.edit {
			case "condition":
				spec.Condition.ThresholdCount = 10
			case "action":
				spec.Actions = nil
			case "pause":
				spec.Enabled = false
			}
			if i == 0 {
				// Presentation edits still authorize enabled actions through the
				// existing HTTP step-up flow; the internal save is not a bypass.
				router := gin.New()
				router.Use(func(c *gin.Context) { c.Set("id", 1); c.Set("role", common.RoleCommonUser); c.Next() })
				router.PATCH("/rules/:id", controller.SaveAlertRule)
				body, err := common.Marshal(map[string]any{"config": spec, "owner_user_id": 1, "expected_revision": saved.Revision})
				require.NoError(t, err)
				request := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/rules/%d", saved.ID), bytes.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
				var untouched model.AlertRule
				require.NoError(t, model.DB.First(&untouched, saved.ID).Error)
				assert.Equal(t, saved.Revision, untouched.Revision)
			}
			_, err = alerting.SaveRule(ctx, alerting.Actor{ID: 2, Role: common.RoleCommonUser}, 1, saved.ID, saved.Revision, spec)
			require.ErrorIs(t, err, alerting.ErrForbidden)
			edited, err := alerting.SaveRule(ctx, alerting.Actor{ID: 3, Role: common.RoleRootUser}, 1, saved.ID, saved.Revision, spec)
			require.NoError(t, err)
			var current model.AlertJob
			require.NoError(t, model.DB.First(&current, job.ID).Error)
			assert.Equal(t, job.EventID, current.EventID)
			assert.Equal(t, job.DedupKey, current.DedupKey)
			assert.Equal(t, job.ExpiresAt, current.ExpiresAt)
			assert.Equal(t, job.Attempts, current.Attempts)
			assert.Equal(t, job.AvailableAt, current.AvailableAt)
			if tc.reauthorize {
				assert.Equal(t, saved.Generation, edited.Generation)
				assert.Equal(t, edited.Revision, current.RuleRevision)
				assert.Empty(t, current.LockedBy)
				assert.Zero(t, current.LockedUntil)
				var audits int64
				require.NoError(t, model.DB.Model(&model.AlertAudit{}).Where("operation = ? AND object_id = ? AND revision = ?", "action.reauthorize", job.ID, edited.Revision).Count(&audits).Error)
				assert.EqualValues(t, 1, audits)
			} else {
				assert.Equal(t, saved.Revision, current.RuleRevision)
			}
			if tc.status == "running" {
				var event model.AlertEvent
				require.NoError(t, model.DB.First(&event, job.EventID).Error)
				_, err := engine.ExecuteAction(ctx, job, *saved, spec, target, event)
				require.ErrorIs(t, err, model.ErrSystemTaskLockLost, "the revoked claim cannot prepare or commit after reauthorization")
				stale := model.DB.Model(&model.AlertJob{}).Where("id = ? AND status = ? AND locked_by = ? AND locked_until = ?", job.ID, "running", job.LockedBy, job.LockedUntil).Update("status", "canceled")
				require.NoError(t, stale.Error)
				assert.Zero(t, stale.RowsAffected, "old completion cannot overwrite requeued work")
			}
			require.NoError(t, engine.RunJobs(ctx, "action", now))
			require.NoError(t, model.DB.First(&current, job.ID).Error)
			if tc.expected == "succeeded" {
				require.Equal(t, "retry_wait", current.Status, current.LastError)
				assert.Empty(t, current.LockedBy)
				assert.Zero(t, current.LockedUntil)
				assert.Equal(t, job.Attempts, current.Attempts)
				testMatureAlertAction(t, current, 0, token.Id)
				require.NoError(t, engine.RunJobs(ctx, "action", time.UnixMilli(current.AvailableAt)))
				require.NoError(t, model.DB.First(&current, job.ID).Error)
			}
			assert.Equal(t, tc.expected, current.Status, current.LastError)
			require.NoError(t, model.DB.First(&token, token.Id).Error)
			if tc.expected == "succeeded" {
				assert.Equal(t, common.TokenStatusDisabled, token.Status)
			} else {
				assert.Equal(t, common.TokenStatusEnabled, token.Status)
			}
			var holds int64
			require.NoError(t, model.DB.Model(&model.AlertDisableHold{}).Where("rule_id = ?", row.ID).Count(&holds).Error)
			if tc.expected == "succeeded" {
				assert.EqualValues(t, 1, holds)
			} else {
				assert.Zero(t, holds)
			}
		})
	}
}

func testAlertMilestoneActions(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	oldActions, oldShadow, oldControls := common.AlertingActionsEnabled, common.AlertingShadowMode, common.AlertingControlsEnabled
	common.AlertingActionsEnabled, common.AlertingShadowMode, common.AlertingControlsEnabled = true, false, true
	t.Cleanup(func() {
		common.AlertingActionsEnabled, common.AlertingShadowMode, common.AlertingControlsEnabled = oldActions, oldShadow, oldControls
	})
	require.NoError(t, model.DB.Create(&model.Token{Id: 32, UserId: 1, Name: "Milestone business key", Key: "milestone-action-key", Status: common.TokenStatusEnabled}).Error)
	row, spec, target := alertRuleFixture(t, "spend_net")
	target.ID, target.Name, target.OwnerUserID = 32, "Milestone business key", 1
	spec.Scope.EntityIDs = []int{32}
	spec.Condition.MinSamples = 1
	spec.Condition.Window.Type = "cumulative"
	spec.Trigger.Mode = "milestone"
	spec.Trigger.StepUSD = "100"
	spec.Actions = []model.AlertAction{{Type: "disable_api_key", Target: "matched_entity"}}
	encoded, err := common.Marshal(spec)
	require.NoError(t, err)
	row.Config = string(encoded)
	row.EffectiveAt = now.Add(-time.Hour).Truncate(time.Hour).UnixMilli()
	require.NoError(t, model.DB.Model(&row).Select("config", "effective_at").Updates(&row).Error)
	quota, err := alerting.USDQuota("150")
	require.NoError(t, err)
	oldExport := common.DataExportEnabled
	common.DataExportEnabled = true
	t.Cleanup(func() { common.DataExportEnabled = oldExport })
	charge := model.QuotaData{UserID: 1, TokenId: 32, ModelName: "milestone", Quota: int(quota), Count: 1, CreatedAt: now.Truncate(time.Hour).Unix()}
	require.NoError(t, model.DB.Create(&charge).Error)
	engine := alerting.Engine{BootID: "milestone-actions"}
	testAlertLeader(t, "milestone-actions")
	require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, alerting.Measurement{Status: "complete", Value: quota, Samples: 1}, now))
	require.NoError(t, engine.RunJobs(ctx, "action", now))
	var jobs []model.AlertJob
	require.NoError(t, model.DB.Where("rule_id = ? AND kind = ?", row.ID, "action").Find(&jobs).Error)
	require.Len(t, jobs, 1)
	first := jobs[0]
	require.Equal(t, "retry_wait", first.Status, first.LastError)
	assert.Equal(t, "admission_wait", first.LastError)
	assert.Empty(t, first.LockedBy)
	assert.Zero(t, first.Attempts)
	assert.GreaterOrEqual(t, first.AvailableAt, now.Add(30*time.Second).UnixMilli())
	var token model.Token
	require.NoError(t, model.DB.First(&token, 32).Error)
	assert.Equal(t, common.TokenStatusEnabled, token.Status)
	// Delivery remains independent of the isolate-after deadline.
	var sent int
	engine.Deliver = func(_ context.Context, _ model.AlertTarget, event model.AlertEvent) (int, error) {
		if event.ID == first.EventID {
			sent++
		}
		return 200, nil
	}
	require.NoError(t, engine.RunJobs(ctx, "notify", now))
	assert.Equal(t, 1, sent)
	// A different replica can resume this job using the same durable ticket.
	testMatureAlertAction(t, first, 0, 32)
	successor := alerting.Engine{BootID: "milestone-successor"}
	testAlertLeader(t, successor.BootID)
	due := time.UnixMilli(first.AvailableAt)
	require.NoError(t, engine.RunJobs(ctx, "action", due))
	require.NoError(t, successor.RunJobs(ctx, "action", due))
	require.NoError(t, model.DB.Take(&first, first.ID).Error)
	assert.Equal(t, "succeeded", first.Status, first.LastError)
	require.NoError(t, model.DB.First(&token, 32).Error)
	assert.Equal(t, common.TokenStatusDisabled, token.Status)

	// An accepted refund during the wait cancels the second action on recheck.
	require.NoError(t, model.DB.Model(&charge).Update("quota", quota*2).Error)
	require.NoError(t, successor.ApplyMeasurement(ctx, row, spec, target, alerting.Measurement{Status: "complete", Value: quota * 2, Samples: 1}, now))
	require.NoError(t, successor.RunJobs(ctx, "action", now))
	require.NoError(t, model.DB.Where("rule_id = ? AND kind = ?", row.ID, "action").Order("id asc").Find(&jobs).Error)
	require.Len(t, jobs, 2)
	second := jobs[1]
	require.Equal(t, "retry_wait", second.Status, second.LastError)
	require.NoError(t, model.DB.Model(&charge).Update("quota", 0).Error)
	testMatureAlertAction(t, second, 0, 32)
	require.NoError(t, successor.RunJobs(ctx, "action", time.UnixMilli(second.AvailableAt)))
	require.NoError(t, model.DB.Take(&second, second.ID).Error)
	assert.Equal(t, "canceled", second.Status, second.LastError)
	assert.Equal(t, "condition_changed", second.LastError)
	var tickets int64
	require.NoError(t, model.DB.Model(&model.AlertAdmissionGuard{}).Where("subject = ?", fmt.Sprintf("token/32#job/%d", second.ID)).Count(&tickets).Error)
	assert.Zero(t, tickets, "a recovered condition immediately releases this job's admission ticket")
	// Historical preview shares exact window arithmetic and has no side effects.
	spec.Condition.Window.Type = "rolling"
	spec.Condition.Window.DurationSeconds = 300
	points, err := alerting.ReplayRule(ctx, row, spec, now.Add(-time.Hour).UnixMilli(), now.UnixMilli(), 12, now)
	require.NoError(t, err)
	require.Len(t, points, 12)
	for _, point := range points {
		assert.Equal(t, "Milestone business key", point.Target.Name)
		assert.False(t, point.Matched)
	}
	var count int64
	require.NoError(t, model.DB.Model(&model.AlertJob{}).Where("rule_id = ? AND kind = ?", row.ID, "action").Count(&count).Error)
	assert.EqualValues(t, 2, count)
}

func testAlertFallback(t *testing.T) {
	redisEnabled := common.RedisEnabled
	common.RedisEnabled = true
	t.Cleanup(func() { common.RedisEnabled = redisEnabled })
	ctx := context.Background()
	now := time.Now()
	oldShadow := common.AlertingShadowMode
	common.AlertingShadowMode = false
	t.Cleanup(func() { common.AlertingShadowMode = oldShadow })
	row, spec, target := alertRuleFixture(t, "request_count")
	fallback := model.AlertTarget{OwnerUserID: 1, Name: "Independent backup destination", Type: "email", Enabled: true, Revision: 1}
	require.NoError(t, model.DB.Create(&fallback).Error)
	spec.Acknowledgement.EscalationTargetIDs = []int64{spec.Notify.TargetIDs[0], fallback.ID}
	encoded, err := common.Marshal(spec)
	require.NoError(t, err)
	row.Config = string(encoded)
	require.NoError(t, model.DB.Model(&row).Update("config", row.Config).Error)
	engine := alerting.Engine{BootID: "fallback-receipts", Deliver: func(context.Context, model.AlertTarget, model.AlertEvent) (int, error) {
		return 429, &alerting.DeliveryError{RetryAfter: time.Second}
	}}
	testAlertLeader(t, "fallback-receipts")
	require.NoError(t, engine.ApplyMeasurement(ctx, row, spec, target, alerting.Measurement{Status: "complete", Value: 100000, Samples: 1}, now))
	require.NoError(t, engine.RunJobs(ctx, "notify", now))
	var jobs []model.AlertJob
	require.NoError(t, model.DB.Where("rule_id = ?", row.ID).Find(&jobs).Error)
	require.Len(t, jobs, 2)
	ids := map[int64]bool{}
	for _, job := range jobs {
		ids[job.TargetID] = true
		assert.Equal(t, "retry_wait", job.Status)
	}
	assert.True(t, ids[fallback.ID])
	assert.True(t, ids[spec.Notify.TargetIDs[0]])
}

func testAlertTargetManagement(t *testing.T) {
	ctx := context.Background()
	keys := map[string]string{"old": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("o", 32))), "new": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("n", 32)))}
	old, err := alerting.NewTargetVault("old", keys)
	require.NoError(t, err)
	input := alerting.TargetInput{Name: "Private operations address", Type: "email", Enabled: true, Language: "en", Credentials: &alerting.TargetSecret{Address: "ops@example.com"}}
	user := alerting.Actor{ID: 1, Role: common.RoleCommonUser}
	root := alerting.Actor{ID: 3, Role: common.RoleRootUser}
	for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser} {
		_, err := old.Save(ctx, alerting.Actor{ID: 1, Role: role}, 1, 0, input)
		assert.ErrorIs(t, err, alerting.ErrForbidden)
	}
	target, err := old.Save(ctx, root, 1, 0, input)
	require.NoError(t, err)
	encoded, err := common.Marshal(target)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "ops@example.com")
	assert.NotContains(t, string(encoded), "ciphertext")
	rotated, err := alerting.NewTargetVault("new", keys)
	require.NoError(t, err)
	input.ExpectedRevision, input.Credentials = target.Revision, nil
	_, err = rotated.Save(ctx, user, 1, target.ID, input)
	assert.ErrorIs(t, err, alerting.ErrForbidden)
	updated, err := rotated.Save(ctx, root, 1, target.ID, input)
	require.NoError(t, err)
	assert.Equal(t, "new", updated.KeyID)
	secret, err := rotated.Open(*updated)
	require.NoError(t, err)
	assert.Equal(t, "ops@example.com", secret.Address)
	input.Credentials = &alerting.TargetSecret{Address: "other@example.com"}
	input.ExpectedRevision = 0
	_, err = rotated.Save(ctx, user, 2, 0, input)
	assert.ErrorIs(t, err, alerting.ErrForbidden)
	_, err = rotated.Save(ctx, root, 2, 0, input)
	require.NoError(t, err)
	t.Setenv("ALERTING_PRIVATE_TARGET_CIDRS", "10.0.0.0/24")
	input.Type = "webhook_v2"
	input.Credentials = &alerting.TargetSecret{Address: "https://10.0.0.7/notify", PrivateNetwork: true}
	_, err = rotated.Save(ctx, user, 1, 0, input)
	assert.ErrorIs(t, err, alerting.ErrForbidden)
	_, err = rotated.Save(ctx, root, 0, 0, input)
	require.NoError(t, err)
	input.Credentials.Address = "https://10.1.0.7/notify"
	_, err = rotated.Save(ctx, root, 0, 0, input)
	assert.ErrorIs(t, err, alerting.ErrTargetRejected)
	input.Credentials.Address = "https://169.254.169.254/metadata"
	_, err = rotated.Save(ctx, root, 0, 0, input)
	assert.ErrorIs(t, err, alerting.ErrTargetRejected)
	var lookups atomic.Int64
	previousResolver := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		lookups.Add(1)
		return nil, errors.New("DNS is unavailable during migration")
	}}
	t.Cleanup(func() { net.DefaultResolver = previousResolver })
	for _, item := range []struct {
		setting map[string]any
		kind    string
		feishu  bool
	}{
		{map[string]any{"notify_type": "email", "notification_email": "legacy@example.com"}, "email", false},
		{map[string]any{"notify_type": "webhook", "webhook_url": "https://legacy-alert.invalid/generic", "webhook_secret": "old-secret"}, "webhook_v1", false},
		{map[string]any{"notify_type": "webhook", "webhook_url": "https://127.0.0.1/bot", "webhook_secret": "old-secret"}, "feishu", true},
		{map[string]any{"notify_type": "bark", "bark_url": "https://198.18.0.7/key/{{title}}/{{content}}"}, "bark", false},
		{map[string]any{"notify_type": "gotify", "gotify_url": "http://10.0.0.7:8080", "gotify_token": "old-token", "gotify_priority": 7}, "gotify", false},
	} {
		setting, err := common.Marshal(item.setting)
		require.NoError(t, err)
		require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 2).Update("setting", string(setting)).Error)
		_, err = alerting.ImportLegacyNotification(ctx, user, rotated, 2, item.feishu)
		assert.ErrorIs(t, err, alerting.ErrForbidden)
		first, err := alerting.ImportLegacyNotification(ctx, root, rotated, 2, item.feishu)
		require.NoError(t, err)
		assert.Equal(t, item.kind, first.Type)
		second, err := alerting.ImportLegacyNotification(ctx, root, rotated, 2, item.feishu)
		require.NoError(t, err)
		assert.Equal(t, first.ID, second.ID, "repeat import reuses the same encrypted destination")
		secret, err := rotated.Open(*first)
		require.NoError(t, err)
		switch item.kind {
		case "email":
			assert.Equal(t, item.setting["notification_email"], secret.Address)
		case "webhook_v1", "feishu":
			assert.Equal(t, item.setting["webhook_url"], secret.Address)
			assert.Equal(t, "old-secret", secret.Secret)
		case "bark":
			assert.Equal(t, item.setting["bark_url"], secret.Address)
		case "gotify":
			assert.Equal(t, item.setting["gotify_url"], secret.Address)
		}
		if item.kind == "gotify" {
			assert.Equal(t, "old-token", secret.Token)
			assert.Equal(t, 7, secret.Priority)
		}
		var unchanged model.User
		require.NoError(t, model.DB.Select("id", "setting").First(&unchanged, 2).Error)
		assert.Equal(t, string(setting), unchanged.Setting)
		if item.kind == "feishu" {
			_, err = rotated.Save(ctx, root, 2, 0, alerting.TargetInput{Name: "New target", Type: "feishu", Enabled: true, Credentials: &secret})
			assert.ErrorIs(t, err, alerting.ErrTargetRejected, "new target validation remains independent of migration")
			_, err = rotated.Deliver(ctx, *first, model.AlertEvent{Kind: "test"})
			assert.ErrorIs(t, err, alerting.ErrTargetRejected, "import must not bypass delivery-time network checks")
		}
	}
	assert.Zero(t, lookups.Load(), "legacy imports must not depend on DNS availability")
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 2).Update("setting", "").Error)
}

func testAlertWatchdog(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	destination := model.AlertTarget{OwnerUserID: 0, Name: "Independent platform operations", Type: "email", Enabled: true, Revision: 1}
	require.NoError(t, model.DB.Create(&destination).Error)
	engine := alerting.Engine{BootID: "independent-watchdog"}
	for range 2 {
		require.NoError(t, engine.Watchdog(ctx, []int64{destination.ID}, now))
	}
	var events []model.AlertEvent
	require.NoError(t, model.DB.Where("kind = ?", "engine_health").Find(&events).Error)
	require.Len(t, events, 1)
	var jobs []model.AlertJob
	require.NoError(t, model.DB.Where("event_id = ?", events[0].ID).Find(&jobs).Error)
	require.Len(t, jobs, 1)
	assert.True(t, jobs[0].Platform)
}

func testAlertFirstOutputAggregations(t *testing.T) {
	ctx := t.Context()
	row, spec, target := alertRuleFixture(t, "ttft_ms")
	spec.Condition.Stream = new(true)
	spec.Condition.Aggregation = "max"
	spec.Condition.ThresholdMS, spec.Condition.RecoveryThresholdMS = 3000, 100
	spec.Condition.MinSamples, spec.Condition.Window.DurationSeconds = 1, 120
	actor := alerting.Actor{ID: 3, Role: common.RoleRootUser}
	saved, err := alerting.SaveRule(ctx, actor, 1, row.ID, row.Revision, spec)
	require.NoError(t, err)
	spec, err = model.AlertRuleConfig(*saved)
	require.NoError(t, err)
	require.Equal(t, "max", spec.Condition.Aggregation)

	start := time.Now().Truncate(time.Minute).Add(time.Minute)
	end := start.Add(2 * time.Minute)
	now := end.Add(36 * time.Second)
	sample := model.AlertObservation{Namespace: "health", Kind: "finished", Layer: "request", Stream: true, UserID: 1, TokenID: 11, SampleClass: "production", Outcome: "success", AttributionCovered: true, DurationMS: new(int64(12000)), OccurredAt: start.UnixMilli()}
	facts := []model.AlertObservation{sample} // A finished stream with no observed output.
	for _, group := range []struct{ ms, count int }{{500, 1}, {501, 1}, {750, 8}, {1000, 5}, {1500, 3}, {3000, 1}, {3001, 1}} {
		for range group.count {
			sample.OccurredAt = start.Add(time.Duration(len(facts)%2) * time.Minute).UnixMilli()
			sample.TTFTMS = new(int64(group.ms))
			facts = append(facts, sample)
		}
	}
	testAlertFeedMinutes(t, start, end, facts)
	for _, tc := range []struct {
		aggregation string
		value       int64
	}{{"min", 500}, {"p50", 750}, {"p75", 1000}, {"p90", 1500}, {"max", 3001}} {
		spec.Condition.Aggregation = tc.aggregation
		require.NoError(t, alerting.Validate(ctx, actor, 1, &spec))
		m, err := alerting.Measure(ctx, *saved, spec, target, now)
		require.NoError(t, err)
		require.Equal(t, "complete", m.Status, "%s: %s", tc.aggregation, m.Reason)
		assert.Equal(t, tc.value, m.Value, tc.aggregation)
		assert.EqualValues(t, 20, m.Samples)
		assert.EqualValues(t, 1, m.Missing)
		points, err := alerting.ReplayRule(ctx, *saved, spec, start.UnixMilli(), end.UnixMilli(), 1, now)
		require.NoError(t, err)
		require.Len(t, points, 1)
		assert.Equal(t, tc.value, points[0].Measurement.Value)
		assert.Equal(t, tc.aggregation == "max", points[0].Matched)
	}
	// 3000 and 3001 share a histogram bin. One slow stream still triggers max.
	engine := alerting.Engine{BootID: "test-worker"}
	require.NoError(t, engine.Evaluate(ctx, now))
	var triggers int64
	require.NoError(t, model.DB.Model(&model.AlertEvent{}).Where("rule_id = ? AND kind = ?", saved.ID, "trigger").Count(&triggers).Error)
	assert.EqualValues(t, 1, triggers)
}

func testAlertSlowChannelCalibration(t *testing.T) {
	ctx := context.Background()
	end := time.Now().Truncate(time.Minute)
	now := end.Add(36 * time.Second)
	// Business-equivalent histograms reproduce the documented rounded means,
	// exact percentile ranks and 82/60 slow-request counts without user log IDs.
	cases := []struct {
		id                             int
		name                           string
		distribution                   [][2]int
		count                          int64
		mean, p95, p99, slow, verySlow int64
	}{
		{101, "Control provider A", [][2]int{{316, 2000}, {1274, 3000}, {100, 7000}, {26, 9000}}, 1716, 3139, 7000, 9000, 0, 0},
		{102, "Control provider B", [][2]int{{232, 2000}, {1347, 3000}, {100, 7000}, {26, 9000}}, 1705, 3190, 7000, 9000, 0, 0},
		{103, "Slow provider", [][2]int{{644, 11000}, {586, 12000}, {22, 48000}, {46, 90000}, {14, 224000}}, 1312, 17109, 48000, 224000, 82, 60},
	}
	rule := model.AlertRule{EffectiveAt: now.Add(-time.Hour).UnixMilli()}
	spec := model.AlertRuleSpec{Scope: model.AlertScope{Type: "channel", GroupMode: "per_entity"}, Condition: model.AlertCondition{Metric: "duration_ms", Aggregation: "p95", LatencyBasis: "channel_attempt", Operator: "gt", ThresholdMS: 30000, RecoveryThresholdMS: 10000, MinSamples: 20, Window: model.AlertWindow{Type: "rolling", DurationSeconds: 300, Timezone: "Asia/Shanghai"}}, Trigger: model.AlertTrigger{Mode: "incident"}}
	for _, tc := range cases {
		channel := model.Channel{Id: tc.id, Name: tc.name, Type: 1, Models: "sample-model", Group: "default", Status: common.ChannelStatusEnabled}
		require.NoError(t, model.DB.Create(&channel).Error)
		spec.Scope.ChannelIDs = []int{tc.id}
		targets, err := alerting.ResolveTargets(ctx, rule, spec)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		assert.Equal(t, tc.name, targets[0].Name)
		facts := make([]model.AlertObservation, 0, tc.count)
		for _, bucket := range tc.distribution {
			for range bucket[0] {
				duration := int64(bucket[1])
				id := model.AlertIdentity("latency-calibration", tc.id, len(facts))
				facts = append(facts, model.AlertObservation{ID: id, SourceID: id, Namespace: "health", Kind: "finished", Layer: "channel_attempt", ChannelID: tc.id, ChannelName: tc.name, ModelKey: "sample-model", ConfigVersion: targets[0].ConfigVersion, SampleClass: "production", Outcome: "success", OccurredAt: now.Add(-time.Minute).UnixMilli(), DurationMS: &duration, AttributionCovered: true})
			}
		}
		for _, threshold := range []int64{0, 30000, 60000} {
			selected := spec
			selected.Condition.SlowThresholdMS = threshold
			if threshold > 0 {
				selected.Condition.Metric = "slow_request_count"
			}
			encoded, e := common.Marshal(selected)
			require.NoError(t, e)
			require.NoError(t, model.DB.Create(&model.AlertRule{Enabled: true, Revision: 1, EffectiveAt: rule.EffectiveAt, Config: string(encoded)}).Error)
		}
		testAlertFeedMinutes(t, end.Add(-5*time.Minute), end, facts)
		for _, aggregation := range []struct {
			name string
			want int64
		}{
			{"mean", tc.mean}, {"p95", tc.p95}, {"p99", tc.p99},
			{"min", int64(tc.distribution[0][1])},
			{"max", int64(tc.distribution[len(tc.distribution)-1][1])},
		} {
			spec.Condition.Aggregation = aggregation.name
			m, err := alerting.Measure(ctx, rule, spec, targets[0], now)
			require.NoError(t, err)
			require.Equal(t, "complete", m.Status, m.Reason)
			assert.Equal(t, tc.count, m.Samples)
			assert.Equal(t, aggregation.want, m.Value)
		}
		spec.Condition.Metric = "slow_request_count"
		for _, threshold := range []struct{ ms, want int64 }{{30000, tc.slow}, {60000, tc.verySlow}} {
			spec.Condition.SlowThresholdMS = threshold.ms
			m, err := alerting.Measure(ctx, rule, spec, targets[0], now)
			require.NoError(t, err)
			assert.Equal(t, threshold.want, m.Value)
		}
		spec.Condition.Metric = "duration_ms"
		spec.Condition.SlowThresholdMS = 0
		spec.Condition.Aggregation = "p95"
		points, err := alerting.ReplayRule(ctx, rule, spec, now.Add(-time.Minute).UnixMilli(), now.UnixMilli(), 1, now)
		require.NoError(t, err)
		require.Len(t, points, 1)
		assert.Equal(t, tc.id == 103, points[0].Matched, "only the slow provider exceeds a 30 second p95 threshold")
	}
}

func testAlertUsageBridge(t *testing.T) {
	oldAlert, oldStats, oldLogs, oldRedis := common.AlertingEnabled, common.DataExportEnabled, common.LogConsumeEnabled, common.RedisEnabled
	common.AlertingEnabled, common.DataExportEnabled, common.LogConsumeEnabled, common.RedisEnabled = true, false, false, false
	t.Cleanup(func() {
		common.AlertingEnabled, common.DataExportEnabled, common.LogConsumeEnabled, common.RedisEnabled = oldAlert, oldStats, oldLogs, oldRedis
	})
	params := model.LogQuotaDataCache{EventID: model.QuotaDataActionID("alert-fixture", "statistics-toggle"), UserId: 1, Username: "alert-owner", ModelName: "alert-usage-bridge", ClientUserId: strings.Repeat("u", 200), ClientScenairo: strings.Repeat("s", 200), ProjectName: strings.Repeat("p", 200), PlanId: 1, Quota: 5000, CreatedAt: time.Now().Unix(), TokenId: 11, ChannelId: 77, TokenUsed: 15, PromptTokens: 10, CompletionTokens: 5, CachedTokens: 4, ClaudeCacheCreation5mTokens: 2, ClaudeCacheCreation1hTokens: 3, FirstTokenMs: 100, UseTimeSeconds: 2}
	require.NoError(t, model.LogQuotaData(&params))
	var count int64
	require.NoError(t, model.DB.Model(&model.QuotaData{}).Where("model_name = ?", params.ModelName).Count(&count).Error)
	assert.Zero(t, count, "alert-only acceptance must not enable statistics")
	common.DataExportEnabled = true
	require.NoError(t, model.LogQuotaData(&params))
	require.NoError(t, model.SaveQuotaDataCache())
	refund := params
	refund.EventID = model.QuotaDataActionID("alert-fixture", "statistics-refund")
	refund.Quota = -2000
	refund.IsSettlementAdjustment = true
	require.NoError(t, model.LogQuotaData(&refund))
	require.NoError(t, model.SaveQuotaDataCache())
	var aggregate model.QuotaData
	require.NoError(t, model.DB.Where("model_name = ?", params.ModelName).First(&aggregate).Error)
	assert.Equal(t, 3000, aggregate.Quota)
	assert.Equal(t, 1, aggregate.Count)
	assert.Equal(t, 15, aggregate.TokenUsed)
	assert.Equal(t, 10, aggregate.PromptTokens)
	assert.Equal(t, 5, aggregate.CompletionTokens)
	assert.Equal(t, 4, aggregate.CachedTokens)
	assert.Equal(t, 2, aggregate.ClaudeCacheCreation5mTokens)
	assert.Equal(t, 3, aggregate.ClaudeCacheCreation1hTokens)
	assert.Equal(t, 1, aggregate.CacheWrite5mRequestCount)
	assert.Equal(t, 1, aggregate.CacheWrite1hRequestCount)
	assert.Equal(t, 1, aggregate.CacheReadRequestCount)
	assert.Equal(t, 1, aggregate.StreamRequestCount)
	assert.Equal(t, 100, aggregate.FrtSum)
	assert.Equal(t, 2000, aggregate.RequestTimeSum)
	common.DataExportEnabled = false
	model.RefundQuotaData(&model.Task{ID: 501, TaskID: "legacy-video-refund-fixture", UserId: 1, Quota: 1000, ChannelId: 77, Properties: model.Properties{TokenId: 11, OriginModelName: params.ModelName, ClientUserId: params.ClientUserId, ClientScenairo: params.ClientScenairo, ProjectName: params.ProjectName, PlanId: params.PlanId}})
	var settled []model.AlertObservation
	model.AlertIngress.Drain(time.Now(), func(f model.AlertObservation) {
		if f.ModelKey == params.ModelName {
			settled = append(settled, f)
		}
	})
	require.NotEmpty(t, settled)
	var copied model.AlertObservation
	for _, f := range settled {
		if f.SourceID == params.EventID {
			copied = f
			break
		}
	}
	assert.Equal(t, params.ClientUserId, copied.ClientUserID)
	assert.Equal(t, params.ClientScenairo, copied.ClientScenario)
	assert.Equal(t, params.ProjectName, copied.ProjectName)
	assert.Equal(t, params.PlanId, copied.PlanID)
	require.NoError(t, model.DB.Where("id = ?", aggregate.Id).First(&aggregate).Error)
	assert.Equal(t, 3000, aggregate.Quota, "independent alert refund never updates quota_data")
	// Exercise the actual consume-log entry: all traditional logging switches
	// are off, and no log database is configured by this fixture.
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("username", "alert-owner")
	c.Set(common.RequestIdKey, "minimal-alert-only-log")
	model.RecordConsumeLog(c, 1, model.RecordConsumeLogParams{ModelName: "alert-minimal-only", Quota: 250, TokenId: 11, ChannelId: 77, Other: model.NewLogOther()})
	var collected int
	model.AlertIngress.Drain(time.Now(), func(f model.AlertObservation) {
		if f.ModelKey == "alert-minimal-only" {
			collected++
		}
	})
	assert.Equal(t, 1, collected)
	require.NoError(t, model.DB.Model(&model.QuotaData{}).Where("model_name = ?", "alert-minimal-only").Count(&count).Error)
	assert.Zero(t, count)
}

func TestAlertNotificationUsageDetails(t *testing.T) {
	for _, language := range []string{"en", "zh-CN", "zh-TW"} {
		t.Run(language, func(t *testing.T) {
			condition := model.AlertCondition{Metric: "spend_net", ThresholdUSD: "1000", Window: model.AlertWindow{Timezone: "Asia/Shanghai"}}
			event := alertNotificationFixture(t, condition, 157340000, "milestone")
			spec := model.AlertRuleSpec{Name: "User spending", Severity: "P2", QuotaUnit: 1000000, Scope: model.AlertScope{Type: "account"}, Condition: condition, Trigger: model.AlertTrigger{Mode: "milestone", StepUSD: "1000"}}
			config, err := common.Marshal(spec)
			require.NoError(t, err)
			event.RuleConfig = string(config)
			event.MilestoneFirst, event.MilestoneLast = 443, 444
			for _, target := range []alerting.MonitoredTarget{{Type: "account", ID: 62, OwnerUserID: 62}, {Type: "api_key", ID: 19, OwnerUserID: 62}} {
				evidence, err := common.Marshal(map[string]any{"target": target, "measurement": alerting.Measurement{Value: 444500000000, Samples: 16, Status: "complete"}})
				require.NoError(t, err)
				event.Evidence = string(evidence)
				message := alerting.RenderNotification(language, event)
				assert.Contains(t, message, "UserID=62")
				if target.Type == "api_key" {
					assert.Contains(t, message, "KeyID=19")
				}
				assert.Contains(t, message, "444000 USD")
				assert.Contains(t, message, "1000 USD")
				assert.NotContains(t, message, "alert.target.")
				assert.NotContains(t, message, "alert.milestone.amount")
			}
		})
	}
}

func testAlertTrafficBaselines(t *testing.T) {
	ctx := context.Background()
	root := alerting.Actor{ID: 3, Role: common.RoleRootUser}
	target := model.AlertTarget{OwnerUserID: 0, Name: "Traffic operations", Type: "email", Enabled: true, Revision: 1}
	require.NoError(t, model.DB.Create(&target).Error)
	for _, id := range []int{3101, 3102} {
		require.NoError(t, model.DB.Create(&model.Channel{Id: id, Name: fmt.Sprintf("traffic-%d", id), Type: 1, Status: common.ChannelStatusEnabled, Models: "traffic-model", Group: "default"}).Error)
	}
	var spec model.AlertRuleSpec
	require.NoError(t, common.UnmarshalJsonStr(fmt.Sprintf(`{"name":"Traffic drop","category":"health","severity":"P2","enabled":true,"management_mode":"platform_enforced","scope":{"type":"channel_model","channel_ids":[3101],"group_mode":"per_entity","model_selector":{"mode":"explicit","models":["traffic-model"]}},"condition":{"metric":"request_volume_change","change_direction":"decrease","baseline":{"mode":"manual","count":10},"operator":"gte","threshold_bps":5000,"recovery_threshold_bps":2000,"min_samples":0,"hold_seconds":0,"recovery_seconds":0,"window":{"type":"rolling","duration_seconds":300,"timezone":"Asia/Shanghai"}},"trigger":{"mode":"incident","repeat_seconds":60},"notify":{"target_ids":[%d],"on_recovery":true},"actions":[],"recovery":{"mode":"manual"}}`, target.ID), &spec))
	require.NoError(t, alerting.Validate(ctx, root, 0, &spec))
	row, err := alerting.SaveRule(ctx, root, 0, 0, 0, spec)
	require.NoError(t, err)
	end := time.Now().Truncate(time.Minute)
	now := end.Add(36 * time.Second)
	var facts []model.AlertObservation
	row.EffectiveAt = now.Add(-time.Hour).UnixMilli()
	require.NoError(t, model.DB.Model(row).Update("effective_at", row.EffectiveAt).Error)
	targets, err := alerting.ResolveTargets(ctx, *row, spec)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	monitored := targets[0]
	for i := range 4 {
		at := end.Add(-time.Duration(30+i) * time.Second).UnixMilli()
		fact := model.AlertObservation{ID: model.AlertIdentity("traffic-start", i), SourceID: model.AlertIdentity("traffic-source", i), Namespace: "health", Kind: "started", Layer: "channel_attempt", ChannelID: 3101, ChannelName: "traffic-3101", UserID: 1, TokenID: 11, ModelKey: monitored.Model, ConfigVersion: monitored.ConfigVersion, SampleClass: "production", AttributionCovered: true, Sequence: 1, StartedAt: at, OccurredAt: at, RequestID: "same-user-request"}
		fact.Kind = "admission"
		facts = append(facts, fact)
	}
	facts = append(facts, model.AlertObservation{Kind: "admission", Namespace: "health", Layer: "request", SampleClass: "production", UserID: 1, ModelKey: "traffic-model", OccurredAt: end.Add(-time.Minute).UnixMilli()})
	testAlertFeedMinutes(t, end.Add(-5*time.Minute), end, facts)
	measured, err := alerting.Measure(ctx, *row, spec, monitored, now)
	require.NoError(t, err)
	require.Equal(t, "complete", measured.Status, measured.Reason)
	assert.EqualValues(t, 6000, measured.Value, "four started attempts against a baseline of ten is a 60 percent decrease, even while all are in flight")
	engine := alerting.Engine{}
	require.NoError(t, engine.ApplyMeasurement(ctx, *row, spec, monitored, measured, now))
	var events []model.AlertEvent
	require.NoError(t, model.DB.Where("rule_id = ?", row.ID).Find(&events).Error)
	require.Len(t, events, 1)
	for _, language := range []string{"en", "zh-CN", "zh-TW"} {
		notification := alerting.RenderNotification(language, events[0])
		assert.Contains(t, notification, "60%")
		assert.Contains(t, notification, "50%")
		assert.NotContains(t, notification, "6000")
	}
	// A drifted history must not replace the incident's original baseline.
	drifted := measured
	var payload map[string]any
	encoded, err := common.Marshal(drifted)
	require.NoError(t, err)
	require.NoError(t, common.Unmarshal(encoded, &payload))
	traffic := payload["traffic"].(map[string]any)
	traffic["baseline_scaled"] = "40000"
	encoded, err = common.Marshal(payload)
	require.NoError(t, err)
	require.NoError(t, common.Unmarshal(encoded, &drifted))
	require.NoError(t, engine.ApplyMeasurement(ctx, *row, spec, monitored, drifted, now.Add(time.Second)))
	var incident model.AlertIncident
	require.NoError(t, model.DB.Where("rule_id = ?", row.ID).First(&incident).Error)
	assert.Equal(t, "firing", incident.Status, "a falling baseline must not silently recover an ongoing drop")
	// A fresh engine must recover against the persisted baseline, with its own
	// recovery hold, even when the current historical baseline is unavailable.
	recovered := measured
	recovered.Traffic = &alerting.TrafficMeasurement{Count: 8, CurrentComplete: true}
	recovered.Status, recovered.Reason = "warming_up", "baseline_insufficient"
	recoverySpec := spec
	recoverySpec.Condition.RecoverySeconds = 10
	restarted := alerting.Engine{}
	require.NoError(t, restarted.ApplyMeasurement(ctx, *row, recoverySpec, monitored, recovered, now.Add(2*time.Second)))
	require.NoError(t, model.DB.First(&incident, incident.ID).Error)
	assert.Equal(t, "firing", incident.Status)
	require.NoError(t, restarted.ApplyMeasurement(ctx, *row, recoverySpec, monitored, recovered, now.Add(12*time.Second)))
	require.NoError(t, model.DB.First(&incident, incident.ID).Error)
	assert.Equal(t, "resolved", incident.Status)
	var recoveryEvent model.AlertEvent
	require.NoError(t, model.DB.Where("rule_id = ? AND kind = ?", row.ID, "recovery").First(&recoveryEvent).Error)
	assert.Contains(t, alerting.RenderNotification("en", recoveryEvent), "20%")
	// Absolute request counts treat a fully covered empty window as zero.
	absolute := spec
	absolute.Condition.Metric = "request_started_count"
	absolute.Condition.Operator = "lt"
	absolute.Condition.ThresholdCount = 1
	absolute.Condition.RecoveryThresholdCount = 1
	absolute.Condition.Window.DurationSeconds = 60
	absolute.Scope.Type = "channel"
	absolute.Scope.ChannelIDs = []int{3102}
	absolute.Condition.Baseline = nil
	absolute.Condition.ChangeDirection = ""
	require.NoError(t, alerting.Validate(ctx, root, 0, &absolute))
	emptyRow, err := alerting.SaveRule(ctx, root, 0, 0, 0, absolute)
	require.NoError(t, err)
	finalRule := absolute
	finalRule.Name = "Completed requests for the idle channel"
	finalRule.Condition.Metric = "request_count"
	_, err = alerting.SaveRule(ctx, root, 0, 0, 0, finalRule)
	require.NoError(t, err)
	emptyRow.EffectiveAt = row.EffectiveAt
	require.NoError(t, model.DB.Model(emptyRow).Update("effective_at", emptyRow.EffectiveAt).Error)
	emptyTargets, err := alerting.ResolveTargets(ctx, *emptyRow, absolute)
	require.NoError(t, err)
	testAlertFeedMinutes(t, end.Add(-35*time.Minute), end, facts)
	zero, err := alerting.Measure(ctx, *emptyRow, absolute, emptyTargets[0], now)
	require.NoError(t, err)
	assert.Equal(t, "complete", zero.Status, zero.Reason)
	assert.Zero(t, zero.Value)
	require.NoError(t, engine.ApplyMeasurement(ctx, *emptyRow, absolute, emptyTargets[0], zero, now))
	var zeroEvents int64
	require.NoError(t, model.DB.Model(&model.AlertEvent{}).Where("rule_id = ?", emptyRow.ID).Count(&zeroEvents).Error)
	assert.EqualValues(t, 1, zeroEvents)
	// Global models use parent operations, not the four retry attempts.
	global := spec
	global.Scope.Type = "model"
	global.Scope.ChannelIDs = nil
	global.Condition.LatencyBasis = "gateway_request"
	globalRow, err := alerting.SaveRule(ctx, root, 0, 0, 0, global)
	require.NoError(t, err)
	globalRow.EffectiveAt = row.EffectiveAt
	require.NoError(t, model.DB.Model(globalRow).Update("effective_at", globalRow.EffectiveAt).Error)
	globalTargets, err := alerting.ResolveTargets(ctx, *globalRow, global)
	require.NoError(t, err)
	require.Len(t, globalTargets, 1)
	testAlertFeedMinutes(t, end.Add(-35*time.Minute), end, facts)
	overall, err := alerting.Measure(ctx, *globalRow, global, globalTargets[0], now)
	require.NoError(t, err)
	assert.Equal(t, "complete", overall.Status, overall.Reason)
	assert.EqualValues(t, 9000, overall.Value)
	assert.Error(t, alerting.Validate(ctx, alerting.Actor{ID: 1, Role: common.RoleCommonUser}, 0, &global))
	for _, invalid := range []struct {
		name   string
		change func(*model.AlertRuleSpec)
	}{
		{"zero manual baseline", func(s *model.AlertRuleSpec) { s.Condition.Baseline.Count = 0 }},
		{"decrease above 100 percent", func(s *model.AlertRuleSpec) { s.Condition.ThresholdBPS = 10001 }},
		{"recovery overlaps trigger", func(s *model.AlertRuleSpec) { s.Condition.RecoveryThresholdBPS = s.Condition.ThresholdBPS }},
		{"overlapping history", func(s *model.AlertRuleSpec) {
			s.Condition.Baseline = &model.AlertTrafficBaseline{Mode: "historical", HistorySeconds: 60}
		}},
		{"non-incident trigger", func(s *model.AlertRuleSpec) { s.Trigger.Mode = "once" }},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			encoded, err := common.Marshal(spec)
			require.NoError(t, err)
			var candidate model.AlertRuleSpec
			require.NoError(t, common.Unmarshal(encoded, &candidate))
			invalid.change(&candidate)
			assert.ErrorIs(t, alerting.Validate(ctx, root, 0, &candidate), alerting.ErrInvalid)
		})
	}
	historical := spec
	historical.Condition.ChangeDirection = "increase"
	historical.Condition.ThresholdBPS = 15000
	historical.Condition.Window.DurationSeconds = 299
	historical.Condition.Baseline = &model.AlertTrafficBaseline{Mode: "historical", HistorySeconds: 1799, MinimumCount: 1}
	legacyJSON, err := common.Marshal(historical)
	require.NoError(t, err)
	historyRow, err := alerting.SaveRule(ctx, root, 0, 0, 0, historical)
	require.NoError(t, err)
	var stored model.AlertRuleSpec
	require.NoError(t, common.UnmarshalJsonStr(historyRow.Config, &stored))
	assert.EqualValues(t, 300, stored.Condition.Window.DurationSeconds)
	assert.EqualValues(t, 1800, stored.Condition.Baseline.HistorySeconds)
	historyRow.Config = string(legacyJSON)
	require.NoError(t, model.DB.Model(historyRow).Update("config", historyRow.Config).Error)
	historical, err = model.AlertRuleConfig(*historyRow)
	require.NoError(t, err)
	historyRow.EffectiveAt = row.EffectiveAt
	require.NoError(t, model.DB.Model(historyRow).Update("effective_at", historyRow.EffectiveAt).Error)
	for i := range 9 {
		at := now.Add(-10 * time.Minute).UnixMilli()
		fact := model.AlertObservation{ID: model.AlertIdentity("traffic-history", i), SourceID: model.AlertIdentity("traffic-history-source", i), Namespace: "health", Kind: "started", Layer: "channel_attempt", ChannelID: 3101, UserID: 1, ModelKey: monitored.Model, ConfigVersion: monitored.ConfigVersion, SampleClass: "production", AttributionCovered: true, Sequence: 1, StartedAt: at, OccurredAt: at}
		fact.Kind = "admission"
		facts = append(facts, fact)
	}
	for _, excluded := range []struct {
		class   string
		channel int
	}{{"probe", 3101}, {"production", 3102}} {
		at := now.Add(-10 * time.Minute).UnixMilli()
		fact := model.AlertObservation{ID: model.AlertIdentity("traffic-excluded", excluded.class), SourceID: model.AlertIdentity("traffic-excluded-source", excluded.class), Namespace: "health", Kind: "started", Layer: "channel_attempt", ChannelID: excluded.channel, UserID: 1, ModelKey: monitored.Model, ConfigVersion: monitored.ConfigVersion, SampleClass: excluded.class, Sequence: 1, StartedAt: at, OccurredAt: at}
		fact.Kind = "admission"
		facts = append(facts, fact)
	}
	testAlertFeedMinutes(t, end.Add(-35*time.Minute), end, facts)
	growth, err := alerting.Measure(ctx, *historyRow, historical, monitored, now)
	require.NoError(t, err)
	require.Equal(t, "complete", growth.Status, growth.Reason)
	assert.EqualValues(t, 15000, growth.Traffic.BaselineScaled, "nine historical starts over 30 minutes normalize to 1.5 calls per five-minute window")
	assert.EqualValues(t, 16666, growth.Value, "growth beyond 100 percent is valid")
	var beforeEvents, afterEvents int64
	require.NoError(t, model.DB.Model(&model.AlertEvent{}).Count(&beforeEvents).Error)
	points, err := alerting.ReplayRule(ctx, *historyRow, historical, end.Add(-time.Minute).UnixMilli(), end.UnixMilli(), 1, now)
	require.NoError(t, err)
	require.Len(t, points, 1)
	assert.True(t, points[0].Matched)
	assert.EqualValues(t, 16666, points[0].Measurement.Value)
	require.NoError(t, model.DB.Model(&model.AlertEvent{}).Count(&afterEvents).Error)
	assert.Equal(t, beforeEvents, afterEvents, "replay does not emit notifications")
	historical.Condition.Baseline.MinimumCount = 2
	low, err := alerting.Measure(ctx, *historyRow, historical, monitored, now)
	require.NoError(t, err)
	assert.Equal(t, "warming_up", low.Status)
	assert.Equal(t, "baseline_insufficient", low.Reason)
	// Previously configured final-request counts also accept a healthy zero.
	absolute.Condition.Metric = "request_count"
	finalCount, err := alerting.Measure(ctx, *emptyRow, absolute, emptyTargets[0], now)
	require.NoError(t, err)
	assert.Equal(t, "complete", finalCount.Status, finalCount.Reason)
	assert.Zero(t, finalCount.Value)
	require.NoError(t, model.AlertLogDB().Where("occurred_at = ?", end.Add(-time.Minute).UnixMilli()).Delete(&model.AlertCoverageMinute{}).Error)
	absolute.Condition.Metric = "request_started_count"
	unknown, err := alerting.Measure(ctx, *emptyRow, absolute, emptyTargets[0], now)
	require.NoError(t, err)
	assert.NotEqual(t, "complete", unknown.Status, "a telemetry outage cannot be treated as zero traffic")
}

func TestAlertTrafficPreviewThreshold(t *testing.T) {
	spec := model.AlertRuleSpec{}
	spec.Condition.Metric = "request_volume_change"
	spec.Condition.Operator = "gte"
	spec.Condition.ThresholdBPS = 5000
	for _, tc := range []struct {
		status string
		value  int64
		match  bool
	}{{"complete", 5000, true}, {"complete", 4999, false}, {"warming_up", 0, false}, {"partial", 0, false}} {
		m := alerting.Measurement{Value: tc.value, Status: tc.status}
		result := m.ThresholdMatch(spec)
		if tc.status != "complete" {
			assert.Nil(t, result)
			continue
		}
		require.NotNil(t, result)
		assert.Equal(t, tc.match, *result)
	}
}

func testReplicatedAlertWindow(t *testing.T) {
	ctx := context.Background()
	rule, spec, target := alertRuleFixture(t, "failure_rate")
	// Keep only this rule in the disposable fixture so its real writer produces
	// a unique seed dimension and plan for the seven-replica history.
	require.NoError(t, model.DB.Model(&model.AlertRule{}).Where("id <> ?", rule.ID).Update("enabled", false).Error)
	end := time.Now().Truncate(time.Minute)
	start := end.Add(-24 * time.Hour)
	rule.EffectiveAt = start.Add(-time.Minute).UnixMilli()
	spec.Condition.Window.DurationSeconds = 86400
	fact := model.AlertObservation{Kind: "finished", Namespace: "health", Layer: "request", UserID: 1, TokenID: 11, SampleClass: "production", Outcome: "failure", OccurredAt: end.Add(-time.Second).UnixMilli(), AttributionCovered: true}
	testAlertFeedMinutes(t, end.Add(-time.Minute), end, []model.AlertObservation{fact})
	db := model.AlertLogDB()
	var seed model.AlertMetricMinute
	var coverage model.AlertCoverageMinute
	require.NoError(t, db.Where("occurred_at = ?", end.Add(-time.Minute).UnixMilli()).Take(&seed).Error)
	require.NoError(t, db.Where("occurred_at = ?", seed.OccurredAt).Take(&coverage).Error)
	require.NoError(t, db.Where("1=1").Delete(&model.AlertMetricMinute{}).Error)
	require.NoError(t, db.Where("1=1").Delete(&model.AlertCoverageMinute{}).Error)
	members := []string{"n1", "n2", "n3", "n4", "n5", "n6", "n7"}
	coverage.Members = strings.Join(members, ",")
	minutes := make([]model.AlertMetricMinute, 0, 1440*len(members))
	reports := make([]model.AlertCoverageMinute, 0, cap(minutes))
	for at := start; at.Before(end); at = at.Add(time.Minute) {
		for _, boot := range members {
			row := model.AlertHistoryRow{ID: fmt.Sprintf("%s-%d", boot, at.UnixMilli()), OccurredAt: at.UnixMilli()}
			seed.AlertHistoryRow = row
			coverage.AlertHistoryRow, coverage.BootID, coverage.NodeName = row, boot, boot
			minutes = append(minutes, seed)
			reports = append(reports, coverage)
		}
	}
	for batch := range slices.Chunk(minutes, 100) {
		require.NoError(t, db.Create(&batch).Error)
	}
	for batch := range slices.Chunk(reports, 100) {
		require.NoError(t, db.Create(&batch).Error)
	}
	now := end.Add(36 * time.Second)
	m, err := alerting.Measure(ctx, rule, spec, target, now)
	require.NoError(t, err)
	require.Equal(t, "complete", m.Status, m.Reason)
	assert.EqualValues(t, 10080, m.Samples)
	assert.EqualValues(t, 10000, m.Value)
	// Removing a single node near the far edge must still invalidate the window.
	require.NoError(t, db.Delete(&reports[1]).Error)
	m, err = alerting.Measure(ctx, rule, spec, target, now)
	require.NoError(t, err)
	assert.Equal(t, "partial", m.Status)
}
