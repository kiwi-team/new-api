package model

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	filterdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestRelayRequestGzipOptionsDatabaseMatrix(t *testing.T) {
	const enabled, channels = "RELAY_REQUEST_GZIP_ENABLED", "RELAY_REQUEST_GZIP_CHANNEL_IDS"
	const level = "RELAY_REQUEST_GZIP_LEVEL"
	t.Setenv(enabled, "false")
	t.Setenv(channels, "1609")
	t.Setenv(level, "3")
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := useSystemTaskMatrixDB(t, dialect)
			require.NoError(t, db.AutoMigrate(&Option{}))
			oldType, oldPolicy := common.MainDatabaseType(), requestPolicySnapshot.Load()
			common.OptionMapRWMutex.RLock()
			oldOptions, oldDefaults, oldKeys := common.OptionMap, optionDefaults, persistedOptionKeys
			common.OptionMapRWMutex.RUnlock()
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			initCol()
			t.Cleanup(func() {
				common.OptionMapRWMutex.Lock()
				common.OptionMap, optionDefaults, persistedOptionKeys = oldOptions, oldDefaults, oldKeys
				common.OptionMapRWMutex.Unlock()
				common.RefreshRelayRequestGzip()
				requestPolicySnapshot.Store(oldPolicy)
				common.SetMainDatabaseType(oldType)
				initCol()
				require.NoError(t, db.Migrator().DropTable(&Option{}))
			})

			require.NoError(t, db.Create(&Option{Key: enabled, Value: "true"}).Error)
			InitOptionMap()
			assert.Equal(t, 3, common.RelayRequestGzipLevel(1609))
			assert.Zero(t, common.RelayRequestGzipLevel(1625))

			require.NoError(t, UpdateOption(channels, ""))
			assert.Equal(t, 3, common.RelayRequestGzipLevel(1625), "an explicit empty list overrides the environment")
			require.NoError(t, UpdateOptionsBulk(map[string]string{enabled: "0", channels: "1625, 1701", level: "9"}))
			assert.Zero(t, common.RelayRequestGzipLevel(1625))
			require.NoError(t, UpdateOption(enabled, "1"))
			assert.Zero(t, common.RelayRequestGzipLevel(1609))
			assert.Equal(t, 9, common.RelayRequestGzipLevel(1701))
			require.NoError(t, UpdateOption(level, "1"))
			assert.Equal(t, 1, common.RelayRequestGzipLevel(1625))
			require.NoError(t, UpdateOptionsBulk(map[string]string{level: "6"}))
			assert.Equal(t, 6, common.RelayRequestGzipLevel(1625))

			require.Error(t, UpdateOption(enabled, "invalid"))
			for _, invalid := range []string{"", "0", "10", "1.5", "fast"} {
				require.Error(t, UpdateOption(level, invalid))
			}
			require.Error(t, UpdateOptionsBulk(map[string]string{enabled: "false", channels: "1625,0"}))
			require.NoError(t, LoadOptionsFromDatabase())
			assert.Equal(t, 6, common.RelayRequestGzipLevel(1625), "invalid changes must not be persisted")
			require.NoError(t, db.Save(&Option{Key: level, Value: "-1"}).Error)
			require.NoError(t, LoadOptionsFromDatabase())
			assert.Equal(t, 1, common.RelayRequestGzipLevel(1625), "invalid stored levels fall back to best speed")
			require.NoError(t, ChangeStoredOption(t.Context(), level, nil, false))
			assert.Equal(t, 3, common.RelayRequestGzipLevel(1625), "deleting the level restores the environment default")
			require.NoError(t, db.Save(&Option{Key: channels, Value: "1625,invalid"}).Error)
			require.NoError(t, LoadOptionsFromDatabase())
			assert.Zero(t, common.RelayRequestGzipLevel(1625), "invalid stored lists disable compression")

			require.NoError(t, ChangeStoredOption(t.Context(), channels, nil, false))
			assert.Equal(t, 3, common.RelayRequestGzipLevel(1609))
			assert.Zero(t, common.RelayRequestGzipLevel(1625))
			require.NoError(t, db.Delete(&Option{Key: enabled}).Error)
			require.NoError(t, LoadOptionsFromDatabase())
			assert.Zero(t, common.RelayRequestGzipLevel(1609), "deleting an override restores its environment default")
		})
	}
}

func TestChannelValidateSettingsRejectsInvalidHTTPTransport(t *testing.T) {
	tests := []struct {
		name    string
		setting dto.ChannelSettings
		wantErr string
	}{
		{
			name:    "auto with shards is valid",
			setting: dto.ChannelSettings{HTTPProtocol: "auto", HTTP2ConnectionShards: 4},
		},
		{
			name:    "http1 with shards greater than one rejected",
			setting: dto.ChannelSettings{HTTPProtocol: "http1", HTTP2ConnectionShards: 2},
			wantErr: "http2_connection_shards",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			channel := &Channel{}
			channel.SetSetting(tt.setting)
			err := channel.ValidateSettings()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestAdvancedCustomChannelRequiresModelListRouteOnlyWhenUpdateChecksEnabled(t *testing.T) {
	inferenceRoute := dto.AdvancedCustomRoute{
		IncomingPath: "/v1/chat/completions",
		UpstreamPath: "/v1/chat/completions",
		Converter:    "none",
	}

	tests := []struct {
		name          string
		checksEnabled bool
		routes        []dto.AdvancedCustomRoute
		wantErr       string
	}{
		{
			name:   "legacy channel without discovery route remains valid",
			routes: []dto.AdvancedCustomRoute{inferenceRoute},
		},
		{
			name:          "enabled checks require discovery route",
			checksEnabled: true,
			routes:        []dto.AdvancedCustomRoute{inferenceRoute},
			wantErr:       dto.AdvancedCustomModelListPath,
		},
		{
			name:          "enabled checks accept discovery route",
			checksEnabled: true,
			routes: []dto.AdvancedCustomRoute{
				inferenceRoute,
				{
					IncomingPath: dto.AdvancedCustomModelListPath,
					UpstreamPath: dto.AdvancedCustomModelListPath,
					Converter:    "none",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			channel := &Channel{Type: constant.ChannelTypeAdvancedCustom}
			channel.SetOtherSettings(dto.ChannelOtherSettings{
				UpstreamModelUpdateCheckEnabled: tt.checksEnabled,
				AdvancedCustom: &dto.AdvancedCustomConfig{
					Routes: tt.routes,
				},
			})

			err := channel.ValidateSettings()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestInferencePresetSettingsAndDatabaseRoundTrip(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "presets.db"))
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			table := db.Table("inference_preset_channels").Session(&gorm.Session{})
			require.NoError(t, table.AutoMigrate(&Channel{}))
			t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable("inference_preset_channels")) })
			var version string
			if dialect == "sqlite" {
				require.NoError(t, db.Raw("select sqlite_version()").Scan(&version).Error)
			} else {
				require.NoError(t, db.Raw("select version()").Scan(&version).Error)
			}
			t.Logf("%s version: %s", dialect, version)
			for _, channelType := range []int{constant.ChannelTypeVLLM, constant.ChannelTypeSGLang} {
				t.Run(fmt.Sprint(channelType), func(t *testing.T) {
					channel := &Channel{Type: channelType, Key: "EMPTY", Name: "inference", Status: common.ChannelStatusEnabled}
					channel.SetSetting(dto.ChannelSettings{Proxy: "http://localhost:8080", DisableHTTP2Isolation: true, HTTP2ConnectionShards: 8, ModelBehaviors: map[string]dto.ChannelModelBehavior{" m1 ": {ForceUpstreamStreamForNonStream: true}, "orphan": {ForceUpstreamStreamForNonStream: true}}})
					require.NoError(t, channel.ValidateSettings())
					require.NotNil(t, channel.GetOtherSettings().AdvancedCustom)
					require.NoError(t, table.Create(channel).Error)
					for i := range 2 {
						var loaded Channel
						require.NoError(t, table.First(&loaded, channel.Id).Error)
						assert.Equal(t, channelType, loaded.Type)
						assert.Equal(t, channel.GetSetting(), loaded.GetSetting())
						assert.Equal(t, i == 0, loaded.GetSetting().DisableHTTP2Isolation)
						assert.Equal(t, 8, loaded.GetSetting().HTTP2ConnectionShards)
						if i == 0 {
							excluded := []filterdto.ChannelFilter{{Kind: filterdto.FilterExcludeChannel, ChannelIDs: []int{loaded.Id}}}
							ok, kind := ChannelSatisfiesFilters(&loaded, "allowed", excluded)
							assert.False(t, ok)
							assert.Equal(t, filterdto.FilterExcludeChannel, kind)
							setting := channel.GetSetting()
							setting.DisableHTTP2Isolation = false
							channel.SetSetting(setting)
							require.NoError(t, table.Where("id = ?", loaded.Id).Update("setting", channel.Setting).Error)
						}
						assert.True(t, loaded.GetSetting().ModelBehaviors["m1"].ForceUpstreamStreamForNonStream)
						assert.Empty(t, loaded.OtherSettings)
						defaults := loaded.GetOtherSettings().AdvancedCustom
						require.NotNil(t, defaults)
						assert.True(t, defaults.SupportsPath("/v1/messages"))
						assert.Empty(t, loaded.OtherSettings, "reading defaults must not rewrite saved settings")
						defaults.Routes[0].UpstreamPath = "/changed-locally"
						assert.Equal(t, "/v1/chat/completions", loaded.GetOtherSettings().AdvancedCustom.Routes[0].UpstreamPath)
					}
					settings := dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/chat/completions", UpstreamPath: "/custom/chat", Models: []string{"allowed"}, Auth: &dto.AdvancedCustomRouteAuth{Type: "none"}}}}}
					channel.SetOtherSettings(settings)
					require.NoError(t, channel.ValidateSettings())
					require.NoError(t, table.Save(channel).Error)
					for range 2 {
						var loaded Channel
						require.NoError(t, table.First(&loaded, channel.Id).Error)
						actual := loaded.GetOtherSettings().AdvancedCustom
						require.Equal(t, common.GetAdvancedCustomPreset(channelType), actual, "named channels must ignore editable advanced_custom overrides")
						assert.Equal(t, channel.OtherSettings, loaded.OtherSettings)
						for _, tc := range []struct {
							path, model string
							allowed     bool
						}{
							{"/v1/chat/completions", "allowed", true},
							{"/v1/chat/completions", "other", true},
							{"/v1/messages", "allowed", true},
							{"/v1/images/generations", "allowed", false},
						} {
							ok, _ := ChannelSatisfiesFilters(&loaded, tc.model, []filterdto.ChannelFilter{{Kind: filterdto.FilterRequestPath, RequestPath: tc.path}})
							assert.Equal(t, tc.allowed, ok)
						}
						endpoints := getPricingEndpointTypesForAbility(AbilityWithChannel{ChannelType: channelType, Ability: Ability{Model: "allowed", ChannelId: loaded.Id}}, map[int]*dto.AdvancedCustomConfig{loaded.Id: actual})
						expectedEndpoints := []constant.EndpointType{constant.EndpointTypeOpenAI, constant.EndpointTypeOpenAIResponse, constant.EndpointTypeAnthropic, constant.EndpointTypeEmbeddings}
						if channelType == constant.ChannelTypeSGLang {
							expectedEndpoints = append(expectedEndpoints, constant.EndpointTypeJinaRerank)
						}
						assert.ElementsMatch(t, expectedEndpoints, endpoints)
					}
				})
			}
		})
	}
}

// Exercise Options persistence with the real drivers; schema is unchanged.
func TestGeminiFileRoutingOptionsDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "files.db"))
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			previousDB := DB
			DB = db
			common.OptionMapRWMutex.Lock()
			previousOptions := common.OptionMap
			common.OptionMap = make(map[string]string)
			common.OptionMapRWMutex.Unlock()
			t.Cleanup(func() {
				DB = previousDB
				common.OptionMapRWMutex.Lock()
				common.OptionMap = previousOptions
				common.OptionMapRWMutex.Unlock()
			})
			require.NoError(t, db.AutoMigrate(&Option{}))
			// Dedicated test databases only; clean the rows owned by this test.
			keys := []string{"GeminiFileRouting", "LargeFileChannels", "VideoChannels"}
			require.NoError(t, db.Where(map[string]any{"key": keys}).Delete(&Option{}).Error)
			t.Cleanup(func() { require.NoError(t, db.Where(map[string]any{"key": keys}).Delete(&Option{}).Error) })
			var version string
			if dialect == "sqlite" {
				require.NoError(t, db.Raw("select sqlite_version()").Scan(&version).Error)
			} else {
				require.NoError(t, db.Raw("select version()").Scan(&version).Error)
			}
			t.Logf("%s version: %s", dialect, version)
			config, err := model_setting.GetGeminiFileRouting()
			require.NoError(t, err)
			assert.False(t, config.Enabled)
			legacy := Option{Key: "VideoChannels", Value: `[{"model_name":"gemini-test","channel_ids":[[999]],"random_type":"order"}]`}
			require.NoError(t, db.Create(&legacy).Error)
			rules := `[{"model_name":"^gemini-","channel_ids":[[3,4],[7]],"random_type":"order"}]`
			require.NoError(t, UpdateOptionsBulk(map[string]string{"LargeFileChannels": rules, "GeminiFileRouting": `{"enabled":true,"mode":"process","max_inline_request_bytes":335544320}`}))
			for range 2 {
				common.OptionMapRWMutex.Lock()
				clear(common.OptionMap)
				common.OptionMapRWMutex.Unlock()
				rows, err := AllOption()
				require.NoError(t, err)
				// Same update dispatch used on startup. Legacy rules may remain stored,
				// but are never consulted by the new request routing.
				for _, row := range rows {
					require.NoError(t, updateOptionMap(row.Key, row.Value))
				}
				config, err = model_setting.GetGeminiFileRouting()
				require.NoError(t, err)
				assert.True(t, config.Enabled)
				assert.Equal(t, "process", config.Mode)
				assert.Equal(t, int64(335544320), config.MaxInlineRequestBytes)
				common.OptionMapRWMutex.RLock()
				saved := common.OptionMap["LargeFileChannels"]
				common.OptionMapRWMutex.RUnlock()
				parsed, err := model_setting.ParseLargeFileChannels(saved)
				require.NoError(t, err)
				require.Len(t, parsed, 1)
				assert.Equal(t, [][]int{{3, 4}, {7}}, parsed[0].ChannelIds)
			}
			for _, invalid := range []string{"", "null", "{", `[{"model_name":"x","channel_ids":[[]]}]`} {
				require.Error(t, UpdateOption("LargeFileChannels", invalid))
			}
			require.Error(t, UpdateOptionsBulk(map[string]string{"LargeFileChannels": "[]", "GeminiFileRouting": `{"mode":"invalid"}`}))
			var loaded Option
			require.NoError(t, db.Where(&Option{Key: "LargeFileChannels"}).First(&loaded).Error)
			assert.Equal(t, rules, loaded.Value)
			for _, invalid := range []string{"", "null", `{"enabled":null}`, `{"chat_model_patterns":["["]}`, `{"max_inline_request_bytes":0}`, `{"max_inline_request_bytes":-1}`, `{"max_inline_request_bytes":1.5}`} {
				require.Error(t, UpdateOption("GeminiFileRouting", invalid))
			}
			require.Error(t, UpdateOption("VideoChannels", "[]"))
			require.NoError(t, UpdateOption("LargeFileChannels", "[]"))
			require.NoError(t, db.Where(&Option{Key: "LargeFileChannels"}).First(&loaded).Error)
			assert.Equal(t, "[]", loaded.Value)
			// Persistence failure must not mutate the active snapshot.
			DB = db.Session(&gorm.Session{NewDB: true}).Table("missing_gemini_options")
			require.Error(t, UpdateOption("LargeFileChannels", rules))
			common.OptionMapRWMutex.RLock()
			saved := common.OptionMap["LargeFileChannels"]
			common.OptionMapRWMutex.RUnlock()
			assert.Equal(t, "[]", saved)
		})
	}
}

func TestChannelModelBehaviorValidation(t *testing.T) {
	for _, tc := range []struct {
		name, setting string
		valid         bool
	}{
		{"legacy", `{"proxy":""}`, true},
		{"trim and preserve orphan", `{"model_behaviors":{" m1 ":{"force_upstream_stream_for_non_stream":true},"orphan":{"force_upstream_stream_for_non_stream":true}},"future_setting":{"keep":true}}`, true},
		{"empty model", `{"model_behaviors":{" ":{"force_upstream_stream_for_non_stream":true}}}`, false},
		{"unknown behavior", `{"model_behaviors":{"m1":{"unknown":true}}}`, false},
		{"invalid value", `{"model_behaviors":{"m1":{"force_upstream_stream_for_non_stream":"true"}}}`, false},
		{"null value", `{"model_behaviors":{"m1":{"force_upstream_stream_for_non_stream":null}}}`, false},
		{"null behavior", `{"model_behaviors":{"m1":null}}`, false},
		{"normalized duplicate", `{"model_behaviors":{"m1":{}," m1 ":{}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			channel := &Channel{Models: "m1,m2", Setting: common.GetPointer(tc.setting)}
			err := channel.ValidateSettings()
			if !tc.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tc.name == "trim and preserve orphan" {
				assert.True(t, channel.GetSetting().ModelBehaviors["m1"].ForceUpstreamStreamForNonStream)
				assert.True(t, channel.GetSetting().ModelBehaviors["orphan"].ForceUpstreamStreamForNonStream)
				assert.Contains(t, *channel.Setting, `"future_setting":{"keep":true}`)
			}
		})
	}
}
