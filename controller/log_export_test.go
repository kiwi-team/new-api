package controller

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testutil"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// callLogHandler runs a log handler as the given user and returns the JSON
// lines of the response.
func callLogHandler(t *testing.T, handler gin.HandlerFunc, userId int, role int, query string) []map[string]any {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/log?"+query, nil)
	ctx.Set("id", userId)
	ctx.Set("role", role)
	handler(ctx)
	var lines []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(recorder.Body.String()), "\n") {
		var value map[string]any
		require.NoError(t, common.UnmarshalJsonStr(line, &value))
		lines = append(lines, value)
	}
	return lines
}

func exportedRequestIds(lines []map[string]any) []any {
	ids := make([]any, 0, len(lines))
	for _, line := range lines[:len(lines)-1] {
		ids = append(ids, line["request_id"])
	}
	return ids
}

// seedExportLogs stores logs of two users: three in the last hour and one
// from 400 days ago.
func seedExportLogs(t *testing.T, mainDB *gorm.DB, logDB *gorm.DB, now int64) {
	t.Helper()
	require.NoError(t, mainDB.Create(&[]model.User{
		{Id: 1, Username: "alice", AffCode: "alice", Role: common.RoleCommonUser},
		{Id: 2, Username: "bob", AffCode: "bob", Role: common.RoleCommonUser},
		{Id: 3, Username: "admin", AffCode: "admin", Role: common.RoleAdminUser},
	}).Error)
	require.NoError(t, mainDB.Create(&model.Channel{Id: 9, Name: "primary"}).Error)
	extra := model.LogJSON(`{"mt_session_id":"mt-1","trace_id":"trace-1","traj_id":"traj-1"}`)
	header := model.LogJSON(`{"X-Request-ID":"private-header"}`)
	logs := []model.Log{
		{UserId: 1, Username: "alice", CreatedAt: now - 3600, Type: model.LogTypeConsume, ModelName: "gpt-a", ChannelId: 9, Quota: 10, RequestId: "a-1", MessageId: "chat-client", UpstreamMessageId: "msg-provider", UpstreamRequestId: "req-provider", Other: `{"admin_info":{"use_channel":["9"]}}`, Request: "private-request", Response: "private-response", Usage: "private-usage", Extra: &extra, Header: &header, SessionId: "session-1"},
		{UserId: 2, Username: "bob", CreatedAt: now - 1800, Type: model.LogTypeConsume, ModelName: "gpt-b", ChannelId: 9, Quota: 20, RequestId: "b-1"},
		{UserId: 1, Username: "alice", CreatedAt: now - 60, Type: model.LogTypeError, ModelName: "gpt-a", RequestId: "a-2", RequestBodySize: new(int64)},
		{UserId: 1, Username: "alice", CreatedAt: now - 400*24*3600, Type: model.LogTypeConsume, ModelName: "gpt-a", RequestId: "a-old"},
	}
	for i := range logs {
		require.NoError(t, logDB.Create(&logs[i]).Error)
	}
}

func useLogExportDatabases(t *testing.T, mainDB *gorm.DB, logDB *gorm.DB, mainType common.DatabaseType, logType common.DatabaseType) {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	previousRedis, previousMemory := common.RedisEnabled, common.MemoryCacheEnabled
	model.DB, model.LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(mainType, logType)
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMain, previousLog)
		common.RedisEnabled, common.MemoryCacheEnabled = previousRedis, previousMemory
	})
}

func TestLogExportDatabaseMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() { common.IsMasterNode = previousMaster })
	for _, tc := range []struct {
		kind, env string
		typ       common.DatabaseType
	}{
		{"sqlite", "", common.DatabaseTypeSQLite},
		{"mysql", "AUDIT_MYSQL_DSN", common.DatabaseTypeMySQL},
		{"postgres", "AUDIT_POSTGRES_DSN", common.DatabaseTypePostgreSQL},
		{"clickhouse", "AUDIT_CLICKHOUSE_DSN", common.DatabaseTypeClickHouse},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			for _, upgrade := range []bool{false, true} {
				t.Run(fmt.Sprintf("upgrade=%v", upgrade), func(t *testing.T) {
					dsn := os.Getenv(tc.env)
					if tc.env != "" && dsn == "" {
						t.Skip(tc.env + " is not configured")
					}
					db, isolatedDSN := newAuditTestDatabase(t, tc.kind, dsn)
					mainDB, mainType := db, tc.typ
					if tc.kind == "clickhouse" {
						mainDB, _ = newAuditTestDatabase(t, "sqlite", "")
						mainType = common.DatabaseTypeSQLite
					}
					useLogExportDatabases(t, mainDB, db, mainType, tc.typ)

					if upgrade && tc.kind != "clickhouse" {
						require.NoError(t, mainDB.Table("tokens").AutoMigrate(&releasedTokenRC45{}))
						require.NoError(t, mainDB.Table("tokens").Create(&releasedTokenRC45{Key: "release-key", UserId: 1, Name: "release-token"}).Error)
						require.NoError(t, db.Table("logs").AutoMigrate(&releasedLogRC45{}))
						require.NoError(t, db.Table("logs").Create(&releasedLogRC45{RequestId: "release-log", Content: "preserved", Quota: 123, CreatedAt: 1}).Error)
					}
					require.NoError(t, mainDB.AutoMigrate(&model.Channel{}, &model.User{}, &model.Token{}, &model.SystemTaskLock{}))
					if upgrade && tc.kind != "clickhouse" {
						for range 2 {
							require.NoError(t, mainDB.AutoMigrate(&model.Token{}))
						}
						var token model.Token
						require.NoError(t, mainDB.Where(model.Token{Key: "release-key"}).First(&token).Error)
						assert.Equal(t, "release-token", token.Name)
						assert.False(t, token.AllowUserQuotaQuery)
						require.Error(t, mainDB.Create(&model.Token{Key: "release-key"}).Error, "token uniqueness survives the upgrade")
					}

					if tc.kind == "clickhouse" {
						if upgrade {
							require.NoError(t, db.Exec(releasedClickHouseLogsRC45).Error)
							require.NoError(t, db.Table("logs").Create(&releasedLogRC45{RequestId: "release-log", Content: "preserved", Quota: 123, CreatedAt: 1}).Error)
						}
					}
					if tc.kind == "sqlite" {
						previousPath := common.SQLitePath
						t.Cleanup(func() { common.SQLitePath = previousPath })
						common.SQLitePath, isolatedDSN = isolatedDSN, "local"
					}
					t.Setenv("LOG_SQL_DSN", isolatedDSN)
					for range 2 {
						require.NoError(t, model.InitLogDB())
						pool, err := model.LOG_DB.DB()
						require.NoError(t, err)
						t.Cleanup(func() { _ = pool.Close() })
					}
					versionSQL := "SELECT version()"
					if tc.kind == "sqlite" {
						versionSQL = "SELECT sqlite_version()"
					}
					var version string
					require.NoError(t, model.LOG_DB.Raw(versionSQL).Scan(&version).Error)
					t.Logf("log database: %s %s", tc.kind, version)
					now := time.Now().Unix()
					seedExportLogs(t, mainDB, model.LOG_DB, now)
					if tc.kind != "clickhouse" {
						for range 2 {
							require.NoError(t, db.AutoMigrate(&model.Log{}, &model.ErrorLog{}))
						}
					}

					if upgrade {
						var preserved model.Log
						require.NoError(t, db.Where("request_id = ?", "release-log").First(&preserved).Error)
						assert.Equal(t, "preserved", preserved.Content)
						assert.Empty(t, preserved.MessageId)
						assert.Empty(t, preserved.UpstreamMessageId)
						assert.Nil(t, preserved.RequestBodySize)
						assert.Equal(t, 123, preserved.Quota)
						if tc.kind != "clickhouse" {
							assert.True(t, db.Migrator().HasIndex(&model.Log{}, "idx_created_at_id"))
							assert.True(t, db.Migrator().HasIndex(&model.Log{}, "idx_user_id_id"))
						}
					}
					query := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d", now-2*24*3600, now+3600)

					if tc.kind != "clickhouse" {
						for _, index := range []string{"idx_logs_message_id", "idx_logs_upstream_message_id"} {
							assert.True(t, db.Migrator().HasIndex(&model.Log{}, index), index)
						}
					}
					for _, filter := range []string{"message_id=chat-client", "upstream_message_id=msg-provider", "upstream_request_id=req-provider"} {
						filtered := callLogHandler(t, ExportUserLogs, 1, common.RoleRootUser, query+"&"+filter)
						require.Equal(t, []any{"a-1"}, exportedRequestIds(filtered))
						assert.Equal(t, "chat-client", filtered[0]["message_id"])
						assert.Equal(t, "msg-provider", filtered[0]["upstream_message_id"])
						assert.Equal(t, "req-provider", filtered[0]["upstream_request_id"])
					}
					for _, filter := range []string{"message_id=CHAT-CLIENT", "upstream_message_id=msg-%25"} {
						filtered := callLogHandler(t, ExportUserLogs, 1, common.RoleRootUser, query+"&"+filter)
						assert.Empty(t, exportedRequestIds(filtered))
					}
					for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser} {
						filtered := callLogHandler(t, ExportUserLogs, 1, role, query+"&message_id=chat-client&upstream_request_id=unknown&upstream_message_id=unknown")
						require.Equal(t, []any{"a-1"}, exportedRequestIds(filtered))
						assert.Equal(t, "chat-client", filtered[0]["message_id"])
						assert.NotContains(t, filtered[0], "upstream_message_id")
						assert.NotContains(t, filtered[0], "upstream_request_id")
					}
					listed := callLogHandler(t, GetUserLogs, 1, common.RoleCommonUser, query)[0]
					require.Equal(t, true, listed["success"])
					assert.EqualValues(t, 2, listed["data"].(map[string]any)["total"])
					listed = callLogHandler(t, GetAllLogs, 3, common.RoleAdminUser, query+"&username=alice")[0]
					require.Equal(t, true, listed["success"])
					assert.EqualValues(t, 2, listed["data"].(map[string]any)["total"])

					own := callLogHandler(t, ExportUserLogs, 1, common.RoleCommonUser, query)
					require.Len(t, own, 3)
					assert.Equal(t, []any{"a-2", "a-1"}, exportedRequestIds(own))
					assert.Equal(t, float64(0), own[0]["request_body_size"])
					assert.Nil(t, own[1]["request_body_size"])
					assert.Equal(t, map[string]any{"success": true, "message": "", "data": map[string]any{"count": float64(2)}}, own[2])
					if tc.kind == "clickhouse" {
						assert.Equal(t, float64(1), own[0]["id"])
					} else {
						var stored model.Log
						require.NoError(t, db.Where("request_id = ?", "a-2").First(&stored).Error)
						assert.EqualValues(t, stored.Id, own[0]["id"], "user exports preserve the primary key")
					}
					assert.Empty(t, own[1]["channel_name"])
					assert.NotContains(t, own[1]["other"], "admin_info")

					all := callLogHandler(t, ExportAllLogs, 3, common.RoleAdminUser, query+"&model_name=gpt-%25")
					require.Len(t, all, 4)
					assert.Equal(t, []any{"a-2", "b-1", "a-1"}, exportedRequestIds(all))
					assert.Empty(t, all[2]["channel_name"])
					assert.NotContains(t, all[2]["other"], "admin_info")
					for _, logs := range [][]map[string]any{own, all} {
						for _, log := range logs[:len(logs)-1] {
							assert.Empty(t, log["request"])
							assert.Empty(t, log["response"])
							assert.Empty(t, log["usage"])
							assert.Nil(t, log["header"])
						}
					}
					assert.Equal(t, true, all[3]["success"])

					root := callLogHandler(t, ExportAllLogs, 3, common.RoleRootUser, query+"&mt_session_id=mt-1&trace_id=trace-1&traj_id=traj-1&session_id=session-1")
					require.Len(t, root, 2)
					assert.Equal(t, "a-1", root[0]["request_id"])
					assert.Equal(t, "primary", root[0]["channel_name"])
					assert.Contains(t, root[0]["other"], "admin_info")
					assert.Equal(t, "private-request", root[0]["request"])
					assert.Equal(t, "private-response", root[0]["response"])
					assert.Equal(t, "private-usage", root[0]["usage"])
					assert.JSONEq(t, `{"X-Request-ID":"private-header"}`, root[0]["header"].(string))

					// Both log types share JSON filtering and preserve SQL NULL values.
					if tc.kind != "clickhouse" {
						extra := model.LogJSON(`{"mt_session_id":"mt-error","trace_id":"trace-error","traj_id":"traj-error"}`)
						require.NoError(t, db.Create(&model.ErrorLog{UserId: 1, CreatedAt: now, Extra: &extra, SessionId: "error-session", Body: "error-body"}).Error)
						require.NoError(t, db.Create(&model.ErrorLog{UserId: 1, CreatedAt: now}).Error)
						filter := &dto.ErrorLogsRequest{StartTime: now - 60, EndTime: now + 1, MtSessionId: "mt-error", TraceId: "trace-error", TrajId: "traj-error", SessionId: "error-session"}
						failures, total, err := model.GetAllErrorLog(filter)
						require.NoError(t, err)
						require.Len(t, failures, 1)
						assert.EqualValues(t, 1, total)
						assert.Empty(t, failures[0].Body)
						assert.Nil(t, failures[0].Header)
						exported, err := model.GetErrorLogsForExport(filter)
						require.NoError(t, err)
						require.Len(t, exported, 1)
						assert.Equal(t, "error-body", exported[0].Body)
						assert.JSONEq(t, string(extra), string(*exported[0].Extra))
					}

					t.Run("database outage", func(t *testing.T) { verifyDatabaseOutageResponses(t, query) })

					model.RecordLog(1, model.LogTypeTopup, common.NewMessage("merge quota regression"), 456)
					var topup model.Log
					require.NoError(t, db.Where("type = ?", model.LogTypeTopup).First(&topup).Error)
					assert.Equal(t, 456, topup.Quota)
					assert.Contains(t, topup.Content, "merge quota regression")
					assert.Contains(t, topup.Other, "merge quota regression")
				})
			}
		})
	}
}

func TestRequestLogIPDatabaseMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, dialect := range []struct {
		name, env string
		typ       common.DatabaseType
	}{
		{"sqlite", "", common.DatabaseTypeSQLite},
		{"mysql", "AUDIT_MYSQL_DSN", common.DatabaseTypeMySQL},
		{"postgres", "AUDIT_POSTGRES_DSN", common.DatabaseTypePostgreSQL},
	} {
		t.Run(dialect.name, func(t *testing.T) {
			dsn := os.Getenv(dialect.env)
			if dialect.env != "" && dsn == "" {
				t.Skip(dialect.env + " is not configured")
			}
			mainDB, _ := newAuditTestDatabase(t, dialect.name, dsn)
			logDB, _ := newAuditTestDatabase(t, dialect.name, dsn)
			useLogExportDatabases(t, mainDB, logDB, dialect.typ, dialect.typ)
			require.NoError(t, mainDB.AutoMigrate(&model.User{}, &model.Channel{}, &model.Token{}, &model.SystemTaskLock{}))
			require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.ErrorLog{}))
			versionQuery := "SELECT VERSION()"
			if dialect.name == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, logDB.Raw(versionQuery).Scan(&version).Error)
			t.Logf("database version: %s", version)
			previousConsume, previousExport := common.LogConsumeEnabled, common.DataExportEnabled
			previousUserExport := operation_setting.GetLogSetting().UserExportEnabled
			common.LogConsumeEnabled, common.DataExportEnabled = true, false
			testutil.SetLogOption(t, common.SaveErrorLog, true)
			operation_setting.GetLogSetting().UserExportEnabled = true
			testutil.SetLogOption(t, common.SaveRequestResponse, true)
			t.Cleanup(func() {
				common.LogConsumeEnabled, common.DataExportEnabled = previousConsume, previousExport
				operation_setting.GetLogSetting().UserExportEnabled = previousUserExport
			})
			require.NoError(t, mainDB.Create(&model.User{Id: 1, Username: "ip-owner", Setting: `{"record_ip_log":false}`}).Error)

			for index, source := range []struct {
				name, remote, forwarded, ip string
				enabled                     bool
			}{
				{name: "disabled IPv4", remote: "203.0.113.8:45678", ip: "203.0.113.8"},
				{name: "disabled forwarded IPv6", remote: "127.0.0.1:45678", forwarded: "2001:db8::42", ip: "2001:db8::42"},
				{name: "enabled IPv4", remote: "203.0.113.9:45678", ip: "203.0.113.9", enabled: true},
			} {
				t.Run(source.name, func(t *testing.T) {
					require.NoError(t, mainDB.Model(&model.User{}).Where("id = ?", 1).Update("setting", fmt.Sprintf(`{"record_ip_log":%t}`, source.enabled)).Error)
					ctx, engine := gin.CreateTestContext(httptest.NewRecorder())
					require.NoError(t, engine.SetTrustedProxies([]string{"127.0.0.1"}))
					ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
					ctx.Request.RemoteAddr = source.remote
					ctx.Request.Header.Set("X-Forwarded-For", source.forwarded)
					requestID := fmt.Sprintf("ip-request-%d", index)
					ctx.Set("id", 1)
					ctx.Set("username", "ip-owner")
					ctx.Set(common.RequestIdKey, requestID)
					other := model.NewLogOther()
					ctx.Set(common.UpstreamRequestIdKey, "provider-req")
					common.CaptureUpstreamMessageID(ctx, []byte(`{"id":"provider-msg"}`))
					common.CaptureClientMessageID(ctx, []byte(`{"id":"client-msg"}`))
					other.SetPublic("upstream_request_id", "legacy-provider-req")
					other.SetAdmin("timing", map[string]any{"attempts": []any{map[string]any{"upstream_request_id": "retry-provider-req", "attempt_id": "attempt-1"}}})
					other.SetPublic("request_path", "/v1/chat/completions")
					other.SetPublic("ip", source.ip)
					other.SetAdmin("caller_ip", source.ip)
					other.SetAdmin("server_ip", "192.0.2.20")
					other.SetRoot("client_ip", source.ip)
					model.RecordConsumeLog(ctx, 1, model.RecordConsumeLogParams{TokenId: 11, ModelName: "ip-model", Other: other, Response: `{"id":"provider-msg"}`})
					model.RecordErrorLog(ctx, 1, 0, "ip-model", "", "upstream failure", 11, 1, false, "default", common.GetResponseIDs(ctx), other)
					service.RecordRequestError(ctx, types.NewOpenAIError(fmt.Errorf("upstream failure"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway))
					var stored []model.Log
					require.NoError(t, logDB.Where("request_id = ?", requestID).Find(&stored).Error)
					require.Len(t, stored, 2)
					for _, log := range stored {
						assert.Equal(t, source.ip, log.Ip, "request IP is independent of the user preference")
					}
					var failure model.ErrorLog
					require.NoError(t, logDB.Where("request_id = ?", requestID).First(&failure).Error)
					assert.Equal(t, source.ip, failure.Ip)
					assert.Equal(t, "/v1/chat/completions", failure.RequestPath)
					listedErrors := callLogHandler(t, GetAllErrorLogs, 1, common.RoleRootUser, "request_id="+requestID+"&page_size=20")
					errorItems := listedErrors[0]["data"].(map[string]any)["items"].([]any)
					require.Len(t, errorItems, 1)
					assert.Equal(t, source.ip, errorItems[0].(map[string]any)["ip"])

					for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser, common.RoleRootUser} {
						for _, endpoint := range []struct {
							name    string
							handler gin.HandlerFunc
							stream  bool
						}{
							{"self list", GetUserLogs, false},
							{"self export", ExportUserLogs, true},
							{"admin list", GetAllLogs, false},
							{"admin export", ExportAllLogs, true},
						} {
							if role == common.RoleCommonUser && strings.HasPrefix(endpoint.name, "admin") {
								continue
							}
							t.Run(fmt.Sprintf("%s role=%d", endpoint.name, role), func(t *testing.T) {
								query := "request_id=" + requestID
								if role < common.RoleRootUser {
									query += "&upstream_message_id=unknown&upstream_request_id=unknown"
								}
								lines := callLogHandler(t, endpoint.handler, 1, role, query)
								var logs []any
								if endpoint.stream {
									require.Equal(t, true, lines[len(lines)-1]["success"])
									for _, line := range lines[:len(lines)-1] {
										logs = append(logs, line)
									}
								} else {
									require.Equal(t, true, lines[0]["success"])
									logs = lines[0]["data"].(map[string]any)["items"].([]any)
								}
								require.Len(t, logs, 2)
								for _, item := range logs {
									log := item.(map[string]any)
									assert.Equal(t, "client-msg", log["message_id"])
									assert.Equal(t, requestID, log["request_id"])
									if role == common.RoleRootUser {
										assert.Equal(t, "provider-msg", log["upstream_message_id"])
										assert.Equal(t, "provider-req", log["upstream_request_id"])
										assert.Equal(t, source.ip, log["ip"])
									} else {
										serialized := common.MapToJsonStr(log)
										assert.NotContains(t, serialized, "upstream_message_id")
										assert.NotContains(t, serialized, "upstream_request_id")
										assert.NotContains(t, serialized, "provider-req")
										assert.NotContains(t, serialized, "provider-msg")
										assert.Empty(t, log["ip"])
										assert.NotContains(t, serialized, source.ip)
										assert.NotContains(t, serialized, "192.0.2.20")
									}
								}
							})
						}
					}
					tokenRecorder := httptest.NewRecorder()
					tokenContext, _ := gin.CreateTestContext(tokenRecorder)
					tokenContext.Set("token_id", 11)
					GetLogByKey(tokenContext)
					assert.NotContains(t, tokenRecorder.Body.String(), source.ip)
					assert.Contains(t, tokenRecorder.Body.String(), "client-msg")
					assert.NotContains(t, tokenRecorder.Body.String(), "upstream_request_id")
					assert.NotContains(t, tokenRecorder.Body.String(), "upstream_message_id")
					assert.NotContains(t, tokenRecorder.Body.String(), "provider-msg")
					for _, endpoint := range []struct {
						name    string
						handler gin.HandlerFunc
						query   string
					}{
						{"legacy CSV", GetAllLogs, "export=true&request_id=" + requestID},
						{"request CSV", ExportLogsCSV, "request_id=" + requestID},
						{"error CSV", ExportErrorLogsCSV, "request_id=" + requestID},
					} {
						t.Run(endpoint.name, func(t *testing.T) {
							recorder := httptest.NewRecorder()
							ctx, _ := gin.CreateTestContext(recorder)
							ctx.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/log?%s&start_timestamp=%d&end_timestamp=%d", endpoint.query, time.Now().Unix()-60, time.Now().Unix()+1), nil)
							ctx.Set("id", 1)
							ctx.Set("role", common.RoleRootUser)
							endpoint.handler(ctx)
							assert.Equal(t, http.StatusOK, recorder.Code)
							assert.Contains(t, recorder.Header().Get("Content-Disposition"), "attachment;")
							assert.Contains(t, recorder.Body.String(), source.ip)
						})
					}
					require.NoError(t, logDB.Where("request_id = ?", requestID).First(&failure).Error)
					assert.Equal(t, source.ip, failure.Ip, "redacting API views does not erase the stored IP")
				})
			}
		})
	}
}

func TestLogIdentityLookupDatabaseMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, dialect := range []struct {
		name, env string
		typ       common.DatabaseType
	}{
		{"sqlite", "", common.DatabaseTypeSQLite},
		{"mysql", "AUDIT_MYSQL_DSN", common.DatabaseTypeMySQL},
		{"postgres", "AUDIT_POSTGRES_DSN", common.DatabaseTypePostgreSQL},
	} {
		t.Run(dialect.name, func(t *testing.T) {
			dsn := os.Getenv(dialect.env)
			if dialect.env != "" && dsn == "" {
				t.Skip(dialect.env + " is not configured")
			}
			for _, separate := range []bool{false, true} {
				for _, upgrade := range []bool{false, true} {
					t.Run(fmt.Sprintf("separate=%t/upgrade=%t", separate, upgrade), func(t *testing.T) {
						mainDB, _ := newAuditTestDatabase(t, dialect.name, dsn)
						logDB := mainDB
						if separate {
							logDB, _ = newAuditTestDatabase(t, dialect.name, dsn)
						}
						useLogExportDatabases(t, mainDB, logDB, dialect.typ, dialect.typ)
						require.NoError(t, mainDB.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}))
						require.NoError(t, logDB.AutoMigrate(&model.Log{}))
						if upgrade {
							require.NoError(t, logDB.Table("error_logs").AutoMigrate(&errorLogBeforeUpstreamID{}))
							require.NoError(t, logDB.Table("error_logs").Create(&errorLogBeforeUpstreamID{Id: 99, Message: "legacy failure", Body: "legacy body", Ip: "203.0.113.8"}).Error)
						}
						for range 2 {
							require.NoError(t, logDB.AutoMigrate(&model.ErrorLog{}))
						}
						assert.True(t, logDB.Migrator().HasIndex(&model.ErrorLog{}, "idx_error_request_id"))
						assert.True(t, logDB.Migrator().HasIndex(&model.ErrorLog{}, "idx_error_ip"))
						if upgrade {
							var legacy model.ErrorLog
							require.NoError(t, logDB.First(&legacy, 99).Error)
							assert.Equal(t, "legacy failure", legacy.Message)
							assert.Equal(t, "legacy body", legacy.Body)
							assert.Equal(t, "203.0.113.8", legacy.Ip)
							assert.Empty(t, legacy.RequestPath)
						}
						versionSQL := "SELECT version()"
						if dialect.name == "sqlite" {
							versionSQL = "SELECT sqlite_version()"
						}
						var version string
						require.NoError(t, logDB.Raw(versionSQL).Scan(&version).Error)
						t.Logf("database: %s %s", dialect.name, version)
						require.NoError(t, mainDB.Create(&[]model.User{{Id: 1, Username: "owner", AffCode: "owner"}, {Id: 2, Username: "other", AffCode: "other"}}).Error)
						previousOptions := common.OptionMap
						common.OptionMap = map[string]string{"SAVE_ERROR_LOG": "true"}
						t.Cleanup(func() { common.OptionMap = previousOptions })
						ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
						ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages?api_key=must-not-be-logged", nil)
						ctx.Request.RemoteAddr = "[2001:db8::42]:45678"
						ctx.Set("id", 1)
						ctx.Set(common.RequestIdKey, "lookup-error")
						service.RecordRequestError(ctx, types.NewErrorWithStatusCode(fmt.Errorf("invalid schema"), types.ErrorCodeInvalidRequest, http.StatusBadRequest))
						var failure model.ErrorLog
						require.NoError(t, logDB.Where("request_id = ?", "lookup-error").First(&failure).Error)
						assert.Positive(t, failure.Id)
						assert.Equal(t, "/v1/messages", failure.RequestPath)
						assert.Equal(t, "2001:db8::42", failure.Ip)
						for _, query := range []string{fmt.Sprintf("id=%d", failure.Id), "ip=2001:db8::42", fmt.Sprintf("id=%d&ip=2001:db8::42", failure.Id)} {
							response := callLogHandler(t, GetAllErrorLogs, 1, common.RoleRootUser, query)[0]
							require.Equal(t, true, response["success"])
							items := response["data"].(map[string]any)["items"].([]any)
							require.Len(t, items, 1)
							item := items[0].(map[string]any)
							assert.EqualValues(t, failure.Id, item["id"])
							assert.Equal(t, failure.RequestPath, item["request_path"])
							assert.Equal(t, failure.Ip, item["ip"])
						}
						for _, query := range []string{"id=invalid", "id=0", "id=-1", fmt.Sprintf("id=%d&ip=203.0.113.9", failure.Id)} {
							response := callLogHandler(t, GetAllErrorLogs, 1, common.RoleRootUser, query)[0]
							assert.EqualValues(t, 0, response["data"].(map[string]any)["total"])
						}
						recorder := httptest.NewRecorder()
						export, _ := gin.CreateTestContext(recorder)
						export.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/log/error-logs/export?id=%d&ip=2001:db8::42&start_timestamp=%d&end_timestamp=%d", failure.Id, time.Now().Unix()-60, time.Now().Unix()+1), nil)
						export.Set("role", common.RoleRootUser)
						ExportErrorLogsCSV(export)
						rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(recorder.Body.String(), "\uFEFF"))).ReadAll()
						require.NoError(t, err)
						require.Len(t, rows, 2)
						assert.Contains(t, rows[0], "RequestPath")
						assert.Contains(t, rows[1], "/v1/messages")
						assert.NotContains(t, recorder.Body.String(), "must-not-be-logged")
						require.NoError(t, logDB.Create(&[]model.Log{{Id: 401, UserId: 1, CreatedAt: time.Now().Unix(), RequestId: "owned"}, {Id: 402, UserId: 2, CreatedAt: time.Now().Unix(), RequestId: "foreign"}}).Error)
						for _, endpoint := range []struct {
							handler gin.HandlerFunc
							role    int
						}{{GetAllLogs, common.RoleRootUser}, {GetUserLogs, common.RoleCommonUser}} {
							response := callLogHandler(t, endpoint.handler, 1, endpoint.role, "id=401")[0]
							require.Equal(t, true, response["success"])
							items := response["data"].(map[string]any)["items"].([]any)
							require.Len(t, items, 1)
							assert.EqualValues(t, 401, items[0].(map[string]any)["id"])
						}
						for _, query := range []string{"id=402", "id=invalid", "id=0", "id=-1"} {
							response := callLogHandler(t, GetUserLogs, 1, common.RoleCommonUser, query)[0]
							assert.EqualValues(t, 0, response["data"].(map[string]any)["total"])
						}
					})
				}
			}
		})
	}
}

func TestLogIPRootEndpointsRejectLowerRoles(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, role := range []int{0, common.RoleCommonUser, common.RoleAdminUser} {
		for _, endpoint := range []struct {
			name    string
			handler gin.HandlerFunc
		}{
			{"error list", GetAllErrorLogs},
			{"error summary", GetErrorLogSummary},
			{"error CSV", ExportErrorLogsCSV},
			{"request CSV", ExportLogsCSV},
		} {
			t.Run(fmt.Sprintf("%s role=%d", endpoint.name, role), func(t *testing.T) {
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodGet, "/api/log", nil)
				ctx.Set("role", role)
				endpoint.handler(ctx)
				assert.Equal(t, http.StatusForbidden, recorder.Code)
			})
		}
	}
}

// Return the same transport error a driver reports during an outage, including
// for the raw Rows path used by Scan. The other pool operations stay available.
type unavailableQueryPool struct {
	gorm.ConnPool
	cause error
}

func (p unavailableQueryPool) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, p.cause
}

func verifyDatabaseOutageResponses(t *testing.T, query string) {
	t.Helper()
	mainDB, logDB := model.DB, model.LOG_DB
	t.Cleanup(func() { model.DB, model.LOG_DB = mainDB, logDB })
	outage := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(10, 23, 47, 81), Port: 5900}, Err: os.ErrDeadlineExceeded}
	unavailable := logDB.Session(&gorm.Session{Context: t.Context()})
	unavailable.Statement.ConnPool = unavailableQueryPool{unavailable.Statement.ConnPool, outage}

	const message = "Database error, please contact the administrator"
	want := map[string]any{"success": false, "message": message, "message_key": message}
	if !common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		model.DB = unavailable
		// The log query succeeds, then reading the channel names fails.
		assert.Equal(t, want, callLogHandler(t, GetAllLogs, 3, common.RoleAdminUser, query)[0])
		assert.Equal(t, want, callLogHandler(t, GetUserQuotaDates, 1, common.RoleCommonUser, query)[0])
		assert.Equal(t, want, callLogHandler(t, GetDashboardPerfMetricsSummary, 3, common.RoleAdminUser, query)[0])
	}
	model.DB, model.LOG_DB = mainDB, unavailable
	assert.Equal(t, want, callLogHandler(t, GetAllLogs, 3, common.RoleAdminUser, query)[0])
	invalid := callLogHandler(t, GetAllLogs, 3, common.RoleAdminUser, "model_name=%25%25")[0]
	assert.Equal(t, "The search pattern cannot contain consecutive % wildcards", invalid["message_key"])

	var count int
	err := unavailable.Raw("SELECT 1").Scan(&count).Error
	require.ErrorIs(t, err, outage)
	assert.EqualError(t, err, message)
}

func TestLogExportRules(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, _ := newAuditTestDatabase(t, "sqlite", "")
	useLogExportDatabases(t, db, db, common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.User{}, &model.Log{}, &model.QuotaData{}, &model.SystemTaskLock{}))
	now := time.Now().Unix()
	seedExportLogs(t, db, db, now)
	logSetting := operation_setting.GetLogSetting()
	previousSetting := *logSetting
	t.Cleanup(func() { *logSetting = previousSetting })
	recent := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d", now-2*24*3600, now)
	tooLong := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d", now-366*24*3600, now)

	t.Run("time range", func(t *testing.T) {
		rejected := callLogHandler(t, ExportAllLogs, 3, common.RoleAdminUser, tooLong)
		require.Len(t, rejected, 1)
		assert.Equal(t, false, rejected[0]["success"])
		assert.Equal(t, "The time range cannot exceed {{days}} days", rejected[0]["message_key"])
		assert.Equal(t, map[string]any{"days": float64(365)}, rejected[0]["message_params"])

		assert.Equal(t, false, callLogHandler(t, GetUserLogs, 1, common.RoleCommonUser, tooLong)[0]["success"])
		assert.Equal(t, false, callLogHandler(t, GetLogsSelfStat, 1, common.RoleCommonUser, tooLong)[0]["success"])
		assert.Equal(t, true, callLogHandler(t, GetUserLogs, 3, common.RoleAdminUser, tooLong)[0]["success"], "administrators search their own logs without a limit")

		// The dashboard follows the same range instead of its old one-month limit.
		fortyDays := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d", now-40*24*3600, now)
		for _, handler := range []gin.HandlerFunc{GetUserQuotaDates, GetUserFlowQuotaDates} {
			assert.Equal(t, "The time range cannot exceed {{days}} days", callLogHandler(t, handler, 1, common.RoleCommonUser, tooLong)[0]["message_key"])
			assert.Equal(t, true, callLogHandler(t, handler, 1, common.RoleCommonUser, fortyDays)[0]["success"])
		}

		// Without a start, a user's search reaches back the whole range.
		listed := callLogHandler(t, GetUserLogs, 1, common.RoleCommonUser, "")[0]
		assert.Equal(t, true, listed["success"])
		assert.EqualValues(t, 2, listed["data"].(map[string]any)["total"])

		logSetting.MaxRangeDays = 400
		assert.Equal(t, true, callLogHandler(t, GetUserLogs, 1, common.RoleCommonUser, tooLong)[0]["success"])
		logSetting.MaxRangeDays = previousSetting.MaxRangeDays
	})

	t.Run("user export switch", func(t *testing.T) {
		logSetting.UserExportEnabled = false
		t.Cleanup(func() { logSetting.UserExportEnabled = previousSetting.UserExportEnabled })
		disabled := callLogHandler(t, ExportUserLogs, 1, common.RoleCommonUser, recent)
		require.Len(t, disabled, 1)
		assert.Equal(t, "Log export is disabled", disabled[0]["message_key"])
		assert.Equal(t, true, callLogHandler(t, ExportUserLogs, 3, common.RoleAdminUser, recent)[0]["success"], "administrators export their own logs even when users cannot")
	})

	t.Run("one export per user", func(t *testing.T) {
		_, release, ok, err := service.AcquireLogExportLock(context.Background(), 1)
		require.NoError(t, err)
		require.True(t, ok)
		busy := callLogHandler(t, ExportUserLogs, 1, common.RoleCommonUser, recent)
		require.Len(t, busy, 1)
		assert.Equal(t, "Another log export is running. Try again after it finishes.", busy[0]["message_key"])
		other := callLogHandler(t, ExportUserLogs, 2, common.RoleCommonUser, recent)
		assert.Equal(t, true, other[len(other)-1]["success"], "other users are not blocked")
		release()
		assert.Len(t, callLogHandler(t, ExportUserLogs, 1, common.RoleCommonUser, recent), 3)
	})
}

func TestAcquireLogExportLock(t *testing.T) {
	db, _ := newAuditTestDatabase(t, "sqlite", "")
	useLogExportDatabases(t, db, db, common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, db.AutoMigrate(&model.SystemTaskLock{}))
	for _, useRedis := range []bool{false, true} {
		t.Run(fmt.Sprintf("redis=%v", useRedis), func(t *testing.T) {
			previousRedis, previousClient := common.RedisEnabled, common.RDB
			common.RedisEnabled = useRedis
			if useRedis {
				server := miniredis.RunT(t)
				common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr()})
				require.NoError(t, common.RDB.Ping(context.Background()).Err())
			}
			t.Cleanup(func() { common.RedisEnabled, common.RDB = previousRedis, previousClient })

			_, release, ok, err := service.AcquireLogExportLock(context.Background(), 1)
			require.NoError(t, err)
			require.True(t, ok)
			_, _, ok, err = service.AcquireLogExportLock(context.Background(), 1)
			require.NoError(t, err)
			assert.False(t, ok, "a second export of the same user must wait")
			_, releaseOther, ok, err := service.AcquireLogExportLock(context.Background(), 2)
			require.NoError(t, err)
			assert.True(t, ok)
			releaseOther()
			release()
			_, releaseAgain, ok, err := service.AcquireLogExportLock(context.Background(), 1)
			require.NoError(t, err)
			assert.True(t, ok, "a finished export frees the user")
			releaseAgain()
		})
	}
}

// The v1.0.0-rc.45 logs schema is unchanged in v1.0.0-rc.52.
type releasedLogRC45 struct {
	Id                int    `json:"id" gorm:"index:idx_created_at_id,priority:2;index:idx_user_id_id,priority:2"`
	UserId            int    `json:"user_id" gorm:"index;index:idx_user_id_id,priority:1"`
	CreatedAt         int64  `json:"created_at" gorm:"bigint;index:idx_created_at_id,priority:1;index:idx_created_at_type"`
	Type              int    `json:"type" gorm:"index:idx_created_at_type"`
	Content           string `json:"content"`
	Username          string `json:"username" gorm:"index;index:index_username_model_name,priority:2;default:''"`
	TokenName         string `json:"token_name" gorm:"index;default:''"`
	ModelName         string `json:"model_name" gorm:"index;index:index_username_model_name,priority:1;default:''"`
	Quota             int    `json:"quota" gorm:"default:0"`
	PromptTokens      int    `json:"prompt_tokens" gorm:"default:0"`
	CompletionTokens  int    `json:"completion_tokens" gorm:"default:0"`
	UseTime           int    `json:"use_time" gorm:"default:0"`
	IsStream          bool   `json:"is_stream"`
	ChannelId         int    `json:"channel" gorm:"index"`
	ChannelName       string `json:"channel_name" gorm:"->"`
	TokenId           int    `json:"token_id" gorm:"default:0;index"`
	Group             string `json:"group" gorm:"index"`
	Ip                string `json:"ip" gorm:"index;default:''"`
	RequestId         string `json:"request_id,omitempty" gorm:"type:varchar(64);index:idx_logs_request_id;default:''"`
	UpstreamRequestId string `json:"upstream_request_id,omitempty" gorm:"type:varchar(128);index:idx_logs_upstream_request_id;default:''"`
	Other             string `json:"other"`
}

// Schema fixture from v1.0.0-rc.45, retained to verify real upgrades.
type releasedTokenRC45 struct {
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

// Released ClickHouse log schema before branch diagnostic columns.
const releasedClickHouseLogsRC45 = `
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
	` + "`group`" + ` String DEFAULT '',
	ip String DEFAULT '',
	request_id String DEFAULT '',
	upstream_request_id String DEFAULT '',
	other String DEFAULT ''
)
ENGINE = MergeTree()
PARTITION BY toYYYYMM(toDateTime(created_at))
ORDER BY (created_at, request_id)`

func TestErrorLogSummaryDatabaseMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		kind, env string
		typ       common.DatabaseType
	}{
		{"sqlite", "", common.DatabaseTypeSQLite},
		{"mysql", "AUDIT_MYSQL_DSN", common.DatabaseTypeMySQL},
		{"postgres", "AUDIT_POSTGRES_DSN", common.DatabaseTypePostgreSQL},
		{"clickhouse", "AUDIT_CLICKHOUSE_DSN", common.DatabaseTypeClickHouse},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if tc.env != "" && dsn == "" {
				t.Skip(tc.env + " is not configured")
			}
			db, _ := newAuditTestDatabase(t, tc.kind, dsn)
			main, mainType := db, tc.typ
			if tc.kind == "clickhouse" {
				main, _ = newAuditTestDatabase(t, "sqlite", "")
				mainType = common.DatabaseTypeSQLite
				require.NoError(t, db.Set("gorm:table_options", "ENGINE=MergeTree ORDER BY id").AutoMigrate(&model.ErrorLog{}))
			} else {
				require.NoError(t, db.AutoMigrate(&model.ErrorLog{}))
			}
			useLogExportDatabases(t, main, db, mainType, tc.typ)
			require.NoError(t, main.AutoMigrate(&model.Token{}))
			versionQuery := "SELECT version()"
			if tc.kind == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			t.Logf("%s %s", tc.kind, version)
			logs := []model.ErrorLog{
				{Id: 1, CreatedAt: 100, SessionId: "a", RequestId: "retry", ClientUserId: "uid", StatusCode: 502, Code: "network", ChannelId: 3, ModelName: "m", Message: "original", Body: "secret"},
				{Id: 2, CreatedAt: 109, SessionId: "a", RequestId: "retry", ClientUserId: "uid", StatusCode: 502, Code: "network", ChannelId: 4, ModelName: "m", Message: "latest"},
				{Id: 3, CreatedAt: 110, SessionId: "a", RequestId: "other", StatusCode: 429, Code: "<nil>"},
				{Id: 4, CreatedAt: 340, SessionId: "a", StatusCode: 429},
				{Id: 5, CreatedAt: 341, SessionId: "a", RequestId: "outside", StatusCode: 502, Code: "network"},
				{Id: 6, CreatedAt: 210, SessionId: "b", RequestId: "excluded", StatusCode: 502, Code: "network"},
				{Id: 7, CreatedAt: 312, SessionId: "a", RequestId: "another", StatusCode: 400, Code: "network", ChannelId: 3, ModelName: "m"},
			}
			require.NoError(t, db.Create(&logs).Error)
			const filters = "start_timestamp=100&end_timestamp=340&session_id=a"
			response := callLogHandler(t, GetErrorLogSummary, 1, common.RoleRootUser, filters+"&p=2&page_size=1")[0]
			require.Equal(t, true, response["success"], response)
			data := response["data"].(map[string]any)
			assert.EqualValues(t, 5, data["total"])
			assert.EqualValues(t, 3, data["requests"])
			assert.EqualValues(t, 1, data["client_uids"])
			assert.EqualValues(t, 2, data["channels"])
			assert.EqualValues(t, 2, data["server_errors"])
			assert.EqualValues(t, 2, data["rate_limited"])
			assert.EqualValues(t, 10, data["bucket_seconds"])
			trend := data["trend"].([]any)
			require.Len(t, trend, 24)
			assert.EqualValues(t, 2, trend[0])
			assert.EqualValues(t, 1, trend[1])
			assert.EqualValues(t, 0, trend[2])
			assert.EqualValues(t, 1, trend[23])
			groups := data["top_errors"].([]any)
			require.Len(t, groups, 3)
			assert.Equal(t, map[string]any{"status_code": float64(502), "error_code": "network", "sample": "latest", "requests": float64(1), "total": float64(2)}, groups[0])
			assert.EqualValues(t, 2, groups[1].(map[string]any)["total"])
			assert.Equal(t, "", groups[1].(map[string]any)["error_code"])
			assert.EqualValues(t, 3, data["top_models"].([]any)[0].(map[string]any)["total"])
			assert.Len(t, data["top_channels"], 3)

			for query, want := range map[string]int{"&status_code=429&error_code=%3Cnil%3E&no_channel=true": 2, "&status_code=502&error_code=network&channel=3": 1, "&model_name=m": 3, "&channel=99": 0} {
				for _, handler := range []gin.HandlerFunc{GetAllErrorLogs, GetErrorLogSummary} {
					res := callLogHandler(t, handler, 1, common.RoleRootUser, filters+query)[0]
					require.Equal(t, true, res["success"], res)
					assert.EqualValues(t, want, res["data"].(map[string]any)["total"], query)
				}
				w := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(w)
				ctx.Set("role", common.RoleRootUser)
				ctx.Request = httptest.NewRequest(http.MethodGet, "/api/log/error-logs/export?"+filters+query, nil)
				ExportErrorLogsCSV(ctx)
				rows, err := csv.NewReader(w.Body).ReadAll()
				require.NoError(t, err)
				assert.Len(t, rows, want+1, query)
			}
			assert.Equal(t, false, callLogHandler(t, GetErrorLogSummary, 1, common.RoleRootUser, "start_timestamp=1&end_timestamp=604802")[0]["success"])
		})
	}
}
