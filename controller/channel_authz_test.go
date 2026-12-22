package controller

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChannelHasSensitiveChanges(t *testing.T) {
	baseURL := "https://api.example.com"
	headerOverride := `{"Authorization":"Bearer {api_key}"}`
	origin := &model.Channel{
		Type:           1,
		Key:            "old-key",
		BaseURL:        &baseURL,
		HeaderOverride: &headerOverride,
		Models:         "gpt-4o",
		Group:          "default",
	}

	t.Run("non-sensitive routing fields", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		updated.Models = "gpt-4o,gpt-4o-mini"
		updated.Group = "vip"

		assert.False(t, channelHasSensitiveChanges(&updated, origin, map[string]any{
			"models": updated.Models,
			"group":  updated.Group,
		}))
	})

	t.Run("key change", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		updated.Key = "new-key"

		assert.True(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"key": updated.Key}))
	})

	t.Run("base url change", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		newBaseURL := "https://leak.example.com"
		updated.BaseURL = &newBaseURL

		assert.True(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"base_url": newBaseURL}))
	})

	t.Run("header override change", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		newHeaderOverride := `{"X-Key":"{api_key}"}`
		updated.HeaderOverride = &newHeaderOverride

		assert.True(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"header_override": newHeaderOverride}))
	})

	t.Run("omitted sensitive fields do not use zero values", func(t *testing.T) {
		updated := PatchChannel{}
		updated.Id = origin.Id
		updated.Priority = origin.Priority

		assert.False(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"priority": 10}))
	})

	t.Run("unknown field fails closed", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}

		assert.True(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"future_secret_field": "x"}))
	})

	t.Run("status is operational", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		updated.Status = common.ChannelStatusManuallyDisabled

		assert.False(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"status": updated.Status}))
	})

	t.Run("read-only fields are ignored by sensitivity check", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		updated.Balance = 99
		updated.UsedQuota = 100
		updated.ResponseTime = 200

		assert.False(t, channelHasSensitiveChanges(&updated, origin, map[string]any{
			"balance":       updated.Balance,
			"used_quota":    updated.UsedQuota,
			"response_time": updated.ResponseTime,
		}))
	})
}

func TestClearChannelReadOnlyFields(t *testing.T) {
	channel := PatchChannel{Channel: model.Channel{
		CreatedTime:        11,
		TestTime:           22,
		ResponseTime:       33,
		Balance:            44.5,
		BalanceUpdatedTime: 55,
		UsedQuota:          66,
		Models:             "gpt-4o",
		Group:              "default",
	}}

	clearChannelReadOnlyFields(&channel, map[string]any{
		"created_time":         channel.CreatedTime,
		"test_time":            channel.TestTime,
		"response_time":        channel.ResponseTime,
		"balance":              channel.Balance,
		"balance_updated_time": channel.BalanceUpdatedTime,
		"used_quota":           channel.UsedQuota,
		"models":               channel.Models,
		"group":                channel.Group,
	})

	assert.Zero(t, channel.CreatedTime)
	assert.Zero(t, channel.TestTime)
	assert.Zero(t, channel.ResponseTime)
	assert.Zero(t, channel.Balance)
	assert.Zero(t, channel.BalanceUpdatedTime)
	assert.Zero(t, channel.UsedQuota)
	assert.Equal(t, "gpt-4o", channel.Models)
	assert.Equal(t, "default", channel.Group)
}

func TestUpdateChannelRejectsStatusField(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(
		http.MethodPut,
		"/api/channel/",
		bytes.NewBufferString(`{"id":1,"status":2}`),
	)
	ctx.Request.Header.Set("Content-Type", "application/json")

	UpdateChannel(ctx)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.False(t, response.Success)
}

func TestChannelStatusValidation(t *testing.T) {
	assert.True(t, isManageableChannelStatus(common.ChannelStatusEnabled))
	assert.True(t, isManageableChannelStatus(common.ChannelStatusManuallyDisabled))
	assert.False(t, isManageableChannelStatus(common.ChannelStatusAutoDisabled))
	assert.False(t, isManageableChannelStatus(0))
}

// TestChannelFieldsAreClassified guards the fail-closed sensitivity check: every
// JSON field of PatchChannel (including the embedded model.Channel) must be listed
// in channelSensitiveFields, channelNonSensitiveFields, or
// channelOperationalFields. A newly added field that is left unclassified will
// fail this test, forcing a conscious permission decision instead of silently
// defaulting either way.
func TestChannelFieldsAreClassified(t *testing.T) {
	classified := func(name string) bool {
		if _, ok := channelSensitiveFields[name]; ok {
			return true
		}
		if _, ok := channelNonSensitiveFields[name]; ok {
			return true
		}
		if _, ok := channelOperationalFields[name]; ok {
			return true
		}
		_, ok := channelReadOnlyFields[name]
		return ok
	}

	var collect func(rt reflect.Type) []string
	collect = func(rt reflect.Type) []string {
		var names []string
		for i := 0; i < rt.NumField(); i++ {
			field := rt.Field(i)
			if field.Anonymous && field.Type.Kind() == reflect.Struct {
				names = append(names, collect(field.Type)...)
				continue
			}
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			names = append(names, name)
		}
		return names
	}

	for _, name := range collect(reflect.TypeFor[PatchChannel]()) {
		assert.Truef(t, classified(name),
			"channel field %q is not classified; add it to channelSensitiveFields, channelNonSensitiveFields, channelOperationalFields, or channelReadOnlyFields in channel_authz.go", name)
	}
}

// v1.0.0-rc.52 channel schema, before ownership was recorded.
type releasedProviderChannel struct {
	Id                 int               `json:"id"`
	Type               int               `json:"type" gorm:"default:0"`
	Key                string            `json:"key" gorm:"not null"`
	OpenAIOrganization *string           `json:"openai_organization"`
	TestModel          *string           `json:"test_model"`
	Status             int               `json:"status" gorm:"default:1"`
	Name               string            `json:"name" gorm:"index"`
	Weight             *uint             `json:"weight" gorm:"default:0"`
	CreatedTime        int64             `json:"created_time" gorm:"bigint"`
	TestTime           int64             `json:"test_time" gorm:"bigint"`
	ResponseTime       int               `json:"response_time"` // in milliseconds
	BaseURL            *string           `json:"base_url" gorm:"column:base_url;default:''"`
	Other              string            `json:"other"`
	Balance            float64           `json:"balance"` // in USD
	BalanceUpdatedTime int64             `json:"balance_updated_time" gorm:"bigint"`
	Models             string            `json:"models"`
	Group              string            `json:"group" gorm:"type:varchar(64);default:'default'"`
	UsedQuota          int64             `json:"used_quota" gorm:"bigint;default:0"`
	ModelMapping       *string           `json:"model_mapping" gorm:"type:text"`
	StatusCodeMapping  *string           `json:"status_code_mapping" gorm:"type:varchar(1024);default:''"`
	Priority           *int64            `json:"priority" gorm:"bigint;default:0"`
	AutoBan            *int              `json:"auto_ban" gorm:"default:1"`
	OtherInfo          string            `json:"other_info"`
	Tag                *string           `json:"tag" gorm:"index"`
	Setting            *string           `json:"setting" gorm:"type:text"` // 渠道额外设置
	ParamOverride      *string           `json:"param_override" gorm:"type:text"`
	HeaderOverride     *string           `json:"header_override" gorm:"type:text"`
	Remark             *string           `json:"remark" gorm:"type:varchar(255)" validate:"max=255"`
	ChannelInfo        model.ChannelInfo `json:"channel_info" gorm:"type:json"`

	OtherSettings string `json:"settings" gorm:"column:settings"`
}

func (releasedProviderChannel) TableName() string { return "channels" }

func TestChannelProviderDatabaseMatrix(t *testing.T) {
	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		for _, path := range []string{"fresh", "upgrade"} {
			t.Run(dialect.kind+"/"+path, func(t *testing.T) {
				if dialect.env != "" && os.Getenv(dialect.env) == "" {
					t.Skip(dialect.env + " not set")
				}
				db, dsn := newAuditTestDatabase(t, dialect.kind, os.Getenv(dialect.env))
				conn, err := db.DB()
				require.NoError(t, err)
				defer conn.Close()
				previousDB, previousLog := model.DB, model.LOG_DB
				mainKind, logKind := common.MainDatabaseType(), common.LogDatabaseType()
				sqlitePath, master, memory, redis := common.SQLitePath, common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled
				t.Cleanup(func() {
					model.DB, model.LOG_DB = previousDB, previousLog
					common.SetDatabaseTypes(mainKind, logKind)
					common.SQLitePath, common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled = sqlitePath, master, memory, redis
				})
				common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled = true, false, false
				query := "SELECT version()"
				if dialect.kind == "sqlite" {
					common.SQLitePath = dsn
					dsn = "local"
					query = "SELECT sqlite_version()"
				}
				var version string
				require.NoError(t, db.Raw(query).Scan(&version).Error)
				t.Log(version)
				t.Setenv("SQL_DSN", dsn)
				t.Setenv("LOG_SQL_DSN", "")
				legacy := releasedProviderChannel{Name: "platform", Key: "before", Type: 1, Models: "old", UsedQuota: 521}
				if path == "upgrade" {
					require.NoError(t, db.AutoMigrate(&releasedProviderChannel{}))
					require.NoError(t, db.Create(&legacy).Error)
				}
				for range 2 {
					require.NoError(t, model.InitDB())
					model.LOG_DB = model.DB
					sqlDB, err := model.DB.DB()
					require.NoError(t, err)
					defer sqlDB.Close()
					for _, key := range []string{"Name", "Tag", "OwnerUserID"} {
						require.True(t, model.DB.Migrator().HasIndex(&model.Channel{}, key), key)
					}
					if path == "upgrade" {
						var old model.Channel
						require.NoError(t, model.DB.First(&old, legacy.Id).Error)
						assert.Zero(t, old.OwnerUserID)
						assert.Equal(t, legacy.Key, old.Key)
						assert.Equal(t, legacy.UsedQuota, old.UsedQuota)
					}
				}
				engine := gin.New()
				engine.Use(func(c *gin.Context) { c.Set("id", 76); c.Set("role", common.RoleChannelProvider); c.Next() })
				engine.POST("/", AddChannel)
				engine.GET("/search", SearchChannels)
				engine.PUT("/", UpdateChannel)
				engine.DELETE("/:id", DeleteChannel)
				call := func(method, path, body string) string {
					t.Helper()
					req := httptest.NewRequest(method, path, strings.NewReader(body))
					rec := httptest.NewRecorder()
					engine.ServeHTTP(rec, req)
					require.Equal(t, 200, rec.Code, rec.Body.String())
					require.Contains(t, rec.Body.String(), `"success":true`)
					return rec.Body.String()
				}
				call("POST", "/", `{"mode":"batch","channel":{"name":"cloud","type":1,"key":"key-a\nkey-b","models":"test-model","owner_user_id":77}}`)
				var channels []model.Channel
				require.NoError(t, model.DB.Where("owner_user_id = ?", 76).Find(&channels).Error)
				require.Len(t, channels, 2)
				id := strconv.Itoa(channels[0].Id)
				assert.Contains(t, call("GET", "/search?owner_user_id=77", ""), `"total":2`)
				call("PUT", "/", `{"id":`+id+`,"owner_user_id":1,"models":"changed","priority":999}`)
				var stored model.Channel
				require.NoError(t, model.DB.First(&stored, channels[0].Id).Error)
				assert.Equal(t, 76, stored.OwnerUserID)
				assert.Equal(t, "changed", stored.Models)
				assert.Zero(t, stored.GetPriority())
				var ability model.Ability
				require.NoError(t, model.DB.Where("channel_id = ?", stored.Id).First(&ability).Error)
				assert.Equal(t, "changed", ability.Model)
				assert.True(t, ability.Enabled)
				call("DELETE", "/"+id, "")
				assert.Contains(t, call("GET", "/search", ""), `"total":1`)
				call("POST", "/", `{"mode":"single","channel":{"name":"azure","type":3,"models":"gpt-4o","key":"azure-key","base_url":"https://8.8.8.8","other":"2024-10-21","settings":"{\"azure_responses_version\":\"2025-04-01-preview\",\"allow_service_tier\":true}","setting":"{\"proxy\":\"http://localhost\",\"tls_insecure_skip_verify\":true}"}}`)
				var azure model.Channel
				require.NoError(t, model.DB.Where("name = ?", "azure").First(&azure).Error)
				assert.Equal(t, 76, azure.OwnerUserID)
				assert.Equal(t, "2024-10-21", azure.Other)
				assert.Equal(t, "2025-04-01-preview", azure.GetOtherSettings().AzureResponsesVersion)
				assert.False(t, azure.GetOtherSettings().AllowServiceTier)
				assert.Empty(t, azure.GetSetting().Proxy)
				assert.False(t, azure.GetSetting().TLSInsecureSkipVerify)
				azureID := strconv.Itoa(azure.Id)
				call("PUT", "/", `{"id":`+azureID+`,"other":"2025-01-01-preview"}`)
				edited := call("PUT", "/", `{"id":`+azureID+`,"name":"azure-updated"}`)
				assert.Contains(t, edited, "2025-01-01-preview")
				assert.Contains(t, edited, "2025-04-01-preview")
				assert.NotContains(t, edited, "azure-key")

				// New provider options must not overwrite or expose platform controls.
				require.NoError(t, model.DB.Model(&azure).Update("setting", `{"system_prompt":"platform-only"}`).Error)
				edited = call("PUT", "/", `{"id":`+azureID+`,"setting":"{\"PrOxY\":\"http://localhost\",\"TLS_INSECURE_SKIP_VERIFY\":true,\"request_plugins\":[\"private\"],\"system_prompt\":\"changed\",\"future_option\":true}"}`)
				assert.Contains(t, edited, "future_option")
				assert.NotContains(t, edited, "platform-only")
				assert.NotContains(t, edited, "localhost")
				require.NoError(t, model.DB.First(&azure, azure.Id).Error)
				require.NotNil(t, azure.Setting)
				assert.JSONEq(t, `{"system_prompt":"platform-only","future_option":true}`, *azure.Setting)

				var active model.Ability
				require.NoError(t, model.DB.Where("channel_id = ? AND model = ?", azure.Id, "gpt-4o").First(&active).Error)
				assert.True(t, active.Enabled)
			})
		}
	}
}
