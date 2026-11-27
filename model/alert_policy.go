package model

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const AlertPolicyOption = "AlertCenterPolicy"

var AlertHistoryTables = [...]string{"alert_observations", "alert_metric_minutes", "alert_coverage_minutes", "alert_event_evidence", "alert_delivery_summaries"}

type AlertPolicy struct {
	IsolatedLogStorage     bool   `json:"isolated_log_storage"`
	Revision               int64  `json:"revision"`
	Mode                   string `json:"mode"`
	RetentionHours         int64  `json:"retention_hours"`
	CleanupIntervalMinutes int64  `json:"cleanup_interval_minutes"`
	SampleChannelIDs       []int  `json:"sample_channel_ids"`
	SampleBPS              int    `json:"sample_bps"`
}

func DefaultAlertPolicy() AlertPolicy {
	return AlertPolicy{Mode: "off", RetentionHours: 72, CleanupIntervalMinutes: 60}
}

func (p AlertPolicy) Validate() error {
	switch p.Mode {
	case "off", "observe", "notify", "actions":
	default:
		return errors.New("invalid alert mode")
	}
	if p.RetentionHours <= 0 || p.RetentionHours > math.MaxInt64/int64(time.Hour) || p.CleanupIntervalMinutes <= 0 || p.CleanupIntervalMinutes > math.MaxInt64/int64(time.Minute) || p.SampleBPS < 0 || p.SampleBPS > 10000 || len(p.SampleChannelIDs) > 500 || p.Revision < 0 {
		return errors.New("invalid alert policy")
	}
	for _, id := range p.SampleChannelIDs {
		if id <= 0 {
			return errors.New("invalid sample channel")
		}
	}
	return nil
}

func LoadAlertPolicy(ctx context.Context) (AlertPolicy, error) {
	p := DefaultAlertPolicy()
	var row Option
	r := DB.WithContext(ctx).Where(map[string]any{"key": AlertPolicyOption}).Limit(1).Find(&row)
	if r.Error != nil || r.RowsAffected == 0 {
		return p, r.Error
	}
	if err := common.UnmarshalJsonStr(row.Value, &p); err != nil {
		return p, err
	}
	return p, p.Validate()
}

func SaveAlertPolicy(ctx context.Context, policy AlertPolicy) (AlertPolicy, error) {
	if err := policy.Validate(); err != nil {
		return policy, err
	}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		initial, err := common.Marshal(DefaultAlertPolicy())
		if err != nil {
			return err
		}
		row := Option{Key: AlertPolicyOption, Value: string(initial)}
		if err = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return err
		}
		if err = lockForUpdate(tx).Where(map[string]any{"key": AlertPolicyOption}).Take(&row).Error; err != nil {
			return err
		}
		var current AlertPolicy
		if err = common.UnmarshalJsonStr(row.Value, &current); err != nil {
			return err
		}
		if current.Revision != policy.Revision || current.Revision == math.MaxInt64 {
			return ErrAlertConflict
		}
		policy.Revision++
		next, err := common.Marshal(policy)
		if err != nil {
			return err
		}
		return tx.Model(&row).Update("value", string(next)).Error
	})
	return policy, err
}
