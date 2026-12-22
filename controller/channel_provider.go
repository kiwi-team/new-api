package controller

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"gorm.io/gorm"
)

// Channel ownership is immutable. Read the current row before touching
// credentials, issuing an upstream request or modifying the routing cache.
func managedChannel(c *gin.Context, id int, withKey bool) (*model.Channel, bool) {
	if c.GetInt("role") != common.RoleChannelProvider {
		channel, err := model.GetChannelById(id, withKey)
		if err != nil {
			common.ApiError(c, err)
			return nil, false
		}
		return channel, true
	}
	var channel model.Channel
	q := model.DB.WithContext(c.Request.Context())
	if !withKey {
		q = q.Omit("key")
	}
	owner := c.GetInt("id")
	if id <= 0 || owner <= 0 || q.Where("id = ? AND owner_user_id = ?", id, owner).First(&channel).Error != nil {
		common.ApiErrorStatus(c, http.StatusNotFound, common.NewMessage("Channel does not exist"))
		return nil, false
	}
	return &channel, true
}

func channelOwnerScope(c *gin.Context) func(*gorm.DB) *gorm.DB {
	return func(q *gorm.DB) *gorm.DB {
		if c.GetInt("role") == common.RoleChannelProvider {
			if id := c.GetInt("id"); id > 0 {
				return q.Where("owner_user_id = ?", id)
			}
			return q.Where("1 = 0")
		}
		if raw := c.Query("owner_user_id"); raw != "" {
			id, err := strconv.Atoi(raw)
			if err != nil || id < 0 {
				return q.Where("1 = 0")
			}
			return q.Where("owner_user_id = ?", id)
		}
		return q
	}
}

// Keep the wire contract of older scripts without binding platform-managed
// configuration, counters or operational state from their JSON.
func supplierChannelFields(in *model.Channel) model.Channel {
	out := model.Channel{
		Id: in.Id, Type: in.Type, Name: in.Name, Key: in.Key,
		OpenAIOrganization: in.OpenAIOrganization, TestModel: in.TestModel, BaseURL: in.BaseURL,
		Models: in.Models, ModelMapping: in.ModelMapping, Remark: in.Remark,
	}
	// HappyOyster uses Other to select the platform's price schedule.
	if in.Type != constant.ChannelTypeHappyOyster {
		out.Other = in.Other
	}
	return out
}

// Reserve platform controls independently of provider IDs. All other
// connection fields, including ones added by a newer console, round-trip
// without requiring a second schema for supplier channels.
var platformChannelSettings = []string{
	"proxy", "tls_insecure_skip_verify", "http_protocol", "http2_connection_shards", "disable_http2_isolation",
	"request_plugins", "google_request_privacy", "google_file_upload", "world_max_seconds", "model_behaviors",
	"path_whitelist", "path_blacklist", "pass_through_body_enabled", "responses_websocket_enabled",
	"system_prompt", "system_prompt_override", "set_role", "force_format", "thinking_to_content",
	"model_output_mapping", "response_model_use_request_model", "claude_code_guard_enabled", "claude_code_billing_header",
}

var platformChannelOtherSettings = []string{
	"allow_service_tier", "allow_inference_geo", "allow_speed", "allow_safety_identifier",
	"allow_include_obfuscation", "disable_store", "disable_task_polling_sleep", "tool_loss_policy", "claude_beta_query",
	"upstream_model_update_check_enabled", "upstream_model_update_auto_sync_enabled",
	"upstream_model_update_last_check_time", "upstream_model_update_last_detected_models",
	"upstream_model_update_last_removed_models", "upstream_model_update_ignored_models",
}

// Filter both incoming changes and console responses. On update take protected
// values exclusively from the stored row. Match JSON names as the decoder does.
func supplierSettingsJSON(input, stored string, reserved []string) (string, error) {
	fields := make(map[string]common.RawMessage)
	for _, src := range []struct {
		raw      string
		platform bool
	}{{input, false}, {stored, true}} {
		if src.raw == "" {
			continue
		}
		var values map[string]common.RawMessage
		if common.UnmarshalJsonStr(src.raw, &values) != nil || values == nil {
			return "", common.NewMessage("Invalid channel settings")
		}
		for name, value := range values {
			protected := slices.ContainsFunc(reserved, func(key string) bool { return strings.EqualFold(name, key) })
			if protected == src.platform {
				fields[name] = value
			}
		}
	}
	encoded, err := common.Marshal(fields)
	return string(encoded), err
}

func supplierChannelSettings(out, in, stored *model.Channel) error {
	if stored != nil {
		out.Setting, out.OtherSettings = stored.Setting, stored.OtherSettings
	}
	typeChanged := stored != nil && stored.Type != out.Type
	if in.Setting != nil || typeChanged {
		raw, err := supplierSettingsJSON(lo.FromPtr(in.Setting), lo.FromPtr(out.Setting), platformChannelSettings)
		if err != nil {
			return err
		}
		out.Setting = &raw
	}
	if in.OtherSettings != "" || typeChanged {
		raw, err := supplierSettingsJSON(in.OtherSettings, out.OtherSettings, platformChannelOtherSettings)
		if err != nil {
			return err
		}
		out.OtherSettings = raw
	}
	return nil
}

func canBindChannelPlugin(c *gin.Context) bool {
	return c.GetInt("role") == common.RoleChannelProvider || authz.Can(c.GetInt("id"), c.GetInt("role"), authz.TaskPluginBind)
}

func channelForConsole(c *gin.Context, ch *model.Channel) {
	if c.GetInt("role") != common.RoleChannelProvider {
		clearChannelInfo(ch)
		return
	}
	safe := supplierChannelFields(ch)
	_ = supplierChannelSettings(&safe, ch, nil)
	safe.Key = ""
	safe.OwnerUserID = ch.OwnerUserID
	safe.Status = ch.Status
	safe.TestTime, safe.CreatedTime, safe.ResponseTime = ch.TestTime, ch.CreatedTime, ch.ResponseTime
	safe.Balance, safe.UsedQuota, safe.BalanceUpdatedTime = ch.Balance, ch.UsedQuota, ch.BalanceUpdatedTime
	safe.ChannelInfo.IsMultiKey = ch.ChannelInfo.IsMultiKey
	safe.ChannelInfo.MultiKeyMode = ch.ChannelInfo.MultiKeyMode
	safe.ChannelInfo.MultiKeySize = ch.ChannelInfo.MultiKeySize
	if detail := ch.GetBalanceDetail(); detail != nil {
		detail.Keys = nil
		detail.Error = ""
		detail.Windows = nil
		safe.BalanceDetail = detail
	}
	*ch = safe
}

func channelSensitiveWriteAllowed(c *gin.Context) bool {
	if c.GetInt("role") != common.RoleChannelProvider {
		return authz.Can(c.GetInt("id"), c.GetInt("role"), authz.ChannelSensitiveWrite)
	}
	return c.GetInt("access_token_id") == 0 || service.AccessTokenScopeGranted(c.GetStringSlice("access_token_scopes"), service.AccessTokenScopeOf(authz.ChannelSensitiveWrite))
}

func validateSupplierChannel(c *gin.Context, channel *model.Channel) bool {
	if strings.Trim(channel.Models, ", \t\n\r") == "" {
		common.ApiErrorT(c, "Invalid parameters")
		return false
	}
	if channel.TestModel != nil && *channel.TestModel != "" && !channel.SupportsModel(strings.TrimSpace(*channel.TestModel)) {
		common.ApiErrorT(c, "Invalid parameters")
		return false
	}
	if err := service.ValidateSupplierUpstream(c.Request.Context(), channel); err != nil {
		common.ApiError(c, err)
		return false
	}
	return true
}

func supplierChannelEdit(c *gin.Context, patch *PatchChannel, stored *model.Channel) bool {
	if patch.Type == 0 {
		patch.Type = stored.Type
	}
	clean := supplierChannelFields(&patch.Channel)
	if err := supplierChannelSettings(&clean, &patch.Channel, stored); err != nil {
		common.ApiError(c, err)
		return false
	}
	if clean.Type == stored.Type && clean.Other == "" {
		clean.Other = stored.Other
	}
	if clean.BaseURL == nil {
		clean.BaseURL = stored.BaseURL
	}
	if clean.Models == "" {
		clean.Models = stored.Models
	}
	if clean.TestModel == nil && stored.TestModel != nil && *stored.TestModel != "" && !clean.SupportsModel(strings.TrimSpace(*stored.TestModel)) {
		empty := ""
		clean.TestModel = &empty
	}
	patch.Channel = clean
	return true
}

// Validate only after the shared channel validator has checked the submitted
// settings. The model getters repair malformed rows and require trusted JSON.
func supplierDestinationChanged(next, stored *model.Channel) bool {
	if next.Type != stored.Type || !equalStringPtr(next.BaseURL, stored.BaseURL) ||
		!slices.Equal(next.GetSetting().TaskPluginBindings(), stored.GetSetting().TaskPluginBindings()) {
		return true
	}
	before, after := stored.GetOtherSettings().AdvancedCustom, next.GetOtherSettings().AdvancedCustom
	if before == nil || after == nil {
		return before != after
	}
	return !slices.EqualFunc(before.Routes, after.Routes, func(a, b dto.AdvancedCustomRoute) bool {
		return a.UpstreamPath == b.UpstreamPath
	})
}
