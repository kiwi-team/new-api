package controller

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestRequestTimingDatabaseMatrix(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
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
			default:
				driver = sqlite.Open(":memory:")
			}
			mainDriver := driver
			separate := false
			if dialect == "mysql" && os.Getenv("TEST_LOG_MYSQL_DSN") != "" {
				driver = mysql.Open(os.Getenv("TEST_LOG_MYSQL_DSN"))
				separate = true
			}
			if dialect == "postgres" && os.Getenv("TEST_LOG_POSTGRES_DSN") != "" {
				driver = postgres.New(postgres.Config{DSN: os.Getenv("TEST_LOG_POSTGRES_DSN"), PreferSimpleProtocol: true})
				separate = true
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "timing_" + strings.ReplaceAll(common.GetUUID(), "-", "") + "_"}})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			mainDB := db
			if separate {
				mainDB, err = gorm.Open(mainDriver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "timing_main_" + strings.ReplaceAll(common.GetUUID(), "-", "") + "_"}})
				require.NoError(t, err)
				require.NoError(t, mainDB.AutoMigrate(&model.ErrorLog{}, &model.Token{}))
				t.Cleanup(func() {
					require.NoError(t, mainDB.Migrator().DropTable(&model.ErrorLog{}, &model.Token{}))
					conn, err := mainDB.DB()
					require.NoError(t, err)
					require.NoError(t, conn.Close())
				})
			}

			// Consume/settlement logging reads only these account fields. Keep the
			// fixture explicit without migrating unrelated authentication tables.
			userTable := mainDB.NamingStrategy.TableName("User")
			require.NoError(t, mainDB.Table(userTable).AutoMigrate(&struct {
				Id        int
				Username  string
				Setting   string
				DeletedAt gorm.DeletedAt
			}{}))
			require.NoError(t, mainDB.Table(userTable).Create(map[string]any{"id": 1, "username": "timing-log-user", "setting": "{}"}).Error)
			var version string
			versionSQL := "SELECT sqlite_version()"
			if dialect == "mysql" {
				versionSQL = "SELECT VERSION()"
			}
			if dialect == "postgres" {
				versionSQL = "SELECT version()"
			}
			require.NoError(t, db.Raw(versionSQL).Scan(&version).Error)
			t.Logf("database: %s %s; separate log store: %t", dialect, version, separate)
			previousDB, previousLogDB := model.DB, model.LOG_DB
			previousTiming, previousErrors, previousDebug := common.RequestTimingEnabled, common.SaveErrorLog, common.DebugEnabled
			previousConsume, previousExport := common.LogConsumeEnabled, common.DataExportEnabled
			previousRedis, previousMemory := common.RedisEnabled, common.MemoryCacheEnabled
			previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
			model.DB, model.LOG_DB = mainDB, db
			common.RequestTimingEnabled, common.SaveErrorLog = true, true
			common.DebugEnabled = false
			common.LogConsumeEnabled, common.DataExportEnabled = true, false
			common.RedisEnabled, common.MemoryCacheEnabled = false, false
			common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
			t.Cleanup(func() {
				require.NoError(t, mainDB.Migrator().DropTable(userTable))
				require.NoError(t, db.Migrator().DropTable(&model.ErrorLog{}, &model.Log{}, &model.Token{}))
				model.DB, model.LOG_DB = previousDB, previousLogDB
				common.RequestTimingEnabled, common.SaveErrorLog = previousTiming, previousErrors
				common.DebugEnabled = previousDebug
				common.LogConsumeEnabled, common.DataExportEnabled = previousConsume, previousExport
				common.RedisEnabled, common.MemoryCacheEnabled = previousRedis, previousMemory
				common.SetDatabaseTypes(previousMain, previousLog)
				require.NoError(t, sqlDB.Close())
			})
			require.NoError(t, db.AutoMigrate(&model.ErrorLog{}, &model.Log{}, &model.Token{}))
			// Model a released error table without timing, preserving its other columns and indexes.
			require.NoError(t, db.Migrator().DropColumn(&model.ErrorLog{}, "timing"))
			require.NoError(t, db.Model(&model.ErrorLog{}).Create(map[string]any{"request_id": "legacy", "message": "legacy error", "status_code": 502, "created_at": time.Now().Unix()}).Error)
			for range 2 {
				require.NoError(t, db.AutoMigrate(&model.ErrorLog{}))
			}

			columns, err := db.Migrator().ColumnTypes(&model.ErrorLog{})
			require.NoError(t, err)
			for _, column := range columns {
				if column.Name() != "timing" {
					continue
				}
				expectedType := "text"
				if dialect == "mysql" {
					expectedType = "longtext"
				}
				if dialect == "postgres" {
					expectedType = "jsonb"
				}
				assert.Equal(t, expectedType, strings.ToLower(column.DatabaseTypeName()))
				nullable, known := column.Nullable()
				assert.True(t, known)
				assert.True(t, nullable)
			}
			var legacy model.ErrorLog
			require.NoError(t, db.Where("request_id = ?", "legacy").First(&legacy).Error)
			assert.Nil(t, legacy.Timing)
			assert.Equal(t, "legacy error", legacy.Message)
			assert.True(t, db.Migrator().HasIndex(&model.ErrorLog{}, "idx_error_request_id"))
			var timing *common.RequestTiming
			engine := gin.New()
			engine.Use(middleware.RequestTiming(), middleware.RequestId(), middleware.RequestErrorLog())
			engine.POST("/v1/responses", func(c *gin.Context) {
				timing = common.TimingFromContext(c.Request.Context())
				c.Set("id", 7)
				common.SetContextKey(c, constant.ContextKeyOriginalModel, "timing-model")
				_, err := common.GetBodyStorage(c)
				require.NoError(t, err)
				defer common.CleanupBodyStorage(c)
				service.RecordRequestError(c, types.NewErrorWithStatusCode(io.ErrUnexpectedEOF, types.ErrorCodeBadResponse, 499))
				c.Status(499)
			})
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"timing-model"}`))
			local := context.WithValue(request.Context(), http.LocalAddrContextKey, &net.TCPAddr{Port: 3001})
			request = request.WithContext(local)
			request.Host = "proxy:9999"
			engine.ServeHTTP(response, request)
			require.Equal(t, 499, response.Code)
			var stored model.ErrorLog
			require.NoError(t, db.Where("request_id = ?", response.Header().Get(common.RequestIdKey)).First(&stored).Error)
			require.NotNil(t, stored.Timing)
			var snapshot map[string]any
			require.NoError(t, common.UnmarshalJsonStr(string(*stored.Timing), &snapshot))
			assert.Equal(t, "error_log", snapshot["phase"])
			assert.EqualValues(t, 3001, snapshot["server_port"])
			assert.EqualValues(t, os.Getpid(), snapshot["process_id"])
			assert.Equal(t, common.NodeName, snapshot["node_name"])
			assert.Equal(t, common.Version, snapshot["build_version"])
			assert.Equal(t, "HTTP/1.1", snapshot["http_protocol"])
			requestSnapshot := snapshot["request"].(map[string]any)
			assert.Nil(t, requestSnapshot["gateway_total_ms"])
			assert.Equal(t, float64(len(`{"model":"timing-model"}`)), requestSnapshot["body_bytes"])
			assert.NotNil(t, timing.Snapshot("request_end")["request"].(map[string]any)["gateway_total_ms"])
			text, err := model.GetErrorLogTiming(stored.Id)
			require.NoError(t, err)
			assert.JSONEq(t, string(*stored.Timing), text)
			entries, _, err := model.GetAllErrorLog(&hostdto.ErrorLogsRequest{StartTime: time.Now().Unix() - 60, Page: 1, PageSize: 10})
			require.NoError(t, err)
			require.Len(t, entries, 2)
			for _, entry := range entries {
				assert.Nil(t, entry.Timing)
			}
			var consumeCount int64
			require.NoError(t, db.Model(&model.Log{}).Count(&consumeCount).Error)
			assert.Zero(t, consumeCount)
			common.RequestTimingEnabled = false
			engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{}`)))
			var withoutTiming model.ErrorLog
			require.NoError(t, db.Order("id desc").First(&withoutTiming).Error)
			assert.Nil(t, withoutTiming.Timing)
			common.RequestTimingEnabled = true
			engine.POST("/consume", func(c *gin.Context) {
				model.RecordConsumeLog(c, 1, model.RecordConsumeLogParams{ModelName: "timing-model", Quota: 321, PromptTokens: 10, CompletionTokens: 20, UseTimeSeconds: 3})
				c.Status(http.StatusOK)
			})
			engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(local, http.MethodPost, "/consume", nil))
			var consume model.Log
			require.NoError(t, db.First(&consume).Error)
			assert.Equal(t, 321, consume.Quota)
			assert.Equal(t, 10, consume.PromptTokens)
			assert.Equal(t, 20, consume.CompletionTokens)
			assert.Equal(t, 3, consume.UseTime)
			var other map[string]any
			require.NoError(t, common.UnmarshalJsonStr(consume.Other, &other))
			metadata := other["admin_info"].(map[string]any)
			assert.Equal(t, "consume_log", metadata["timing"].(map[string]any)["phase"])
			assert.EqualValues(t, 3001, metadata["timing"].(map[string]any)["server_port"])
			require.NoError(t, db.Model(&model.Log{}).Count(&consumeCount).Error)
			assert.EqualValues(t, 1, consumeCount, "timing only enriches the existing consumption entry")
			taskCtx, _ := common.NewRequestTiming(t.Context(), "settlement-operation", "", nil)
			model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{TimingContext: taskCtx, UserId: 1, LogType: model.LogTypeRefund, Quota: 2})
			var settlement model.Log
			require.NoError(t, db.Order("id desc").First(&settlement).Error)
			assert.Equal(t, model.LogTypeRefund, settlement.Type)
			assert.Equal(t, -2, settlement.Quota)
			assert.Contains(t, settlement.Other, "settlement-operation")

			engine.POST("/v1/messages", middleware.BodyStorageCleanup(), func(c *gin.Context) {
				// The optional tag decoder gets the first chance to read the body.
				require.NoError(t, middleware.SetupContextForToken(c, &model.Token{UserId: 1}))
			}, middleware.RejectFailedRequestBody, middleware.ValidateClaudeMessagesOutput(), func(c *gin.Context) {
				t.Fatal("invalid input must not reach routing")
			})
			for _, tc := range []struct {
				body   string
				err    error
				class  string
				status int
				timing bool
			}{
				{`{"model":`, io.ErrUnexpectedEOF, "request_body_unexpected_eof", 400, true},
				{`{"model":`, nil, "request_json_invalid", 400, true},
				{`{"output_config":{"format":{"type":"json_schema"}}}`, nil, "request_schema_invalid", 400, true},
				{`{"model":`, context.Canceled, "request_body_canceled", 400, true},
				{`{"model":`, common.ErrRequestBodyTooLarge, "request_body_too_large", 413, true},
				{`{"model":`, os.ErrDeadlineExceeded, "request_body_timeout", 408, false},
			} {
				common.RequestTimingEnabled = tc.timing
				var body io.Reader = strings.NewReader(tc.body)
				if tc.err != nil {
					body = io.MultiReader(body, iotest.ErrReader(tc.err))
				}
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", body)
				req.Header.Set("Content-Type", "application/json")
				out := httptest.NewRecorder()
				engine.ServeHTTP(out, req)
				require.Equal(t, tc.status, out.Code, tc.class)
				assert.Contains(t, out.Body.String(), "invalid_request_error")
				if tc.err != nil && tc.status != 413 {
					assert.NotContains(t, out.Body.String(), "Invalid request format")
				}
				var row model.ErrorLog
				require.NoError(t, db.Where("request_id = ?", out.Header().Get(common.RequestIdKey)).First(&row).Error)
				assert.Equal(t, tc.class, row.Code)
				if !tc.timing {
					assert.Nil(t, row.Timing)
					continue
				}
				require.NotNil(t, row.Timing)
				var event map[string]any
				require.NoError(t, common.UnmarshalJsonStr(string(*row.Timing), &event))
				ingress := event["request"].(map[string]any)
				assert.Equal(t, tc.class, ingress["request_error_class"])
				assert.EqualValues(t, 0, event["attempt_count"])
				assert.EqualValues(t, len(tc.body), ingress["body_bytes"])
				if tc.err != nil {
					assert.Equal(t, "interrupted", ingress["body_state"])
					assert.Equal(t, tc.class, ingress["body_read_error_class"])
				} else {
					assert.Equal(t, "complete", ingress["body_state"])
					assert.Nil(t, ingress["body_read_error_class"])
				}
			}

		})
	}
}

func TestRequestTimingServiceLogsRequireDebug(t *testing.T) {
	for _, tc := range []struct {
		timing bool
		debug  bool
	}{
		{false, false}, {false, true}, {true, false}, {true, true},
	} {
		t.Run(fmt.Sprintf("timing=%t/debug=%t", tc.timing, tc.debug), func(t *testing.T) {
			previousTiming, previousDebug := common.RequestTimingEnabled, common.DebugEnabled
			common.RequestTimingEnabled, common.DebugEnabled = tc.timing, tc.debug
			t.Cleanup(func() { common.RequestTimingEnabled, common.DebugEnabled = previousTiming, previousDebug })
			output, err := os.CreateTemp(t.TempDir(), "timing-*.log")
			require.NoError(t, err)
			common.LogWriterMu.Lock()
			previousWriter, previousErrorWriter := gin.DefaultWriter, gin.DefaultErrorWriter
			gin.DefaultWriter, gin.DefaultErrorWriter = output, output
			common.LogWriterMu.Unlock()
			t.Cleanup(func() {
				common.LogWriterMu.Lock()
				gin.DefaultWriter, gin.DefaultErrorWriter = previousWriter, previousErrorWriter
				common.LogWriterMu.Unlock()
				require.NoError(t, output.Close())
			})
			var timing *common.RequestTiming
			var attempt *common.TimingAttempt
			var call *common.TimingCall
			var consumeSnapshot map[string]any
			engine := gin.New()
			engine.Use(middleware.RequestTiming())
			engine.POST("/test", func(c *gin.Context) {
				_, err := common.GetBodyStorage(c)
				require.NoError(t, err)
				defer common.CleanupBodyStorage(c)
				ctx := c.Request.Context()
				timing = common.TimingFromContext(ctx)
				ctx, attempt = common.BeginTimingAttempt(ctx, 7)
				call = common.BeginTimingOperation(ctx, "inference", true)
				consumeSnapshot = common.TimingSnapshot(ctx, "consume_log")
				c.Status(http.StatusNoContent)
			})
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/test", strings.NewReader("body")))
			require.Equal(t, http.StatusNoContent, response.Code)
			// Call and attempt completion after the HTTP boundary use independent events.
			call.End()
			attempt.End()
			background := common.BackgroundTimingContext("task_poll", "task-1")
			common.BeginTimingOperation(background, "poll", false).End()
			scopeCtx, scope := common.BeginTimingOperationScope(t.Context(), "file_prepare", "task-2")
			common.BeginTimingOperation(scopeCtx, "file_upload", false).End()
			scope.EndOperation()
			if tc.timing {
				require.NotNil(t, consumeSnapshot, "DEBUG must not disable snapshots used by existing database logs")
				assert.Equal(t, int64(4), consumeSnapshot["request"].(map[string]any)["body_bytes"])
				assert.NotNil(t, timing.Snapshot("request_end")["request"].(map[string]any)["gateway_total_ms"])
				require.NotNil(t, common.TimingSnapshot(background, "consume_log"))
				require.NotNil(t, common.TimingSnapshot(scopeCtx, "consume_log"))
			} else {
				assert.Nil(t, consumeSnapshot)
				assert.Nil(t, common.TimingSnapshot(background, "consume_log"))
				assert.Nil(t, common.TimingSnapshot(scopeCtx, "consume_log"))
			}
			data, err := os.ReadFile(output.Name())
			require.NoError(t, err)
			if !tc.timing || !tc.debug {
				assert.NotContains(t, string(data), `"event":"request_timing"`)
				return
			}
			phases := make(map[string]int)
			for line := range strings.SplitSeq(string(data), "\n") {
				if !strings.Contains(line, `"event":"request_timing"`) {
					continue
				}
				var event map[string]any
				require.NoError(t, common.UnmarshalJsonStr(line[strings.IndexByte(line, '{'):], &event))
				phases[event["phase"].(string)]++
			}
			assert.Equal(t, map[string]int{"request_end": 1, "call_end": 1, "attempt_end": 1, "operation_end": 2}, phases)
		})
	}
}

func TestRequestTimingHTTPStagesAndCancellation(t *testing.T) {
	ctx, timing := common.NewRequestTiming(t.Context(), "timing-request", "", nil)
	ctx, attempt := common.BeginTimingAttempt(ctx, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.Equal(t, "payload", string(data))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: hello\n\n")
	}))
	t.Cleanup(server.Close)
	req := httptest.NewRequest(http.MethodPost, server.URL, strings.NewReader("payload"))
	req.RequestURI = ""
	resp, err := common.DoTimedHTTP(ctx, server.Client(), req, "inference", true)
	require.NoError(t, err)
	_, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	attempt.End()
	before := timing.Snapshot("error_log")
	call := before["outbound_calls"].([]map[string]any)[0]
	assert.Equal(t, int64(7), call["request_body_bytes"])
	assert.NotNil(t, call["upload_observed_ms"])
	assert.Len(t, call["request_body_read_progress"], 1)
	assert.Nil(t, call["connection_write_during_body_ms"])
	assert.Equal(t, int64(13), call["response_body_bytes"])
	assert.Equal(t, "eof", call["body_end_kind"])
	assert.Equal(t, true, call["request_write_succeeded"])
	assert.Equal(t, "HTTP/1.1", call["upstream_http_protocol"])
	assert.NotNil(t, call["first_header_field_at_ms"])
	assert.NotNil(t, call["upstream_header_write_ms"])
	assert.Nil(t, call["connection_id"], "an uninstrumented client has no socket observations")
	assert.Nil(t, call["connection_write_during_header_ms"])
	assert.NotNil(t, call["response_headers_ready_at_ms"])
	assert.Nil(t, before["request"].(map[string]any)["gateway_total_ms"])
	timing.Finish()
	assert.Nil(t, before["request"].(map[string]any)["gateway_total_ms"], "snapshots must remain frozen")
	// A canceled downstream context must not replace a detached upstream context.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	detached := common.WithTimingContext(t.Context(), canceled)
	assert.NoError(t, detached.Err())
}

type failedPingRecorder struct{ *httptest.ResponseRecorder }

func (failedPingRecorder) FlushError() error { return io.ErrClosedPipe }

type stalledUpload struct{}

func (stalledUpload) Do(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	httptrace.ContextClientTrace(req.Context()).WroteHeaders()
	if _, err := io.CopyN(io.Discard, req.Body, 64<<10); err != nil {
		return nil, err
	}
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestRequestTimingSlowIngressThenFailedPing(t *testing.T) {
	previous := common.RequestTimingEnabled
	common.RequestTimingEnabled = true
	t.Cleanup(func() { common.RequestTimingEnabled = previous })
	synctest.Test(t, func(t *testing.T) {
		const size = 2_500_000
		reader, writer := io.Pipe()
		go func() {
			defer writer.Close()
			time.Sleep(267 * time.Second)
			_, _ = writer.Write(make([]byte, size))
		}()
		recorder := failedPingRecorder{httptest.NewRecorder()}
		app := gin.New()
		app.Use(middleware.RequestTiming())
		app.POST("/v1/messages", func(c *gin.Context) {
			data, err := io.ReadAll(c.Request.Body)
			require.NoError(t, err)
			require.Empty(t, recorder.Body.String())
			stop := helper.StartStreamKeepAlive(c, 15*time.Second)
			defer stop()
			ctx := c.Request.Context()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://upstream.invalid", bytes.NewReader(data))
			require.NoError(t, err)
			_, err = common.DoTimedHTTP(ctx, stalledUpload{}, req, "inference", true)
			require.ErrorIs(t, err, context.Canceled)
			stop()
			assert.Equal(t, ": PING\n\n", recorder.Body.String())
			snapshot := common.TimingSnapshot(ctx, "error_log")
			ingress := snapshot["request"].(map[string]any)
			assert.EqualValues(t, size, ingress["body_bytes"])
			assert.EqualValues(t, 267000, ingress["body_read_call_sum_ms"])
			assert.Zero(t, ingress["body_read_gap_sum_ms"])
			down := snapshot["downstream"].(map[string]any)
			assert.EqualValues(t, 282000, down["first_wait_ping_at_ms"])
			assert.EqualValues(t, 1, down["wait_ping_error_count"])
			assert.EqualValues(t, 1, down["flush_error_count"])
			call := snapshot["outbound_calls"].([]map[string]any)[0]
			assert.EqualValues(t, 15000, call["upload_observed_ms"])
			assert.EqualValues(t, 15000, call["request_body_read_gap_max_ms"])
			assert.EqualValues(t, 64<<10, call["request_body_bytes_at_cancel"])
			assert.Equal(t, "request_body", call["downstream_cancel_stage"])
		})
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", reader)
		req.ContentLength = size
		app.ServeHTTP(recorder, req)
	})
}

func TestRequestTimingClaudeWaitingPingAndCancellation(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	enabled, interval, timing := settings.PingIntervalEnabled, settings.PingIntervalSeconds, common.RequestTimingEnabled
	settings.PingIntervalEnabled, settings.PingIntervalSeconds, common.RequestTimingEnabled = true, 1, true
	service.ResetProxyClientCache()
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds, common.RequestTimingEnabled = enabled, interval, timing
		service.ResetProxyClientCache()
	})
	for _, stage := range []string{"request_body", "response_headers"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			started, aborted := make(chan struct{}), make(chan struct{})
			origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, 2, r.ProtoMajor)
				if stage == "response_headers" {
					_, err := io.Copy(io.Discard, r.Body)
					assert.NoError(t, err)
				}
				close(started)
				select {
				case <-r.Context().Done():
					close(aborted)
				case <-ctx.Done():
				}
			}))
			origin.EnableHTTP2 = true
			// Force flow control to block the transport before the entire
			// 2.5 MB payload can be consumed, without depending on TCP speed.
			origin.Config.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 10}
			origin.StartTLS()
			defer origin.Close()
			type result struct {
				err      error
				snapshot map[string]any
			}
			done := make(chan result, 1)
			app := gin.New()
			app.Use(middleware.RequestTiming())
			app.POST("/v1/messages", func(c *gin.Context) {
				data, err := io.ReadAll(c.Request.Body)
				if err != nil {
					done <- result{err: err}
					return
				}
				info := &relaycommon.RelayInfo{IsStream: true, RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{
					ChannelBaseUrl: origin.URL, ChannelType: constant.ChannelTypeAnthropic,
					ChannelSetting: kitdto.ChannelSettings{TLSInsecureSkipVerify: true},
				}}
				_, err = new(claude.Adaptor).DoRequest(c, info, bytes.NewReader(data))
				done <- result{err, common.TimingSnapshot(c.Request.Context(), "error_log")}
			})
			gateway := httptest.NewServer(app)
			defer gateway.Close()
			clientCtx, disconnect := context.WithCancel(ctx)
			defer disconnect()
			const size = 2_500_000
			req, err := http.NewRequestWithContext(clientCtx, http.MethodPost, gateway.URL+"/v1/messages", bytes.NewReader(make([]byte, size)))
			require.NoError(t, err)
			resp, err := gateway.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
			ping := make([]byte, len(": PING\n\n"))
			_, err = io.ReadFull(resp.Body, ping)
			require.NoError(t, err)
			require.Equal(t, ": PING\n\n", string(ping))
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			disconnect()
			select {
			case <-aborted:
			case <-ctx.Done():
				t.Fatal("upstream HTTP/2 stream did not get canceled")
			}
			var got result
			select {
			case got = <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var apiErr *types.NewAPIError
			require.ErrorAs(t, got.err, &apiErr)
			assert.ErrorIs(t, apiErr, context.Canceled)
			assert.Equal(t, 499, apiErr.StatusCode)
			assert.True(t, apiErr.LocalError)
			assert.True(t, types.IsSkipRetryError(apiErr))
			assert.Positive(t, got.snapshot["downstream"].(map[string]any)["wait_ping_count"])
			calls := got.snapshot["outbound_calls"].([]map[string]any)
			require.Len(t, calls, 1)
			call := calls[0]
			assert.Equal(t, stage, call["downstream_cancel_stage"])
			assert.Equal(t, "HTTP/2.0", call["upstream_http_protocol"])
			assert.Equal(t, "127.0.0.1", call["connection_peer_ip"])
			assert.EqualValues(t, size, call["request_body_content_length"])
			assert.NotNil(t, call["connection_write_during_body_ms"])
			assert.NotNil(t, call["request_body_read_gap_max_ms"])
			assert.NotEmpty(t, call["request_body_read_progress"])
			if runtime.GOOS == "linux" {
				assert.NotNil(t, call["connection_tcp_retrans_bytes"])
				assert.Positive(t, call["connection_tcp_cwnd_segments"])
			}
			if stage == "request_body" {
				assert.Nil(t, call["upstream_body_write_ms"])
				assert.Positive(t, call["request_body_bytes_at_cancel"])
				assert.Less(t, call["request_body_bytes_at_cancel"].(int64), int64(size))
			} else {
				assert.EqualValues(t, size, call["request_body_bytes"])
				assert.NotNil(t, call["upstream_body_write_ms"])
			}
		})
	}
}

func TestRequestTimingSeparatesAuthenticationDecodeAndBusinessValidation(t *testing.T) {
	previousTiming, previousErrors := common.RequestTimingEnabled, common.SaveErrorLog
	common.RequestTimingEnabled, common.SaveErrorLog = true, false
	t.Cleanup(func() { common.RequestTimingEnabled, common.SaveErrorLog = previousTiming, previousErrors })
	for _, tc := range []struct {
		name string
		body string
		tags []string
	}{
		{"missing model", `{"input":"hello","tools":[{"type":"function","function":{"name":"noop"}}]}`, []string{"tools"}},
		{"malformed JSON", `{"input":`, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var timing *common.RequestTiming
			engine := gin.New()
			engine.Use(middleware.RequestTiming())
			engine.POST("/v1/responses", func(c *gin.Context) {
				defer common.CleanupBodyStorage(c)
				timing = common.TimingFromContext(c.Request.Context())
				require.NoError(t, middleware.SetupContextForToken(c, &model.Token{UserId: 1}))
				assert.Equal(t, tc.tags, c.GetStringSlice("multi_model_tags"))
				beforeValidation := timing.Snapshot("auth_done")["request"].(map[string]any)
				assert.Nil(t, beforeValidation["request_parse_ms"], "authentication decoding must not populate business validation timing")
				RelayWithoutRace(c, types.RelayFormatOpenAIResponses)
			})
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			require.Equal(t, http.StatusBadRequest, response.Code)
			snapshot := timing.Snapshot("request_end")
			assert.Equal(t, 2, snapshot["schema_version"])
			spans := snapshot["business_spans"].([]map[string]any)
			require.Len(t, spans, 3)
			assert.Equal(t, "auth_tag_decode", spans[0]["phase"])
			assert.Equal(t, "request_parse", spans[1]["phase"])
			assert.Equal(t, "request_decode", spans[2]["phase"])
			requestSnapshot := snapshot["request"].(map[string]any)
			offsets := requestSnapshot["offsets_ms"].(map[string]any)
			if tc.name == "malformed JSON" {
				assert.Equal(t, common.RequestJSONInvalid, requestSnapshot["request_error_class"])
			} else {
				assert.Equal(t, common.RequestSchemaInvalid, requestSnapshot["request_error_class"])
			}
			assert.Equal(t, spans[1]["started_at_ms"], offsets["request_parse_started_at_ms"])
			assert.Equal(t, spans[1]["ended_at_ms"], offsets["request_parse_ended_at_ms"])
			assert.Equal(t, spans[1]["duration_ms"], requestSnapshot["request_parse_ms"])
			assert.Equal(t, int64(len(tc.body)), requestSnapshot["body_bytes"], "decoding cached bodies must not read the incoming body again")
		})
	}
}

// The body is blocked before its first Read returns, so a snapshot must show
// that ingress started while neither routing nor an upstream call has begun.
func TestRequestTimingPendingIngressAndReplay(t *testing.T) {
	previous := common.RequestTimingEnabled
	common.RequestTimingEnabled = true
	t.Cleanup(func() { common.RequestTimingEnabled = previous })
	reader, writer := io.Pipe()
	started := make(chan *common.RequestTiming, 1)
	finished := make(chan struct{})
	engine := gin.New()
	engine.Use(middleware.RequestTiming())
	engine.POST("/upload", func(c *gin.Context) {
		timing := common.TimingFromContext(c.Request.Context())
		body := c.Request.Body
		c.Request.Body = &timingReadSignal{ReadCloser: body, signal: func() { started <- timing }}
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			panic(err)
		}
		defer common.CleanupBodyStorage(c)
		for range 2 {
			_, err = storage.Seek(0, io.SeekStart)
			if err != nil {
				panic(err)
			}
			if _, err = io.Copy(io.Discard, storage); err != nil {
				panic(err)
			}
		}
		c.Status(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodPost, "/upload", reader)
	request.ContentLength = -1
	go func() { defer close(finished); engine.ServeHTTP(httptest.NewRecorder(), request) }()
	timing := <-started
	// The signal wrapper executes before the timing reader; allow a deterministic
	// Read boundary handshake by making the pipe supply one byte first.
	_, err := writer.Write([]byte("x"))
	require.NoError(t, err)
	pending := timing.Snapshot("error_log")
	requestSnapshot := pending["request"].(map[string]any)
	offsets := requestSnapshot["offsets_ms"].(map[string]any)
	assert.NotNil(t, offsets["body_read_started_at_ms"])
	assert.Nil(t, offsets["body_read_ended_at_ms"])
	assert.Nil(t, requestSnapshot["pre_upstream_ms"])
	require.NoError(t, writer.Close())
	<-finished
	final := timing.Snapshot("request_end")["request"].(map[string]any)
	assert.Equal(t, int64(1), final["body_bytes"], "cached replays cannot count ingress twice")
	assert.Equal(t, "complete", final["body_state"])
	assert.Nil(t, requestSnapshot["gateway_total_ms"], "an earlier snapshot must stay frozen")
}

type timingReadSignal struct {
	io.ReadCloser
	signal func()
}

func (r *timingReadSignal) Read(p []byte) (int, error) {
	if r.signal != nil {
		r.signal()
		r.signal = nil
	}
	return r.ReadCloser.Read(p)
}

type timingFailureWriter struct{ gin.ResponseWriter }

func (w timingFailureWriter) Write(data []byte) (int, error) {
	return min(2, len(data)), io.ErrClosedPipe
}
func (w timingFailureWriter) WriteString(data string) (int, error) { return w.Write([]byte(data)) }
func (w timingFailureWriter) FlushError() error                    { return io.ErrClosedPipe }

func TestRequestTimingDownstreamAndRecovery(t *testing.T) {
	previous := common.RequestTimingEnabled
	common.RequestTimingEnabled = true
	t.Cleanup(func() { common.RequestTimingEnabled = previous })
	for _, name := range []string{"partial_write", "head", "panic"} {
		t.Run(name, func(t *testing.T) {
			var timing *common.RequestTiming
			engine := gin.New()
			if name == "partial_write" {
				engine.Use(func(c *gin.Context) { c.Writer = timingFailureWriter{c.Writer}; c.Next() })
			}
			engine.Use(middleware.RequestTiming(), gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) { c.AbortWithStatus(500) }))
			engine.Any("/test", func(c *gin.Context) {
				timing = common.TimingFromContext(c.Request.Context())
				if name == "panic" {
					panic("test panic")
				}
				if name == "head" {
					c.Status(http.StatusNoContent)
					return
				}
				n, err := c.Writer.WriteString("hello")
				assert.Equal(t, 2, n)
				assert.ErrorIs(t, err, io.ErrClosedPipe)
				err = http.NewResponseController(c.Writer).Flush()
				assert.ErrorIs(t, err, io.ErrClosedPipe)
			})
			method := http.MethodGet
			if name == "head" {
				method = http.MethodHead
			}
			engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/test", nil))
			snapshot := timing.Snapshot("request_end")
			request := snapshot["request"].(map[string]any)
			assert.NotNil(t, request["gateway_total_ms"])
			assert.Equal(t, "no_body", request["body_state"])
			downstream := snapshot["downstream"].(map[string]any)
			if name == "partial_write" {
				assert.Equal(t, int64(2), downstream["body_bytes"])
				assert.Equal(t, int64(1), downstream["write_error_count"])
				assert.Equal(t, int64(1), downstream["flush_error_count"])
			} else {
				assert.Nil(t, downstream["first_write_at_ms"])
				assert.Zero(t, downstream["body_bytes"])
			}
		})
	}
}

func TestRequestTimingLateCallbacksAndOpaqueSDK(t *testing.T) {
	var emitted []map[string]any
	ctx, timing := common.NewRequestTiming(t.Context(), "late-request", "", func(value map[string]any) { emitted = append(emitted, value) })
	ctx, attempt := common.BeginTimingAttempt(ctx, 9)
	phase := common.StartTimingPhase(ctx, "task_wait")
	call := common.BeginTimingOperation(ctx, "file_upload", false)
	timing.Finish()
	before := timing.Snapshot("request_end")
	opaque := before["outbound_calls"].([]map[string]any)[0]
	assert.Nil(t, opaque["upstream_body_write_ms"])
	assert.Nil(t, opaque["upstream_read_call_sum_ms"])
	assert.Equal(t, "unsupported_transport", opaque["missing_reason"])
	assert.Equal(t, "pending_at_finalize", opaque["status"])
	phase.End()
	call.End()
	attempt.End()
	assert.Equal(t, "pending_at_finalize", opaque["status"])
	assert.Nil(t, before["business_spans"].([]map[string]any)[0]["ended_at_ms"])
	require.Len(t, emitted, 2)
	assert.Equal(t, "outbound_call", emitted[0]["scope"])
	assert.Equal(t, "late-request", emitted[1]["request_id"])
}

// A redirect retains one logical call and counts the payload sent on both
// HTTP exchanges; no observer may replay the body a third time.
func TestRequestTimingRedirectKeepsExistingClientAndTrace(t *testing.T) {
	ctx, timing := common.NewRequestTiming(t.Context(), "redirect-request", "", nil)
	var writes atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.Equal(t, "payload", string(data))
		if r.URL.Path == "/first" {
			http.Redirect(w, r, "/last", http.StatusTemporaryRedirect)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/first", strings.NewReader("payload"))
	require.NoError(t, err)
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { writes.Add(1) }}))
	client := &http.Client{Transport: timingTestTransport{http.DefaultTransport}}
	resp, err := common.DoTimedHTTP(ctx, client, req, "inference", true)
	require.NoError(t, err)
	_, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	call := timing.Snapshot("request_end")["outbound_calls"].([]map[string]any)[0]
	assert.EqualValues(t, 2, writes.Load(), "existing httptrace callbacks are composed")
	assert.Equal(t, int64(14), call["request_body_bytes"])
	assert.Equal(t, "ambiguous_transport_retry", call["missing_reason"])
	assert.EqualValues(t, 2, call["got_conn_count"])
	assert.Nil(t, call["upstream_before_header_field_ms"])
	assert.Nil(t, call["upstream_header_write_ms"])
	assert.Nil(t, call["connection_write_before_header_ms"])
	assert.Nil(t, call["connection_write_during_header_ms"])
	assert.Nil(t, call["connection_write_during_body_ms"])
	assert.Nil(t, call["request_body_read_progress"])
	assert.Nil(t, call["connection_peer_ip"])
	assert.Nil(t, call["upstream_wait_headers_ms"])
	assert.Len(t, call["transport_exchanges"], 2)
}

type timingTestTransport struct{ http.RoundTripper }

func (t timingTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return common.TimedRoundTrip(t.RoundTripper, req)
}

func TestErrorTimingDetailRequiresRoot(t *testing.T) {
	user, _ := setupSecurityEnrollmentTest(t)
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.ErrorLog{}))
	stored := model.ErrorLog{Message: "upstream failed", Timing: common.GetPointer(model.LogJSON(`{"schema_version":1}`))}
	require.NoError(t, model.LOG_DB.Create(&stored).Error)
	engine := gin.New()
	engine.GET("/timing/:id", middleware.RootAuth(), GetErrorLogTiming)
	for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser, common.RoleRootUser} {
		user.Role = role
		require.NoError(t, model.DB.Model(user).Update("role", role).Error)
		bundle, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "timing-detail-test")
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/timing/%d", stored.Id), nil)
		req.Header.Set("Authorization", "Bearer "+bundle.AccessToken)
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, req)
		if role != common.RoleRootUser {
			assert.NotContains(t, response.Body.String(), "schema_version")
			continue
		}
		assert.Equal(t, http.StatusOK, response.Code)
		assert.Contains(t, response.Body.String(), "schema_version")
	}
}

// Measures collector bookkeeping plus final JSON encoding, excluding network
// latency and the configured log sink. It is not an end-to-end load test.
func BenchmarkRequestTimingCollector(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprintf("enabled=%t", enabled), func(b *testing.B) {
			b.ReportAllocs()
			var snapshotBytes int
			for b.Loop() {
				ctx := context.Background()
				var timing *common.RequestTiming
				if enabled {
					ctx, timing = common.NewRequestTiming(ctx, "benchmark", "", nil)
				}
				phase := common.StartTimingPhase(ctx, "auth")
				phase.End()
				if timing != nil {
					for range 64 {
						timing.ObserveDownstream("write", time.Microsecond, 128, true, true)
					}
					timing.Finish()
					data, err := common.Marshal(timing.Snapshot("request_end"))
					if err != nil {
						b.Fatal(err)
					}
					snapshotBytes = len(data)
					if len(data) == 0 {
						b.Fatal(errors.New("empty snapshot"))
					}
				}
			}
			b.ReportMetric(float64(snapshotBytes), "snapshot-bytes/op")
		})
	}
}

func TestRequestTimingResponsesSeparatesStartupOutputAndTerminal(t *testing.T) {
	ctx, timing := common.NewRequestTiming(t.Context(), "responses-events", "", nil)
	ctx, attempt := common.BeginTimingAttempt(ctx, 3)
	defer attempt.End()
	accumulator := service.NewResponsesUsageAccumulator(&relaycommon.RelayInfo{TimingContext: ctx})
	for _, wire := range []string{`{"type":"response.created"}`, `{"type":"vendor.unknown.delta","delta":"unrecognized"}`} {
		var event kitdto.ResponsesStreamResponse
		require.NoError(t, common.UnmarshalJsonStr(wire, &event))
		accumulator.Observe(&event, []byte(wire))
	}
	started := timing.Snapshot("error_log")["attempts"].([]map[string]any)[0]
	assert.NotNil(t, started["first_protocol_event_at_ms"])
	assert.Nil(t, started["first_output_at_ms"])
	assert.Nil(t, started["protocol_terminal_at_ms"])
	accumulator.Observe(&kitdto.ResponsesStreamResponse{Type: "response.reasoning_text.delta", Delta: "thinking"}, nil)
	accumulator.Observe(&kitdto.ResponsesStreamResponse{Type: "response.output_text.done"}, nil)
	output := timing.Snapshot("error_log")["attempts"].([]map[string]any)[0]
	assert.NotNil(t, output["first_reasoning_at_ms"])
	assert.Equal(t, "reasoning", output["first_output_kind"])
	assert.Nil(t, output["protocol_terminal_at_ms"], "a local done is not the response terminal")
	accumulator.Observe(&kitdto.ResponsesStreamResponse{Type: "response.incomplete"}, nil)
	terminal := timing.Snapshot("error_log")["attempts"].([]map[string]any)[0]
	assert.NotNil(t, terminal["protocol_terminal_at_ms"])
	assert.Equal(t, "response.incomplete", terminal["protocol_terminal_kind"])
}

func TestRequestTimingExcludesSuccessfulWebSocketLifetime(t *testing.T) {
	previous := common.RequestTimingEnabled
	common.RequestTimingEnabled = true
	t.Cleanup(func() { common.RequestTimingEnabled = previous })
	observed := make(chan *common.RequestTiming, 1)
	finished := make(chan struct{})
	engine := gin.New()
	engine.Use(middleware.RequestTiming())
	engine.GET("/socket", func(c *gin.Context) {
		timing := common.TimingFromContext(c.Request.Context())
		observed <- timing
		conn, err := (&websocket.Upgrader{}).Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			return
		}
		_ = conn.Close()
	})
	// Handler completion is signaled by the outer HTTP server, after Gin's
	// middleware finalizer has had a chance to skip the hijacked connection.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { engine.ServeHTTP(w, r); close(finished) }))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/socket", nil)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	timing := <-observed
	<-finished
	assert.Nil(t, timing.Snapshot("request_end")["request"].(map[string]any)["gateway_total_ms"])
}

func TestRequestTimingIngressReadAndProcessing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Virtual time independently advances inside and between socket reads.
		ctx, timing := common.NewRequestTiming(t.Context(), "ingress", "", nil)
		reader, writer := io.Pipe()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", reader)
		req.ContentLength = 1024
		timing.TrackRequestBody(req)
		go func() {
			defer writer.Close()
			time.Sleep(100 * time.Millisecond)
			_, _ = writer.Write(make([]byte, 256))
			time.Sleep(900 * time.Millisecond)
			_, _ = writer.Write(make([]byte, 768))
		}()
		buf := make([]byte, 1024)
		n, err := req.Body.Read(buf)
		require.NoError(t, err)
		require.Equal(t, 256, n)
		before := timing.Snapshot("pending")["request"].(map[string]any)
		time.Sleep(300 * time.Millisecond)
		n, err = req.Body.Read(buf)
		require.NoError(t, err)
		require.Equal(t, 768, n)
		_, err = req.Body.Read(buf)
		require.ErrorIs(t, err, io.EOF)
		require.NoError(t, req.Body.Close())
		got := timing.Snapshot("consume_log")["request"].(map[string]any)
		assert.EqualValues(t, 1024, got["body_content_length"])
		assert.EqualValues(t, 1024, got["body_bytes"])
		assert.EqualValues(t, 2, got["body_read_calls"])
		assert.EqualValues(t, 1000, got["body_read_ms"])
		assert.EqualValues(t, 700, got["body_read_call_sum_ms"])
		assert.EqualValues(t, 600, got["body_read_call_max_ms"])
		assert.EqualValues(t, 400, got["body_read_call_max_started_at_ms"])
		assert.EqualValues(t, 256, got["body_read_call_max_at_bytes"])
		assert.EqualValues(t, 300, got["body_read_gap_sum_ms"])
		assert.EqualValues(t, 300, got["body_read_gap_max_ms"])
		assert.EqualValues(t, 100, got["body_read_gap_max_started_at_ms"])
		assert.EqualValues(t, 256, got["body_read_gap_max_at_bytes"])
		assert.EqualValues(t, 1, got["body_read_avg_kib_s"])
		offsets := got["offsets_ms"].(map[string]any)
		assert.EqualValues(t, 100, offsets["body_first_byte_at_ms"])
		assert.EqualValues(t, 1000, offsets["body_last_byte_at_ms"])
		progress, err := common.Marshal(got["body_read_progress"])
		require.NoError(t, err)
		assert.JSONEq(t, `[{"at_ms":100,"bytes":256},{"at_ms":1000,"bytes":1024}]`, string(progress))
		assert.Len(t, before["body_read_progress"], 1)
		assert.Equal(t, "in_progress", before["body_state"])
	})
}

func TestRequestTimingIngressCompressionAndProgress(t *testing.T) {
	previous := common.RequestTimingEnabled
	common.RequestTimingEnabled = true
	t.Cleanup(func() { common.RequestTimingEnabled = previous })
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	payload := strings.Repeat("content", 1024)
	_, err := io.WriteString(writer, payload)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	rawSize := compressed.Len()
	engine := gin.New()
	engine.Use(middleware.RequestTiming(), middleware.DecompressRequestMiddleware(), middleware.BodyStorageCleanup())
	engine.POST("/upload", func(c *gin.Context) {
		for range 2 {
			storage, err := common.GetBodyStorage(c)
			require.NoError(t, err)
			assert.EqualValues(t, len(payload), storage.Size())
		}
		got := common.TimingSnapshot(c.Request.Context(), "consume_log")["request"].(map[string]any)
		assert.Equal(t, "memory", got["body_storage_type"])
		assert.Equal(t, "gzip", got["body_content_encoding"])
		assert.EqualValues(t, rawSize, got["body_bytes"])
		assert.EqualValues(t, len(payload), got["decoded_body_bytes"])
	})
	req := httptest.NewRequest(http.MethodPost, "/upload", &compressed)
	req.Header.Set("Content-Encoding", "gzip")
	engine.ServeHTTP(httptest.NewRecorder(), req)

	ctx, timing := common.NewRequestTiming(t.Context(), "chunked", "", nil)
	reader := io.MultiReader(strings.NewReader(strings.Repeat("x", 150000)), iotest.ErrReader(io.ErrUnexpectedEOF))
	req = httptest.NewRequestWithContext(ctx, http.MethodPost, "/upload", reader)
	timing.TrackRequestBody(req)
	_, err = io.CopyBuffer(struct{ io.Writer }{io.Discard}, req.Body, make([]byte, 8192))
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NoError(t, req.Body.Close())
	got := timing.Snapshot("error_log")["request"].(map[string]any)
	assert.EqualValues(t, -1, got["body_content_length"])
	assert.Equal(t, "interrupted", got["body_state"])
	data, err := common.Marshal(got["body_read_progress"])
	require.NoError(t, err)
	var samples []struct {
		Bytes int64 `json:"bytes"`
	}
	require.NoError(t, common.Unmarshal(data, &samples))
	require.Len(t, samples, 3)
	assert.EqualValues(t, 65536, samples[0].Bytes)
	assert.EqualValues(t, 131072, samples[1].Bytes)
	assert.EqualValues(t, 150000, samples[2].Bytes)
}

func TestRequestBodyTimeoutInterruptsStalledSocket(t *testing.T) {
	require.NoError(t, i18n.Init())
	prevIdle, prevTotal, prevTiming, prevSave := common.RequestBodyIdleLimit, common.RequestBodyTotalLimit, common.RequestTimingEnabled, common.SaveErrorLog
	t.Cleanup(func() {
		common.RequestBodyIdleLimit, common.RequestBodyTotalLimit, common.RequestTimingEnabled, common.SaveErrorLog = prevIdle, prevTotal, prevTiming, prevSave
	})
	common.SaveErrorLog = false
	for _, tc := range []struct {
		name        string
		timing      bool
		idle, total time.Duration
		encoding    string
	}{
		{"idle", true, 100 * time.Millisecond, 0, ""},
		{"absolute without timing", false, 0, 100 * time.Millisecond, ""},
		{"gzip header", true, 100 * time.Millisecond, 0, "gzip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			common.RequestTimingEnabled, common.RequestBodyIdleLimit, common.RequestBodyTotalLimit = tc.timing, tc.idle, tc.total
			events := make(chan map[string]any, 1)
			engine := gin.New()
			engine.Use(middleware.RequestTiming(), middleware.RequestErrorLog(), func(c *gin.Context) {
				c.Next()
				events <- common.TimingSnapshot(c.Request.Context(), "request_end")
			}, middleware.DecompressRequestMiddleware(), middleware.BodyStorageCleanup())
			engine.POST("/v1/messages", middleware.ValidateClaudeMessagesOutput(), func(c *gin.Context) { c.Status(http.StatusOK) })
			server := httptest.NewServer(engine)
			defer server.Close()
			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 3*time.Second)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
			_, err = fmt.Fprintf(conn, "POST /v1/messages HTTP/1.1\r\nHost: proxy\r\nContent-Type: application/json\r\nContent-Encoding: %s\r\nContent-Length: 4096\r\n\r\n{", tc.encoding)
			require.NoError(t, err)
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			defer response.Body.Close()
			require.Equal(t, http.StatusRequestTimeout, response.StatusCode)
			data, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			assert.Contains(t, string(data), "Timed out while receiving")
			assert.NotContains(t, string(data), "127.0.0.1")
			event := <-events
			if tc.timing {
				assert.Equal(t, server.Listener.Addr().(*net.TCPAddr).Port, event["server_port"])
				body := event["request"].(map[string]any)
				assert.Equal(t, "request_body_timeout", body["body_read_error_class"])
				assert.EqualValues(t, 1, body["body_bytes"])
				assert.Equal(t, "interrupted", body["body_state"])
			} else {
				assert.Nil(t, event)
			}
		})
	}
}

type uploadDeadlineWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *uploadDeadlineWriter) SetReadDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	return nil
}

func TestRequestBodyDeadlineScope(t *testing.T) {
	prevIdle, prevTotal, prevUpload, prevSlow := common.RequestBodyIdleLimit, common.RequestBodyTotalLimit, common.RequestUploadTotalLimit, common.RequestBodySlowThreshold
	t.Cleanup(func() {
		common.RequestBodyIdleLimit, common.RequestBodyTotalLimit, common.RequestUploadTotalLimit, common.RequestBodySlowThreshold = prevIdle, prevTotal, prevUpload, prevSlow
	})
	for _, tc := range []struct {
		name, contentType   string
		idle, total, upload time.Duration
		expected            []time.Duration
	}{
		{"disabled", "application/json", 0, 0, 0, nil},
		{"idle extends on progress", "application/json", 5 * time.Second, 0, 0, []time.Duration{5 * time.Second, 7 * time.Second}},
		{"total caps idle", "application/json", 5 * time.Second, 6 * time.Second, 0, []time.Duration{5 * time.Second, 6 * time.Second}},
		{"upload independent", "multipart/form-data; boundary=test", 0, time.Second, 20 * time.Second, []time.Duration{20 * time.Second}},
		{"media total disabled", "audio/wav", 0, time.Second, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				common.RequestBodyIdleLimit, common.RequestBodyTotalLimit, common.RequestUploadTotalLimit, common.RequestBodySlowThreshold = tc.idle, tc.total, tc.upload, 0
				rec := &uploadDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
				engine := gin.New()
				engine.Use(middleware.DecompressRequestMiddleware())
				reader, writer := io.Pipe()
				engine.POST("/stream", func(c *gin.Context) {
					// The upload budget begins at the first read.
					time.Sleep(time.Minute)
					require.Empty(t, rec.deadlines)
					start := time.Now()
					go func() {
						defer writer.Close()
						time.Sleep(2 * time.Second)
						_, _ = writer.Write([]byte("{"))
						time.Sleep(time.Second)
						_, _ = writer.Write([]byte("}"))
					}()
					data, err := io.ReadAll(c.Request.Body)
					require.NoError(t, err)
					assert.Equal(t, "{}", string(data))
					require.NoError(t, c.Request.Body.Close())
					if len(tc.expected) == 0 {
						assert.Empty(t, rec.deadlines)
					} else {
						require.Len(t, rec.deadlines, len(tc.expected)+1)
						for i, offset := range tc.expected {
							assert.Equal(t, start.Add(offset), rec.deadlines[i])
						}
						assert.True(t, rec.deadlines[len(tc.expected)].IsZero(), "deadline must clear before streaming")
					}
					c.Header("Content-Type", "text/event-stream")
					_, err = io.WriteString(c.Writer, "data: first\n\n")
					require.NoError(t, err)
					c.Writer.Flush()
					time.Sleep(time.Hour)
					_, err = io.WriteString(c.Writer, "data: last\n\n")
					require.NoError(t, err)
				})
				req := httptest.NewRequest(http.MethodPost, "/stream", reader)
				req.ContentLength = 2
				req.Header.Set("Content-Type", tc.contentType)
				engine.ServeHTTP(rec, req)
				assert.Equal(t, "data: first\n\ndata: last\n\n", rec.Body.String())
			})
		})
	}
}

func TestRequestBodySlowWarningDuringUpload(t *testing.T) {
	prevSlow, prevIdle, prevTotal := common.RequestBodySlowThreshold, common.RequestBodyIdleLimit, common.RequestBodyTotalLimit
	common.RequestBodySlowThreshold, common.RequestBodyIdleLimit, common.RequestBodyTotalLimit = 5*time.Second, 0, 0
	var output bytes.Buffer
	common.LogWriterMu.Lock()
	prevWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &output
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.RequestBodySlowThreshold, common.RequestBodyIdleLimit, common.RequestBodyTotalLimit = prevSlow, prevIdle, prevTotal
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = prevWriter
		common.LogWriterMu.Unlock()
	})
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		engine := gin.New()
		engine.Use(middleware.RequestId(), middleware.DecompressRequestMiddleware())
		engine.POST("/upload", func(c *gin.Context) {
			body, err := io.ReadAll(c.Request.Body)
			assert.NoError(t, err)
			assert.NoError(t, c.Request.Body.Close())
			assert.Equal(t, "private-data", string(body))
			c.Status(http.StatusNoContent)
		})
		ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, &net.TCPAddr{Port: 3000})
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/upload", reader)
		req.ContentLength = 12
		rec := httptest.NewRecorder()
		go engine.ServeHTTP(rec, req)
		synctest.Wait()
		_, err := io.WriteString(writer, "private")
		require.NoError(t, err)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Contains(t, output.String(), "server_port=3000 elapsed_ms=5000 idle_ms=5000 bytes=7 content_length=12 in_read=true")
		time.Sleep(time.Minute)
		_, err = io.WriteString(writer, "-data")
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		synctest.Wait()
		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Contains(t, output.String(), rec.Header().Get(common.RequestIdKey))
		assert.NotContains(t, output.String(), "private")
		assert.Equal(t, 1, strings.Count(output.String(), "in_read="))
	})
}
