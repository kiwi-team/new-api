package model

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type LegacyUserQuotaMilestone struct {
	Initialized      bool  `json:"initialized"`
	BaselineAt       int64 `json:"baseline_at"`
	WindowStart      int64 `json:"window_start"`
	WindowQuota      int64 `json:"window_quota"`
	AccumulatedQuota int64 `json:"accumulated_quota"`
	MilestoneUSD     int64 `json:"milestone_usd"`
}

type LegacyKeyQuotaRule struct {
	QuotaUSD float64 `json:"quota_usd"`
	Action   string  `json:"action"`
}

type LegacyKeyQuotaUserConfig struct {
	FeishuRobotURL string               `json:"feishu_robot_url"`
	OneHour        []LegacyKeyQuotaRule `json:"one_hour"`
	OneDay         []LegacyKeyQuotaRule `json:"one_day"`
}

func LegacyKeyQuotaObject(owner int, period string, rule LegacyKeyQuotaRule) string {
	return strconv.Itoa(owner) + ":" + AlertIdentity(period, decimal.NewFromFloat(rule.QuotaUSD).String(), rule.Action)
}

// DisableLegacyQuotaToken changes only credential status. Never save a stale
// token snapshot over concurrent quota, permission or name changes.
func DisableLegacyQuotaToken(ctx context.Context, id int) error {
	var token Token
	if err := DB.WithContext(ctx).Select([]string{"id", "key"}).First(&token, id).Error; err != nil {
		return err
	}
	if err := invalidateTokenCacheForMutation(token.Key); err != nil {
		common.SysError(common.LogText("failed to invalidate token cache before quota protection"))
	}
	return DB.WithContext(ctx).Model(&Token{}).Where("id = ? AND status <> ?", id, common.TokenStatusDisabled).Updates(map[string]any{
		"status": common.TokenStatusDisabled, "auth_version": gorm.Expr("auth_version + 1"),
	}).Error
}

// Read the persisted thresholds and progress while this notification runner
// holds the lease. Another instance may have completed the previous pass.
func LegacyQuotaAlertOptions(ctx context.Context) (map[string]string, error) {
	keys := []string{"quota_alert_user_last_day_summary_map", "quota_alert_user_cumulative_milestone", "quota_alert_uid_day_map", "quota_alert_uid_month_threshold_map", "quota_alert_uid_project_threshold_map", "uid_quota_warning_robot", "uid_quota_warning_email", "key_quota_warning_config", "key_quota_warning_alerted"}
	var rows []Option
	if err := DB.WithContext(ctx).Where(map[string]any{"key": keys}).Find(&rows).Error; err != nil {
		return nil, err
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	return values, nil
}

func SaveLegacyAlertOption(ctx context.Context, key, value string) error {
	row := Option{Key: key, Value: value}
	if err := DB.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoUpdates: clause.AssignmentColumns([]string{"value"})}).Create(&row).Error; err != nil {
		return err
	}
	return updateOptionMap(key, value)
}

// DisableLegacyAlertChannel serializes a legacy failure with a protection-mode
// change. The policy check and status write must share the channel row lock;
// checking in service before UpdateChannelStatus leaves a widening race.
func DisableLegacyAlertChannel(ctx context.Context, channelID int, usingKey, reason string) bool {
	if !alertControlsEnabled() {
		return UpdateChannelStatus(channelID, usingKey, common.ChannelStatusAutoDisabled, reason)
	}
	polling := GetChannelPollingLock(channelID)
	polling.Lock()
	defer polling.Unlock()
	var channel Channel
	changed := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx).First(&channel, channelID).Error; err != nil {
			return err
		}
		var policy AlertChannelPolicy
		if err := tx.First(&policy, channelID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if policy.ProtectionMode == "scoped" || !channel.GetAutoBan() || channel.Status == common.ChannelStatusManuallyDisabled || channel.Status == common.ChannelStatusAutoDisabled {
			return nil
		}
		if channel.ChannelInfo.IsMultiKey {
			handlerMultiKeyUpdate(&channel, usingKey, common.ChannelStatusAutoDisabled, reason)
		} else {
			info := channel.GetOtherInfo()
			info["status_reason"], info["status_time"] = reason, common.GetTimestamp()
			channel.SetOtherInfo(info)
			channel.Status = common.ChannelStatusAutoDisabled
		}
		updates := map[string]any{"status": channel.Status, "other_info": channel.OtherInfo}
		if channel.ChannelInfo.IsMultiKey {
			updates["channel_info"] = channel.ChannelInfo
		}
		if err := tx.Model(&Channel{}).Where("id = ?", channelID).Updates(updates).Error; err != nil {
			return err
		}
		changed = true
		return tx.Model(&Ability{}).Where("channel_id = ?", channelID).Update("enabled", channel.Status == common.ChannelStatusEnabled).Error
	})
	if err != nil || !changed {
		return false
	}
	if common.MemoryCacheEnabled {
		CacheUpdateChannel(&channel)
	}
	return true
}

// CommitScopedLegacyProtection preserves the existing single-error protection
// after Root explicitly changes its scope. It never edits channel-wide status.
func CommitScopedLegacyProtection(ctx context.Context, channelID int, requested string) (*AlertDisableHold, error) {
	var hold *AlertDisableHold
	err := withAlertAdmissionChange(ctx, channelID, 0, true, func(tx *gorm.DB) error {
		var channel Channel
		if err := lockForUpdate(tx).First(&channel, channelID).Error; err != nil {
			return err
		}
		var policy AlertChannelPolicy
		if err := lockForUpdate(tx).First(&policy, channelID).Error; err != nil {
			return err
		}
		if policy.ProtectionMode != "scoped" {
			return ErrAlertConflict
		}
		if !channel.GetAutoBan() {
			return nil
		}
		key, _, version := ResolveChannelModelIdentity(&channel, requested)
		targetKey := AlertIdentity("channel_model", channelID, "routing", key)
		var existing AlertDisableHold
		result := tx.Where("target_key = ? AND rule_id = 0 AND active = ?", targetKey, true).Limit(1).Find(&existing)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 {
			return nil
		}
		now := time.Now().UnixMilli()
		hold = &AlertDisableHold{DedupKey: AlertIdentity("legacy-scoped", targetKey, common.GetUUID()), TargetKey: targetKey, TargetType: "channel_model", TargetName: channel.Name + " / " + key, ChannelID: channelID, ModelKey: key, Active: true, Platform: true, ConfigVersion: version, Recovery: `{"mode":"manual"}`, CreatedAt: now}
		if err := tx.Create(hold).Error; err != nil {
			return err
		}
		return tx.Create(&AlertAudit{Operation: "legacy.scoped_hold", ObjectID: hold.ID, CreatedAt: now}).Error
	})
	return hold, err
}

// WithQuotaAlertLease limits each original quota notifier to a single
// concurrent sender across gateway instances.
func WithQuotaAlertLease(ctx context.Context, kind, objectID string, work func(context.Context) error) error {

	owner := common.GetUUID()
	key := AlertIdentity("quota-notification-runner", kind, objectID)
	acquired, err := AcquireResourceLease(ctx, key, owner, time.Now().Add(35*time.Second).Unix())
	if err != nil {
		return err
	}
	if !acquired {
		return ErrAlertConflict
	}
	defer func() {
		release, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ReleaseResourceLease(release, key, owner)
	}()
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return work(bounded)
}
