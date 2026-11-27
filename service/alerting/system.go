package alerting

import (
	"context"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/model"
)

func systemMetric(metric string) bool {
	return slices.Contains([]string{"task_failure_count", "task_overdue", "evaluation_lag", "source_lag", "delivery_backlog"}, metric)
}

func measureSystem(ctx context.Context, spec model.AlertRuleSpec, m Measurement, now time.Time) (Measurement, error) {
	c := spec.Condition
	switch c.Metric {
	case "task_failure_count", "task_overdue":
		query := model.DB.WithContext(ctx).Model(&model.SystemTask{})
		if c.TaskType != "" {
			query = query.Where("type = ?", c.TaskType)
		}
		if c.Metric == "task_failure_count" {
			query = query.Where("status = ? AND updated_at >= ? AND updated_at < ?", model.SystemTaskStatusFailed, m.WindowStart/1000, m.WindowEnd/1000)
		} else {
			// Only accepted work creates an obligation. An idle on-demand
			// poller with no pending business is never declared overdue.
			query = query.Where("status IN ? AND created_at <= ?", []model.SystemTaskStatus{model.SystemTaskStatusPending, model.SystemTaskStatusRunning}, (now.UnixMilli()-c.DeadlineMS)/1000)
		}
		if err := query.Count(&m.Value).Error; err != nil {
			return m, err
		}
	case "delivery_backlog":
		if err := model.DB.WithContext(ctx).Model(&model.AlertJob{}).Where("kind = ? AND status IN ? AND available_at <= ?", "notify", []string{"pending", "retry_wait", "running"}, now.UnixMilli()).Count(&m.Value).Error; err != nil {
			return m, err
		}
	case "evaluation_lag":
		var latest int64
		if err := model.DB.WithContext(ctx).Model(&model.AlertRule{}).Select("COALESCE(MAX(last_evaluated_at),0)").Where("enabled = ?", true).Scan(&latest).Error; err != nil {
			return m, err
		}
		if latest == 0 {
			m.Status = "warming_up"
			return m, nil
		}
		m.Value = max(now.UnixMilli()-latest, 0)
	case "source_lag":
		end, status, reason, err := SourceWatermark(ctx, now)
		if err != nil {
			return m, err
		}
		m.Status, m.Reason = status, reason
		m.Value = max(now.UnixMilli()-end, 0)
	default:
		return m, ErrInvalid
	}
	m.Samples = 1
	return m, nil
}
