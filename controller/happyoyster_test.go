package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/internal/testutil"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/happyoyster"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestValidateHappyOysterFirstFrame(t *testing.T) {
	encodePNG := func(width, height int) string {
		var output bytes.Buffer
		img := image.NewRGBA(image.Rect(0, 0, width, height))
		img.Set(0, 0, color.White)
		require.NoError(t, png.Encode(&output, img))
		return base64.StdEncoding.EncodeToString(output.Bytes())
	}

	assert.NoError(t, validateHappyOysterImage("https://example.com/frame.webp", "", true, constant.HappyOysterAdventure))
	assert.NoError(t, validateHappyOysterImage("https://example.com/frame.JPEG?sig=.gif", "", true, constant.HappyOysterAdventure15))
	assert.NoError(t, validateHappyOysterImage("https://example.com/frame", "", true, constant.HappyOysterAdventure15))
	assert.Error(t, validateHappyOysterImage("https://example.com/frame.gif?x=.jpg", "", true, constant.HappyOysterAdventure15))
	webp := make([]byte, 30)
	copy(webp, "RIFF0000WEBPVP8X")
	webp[24], webp[25], webp[27], webp[28] = 0xff, 0x17, 0xff, 0x0b // 6144 × 3072
	assert.ErrorContains(t, validateHappyOysterImage("", base64.StdEncoding.EncodeToString(webp), true, constant.HappyOysterAdventure15), "4096")
	assert.Error(t, validateHappyOysterImage("file:///tmp/frame.png", "", true, constant.HappyOysterAdventure))
	assert.NoError(t, validateHappyOysterImage("", encodePNG(160, 100), true, constant.HappyOysterAdventure))
	assert.Error(t, validateHappyOysterImage("", encodePNG(100, 100), true, constant.HappyOysterAdventure))
	assert.Error(t, validateHappyOysterImage("", "not-base64", true, constant.HappyOysterAdventure))
}

func TestHappyOysterModelsAutoMigrateIdempotently(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:happyoyster-migration?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	models := []any{&model.HappyOysterWorld{}, &model.HappyOysterTicket{}, &model.HappyOysterTravel{}, &model.HappyOysterClientToken{}}
	require.NoError(t, db.AutoMigrate(models...))
	require.NoError(t, db.AutoMigrate(models...))
	for _, table := range []string{"happy_oyster_worlds", "happy_oyster_tickets", "happy_oyster_travels", "happy_oyster_client_tokens"} {
		assert.True(t, db.Migrator().HasTable(table), table)
	}
}

func TestHappyOysterDirectingValidation(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"text world", `{"prompt":"海边", "resolution":"480p", "async":false}`, true},
		{"image world", `{"prompt":"海边", "resolution":"720p", "inputImages":[{"url":"https://example.com/ref.png","referenceType":"default"}]}`, true},
		{"script defaults", `{"creationModel":"scriptlist","resolution":"720p","firstFrameImage":{"url":"https://example.com/frame.png"},"scriptList":{"synopsis":"故事","subjects":[{"name":"主角"}],"acts":[{"content":"出场"}]}}`, true},
		{"missing resolution", `{"prompt":"海边"}`, false},
		{"unsupported resolution", `{"prompt":"海边","resolution":"1080p"}`, false},
		{"wrong mode", `{"prompt":"海边","resolution":"480p","mode":1}`, false},
		{"dual image", `{"prompt":"海边","resolution":"480p","firstFrameImage":{"url":"https://example.com/a","base64":"bad"}}`, false},
		{"script missing frame", `{"creationModel":"scriptlist","resolution":"480p","scriptList":{"synopsis":"故事","acts":[{"content":"出场"}]}}`, false},
		{"duplicate turn", `{"creationModel":"scriptlist","resolution":"480p","firstFrameImage":{"url":"https://example.com/a"},"scriptList":{"synopsis":"故事","acts":[{"turn":1,"content":"出场"},{"turn":1,"content":"离场"}]}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req happyOysterCreateRequest
			require.NoError(t, common.Unmarshal([]byte(tc.body), &req))
			if tc.valid {
				assert.NoError(t, req.validateDirecting())
			} else {
				assert.Error(t, req.validateDirecting())
			}
		})
	}
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"rewindToSec":0}`, true}, {`{"rewindToSec":6.5}`, true}, {`{}`, false}, {`{"rewindToSec":-1}`, false},
	} {
		var req happyOysterControlRequest
		require.NoError(t, common.Unmarshal([]byte(tc.body), &req))
		if tc.valid {
			assert.NoError(t, req.validate("/travels/rewind"))
		} else {
			assert.Error(t, req.validate("/travels/rewind"))
		}
	}
	script := happyOysterScript{Synopsis: strings.Repeat("ignored", 1000)}
	for i := range 45 {
		turn := i + 1
		script.Acts = append(script.Acts, happyOysterAct{Turn: &turn, Content: "场景"})
	}
	require.NoError(t, script.validate(true), "update-script ignores creation metadata")
	script.Acts[44].Turn = script.Acts[0].Turn
	assert.Error(t, script.validate(true))
}

func TestHappyOysterModelAndTemporaryScopeIsolation(t *testing.T) {
	for _, tc := range []struct {
		name, tokenModel, scope, path string
		allowed                       bool
	}{
		{"directing pause", constant.HappyOysterDirecting, "travel:pause", "/travels/pause", true},
		{"adventure cannot pause", constant.HappyOysterAdventure, "travel:pause", "/travels/pause", false},
		{"scope missing", constant.HappyOysterDirecting, "travel:status", "/travels/pause", false},
		{"main only", constant.HappyOysterDirecting, "world:build-status", "/worlds/detail", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := gin.New()
			engine.GET(constant.HappyOysterAPIPath(constant.HappyOysterDirecting)+tc.path, func(c *gin.Context) {
				c.Set("resolved_task_model", constant.HappyOysterDirecting)
				c.Set(middleware.ContextKeyHappyOysterClientToken, &model.HappyOysterClientToken{Model: tc.tokenModel, Scopes: tc.scope})
			}, middleware.HappyOysterModelAuth(), func(c *gin.Context) { c.Status(204) })
			out := httptest.NewRecorder()
			engine.ServeHTTP(out, httptest.NewRequest("GET", constant.HappyOysterAPIPath(constant.HappyOysterDirecting)+tc.path, nil))
			if tc.allowed {
				assert.Equal(t, 204, out.Code)
			} else {
				assert.Equal(t, 403, out.Code)
			}
		})
	}
	for _, allowed := range []bool{true, false} {
		out := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(out)
		c.Set("resolved_task_model", constant.HappyOysterDirecting)
		common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
		common.SetContextKey(c, constant.ContextKeyTokenModelLimit, map[string]bool{constant.HappyOysterAdventure: true, constant.HappyOysterDirecting: allowed})
		middleware.HappyOysterModelAuth()(c)
		assert.Equal(t, !allowed, c.IsAborted())
	}
}

// Optional DSNs must point at disposable databases. Only this test's own
// prefixed tables are created/dropped; no application tables are touched.
func TestHappyOysterDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open("file:happyoyster-matrix?mode=memory&cache=shared")
			case "mysql":
				dsn := os.Getenv("HAPPYOYSTER_TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("set HAPPYOYSTER_TEST_MYSQL_DSN for real MySQL verification")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("HAPPYOYSTER_TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("set HAPPYOYSTER_TEST_POSTGRES_DSN for real PostgreSQL verification")
				}
				driver = postgres.Open(dsn)
			}
			for _, version := range []string{"fresh", "pre_directing", "pre_adventure_15"} {
				t.Run(version, func(t *testing.T) {
					upgrade := version != "fresh"
					db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "ho_matrix_"}})
					require.NoError(t, err)
					sqlDB, err := db.DB()
					require.NoError(t, err)
					sqlDB.SetMaxOpenConns(1)
					if dialect == "sqlite" {
						var version string
						require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
						t.Logf("SQLite %s", version)
					}
					t.Cleanup(func() { assert.NoError(t, sqlDB.Close()) })
					tables := []any{&model.HappyOysterWorld{}, &model.HappyOysterTicket{}, &model.HappyOysterTravel{}, &model.HappyOysterClientToken{}, &model.HappyOysterInstruction{}}
					for _, table := range tables {
						require.False(t, db.Migrator().HasTable(table), "test database contains existing test tables; refusing to overwrite")
					}
					t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(tables...)) })
					if upgrade {
						// Reconstruct both deployed schemas. The latest one already
						// includes model-scoped unique indexes and Directing.
						added := map[string]bool{"Model": true, "Resolution": true, "HasReferenceImage": true, "CreationModel": true, "DurationKnown": true, "ErrorCode": true, "ErrorMessage": true, "LastPolledAt": true}
						if version == "pre_adventure_15" {
							added = map[string]bool{}
							require.NoError(t, db.AutoMigrate(&model.HappyOysterInstruction{}))
						}
						added["BillingDurationSeconds"] = true
						for _, table := range tables[:4] {
							typ := reflect.TypeOf(table).Elem()
							var fields []reflect.StructField
							for i := range typ.NumField() {
								f := typ.Field(i)
								if added[f.Name] && !(typ.Name() == "HappyOysterWorld" && f.Name == "CreationModel") {
									continue
								}
								if version == "pre_directing" {
									f.Tag = reflect.StructTag(strings.ReplaceAll(string(f.Tag), "_model_user", "_user"))
								}
								fields = append(fields, f)
							}
							legacy := reflect.New(reflect.StructOf(fields)).Interface()
							require.NoError(t, db.Table(db.NamingStrategy.TableName(typ.Name())).AutoMigrate(legacy))
						}
						worldTable := db.NamingStrategy.TableName("HappyOysterWorld")
						require.NoError(t, db.Table(worldTable).Create(map[string]any{"user_id": 7, "encrypted_world_id": "legacy-world", "channel_id": 9, "channel_account_hash": "account", "base_url": "https://workspace.example", "deleted": false, "creation_model": "simple"}).Error)
						require.NoError(t, db.Table(db.NamingStrategy.TableName("HappyOysterTravel")).Create(map[string]any{"user_id": 7, "encrypted_travel_id": "legacy-travel", "world_record_id": 1, "pre_consumed_quota": 12345, "billing_snapshot": "legacy-snapshot", "settlement_state": "pending"}).Error)
						require.NoError(t, db.Table(db.NamingStrategy.TableName("HappyOysterClientToken")).Create(map[string]any{"token_hash": "hash", "user_id": 7, "scopes": "travel:status"}).Error)
					}
					for range 2 {
						require.NoError(t, db.AutoMigrate(tables...))
						require.NoError(t, model.MigrateHappyOysterModels(db))
					}
					if upgrade {
						var world model.HappyOysterWorld
						require.NoError(t, db.First(&world, 1).Error)
						assert.Equal(t, constant.HappyOysterAdventure, world.Model)
						assert.Equal(t, "account", world.ChannelAccountHash)
						var travel model.HappyOysterTravel
						require.NoError(t, db.First(&travel, 1).Error)
						assert.Equal(t, constant.HappyOysterAdventure, travel.Model)
						assert.Nil(t, travel.BillingDurationSeconds)
						assert.Equal(t, 12345, travel.PreConsumedQuota)
						assert.Equal(t, "legacy-snapshot", travel.BillingSnapshot)
						var token model.HappyOysterClientToken
						require.NoError(t, db.First(&token, 1).Error)
						assert.Equal(t, constant.HappyOysterAdventure, token.Model)
						assert.Equal(t, "travel:status", token.Scopes)
					}
					previousDB, previousType := model.DB, common.MainDatabaseType()
					model.DB = db
					common.SetMainDatabaseType(common.DatabaseType(dialect))
					t.Cleanup(func() {
						model.DB = previousDB
						common.SetMainDatabaseType(previousType)
					})
					ticket := model.HappyOysterTicket{UserId: 8, TicketHash: "entry-hash", State: model.HappyOysterTicketIssued, ExpiresAt: time.Now().Unix() + 300}
					require.NoError(t, db.Create(&ticket).Error)
					expired := model.HappyOysterTicket{UserId: 8, TicketHash: "expired-hash", State: model.HappyOysterTicketIssued, ExpiresAt: time.Now().Unix() - 1}
					require.NoError(t, db.Create(&expired).Error)
					_, err = model.GetHappyOysterTicket(8, expired.TicketHash)
					assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
					_, err = model.ClaimHappyOysterTicket(8, ticket.TicketHash)
					require.NoError(t, err)
					_, err = model.ClaimHappyOysterTicket(8, ticket.TicketHash)
					assert.ErrorIs(t, err, model.ErrHappyOysterTicketUsed)
					for _, name := range constant.HappyOysterModels() {
						world := model.HappyOysterWorld{UserId: 8, Model: name, EncryptedWorldId: "same-opaque-id"}
						require.NoError(t, db.Create(&world).Error)
						duplicate := model.HappyOysterWorld{UserId: 8, Model: name, EncryptedWorldId: "same-opaque-id"}
						assert.Error(t, db.Create(&duplicate).Error, "duplicates within a model must still be rejected")
						travel := model.HappyOysterTravel{UserId: 8, Model: name, EncryptedTravelId: "same-opaque-id", WorldRecordId: world.Id}
						travel.SettlementState = model.HappyOysterSettlementPending
						require.NoError(t, db.Create(&travel).Error)
						if name == constant.HappyOysterAdventure15 {
							claimed, err := model.ClaimHappyOysterSettlement(travel.Id)
							require.NoError(t, err)
							require.True(t, claimed)
							travel.DurationSeconds, travel.DurationKnown = 10, true
							require.NoError(t, model.FinishHappyOysterSettlement(&travel, 0, 0, "completed"))
						}
						var stored model.HappyOysterTravel
						require.NoError(t, db.First(&stored, travel.Id).Error)
						assert.Equal(t, travel.DurationSeconds, stored.DurationSeconds)
						if name == constant.HappyOysterAdventure15 {
							require.NotNil(t, stored.BillingDurationSeconds)
							assert.Zero(t, *stored.BillingDurationSeconds)
							assert.Equal(t, model.HappyOysterSettlementDone, stored.SettlementState)
						} else {
							assert.Nil(t, stored.BillingDurationSeconds)
						}
						travel.Id = 0
						assert.Error(t, db.Create(&travel).Error)
					}
					requestKey := fmt.Sprintf("%x", sha256.Sum256([]byte("retry-key")))
					instruction := model.HappyOysterInstruction{TravelId: 1, ClientRequestId: "retry-key", RequestKey: requestKey, State: "pending"}
					require.NoError(t, db.Create(&instruction).Error)
					assert.Error(t, db.Create(&model.HappyOysterInstruction{TravelId: 1, ClientRequestId: "retry-key", RequestKey: requestKey}).Error)
					caseDistinctKey := fmt.Sprintf("%x", sha256.Sum256([]byte("RETRY-KEY")))
					require.NoError(t, db.Create(&model.HappyOysterInstruction{TravelId: 1, ClientRequestId: "RETRY-KEY", RequestKey: caseDistinctKey}).Error, "protocol IDs are case sensitive on every database")
				})
			}
		})
	}
}

func TestHappyOysterWebPDimensions(t *testing.T) {
	data := make([]byte, 30)
	copy(data[:4], "RIFF")
	copy(data[8:12], "WEBP")
	copy(data[12:16], "VP8X")
	data[24], data[27] = 159, 99
	width, height := happyOysterWebPDimensions(data)
	assert.Equal(t, 160, width)
	assert.Equal(t, 100, height)
}

const beijingHost = "https://ws-test.cn-beijing.maas.aliyuncs.com"

func TestHappyOysterBeijingChannel(t *testing.T) {
	for _, tc := range []struct {
		host, models string
		valid        bool
	}{
		{beijingHost + "/", constant.HappyOysterAdventure, true},
		{beijingHost, constant.HappyOysterAdventure15, true},
		{"", constant.HappyOysterAdventure, false},
		{"https://cn-beijing.maas.aliyuncs.com", constant.HappyOysterAdventure, false},
		{"http://ws-test.cn-beijing.maas.aliyuncs.com", constant.HappyOysterAdventure, false},
		{beijingHost + happyoyster.APIPath, constant.HappyOysterAdventure, false},
		{beijingHost + "?region=international", constant.HappyOysterAdventure, false},
		{beijingHost + ".example.com", constant.HappyOysterAdventure, false},
		{beijingHost, constant.HappyOysterAdventure + "," + constant.HappyOysterDirecting, true},
		{"https://ws-test.ap-southeast-1.maas.aliyuncs.com", constant.HappyOysterDirecting, true},
		{"https://ws-test.us-east-1.maas.aliyuncs.com", constant.HappyOysterDirecting, true},
	} {
		t.Run(tc.host+tc.models, func(t *testing.T) {
			channel := model.Channel{Type: constant.ChannelTypeHappyOyster, BaseURL: &tc.host, Key: "test-only", Models: tc.models}
			err := validateChannel(&channel, true)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestHappyOysterPriceScope(t *testing.T) {
	for _, tc := range []struct {
		configured string
		baseURL    string
		want       string
		wantError  bool
	}{
		{baseURL: "https://workspace.ap-southeast-1.maas.aliyuncs.com", want: "international"},
		{baseURL: "https://workspace.cn-beijing.maas.aliyuncs.com", want: "global"},
		{baseURL: "https://workspace.us-east-1.maas.aliyuncs.com", want: "global"},
		{configured: " International ", baseURL: "https://proxy.example.com", want: "international"},
		{configured: "GLOBAL", baseURL: "https://proxy.example.com", want: "global"},
		{configured: "cn-beijing", baseURL: "https://proxy.example.com", want: "global"},
		{configured: "cn-beijing", baseURL: "http://proxy.example.com", wantError: true},
		{configured: "cn-beijing", baseURL: "https://workspace.us-east-1.maas.aliyuncs.com", wantError: true},
		{baseURL: "https://proxy.example.com", wantError: true},
		{configured: "unknown", wantError: true},
	} {
		t.Run(tc.configured+tc.baseURL, func(t *testing.T) {
			got, err := resolveHappyOysterWorkspace(tc.configured, tc.baseURL)
			if tc.wantError {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.priceScope)
		})
	}
}

func TestHappyOysterTemporaryAPIKeyEndpointAllowlist(t *testing.T) {
	assert.Empty(t, constant.HappyOysterClientScope(constant.HappyOysterAdventure, "/travels/instruct"))
	assert.Equal(t, "travel:instruct", constant.HappyOysterClientScope(constant.HappyOysterAdventure15, "/travels/instruct"))
	assert.Empty(t, constant.HappyOysterClientScope(constant.HappyOysterAdventure15, "/travels/pause"))
	for _, path := range []string{"/worlds/build-status", "/travels/enter-travel", "/travels/status", "/travels/end"} {
		assert.NotEmpty(t, constant.HappyOysterClientScope(constant.HappyOysterAdventure, path), path)
	}
	for _, path := range []string{"/worlds", "/worlds/get-travel-credential", "/worlds/detail", "/worlds/delete", "/travels", "/travels/artifacts"} {
		assert.Empty(t, constant.HappyOysterClientScope(constant.HappyOysterAdventure, path), path)
	}
}

func TestHappyOysterCreateWorldValidationUsesOfficialEnvelope(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, happyoyster.APIPath+"/worlds", strings.NewReader(`{}`))
	c.Request.Header.Set("Content-Type", "application/json")

	HappyOysterCreateWorld(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Code int `json:"code"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, 400000, response.Code)
}

func TestHappyOysterOfficialResponseEnvelope(t *testing.T) {
	payload, response, requestId, err := decodeHappyOysterResponse([]byte(`{"code":0,"message":null,"data":{"encryptedWorldId":"enc_test","status":"generating","firstFrame":null}}`))
	require.NoError(t, err)
	assert.Empty(t, requestId)
	assert.JSONEq(t, `{"code":0,"message":null,"data":{"encryptedWorldId":"enc_test","status":"generating","firstFrame":null}}`, string(payload))
	assert.True(t, response.successful())

	var world happyOysterWorldData
	require.NoError(t, common.Unmarshal(response.Data, &world))
	assert.Equal(t, "enc_test", world.EncryptedWorldId)
	assert.Equal(t, "generating", world.Status)
}

func TestHappyOysterDashScopeResponseEnvelope(t *testing.T) {
	payload, response, requestId, err := decodeHappyOysterResponse([]byte(`{"output":{"encryptedWorldId":"enc_wrapped","status":"generating","firstFrame":null},"request_id":"req_test"}`))
	require.NoError(t, err)
	assert.Equal(t, "req_test", requestId)
	assert.True(t, response.successful())
	assert.JSONEq(t, `{"code":0,"message":null,"data":{"encryptedWorldId":"enc_wrapped","status":"generating","firstFrame":null}}`, string(payload))

	var world happyOysterWorldData
	require.NoError(t, common.Unmarshal(response.Data, &world))
	assert.Equal(t, "enc_wrapped", world.EncryptedWorldId)
}

func TestHappyOysterDashScopeNestedOfficialEnvelope(t *testing.T) {
	payload, response, requestId, err := decodeHappyOysterResponse([]byte(`{"output":{"code":0,"message":null,"data":{"encryptedWorldId":"enc_nested","status":"ready"}},"request_id":"req_nested"}`))
	require.NoError(t, err)
	assert.Equal(t, "req_nested", requestId)
	assert.True(t, response.successful())
	assert.JSONEq(t, `{"code":0,"message":null,"data":{"encryptedWorldId":"enc_nested","status":"ready"}}`, string(payload))
}

func TestHappyOysterTravelResponsePreservesOptionalDuration(t *testing.T) {
	_, response, _, err := decodeHappyOysterResponse([]byte(`{"output":{"encryptedTravelId":"trvl_test","encryptedWorldId":"enc_test","status":"completed","durationSec":null,"maxExperienceTimeSec":90},"request_id":"req_travel"}`))
	require.NoError(t, err)

	var travel happyOysterTravelData
	require.NoError(t, common.Unmarshal(response.Data, &travel))
	assert.Nil(t, travel.DurationSec)
	require.NotNil(t, travel.MaxExperienceTimeSec)
	assert.Equal(t, 90, *travel.MaxExperienceTimeSec)
}

func TestHappyOysterTravelRoutingAcceptsOpaqueEncryptedID(t *testing.T) {
	worldId := "zAFXAwF7DMjt_C7Axt4L66bH-plkNAhYQwYYAN0YyOMaq9tS39yZ8Z0EybgApjCt"
	travel := happyOysterTravelData{
		EncryptedTravelId: "fM8u4vA9_wQZc6pL1xY2nR7sK3tB5dE0",
		EncryptedWorldId:  worldId,
	}

	assert.True(t, travel.validForWorld(worldId))
	travel.EncryptedWorldId = "another-world"
	assert.False(t, travel.validForWorld(worldId))
	travel.EncryptedWorldId = worldId
	travel.EncryptedTravelId = ""
	assert.False(t, travel.validForWorld(worldId))
}

func TestHappyOysterLogRetainsCompleteWorldPayloads(t *testing.T) {
	previousConsume, previousExport := common.LogConsumeEnabled, common.DataExportEnabled
	common.LogConsumeEnabled, common.DataExportEnabled = true, false
	t.Cleanup(func() { common.LogConsumeEnabled, common.DataExportEnabled = previousConsume, previousExport })
	db, err := gorm.Open(sqlite.Open("file:happyoyster-log-payloads?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.User{}, &model.Channel{}))
	previousDB, previousLogDB := model.DB, model.LOG_DB
	model.DB, model.LOG_DB = db, db
	previousRedisEnabled := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled = previousRedisEnabled
	})

	requestBody := `{"async":true,"prompt":"完整提示词","firstFrameImage":{"base64":"iVBORw0KGgoAAAANSUhEUg=="}}`
	responseBody := `{"code":0,"message":null,"data":{"encryptedWorldId":"opaque-world-id","status":"generating","firstFrame":null}}`
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, happyoyster.APIPath+"/worlds", strings.NewReader(requestBody))

	info := &relaycommon.RelayInfo{UserId: 7, TokenId: 11, UsingGroup: "default", ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 9}}
	for _, enabled := range []bool{true, false} {
		testutil.SetLogOption(t, common.SaveRequestResponse, enabled)
		happyOysterLog(c, info, 123, "HappyOyster world creation", "opaque-world-id", "", happyOysterLogPayload{Request: requestBody, Response: responseBody})

		var log model.Log
		require.NoError(t, db.Where("model_name = ?", constant.HappyOysterAdventure).Last(&log).Error)
		assert.Equal(t, 123, log.Quota)
		if enabled {
			assert.Equal(t, requestBody, log.Request)
			assert.Equal(t, responseBody, log.Response)
		} else {
			assert.Empty(t, log.Request)
			assert.Empty(t, log.Response)
		}
	}
}

func TestHappyOysterListValidationUsesOfficialBusinessEnvelope(t *testing.T) {
	for _, path := range []string{
		happyoyster.APIPath + "/worlds?mode=2",
		happyoyster.APIPath + "/travels?pageSize=invalid",
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, path, nil)

		happyOysterList(c, strings.Contains(path, "/worlds"))

		assert.Equal(t, http.StatusOK, recorder.Code)
		var response struct {
			Code int `json:"code"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
		assert.Equal(t, 400000, response.Code)
	}
}

func TestHappyOysterEnterTravelValidationUsesOfficialBusinessEnvelope(t *testing.T) {
	for _, body := range []string{
		`{"ticket":"tk_test","maxExperienceTimeSec":30}`,
		`{"ticket":"tk_test","maxExperienceTimeSec":"60"}`,
		`{"maxExperienceTimeSec":60}`,
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, happyoyster.APIPath+"/travels/enter-travel", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		HappyOysterEnterTravel(c)

		assert.Equal(t, http.StatusOK, recorder.Code)
		var response struct {
			Code int `json:"code"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
		assert.Equal(t, 400000, response.Code)
	}
}

func TestHappyOysterDeleteWorldIsIdempotent(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:happyoyster-delete-idempotent?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.HappyOysterWorld{}))
	originalDB := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = originalDB })

	world := model.HappyOysterWorld{UserId: 7, EncryptedWorldId: "enc_deleted", Deleted: true}
	require.NoError(t, db.Create(&world).Error)

	recorder := httptest.NewRecorder()
	engine := gin.New()
	engine.POST(happyoyster.APIPath+"/worlds/delete", func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyUserId, 7)
		HappyOysterWorldOperation(c)
	})
	request := httptest.NewRequest(http.MethodPost, happyoyster.APIPath+"/worlds/delete", strings.NewReader(`{"encryptedWorldId":"enc_deleted"}`))
	request.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.JSONEq(t, `{"code":0,"message":null,"data":{"encryptedWorldId":"enc_deleted","deleted":false}}`, recorder.Body.String())
}

func TestHappyOysterEnvelopeDoesNotTreatMissingCodeAsSuccess(t *testing.T) {
	var response happyOysterEnvelope
	require.NoError(t, common.Unmarshal([]byte(`{"data":{"encryptedWorldId":"enc_test"}}`), &response))
	assert.False(t, response.successful())
}

func happyOysterLifecycleDB(t *testing.T) (*gorm.DB, model.User, model.Token) {
	t.Helper()
	t.Setenv("QUOTA_DATA_SPOOL_DIR", t.TempDir())
	testutil.SetLogOption(t, common.SaveRequestResponse, true)
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&model.HappyOysterWorld{}, &model.HappyOysterTravel{}, &model.HappyOysterTicket{}, &model.HappyOysterClientToken{}, &model.HappyOysterInstruction{}, &model.User{}, &model.Token{}, &model.Channel{}, &model.Log{}, &model.SettlementConfig{}, &model.QuotaDataEventRecord{}))
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedis, previousBatch := common.RedisEnabled, common.BatchUpdateEnabled
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	model.DB, model.LOG_DB = db, db
	common.RedisEnabled, common.BatchUpdateEnabled = false, false
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled, common.BatchUpdateEnabled = previousRedis, previousBatch
		common.SetDatabaseTypes(previousMain, previousLog)
	})
	user := model.User{Username: "ho-test", Quota: 10_000_000, Group: "default"}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "ho-client-test", RemainQuota: 10_000_000, Status: common.TokenStatusEnabled}
	require.NoError(t, db.Create(&token).Error)
	return db, user, token
}

type happyOysterTransport func(*http.Request) (*http.Response, error)

func (f happyOysterTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestHappyOysterBeijingWorkspaceTransport(t *testing.T) {
	client, err := service.GetHttpClientWithProxySettings("", dto.ChannelSettings{})
	require.NoError(t, err)
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	calls := 0
	client.Transport = happyOysterTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, beijingHost, "https://"+r.URL.Host)
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     http.Header{"Location": {"https://ws-test.us-east-1.maas.aliyuncs.com/api/v1/tokens"}},
			Body:       http.NoBody,
		}, nil
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tokens", nil)
	_, _, err = happyoyster.GenerateTemporaryAPIKey(req, beijingHost, "test-only", "", dto.ChannelSettings{TLSInsecureSkipVerify: true}, 60)
	require.Error(t, err)
	assert.Zero(t, calls)
	status, _, err := happyoyster.GenerateTemporaryAPIKey(req, beijingHost, "test-only", "", dto.ChannelSettings{}, 60)
	require.NoError(t, err)
	assert.Equal(t, http.StatusTemporaryRedirect, status)
	assert.Equal(t, 1, calls)
}

func TestHappyOysterBeijingAllowsDirectingOnPartialUpdate(t *testing.T) {
	setupTaskPluginBindChannelTest(t)
	require.NoError(t, model.DB.AutoMigrate(&model.SystemTask{}))
	for _, tc := range []struct {
		host, modelName, field, value string
	}{
		{beijingHost, constant.HappyOysterAdventure, "models", constant.HappyOysterDirecting},
		{"https://ws-test.us-east-1.maas.aliyuncs.com", constant.HappyOysterDirecting, "base_url", beijingHost},
	} {
		t.Run(tc.field, func(t *testing.T) {
			channel := model.Channel{Type: constant.ChannelTypeHappyOyster, BaseURL: &tc.host, Key: "test-only", Models: tc.modelName, Group: "default"}
			require.NoError(t, channel.Insert())
			body, err := common.Marshal(gin.H{"id": channel.Id, tc.field: tc.value})
			require.NoError(t, err)
			out := putUpdateChannel(t, 1, common.RoleRootUser, string(body))
			require.Contains(t, out.Body.String(), `"success":true`)
			var stored model.Channel
			require.NoError(t, model.DB.First(&stored, channel.Id).Error)
			assert.Equal(t, constant.HappyOysterDirecting, stored.Models)
			assert.Equal(t, beijingHost, stored.GetBaseURL())
		})
	}
}

func happyOysterAdventureEngine(t *testing.T, channel *model.Channel, user model.User, token model.Token, name string) *gin.Engine {
	t.Helper()
	prefix := constant.HappyOysterAPIPath(name)
	engine := gin.New()
	engine.Use(middleware.HappyOysterClientTokenAuth(), func(c *gin.Context) {
		c.Set("resolved_task_model", name)
		common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
		common.SetContextKey(c, constant.ContextKeyTokenId, token.Id)
		common.SetContextKey(c, constant.ContextKeyTokenKey, token.Key)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: "wallet_only"})
		require.NoError(t, middlewareSetupHappyOysterContext(c, channel, channel.Key, 0, channel.GetBaseURL()))
	}, middleware.HappyOysterModelAuth())
	engine.POST("/api/v1/tokens", HappyOysterIssueTemporaryAPIKey)
	engine.POST(prefix+"/worlds", HappyOysterCreateWorld)
	engine.POST(prefix+"/worlds/get-travel-credential", HappyOysterWorldOperation)
	engine.POST(prefix+"/travels/enter-travel", HappyOysterEnterTravel)
	engine.GET(prefix+"/worlds", HappyOysterListWorlds)
	engine.GET(prefix+"/travels", HappyOysterListTravels)
	engine.GET(prefix+"/travels/artifacts", HappyOysterTravelOperation)
	engine.GET(prefix+"/travels/status", HappyOysterTravelOperation)
	engine.POST(prefix+"/travels/end", HappyOysterTravelOperation)
	if name == constant.HappyOysterAdventure15 {
		engine.POST(prefix+"/travels/instruct", HappyOysterTravelOperation)
	}
	return engine
}

func TestHappyOysterAdventure15Lifecycle(t *testing.T) {
	db, user, token := happyOysterLifecycleDB(t)
	baseURL := beijingHost
	const name = constant.HappyOysterAdventure15
	prefix := constant.HappyOysterAPIPath(name)
	channel := model.Channel{Type: constant.ChannelTypeHappyOyster, Status: common.ChannelStatusEnabled, Name: "Beijing", Key: "upstream-test", BaseURL: &baseURL, Models: name}
	require.NoError(t, db.Create(&channel).Error)
	client, err := service.GetHttpClientWithProxySettings("", channel.GetSetting())
	require.NoError(t, err)
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	const create = `{"model":"happyoyster-1.5-adventure","async":false,"resolution":"720P","perspective":"first_person","prompt":"山谷","firstFrameImage":{"url":"https://example.org/frame.jpg"}}`
	const instruct = `{"encryptedTravelId":"trip","content":"天边出现极光","clientRequestId":"sky-01"}`
	artifactSeconds := "null"
	instructions := 0
	client.Transport = happyOysterTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, beijingHost, "https://"+r.URL.Host)
		key := "Bearer upstream-test"
		var body string
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET " + prefix + "/worlds?page=1&pageSize=1":
			body = `{"code":0,"data":{"items":[]}}`
		case "POST " + prefix + "/worlds":
			data, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			assert.JSONEq(t, create, string(data))
			body = `{"output":{"code":0,"data":{"encryptedWorldId":"world15","status":"ready","model":"happyoyster-1.5-adventure"}}}`
		case "POST " + prefix + "/worlds/get-travel-credential":
			body = `{"code":0,"data":{"encryptedWorldId":"world15","ticket":"tk_15","expiresIn":1800}}`
		case "POST /api/v1/tokens?expire_in_seconds=60":
			body = fmt.Sprintf(`{"token":"st-adventure15","expires_at":%d}`, time.Now().Unix()+60)
		case "POST " + prefix + "/travels/enter-travel":
			key = "Bearer st-adventure15"
			data, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			assert.JSONEq(t, `{"ticket":"tk_15","maxExperienceTimeSec":125}`, string(data))
			body = `{"code":0,"data":{"encryptedWorldId":"world15","encryptedTravelId":"trip","maxExperienceTimeSec":125,"version":"wanderV3","resolution":"720p","model":"happyoyster-1.5-adventure","rtcConfig":{"token":"rtc-private"}}}`
		case "POST " + prefix + "/travels/instruct":
			key = "Bearer st-adventure15"
			data, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			assert.JSONEq(t, instruct, string(data))
			instructions++
			body = `{"output":{"code":0,"data":{"accepted":true,"encryptedTravelId":"trip"}}}`
		case "POST " + prefix + "/travels/end", "GET " + prefix + "/travels/status?encryptedTravelId=trip":
			body = `{"code":0,"data":{"encryptedTravelId":"trip","status":"completed","durationSec":100,"userInstructions":[{"content":"天边出现极光"}]}}`
		case "GET " + prefix + "/travels/artifacts?encryptedTravelId=trip":
			body = fmt.Sprintf(`{"code":0,"data":{"encryptedTravelId":"trip","resolution":"720p","video":{"original":{"durationSec":100,"billingDurationSec":%s},"withWatermark":{"billingDurationSec":90}}}}`, artifactSeconds)
		default:
			t.Fatalf("unexpected request %s", r.URL)
		}
		assert.Equal(t, key, r.Header.Get("Authorization"))
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	require.NoError(t, testChannel(t.Context(), &channel, user.Id, name, "", false).localErr)
	engine := happyOysterAdventureEngine(t, &channel, user, token, name)
	const temp = "st-adventure15"
	call := func(path, body, key string) string {
		method := http.MethodPost
		if body == "" && !strings.HasPrefix(path, "/api/v1/tokens") {
			method = http.MethodGet
		}
		if !strings.HasPrefix(path, "/api/") {
			path = prefix + path
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		engine.ServeHTTP(out, req)
		require.Equal(t, 200, out.Code, out.Body.String())
		return out.Body.String()
	}
	for _, bad := range []string{strings.Replace(create, name, constant.HappyOysterAdventure, 1), strings.Replace(create, "720P", "1080p", 1), strings.Replace(create, "720P", "", 1)} {
		assert.Contains(t, call("/worlds", bad, token.Key), `"code":400000`)
	}
	require.Contains(t, call("/worlds", create, token.Key), "world15")
	assert.Contains(t, call("/worlds?model="+name, "", token.Key), `"resolution":"720p"`)
	assert.Contains(t, call("/travels?model="+constant.HappyOysterAdventure, "", token.Key), `"code":400000`)
	_, err = model.GetHappyOysterWorld(user.Id, "world15", constant.HappyOysterAdventure)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.Contains(t, call("/worlds/get-travel-credential", `{"encryptedWorldId":"world15"}`, token.Key), "tk_15")
	require.Contains(t, call("/api/v1/tokens?model="+name, "", token.Key), temp)
	for _, target := range []struct{ model, path string }{
		{constant.HappyOysterAdventure, "/travels/status"},
		{name, "/travels/artifacts"},
	} {
		other := happyOysterAdventureEngine(t, &channel, user, token, target.model)
		req := httptest.NewRequest(http.MethodGet, constant.HappyOysterAPIPath(target.model)+target.path+"?encryptedTravelId=trip", nil)
		req.Header.Set("Authorization", "Bearer "+temp)
		out := httptest.NewRecorder()
		other.ServeHTTP(out, req)
		assert.Equal(t, http.StatusForbidden, out.Code)
		assert.Contains(t, out.Body.String(), `"code":403003`)
	}
	for _, tc := range []struct{ seconds, code string }{
		{`"60"`, "400003"}, {"90.5", "400003"}, {"null", "400003"}, {"false", "400003"},
		{"59", "400004"}, {"601", "400004"}, {"99999999999999999999", "400004"},
	} {
		assert.Contains(t, call("/travels/enter-travel", `{"ticket":"tk_15","maxExperienceTimeSec":`+tc.seconds+`}`, temp), `"code":`+tc.code)
	}
	assert.Contains(t, call("/travels/enter-travel", `{"ticket":"tk_invalid"}`, temp), `"code":401010`)
	const enter = `{"ticket":"tk_15","model":"ignored","resolution":"480p","maxExperienceTimeSec":125}`
	require.Contains(t, call("/travels/enter-travel", enter, temp), "wanderV3")
	assert.Contains(t, call("/travels/enter-travel", enter, temp), `"code":401011`)
	travel, err := model.GetHappyOysterTravel(user.Id, "trip", name)
	require.NoError(t, err)
	assert.Equal(t, 2_650_000, travel.PreConsumedQuota)
	assert.Equal(t, "720p", travel.Resolution)
	for _, invalid := range []string{"  ", strings.Repeat("云", 2001)} {
		assert.Contains(t, call("/travels/instruct", strings.Replace(instruct, "天边出现极光", invalid, 1), temp), `"code":400000`)
	}
	for range 2 {
		assert.Contains(t, call("/travels/instruct", instruct, temp), `"accepted":true`)
	}
	assert.Equal(t, 2, instructions, "the provider deduplicates Adventure instructions")
	assert.Contains(t, call("/travels/status?encryptedTravelId=trip&encryptedTravelId=other", "", token.Key), `"code":400000`)
	assert.Contains(t, call("/travels/instruct", strings.Replace(instruct, "trip", "other", 1), temp), `"code":404000`)
	assert.Contains(t, call("/travels/status?encryptedTravelId=trip", "", token.Key), "userInstructions")
	assert.Contains(t, call("/travels/instruct", instruct, temp), `"code":409000`)
	assert.Contains(t, call("/travels/end", `{"encryptedTravelId":"trip"}`, token.Key), "completed")
	assert.Contains(t, call("/travels/artifacts?encryptedTravelId=trip", "", token.Key), `"billingDurationSec":null`)
	assert.Equal(t, 1, RunHappyOysterPollingOnce(t.Context()))
	require.NoError(t, db.First(travel, travel.Id).Error)
	assert.Equal(t, model.HappyOysterSettlementPending, travel.SettlementState)
	assert.Nil(t, travel.BillingDurationSeconds)
	assert.Contains(t, call("/travels", "", token.Key), `"billingDurationSec":null`)
	settleHappyOysterArtifacts(t.Context(), travel, []byte(`{"resolution":"480p","video":{"original":{"billingDurationSec":4}}}`))
	for _, invalid := range []string{"-1", "126"} {
		artifactSeconds = invalid
		call("/travels/artifacts?encryptedTravelId=trip", "", token.Key)
		require.NoError(t, db.First(travel, travel.Id).Error)
		assert.Equal(t, model.HappyOysterSettlementPending, travel.SettlementState)
	}
	artifactSeconds = "90"
	assert.Equal(t, 1, RunHappyOysterPollingOnce(t.Context()))
	assert.Equal(t, 0, RunHappyOysterPollingOnce(t.Context()))
	assert.Contains(t, call("/travels/artifacts?encryptedTravelId=trip", "", token.Key), `"billingDurationSec":90`)
	list := call("/travels", "", token.Key)
	assert.Contains(t, list, `"billingDurationSec":90`)
	assert.Contains(t, list, `"durationSec":100`)
	assert.Contains(t, list, name)
	require.NoError(t, db.First(travel, travel.Id).Error)
	assert.Equal(t, 1_908_000, travel.ActualQuota)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, 10_000_000-3534-1_908_000, user.Quota)
	assert.Equal(t, user.Quota, token.RemainQuota)
	var logs []model.Log
	require.NoError(t, db.Find(&logs).Error)
	for _, log := range logs {
		for _, secret := range []string{temp, "rtc-private", "tk_15", channel.Key} {
			assert.NotContains(t, log.Request+log.Response+log.Other, secret)
		}
	}
}

func TestHappyOysterAdventure15ZeroCharge(t *testing.T) {
	for _, status := range []string{"completed", "failed"} {
		t.Run(status, func(t *testing.T) {
			db, user, token := happyOysterLifecycleDB(t)
			const name = constant.HappyOysterAdventure15
			baseURL := beijingHost
			channel := model.Channel{Type: constant.ChannelTypeHappyOyster, Status: common.ChannelStatusEnabled, Name: "Beijing", Key: "test", BaseURL: &baseURL, Models: name}
			require.NoError(t, db.Create(&channel).Error)
			world := model.HappyOysterWorld{UserId: user.Id, Model: name, EncryptedWorldId: "world", ChannelId: channel.Id, BaseURL: baseURL, ChannelAccountHash: happyOysterAccountHash(baseURL, channel.Key)}
			require.NoError(t, db.Create(&world).Error)
			ticket := model.HappyOysterTicket{UserId: user.Id, WorldId: world.Id, TicketHash: fmt.Sprintf("%x", sha256.Sum256([]byte("tk_once"))), State: model.HappyOysterTicketIssued, ExpiresAt: time.Now().Unix() + 300}
			require.NoError(t, db.Create(&ticket).Error)
			client, err := service.GetHttpClientWithProxySettings("", channel.GetSetting())
			require.NoError(t, err)
			original := client.Transport
			t.Cleanup(func() { client.Transport = original })
			client.Transport = happyOysterTransport(func(r *http.Request) (*http.Response, error) {
				assert.Equal(t, constant.HappyOysterAPIPath(name)+"/travels/enter-travel", r.URL.Path)
				body := `{"code":0,"data":{"encryptedTravelId":"zero","resolution":"480p"}}`
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			engine := happyOysterAdventureEngine(t, &channel, user, token, name)
			out := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, constant.HappyOysterAPIPath(name)+"/travels/enter-travel", strings.NewReader(`{"ticket":"tk_once"}`))
			req.Header.Set("Content-Type", "application/json")
			engine.ServeHTTP(out, req)
			require.Contains(t, out.Body.String(), `"encryptedTravelId":"zero"`)
			travel, err := model.GetHappyOysterTravel(user.Id, "zero", name)
			require.NoError(t, err)
			assert.Equal(t, "480p", travel.Resolution)
			assert.Equal(t, 60, travel.MaxExperienceSeconds)
			assert.Equal(t, 848010, travel.PreConsumedQuota)
			if status == "completed" {
				settleHappyOysterArtifacts(t.Context(), travel, []byte(`{"video":{"original":{"durationSec":7,"billingDurationSec":0}}}`))
			} else {
				seconds := 7
				applyHappyOysterTravelStatus(t.Context(), travel, happyOysterTravelData{Status: "failed", DurationSec: &seconds})
			}
			require.NoError(t, db.First(travel, travel.Id).Error)
			assert.Equal(t, model.HappyOysterSettlementDone, travel.SettlementState)
			assert.Equal(t, status, travel.Status)
			assert.Zero(t, travel.ActualQuota)
			if status == "completed" {
				require.NotNil(t, travel.BillingDurationSeconds)
				assert.Zero(t, *travel.BillingDurationSeconds)
				assert.Equal(t, 7, travel.DurationSeconds)
			} else {
				assert.Nil(t, travel.BillingDurationSeconds)
			}
			require.NoError(t, db.First(&user, user.Id).Error)
			require.NoError(t, db.First(&token, token.Id).Error)
			assert.Equal(t, 10_000_000, user.Quota)
			assert.Equal(t, user.Quota, token.RemainQuota)
		})
	}
}

func TestHappyOysterBeijingAdventureLifecycle(t *testing.T) {
	db, user, token := happyOysterLifecycleDB(t)
	baseURL := beijingHost + "/"
	channel := model.Channel{Type: constant.ChannelTypeHappyOyster, Status: common.ChannelStatusEnabled, Name: "Beijing", Key: "upstream-test", BaseURL: &baseURL, Models: constant.HappyOysterAdventure}
	require.NoError(t, db.Create(&channel).Error)
	client, err := service.GetHttpClientWithProxySettings("", channel.GetSetting())
	require.NoError(t, err)
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	calls := 0
	list := `{"output":{"items":[],"pagination":{"total":0}}}`
	const create = `{"mode":1,"async":false,"perspective":"first_person","prompt":"雪山","firstFrameImage":{"url":"https://example.org/frame.png"}}`
	client.Transport = happyOysterTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "https", r.URL.Scheme)
		assert.Equal(t, "ws-test.cn-beijing.maas.aliyuncs.com", r.URL.Host)
		calls++
		key := "Bearer upstream-test"
		var body string
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET " + happyoyster.APIPath + "/worlds?page=1&pageSize=1":
			body = list
		case "POST " + happyoyster.APIPath + "/worlds":
			data, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			assert.JSONEq(t, create, string(data))
			body = `{"output":{"encryptedWorldId":"beijing-world","status":"ready"},"request_id":"bj-1"}`
		case "POST " + happyoyster.APIPath + "/worlds/get-travel-credential":
			body = `{"code":0,"data":{"encryptedWorldId":"beijing-world","ticket":"tk_bj","expiresIn":1800}}`
		case "POST /api/v1/tokens?expire_in_seconds=60":
			body = fmt.Sprintf(`{"token":"st-bj","expires_at":%d}`, time.Now().Unix()+60)
		case "POST " + happyoyster.APIPath + "/travels/enter-travel":
			key = "Bearer st-bj"
			body = `{"code":0,"data":{"encryptedWorldId":"beijing-world","encryptedTravelId":"bj-travel","maxExperienceTimeSec":90,"version":"wanderV2","rtcConfig":{"token":"rtc-private"}}}`
		case "GET " + happyoyster.APIPath + "/travels/status?encryptedTravelId=bj-travel":
			body = `{"code":0,"data":{"encryptedTravelId":"bj-travel","status":"completed"}}`
		case "GET " + happyoyster.APIPath + "/travels/artifacts?encryptedTravelId=bj-travel":
			body = `{"code":0,"data":{"encryptedTravelId":"bj-travel","video":{"original":{"durationSec":10},"withWatermark":{"durationSec":10}}}}`
		default:
			t.Fatalf("unexpected HappyOyster request %s", r.URL)
		}
		assert.Equal(t, key, r.Header.Get("Authorization"))
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	result := testChannel(t.Context(), &channel, user.Id, "", "", false)
	require.NoError(t, result.localErr)
	require.Equal(t, 1, calls)
	list = `{"code":403003,"message":"private upstream details","data":null}`
	result = testChannel(t.Context(), &channel, user.Id, "", "", false)
	require.Error(t, result.localErr)
	assert.NotContains(t, result.localErr.Error(), "private upstream details")
	assert.NotNil(t, result.newAPIError)
	assert.Error(t, testChannel(t.Context(), &channel, user.Id, constant.HappyOysterDirecting, "", false).localErr)
	assert.Equal(t, 2, calls)

	engine := happyOysterAdventureEngine(t, &channel, user, token, constant.HappyOysterAdventure)
	post := func(path, body, key string) *httptest.ResponseRecorder {
		out := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(out, req)
		return out
	}
	invalid := post(happyoyster.APIPath+"/worlds", strings.Replace(create, `"mode":1`, `"mode":2`, 1), token.Key)
	assert.Contains(t, invalid.Body.String(), `"code":400000`)
	created := post(happyoyster.APIPath+"/worlds", create, token.Key)
	require.Equal(t, 200, created.Code, created.Body.String())
	assert.Contains(t, created.Body.String(), "beijing-world")
	var creation model.Log
	require.NoError(t, db.Where(map[string]any{"type": model.LogTypeConsume}).First(&creation).Error)
	assert.Equal(t, 3534, creation.Quota)
	assert.Contains(t, creation.Other, `"matched_tier":"cn-beijing"`)
	assert.Contains(t, creation.Other, `"price_scope":"global"`)
	assert.Contains(t, creation.Other, `"region":"cn-beijing"`)
	ticket := post(happyoyster.APIPath+"/worlds/get-travel-credential", `{"encryptedWorldId":"beijing-world"}`, token.Key)
	require.Contains(t, ticket.Body.String(), "tk_bj")
	temporary := post("/api/v1/tokens", "", token.Key)
	require.Contains(t, temporary.Body.String(), "st-bj")
	assert.Equal(t, "no-store", temporary.Header().Get("Cache-Control"))
	assert.Equal(t, 403, post(happyoyster.APIPath+"/worlds", create, "st-bj").Code)
	const enter = `{"ticket":"tk_bj","maxExperienceTimeSec":90}`
	entered := post(happyoyster.APIPath+"/travels/enter-travel", enter, "st-bj")
	require.Equal(t, 200, entered.Code, entered.Body.String())
	assert.Contains(t, entered.Body.String(), "wanderV2")
	assert.Equal(t, 400, post(happyoyster.APIPath+"/travels/enter-travel", enter, "st-bj").Code)
	travel, err := model.GetHappyOysterTravel(user.Id, "bj-travel", constant.HappyOysterAdventure)
	require.NoError(t, err)
	assert.Equal(t, baseURL, travel.BaseURL)
	assert.Equal(t, 1_272_015, travel.PreConsumedQuota)
	assert.Equal(t, 1, RunHappyOysterPollingOnce(t.Context()))
	assert.Equal(t, 0, RunHappyOysterPollingOnce(t.Context()))
	require.NoError(t, db.First(travel, travel.Id).Error)
	assert.Equal(t, model.HappyOysterSettlementDone, travel.SettlementState)
	assert.Equal(t, 141335, travel.ActualQuota)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, 10_000_000-3534-141335, user.Quota)
	assert.Equal(t, user.Quota, token.RemainQuota)
	assert.Equal(t, 8, calls)
	require.NoError(t, db.Model(&model.HappyOysterClientToken{}).Where("user_id = ?", user.Id).Update("expires_at", time.Now().Unix()-1).Error)
	assert.Equal(t, http.StatusUnauthorized, post(happyoyster.APIPath+"/travels/enter-travel", enter, "st-bj").Code)
	var logs []model.Log
	require.NoError(t, db.Find(&logs).Error)
	for _, log := range logs {
		for _, secret := range []string{channel.Key, "tk_bj", "st-bj", "rtc-private"} {
			assert.NotContains(t, log.Request+log.Response+log.Other, secret)
		}
	}
}

func TestHappyOysterDirectingLifecycleAndInstructionBilling(t *testing.T) {
	db, user, token := happyOysterLifecycleDB(t)
	var instructions atomic.Int32
	instructionEntered := make(chan struct{})
	allowInstruction := make(chan struct{})
	var releaseInstruction sync.Once
	t.Cleanup(func() { releaseInstruction.Do(func() { close(allowInstruction) }) })
	var statusComplete atomic.Bool
	prefix := constant.HappyOysterAPIPath(constant.HappyOysterDirecting)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer upstream-test", r.Header.Get("Authorization"))
		assert.True(t, strings.HasPrefix(r.URL.Path, prefix), r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		var data any
		switch strings.TrimPrefix(r.URL.Path, prefix) {
		case "/worlds":
			var req map[string]any
			assert.NoError(t, common.DecodeJson(r.Body, &req))
			assert.Equal(t, false, req["async"])
			data = gin.H{"encryptedWorldId": "world-directing", "status": "ready", "name": "test"}
		case "/worlds/get-travel-credential":
			data = gin.H{"ticket": "tk_test-only", "expiresIn": 1800, "encryptedWorldId": "world-directing"}
		case "/travels/enter-travel":
			data = gin.H{"encryptedTravelId": "travel-directing", "encryptedWorldId": "world-directing", "maxExperienceTimeSec": nil, "rtcConfig": gin.H{"token": "rtc-secret-never-log"}}
		case "/travels/instruct":
			if instructions.Add(1) == 1 {
				close(instructionEntered)
				<-allowInstruction
			}
			var req happyOysterControlRequest
			assert.NoError(t, common.DecodeJson(r.Body, &req))
			assert.True(t, happyOysterClientRequestID.MatchString(req.ClientRequestId))
			if req.Content == "unknown" {
				w.WriteHeader(502)
				return
			}
			if req.Content == "rejected" {
				payload, _ := common.Marshal(gin.H{"code": 403004, "message": "rejected", "data": nil})
				_, _ = w.Write(payload)
				return
			}
			data = gin.H{"encryptedTravelId": "travel-directing", "accepted": true}
		case "/travels/pause":
			data = gin.H{"encryptedTravelId": "travel-directing", "status": "paused"}
		case "/travels/rewind":
			var req map[string]any
			assert.NoError(t, common.DecodeJson(r.Body, &req))
			assert.Equal(t, float64(0), req["rewindToSec"])
			data = gin.H{"encryptedTravelId": "travel-directing", "status": "running", "actualRewindToSec": 0}
		case "/travels/status":
			status := "paused"
			if statusComplete.Load() {
				status = "completed"
			}
			data = gin.H{"encryptedTravelId": "travel-directing", "status": status, "durationSec": nil}
		case "/travels/artifacts":
			data = gin.H{"encryptedTravelId": "travel-directing", "composeStatus": "partial", "video": gin.H{"original": gin.H{"durationSec": 10, "url": "https://example.com/original.mp4"}, "withWatermark": gin.H{"durationSec": 10}}}
		default:
			t.Errorf("unexpected upstream route %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		payload, _ := common.Marshal(gin.H{"code": 0, "message": nil, "data": data})
		_, _ = w.Write(payload)
	}))
	t.Cleanup(upstream.Close)
	baseURL := upstream.URL
	channel := model.Channel{Type: constant.ChannelTypeHappyOyster, Status: common.ChannelStatusEnabled, Name: "HappyOyster", Key: "upstream-test", BaseURL: &baseURL, Other: "international", Models: constant.HappyOysterDirecting}
	require.NoError(t, db.Create(&channel).Error)
	engine := gin.New()
	group := engine.Group(prefix, func(c *gin.Context) {
		c.Set("resolved_task_model", constant.HappyOysterDirecting)
		common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
		common.SetContextKey(c, constant.ContextKeyTokenId, token.Id)
		common.SetContextKey(c, constant.ContextKeyTokenKey, token.Key)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: "wallet_only"})
		require.NoError(t, middlewareSetupHappyOysterContext(c, &channel, channel.Key, 0, baseURL))
	})
	group.POST("/worlds", HappyOysterCreateWorld)
	group.POST("/worlds/get-travel-credential", HappyOysterWorldOperation)
	group.POST("/travels/enter-travel", HappyOysterEnterTravel)
	for _, path := range []string{"instruct", "pause", "rewind"} {
		group.POST("/travels/"+path, HappyOysterTravelOperation)
	}
	group.GET("/travels/artifacts", HappyOysterTravelOperation)
	group.GET("/worlds", HappyOysterListWorlds)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		out := httptest.NewRecorder()
		req := httptest.NewRequest(method, prefix+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(out, req)
		return out
	}
	const createBody = `{"prompt":"海边","resolution":"480p","async":false}`
	created := call("POST", "/worlds", createBody)
	require.Equal(t, 200, created.Code, created.Body.String())
	var creation model.Log
	require.NoError(t, db.Where(map[string]any{"type": model.LogTypeConsume}).First(&creation).Error)
	assert.JSONEq(t, createBody, creation.Request)
	assert.JSONEq(t, created.Body.String(), creation.Response)
	world, err := model.GetHappyOysterWorld(user.Id, "world-directing", constant.HappyOysterDirecting)
	require.NoError(t, err)
	assert.Equal(t, "480p", world.Resolution)
	_, err = model.GetHappyOysterWorld(user.Id, "world-directing", constant.HappyOysterAdventure)
	assert.Error(t, err)
	_, err = model.GetHappyOysterWorld(user.Id+1, "world-directing", constant.HappyOysterDirecting)
	assert.Error(t, err)
	require.Equal(t, 200, call("POST", "/worlds/get-travel-credential", `{"encryptedWorldId":"world-directing"}`).Code)
	entered := call("POST", "/travels/enter-travel", `{"ticket":"tk_test-only"}`)
	require.Equal(t, 200, entered.Code, entered.Body.String())
	travel, err := model.GetHappyOysterTravel(user.Id, "travel-directing", constant.HappyOysterDirecting)
	require.NoError(t, err)
	assert.Equal(t, 180, travel.MaxExperienceSeconds)
	assert.Equal(t, 4_851_000, travel.PreConsumedQuota)
	assert.Equal(t, 400, call("POST", "/travels/enter-travel", `{"ticket":"tk_test-only"}`).Code)
	instruction := `{"encryptedTravelId":"travel-directing","content":"turn left","clientRequestId":"once"}`
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { firstDone <- call("POST", "/travels/instruct", instruction) }()
	select {
	case <-instructionEntered:
	case early := <-firstDone:
		t.Fatalf("instruction did not reach upstream: %d %s", early.Code, early.Body.String())
	}
	concurrent := call("POST", "/travels/instruct", instruction)
	assert.Equal(t, 409, concurrent.Code, "an in-flight key cannot execute twice")
	releaseInstruction.Do(func() { close(allowInstruction) })
	first := <-firstDone
	require.Equal(t, 200, first.Code, first.Body.String())
	second := call("POST", "/travels/instruct", instruction)
	assert.Equal(t, first.Body.String(), second.Body.String())
	assert.Equal(t, int32(1), instructions.Load())
	assert.Equal(t, 409, call("POST", "/travels/instruct", strings.Replace(instruction, "turn left", "different", 1)).Code)
	require.Equal(t, 200, call("POST", "/travels/pause", `{"encryptedTravelId":"travel-directing"}`).Code)
	require.NoError(t, db.First(travel, travel.Id).Error)
	assert.Equal(t, "pending", travel.Status, "pause response is not confirmation")
	require.Equal(t, 200, call("POST", "/travels/rewind", `{"encryptedTravelId":"travel-directing","rewindToSec":0}`).Code)
	statusComplete.Store(true)
	assert.Equal(t, 1, RunHappyOysterPollingOnce(context.Background()))
	require.NoError(t, db.First(travel, travel.Id).Error)
	assert.Equal(t, model.HappyOysterSettlementDone, travel.SettlementState)
	assert.Equal(t, 269_500, travel.ActualQuota)
	require.Equal(t, 200, call("GET", "/travels/artifacts?encryptedTravelId=travel-directing", "").Code)
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Equal(t, 9_567_150, user.Quota)
	assert.Equal(t, 432_850, user.UsedQuota)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, user.Quota, token.RemainQuota)
	rejected := `{"encryptedTravelId":"travel-directing","content":"rejected","clientRequestId":"rejected-once"}`
	require.Equal(t, 200, call("POST", "/travels/instruct", rejected).Code)
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Equal(t, 9_567_150, user.Quota, "explicit rejection refunds")
	unknown := `{"encryptedTravelId":"travel-directing","content":"unknown","clientRequestId":"unknown-once"}`
	assert.Equal(t, 502, call("POST", "/travels/instruct", unknown).Code)
	assert.Equal(t, 409, call("POST", "/travels/instruct", unknown).Code)
	assert.Equal(t, int32(3), instructions.Load())
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Equal(t, 9_559_450, user.Quota, "unknown outcome retains one reservation")
	var logs []model.Log
	require.NoError(t, db.Find(&logs).Error)
	for _, log := range logs {
		assert.Equal(t, constant.HappyOysterDirecting, log.ModelName)
		assert.NotContains(t, log.Request+log.Response, "tk_test-only")
		assert.NotContains(t, log.Request+log.Response, "rtc-secret-never-log")
	}
}
