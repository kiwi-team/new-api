package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/internal/testutil"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel/task/seedworld"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSeedWorldModelDiscovery(t *testing.T) {
	out := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(out)
	DashboardListModels(c)
	var response struct {
		Data map[int][]string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(out.Body.Bytes(), &response))
	for _, channelType := range []int{constant.ChannelTypeVolcEngine, constant.ChannelTypeDoubaoVideo} {
		assert.Contains(t, response.Data[channelType], constant.SeedWorldModel)
		endpoints := common.GetEndpointTypesByChannelType(channelType, constant.SeedWorldModel)
		require.Len(t, endpoints, 1)
		endpoint, ok := common.GetDefaultEndpointInfo(endpoints[0])
		require.True(t, ok)
		assert.Equal(t, "POST", endpoint.Method)
		assert.Equal(t, "/api/v3/seed_world/worlds", endpoint.Path)
	}
}

func TestSeedWorldLifecycle(t *testing.T) {
	require.NoError(t, i18n.Init())
	t.Setenv("QUOTA_DATA_SPOOL_DIR", t.TempDir())
	testutil.SetLogOption(t, common.SaveRequestResponse, true)
	db, dialect := openTaskDialectDatabase(t, &model.User{}, &model.Token{}, &model.Channel{}, &model.Task{}, &model.Log{}, &model.SettlementConfig{})
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
	oldRedis, oldMemory, oldBatch := common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled
	oldConsume, oldExport, oldRemind := common.LogConsumeEnabled, common.DataExportEnabled, common.QuotaRemindEnabled
	oldFactory, oldLimit := service.GetTaskAdaptorFunc, constant.TaskQueryLimit
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(dialect, dialect)
	common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled = false, false, false
	common.LogConsumeEnabled, common.DataExportEnabled, common.QuotaRemindEnabled = true, false, false
	constant.TaskQueryLimit = 10
	service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor {
		return relay.GetTaskAdaptor(platform)
	}
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMain, oldLog)
		common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled = oldRedis, oldMemory, oldBatch
		common.LogConsumeEnabled, common.DataExportEnabled, common.QuotaRemindEnabled = oldConsume, oldExport, oldRemind
		service.GetTaskAdaptorFunc, constant.TaskQueryLimit = oldFactory, oldLimit
	})

	const initial = 50_000_000
	user := model.User{Username: "seedworld", Group: "default", Status: common.UserStatusEnabled, Quota: initial, Setting: `{"billing_preference":"wallet_only"}`}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "seedclient", Status: common.TokenStatusEnabled, RemainQuota: initial, ExpiredTime: -1, ModelLimitsEnabled: true, ModelLimits: constant.SeedWorldModel}
	require.NoError(t, db.Create(&token).Error)
	other := model.Token{UserId: user.Id, Key: "otherclient", Status: common.TokenStatusEnabled, RemainQuota: initial, ExpiredTime: -1}
	require.NoError(t, db.Create(&other).Error)

	const path = constant.SeedWorldPath
	const world = `{"model":"doubao-seed-world-1-0-preview-261215","perspective":"first_person","content":[{"type":"text","text":"雪山"},{"type":"image_url","role":"first_frame","image_url":{"url":"https://example.org/frame.png"}}]}`
	const session = `{"world_id":"swd-example","max_duration":5,"resolution":"720p","watermark":false}`
	const connection = `{"session_id":"sws-%d","connection_config":{"app_id":"app","room_id":"room","user_id":"u"},"connection_token":{"value":"rtc-private","expires_at":%d},"watermark":false}`
	var submissions, calls atomic.Int32
	var usage atomic.Value
	usage.Store("null")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "Bearer ark-private", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		switch r.Method + " " + r.URL.RequestURI() {
		case "POST " + path + "/worlds":
			assert.JSONEq(t, strings.Replace(world, constant.SeedWorldModel, "ep-real", 1), string(body))
			fmt.Fprint(w, `{"world_id":"swd-example"}`)
		case "GET " + path + "/worlds/swd-example":
			fmt.Fprint(w, `{"world_id":"swd-example","status":"succeeded"}`)
		case "POST " + path + "/sessions":
			n := submissions.Add(1)
			if n == 1 {
				assert.JSONEq(t, session, string(body))
			} else {
				assert.JSONEq(t, `{"world_id":"swd-example"}`, string(body))
			}
			fmt.Fprintf(w, connection, n, time.Now().Add(15*time.Minute).Unix())
		case "GET " + path + "/sessions/sws-1":
			fmt.Fprintf(w, `{"session_id":"sws-1","world_id":"swd-example","status":"succeeded","content":{"video_url":"https://signed/video","session_info_url":"https://signed/events"},"connection_token":{"value":"not-for-replay"},"usage":%s}`, usage.Load())
		case "GET " + path + "/sessions/sws-2":
			fmt.Fprint(w, `{"session_id":"sws-2","world_id":"swd-example","status":"failed","error":{"code":"rejected","message":"failed"}}`)
		default:
			t.Errorf("unexpected Ark call %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	base := upstream.URL + "/api/v3/"
	ch := model.Channel{Type: constant.ChannelTypeVolcEngine, Name: "ark", Models: constant.SeedWorldModel, Status: common.ChannelStatusEnabled, Group: "default", Key: "ark-private", BaseURL: &base, ModelMapping: common.GetPointer(`{"doubao-seed-world-1-0-preview-261215":"ep-real"}`)}
	require.NoError(t, db.Create(&ch).Error)
	engine := gin.New()
	engine.Use(middleware.BodyStorageCleanup(), middleware.TokenAuth(), func(c *gin.Context) {
		service.GetChannelConstraints(c).AddPin(dto.ChannelPin{ChannelId: ch.Id, Source: dto.PinSourceToken})
	}, PrepareSeedWorld, middleware.Distribute())
	engine.POST(path+"/worlds", RelayTask)
	engine.POST(path+"/sessions", RelayTask)
	engine.GET(path+"/worlds/:world_id", GetSeedWorldResource)
	engine.GET(path+"/sessions/:session_id", GetSeedWorldResource)
	call := func(key, suffix, body string, want int) string {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		req := httptest.NewRequest(method, path+suffix, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		engine.ServeHTTP(out, req)
		require.Equal(t, want, out.Code, out.Body.String())
		if want == 200 {
			assert.Equal(t, "no-store", out.Header().Get("Cache-Control"))
		}
		return out.Body.String()
	}
	task := func(id string) *model.Task {
		t.Helper()
		saved, ok, err := model.GetByTaskId(user.Id, id)
		require.NoError(t, err)
		require.True(t, ok)
		return saved
	}
	withTieredBillingConfig(t, map[string]string{}, map[string]string{})
	call(token.Key, "/worlds", world, 400)
	assert.Zero(t, calls.Load())
	const expression = `tier("base", u("world_creations") * 0.1 + u("total_tokens") * 2 / 1000000)`
	require.NoError(t, billing_setting.SmokeTestModelExpr(constant.SeedWorldModel, expression))
	withTieredBillingConfig(t, map[string]string{constant.SeedWorldModel: "tiered_expr"}, map[string]string{constant.SeedWorldModel: expression})
	call(token.Key, "/worlds", strings.Replace(world, "first_frame", "last_frame", 1), 400)
	assert.JSONEq(t, `{"world_id":"swd-example"}`, call(token.Key, "/worlds", world, 200))
	assert.Equal(t, common.QuotaRound(0.1*common.QuotaPerUnit), task("swd-example").Quota)
	call(token.Key+"_uid123456", "/worlds/swd-example", "", 404)
	call(token.Key, "/sessions", `{"world_id":"../swd-example"}`, 400)
	require.NoError(t, db.Model(&token).Update("model_limits", "another-model").Error)
	call(token.Key, "/worlds/swd-example", "", 403)
	require.NoError(t, db.Model(&token).Update("model_limits", constant.SeedWorldModel).Error)
	ch.Key = "another-account"
	require.NoError(t, db.Save(&ch).Error)
	call(token.Key, "/worlds/swd-example", "", 502)
	call(token.Key, "/sessions", session, 503)

	// Move the original key to a different slot. The world and its sessions
	// must continue to use the same account on every foreground/background call.
	ch.Key = "another-account\nark-private"
	ch.ChannelInfo.IsMultiKey = true
	ch.ChannelInfo.MultiKeyMode = constant.MultiKeyModePolling
	require.NoError(t, db.Save(&ch).Error)
	call(other.Key, "/worlds/swd-example", "", 404)
	call(other.Key, "/sessions", session, 404)
	call(token.Key, "/sessions/swd-example", "", 404)
	for _, invalid := range []string{"0", "61", "-1", "1.5", "18446744073709551615"} {
		call(token.Key, "/sessions", strings.Replace(session, ":5,", ":"+invalid+",", 1), 400)
	}
	call(token.Key, "/sessions", strings.Replace(session, "720p", "1080p", 1), 400)
	assert.EqualValues(t, 1, calls.Load())
	assert.Contains(t, call(token.Key, "/worlds/swd-example", "", 200), "succeeded")
	created := call(token.Key, "/sessions", session, 200)
	assert.Contains(t, created, "rtc-private")
	assert.Contains(t, created, `"watermark":false`)
	first := task("sws-1")
	assert.Equal(t, common.QuotaRound(0.216*common.QuotaPerUnit), first.Quota)
	assert.Empty(t, first.PrivateData.Key)
	assert.NotContains(t, string(first.Data), "rtc-private")
	call(other.Key, "/sessions/sws-1", "", 404)
	body := call(token.Key, "/sessions/sws-1", "", 200)
	assert.Contains(t, body, "https://signed/video")
	assert.Contains(t, body, "https://signed/events")
	assert.NotContains(t, body, "not-for-replay")
	assert.True(t, task("sws-1").PrivateData.BillingPending)
	usage.Store(`{"total_tokens":20000}`)
	summary := service.RunTaskPollingOnce(t.Context(), nil)
	require.Equal(t, 1, summary.UnfinishedTasks)
	settled := task("sws-1")
	assert.False(t, settled.PrivateData.BillingPending)
	assert.False(t, settled.PrivateData.BillingReview)
	assert.Equal(t, common.QuotaRound(0.04*common.QuotaPerUnit), settled.Quota)
	assert.NotContains(t, string(settled.Data), "https://signed")
	call(token.Key, "/sessions/sws-1", "", 200)
	call(token.Key, "/sessions", `{"world_id":"swd-example"}`, 200)
	assert.Equal(t, common.QuotaRound(2.592*common.QuotaPerUnit), task("sws-2").Quota)
	call(token.Key, "/sessions/sws-2", "", 200)
	call(token.Key, "/sessions/sws-2", "", 200)
	assert.Zero(t, task("sws-2").Quota)
	var logs []model.Log
	require.NoError(t, db.Find(&logs).Error)
	require.Len(t, logs, 5)
	for _, entry := range logs {
		assert.NotContains(t, entry.Response, "rtc-private")
		assert.NotContains(t, entry.Response, "ark-private")
		assert.NotContains(t, entry.Response, "https://signed")
	}
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, initial-common.QuotaRound(0.14*common.QuotaPerUnit), user.Quota)
	assert.Equal(t, user.Quota, token.RemainQuota)
}

func TestSeedWorldUsageAndCredentialValidation(t *testing.T) {
	a := &seedworld.Adaptor{}
	task := &model.Task{Action: seedworld.Sessions, TaskID: "sws-1", Data: common.RawMessage(`{"world_id":"swd-1"}`)}
	for _, status := range []string{"pending", "in_progress", "processing"} {
		raw := fmt.Sprintf(`{"world_id":"swd-1","session_id":"sws-1","status":"%s"}`, status)
		result, err := a.ParseTaskResult(task, nil, []byte(raw))
		require.NoError(t, err)
		if status == "pending" {
			assert.Equal(t, string(model.TaskStatusQueued), result.Status)
		} else {
			assert.Equal(t, string(model.TaskStatusInProgress), result.Status)
		}
	}
	_, err := a.ParseTaskResult(task, nil, []byte(`{"world_id":"swd-other","session_id":"sws-1","status":"succeeded"}`))
	require.Error(t, err)
	for _, number := range []string{"0", "-1", "1.2", "2147483648", "null"} {
		raw := fmt.Sprintf(`{"world_id":"swd-1","session_id":"sws-1","status":"succeeded","usage":{"total_tokens":%s}}`, number)
		result, err := a.ParseTaskResult(task, nil, []byte(raw))
		require.NoError(t, err)
		assert.Equal(t, number != "0", result.BillingPending)
		if number == "0" {
			assert.Equal(t, 0.0, result.UsageFacts["total_tokens"])
		}
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: "http://example.org"}, TaskRelayInfo: &relaycommon.TaskRelayInfo{Action: seedworld.Sessions}}
	_, err = a.BuildRequestURL(info)
	require.Error(t, err)
	expired := `{"session_id":"sws-1","connection_config":{"app_id":"a","room_id":"b","user_id":"c"},"connection_token":{"value":"expired-token","expires_at":1}}`
	_, taskErr := a.ParseResponse(c, &http.Response{Body: io.NopCloser(strings.NewReader(expired))}, info)
	require.NotNil(t, taskErr)
	assert.Equal(t, http.StatusBadGateway, taskErr.StatusCode)
	assert.NotContains(t, taskErr.Message, "expired-token")
}
