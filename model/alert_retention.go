package model

import (
	"context"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const alertRetentionBatch = 256

// Receipts outlive the diagnostic rows so a replay cannot charge a metric twice,
// claim a second terminal outcome, or fill a gap in another producer's sequence.
type AlertObservationReceipt struct {
	Archived       bool
	ID             string  `gorm:"primaryKey;size:64"`
	PayloadHash    string  `gorm:"size:64"`
	TerminalKey    *string `gorm:"uniqueIndex;size:64"`
	BootID         string  `gorm:"size:64;uniqueIndex:idx_alert_receipt_position,priority:1"`
	SourceSequence *int64  `gorm:"uniqueIndex:idx_alert_receipt_position,priority:2"`
}

func (f AlertObservation) receipt() AlertObservationReceipt {
	r := AlertObservationReceipt{ID: f.ID, PayloadHash: f.PayloadHash, TerminalKey: f.TerminalKey}
	if f.Namespace == "health" && f.BootID != "" && f.SourceSequence > 0 {
		r.BootID, r.SourceSequence = f.BootID, &f.SourceSequence
	}
	return r
}

type AlertEventReceipt struct {
	DedupKey string `gorm:"primaryKey;size:64"`
	EventID  int64
	// An accepted daily report can advance a legacy scheduler on rollback.
	ReportRuleID    int64 `gorm:"index:idx_alert_report_receipt,priority:1"`
	ReportCreatedAt int64 `gorm:"index:idx_alert_report_receipt,priority:2"`
	ReportStart     int64
	ReportEnd       int64
}

// Only dimensions and numeric inputs to historical measurements survive expiry.
// Terminal latencies retain millisecond precision for exact ordered percentiles.
type AlertMetricHistory struct {
	ID                 string `gorm:"primaryKey;size:64"`
	Namespace          string `gorm:"size:24;index:idx_alert_history_time,priority:1"`
	Kind               string `gorm:"size:24;index:idx_alert_history_start,priority:1"`
	OccurredAt         int64  `gorm:"index:idx_alert_history_time,priority:2;index:idx_alert_history_user,priority:2;index:idx_alert_history_token,priority:2;index:idx_alert_history_channel,priority:2;index:idx_alert_history_model,priority:2"`
	UserID             int    `gorm:"index:idx_alert_history_user,priority:1"`
	TokenID            int    `gorm:"index:idx_alert_history_token,priority:1"`
	ChannelID          int    `gorm:"index:idx_alert_history_channel,priority:1"`
	ModelHash          string `gorm:"size:64;index:idx_alert_history_model,priority:1"`
	ModelKey           string `gorm:"type:text"`
	Protocol           string `gorm:"size:32"`
	Stream             bool
	ConfigVersion      string `gorm:"size:64"`
	Layer              string `gorm:"size:24"`
	SampleClass        string `gorm:"size:24"`
	Outcome            string `gorm:"size:16"`
	DurationMS         *int64
	TTFTMS             *int64 `gorm:"column:ttft_ms"`
	AttributionCovered bool
	SourceID           string `gorm:"size:64"`
	StartedAt          int64  `gorm:"index:idx_alert_history_start,priority:2"`
	Samples            int64
	Quota              int64
	RequestCount       int64
	InputTokens        int64
	OutputTokens       int64
	CachedTokens       int64
	CacheWrite5mTokens int64
	CacheWrite1hTokens int64
}

// AlertMetricRows applies indexed predicates inside each branch. UNION ALL sees
// one consistent snapshot even when cleanup moves a batch during an evaluation.
func AlertMetricRows(db *gorm.DB, filter func(*gorm.DB) *gorm.DB, columns string, withSamples bool) *gorm.DB {
	recentCols, historyCols := columns, columns
	if withSamples {
		recentCols += ", 1 AS samples"
		historyCols += ", samples"
	}
	recent := filter(db.Model(&AlertObservation{})).Select(recentCols)
	history := filter(db.Model(&AlertMetricHistory{})).Select(historyCols)
	return db.Table("(? UNION ALL ?) AS measurements", recent, history)
}

func alertLogRetentionDays() int {
	days := common.GetEnvOrDefault("ALERTING_LOG_RETENTION_DAYS", 3)
	if days < 1 {
		return 3
	}
	return min(days, int(math.MaxInt64/(24*time.Hour)))
}

// Old nodes read metrics and replay identities exclusively from the raw table.
// During a rolling upgrade wait until all online readers understand compaction.
func AlertLogReadersReady(ctx context.Context, now time.Time) (bool, error) {
	var infos []string
	if err := DB.WithContext(ctx).Model(&SystemInstance{}).Where("last_seen_at >= ?", now.Unix()-SystemInstanceStaleAfterSeconds).Pluck("info", &infos).Error; err != nil {
		return false, err
	}
	for _, info := range infos {
		var node struct {
			Runtime struct {
				AlertMetricHistory bool `json:"alert_metric_history"`
			} `json:"runtime"`
		}
		if common.UnmarshalJsonStr(info, &node) != nil || !node.Runtime.AlertMetricHistory {
			return false, nil
		}
	}
	return len(infos) > 0, nil
}

// CleanAlertLogBatch moves the minimum inputs needed for historical metrics
// before erasing raw diagnostics. A committed batch can be retried on any node.
func CleanAlertLogBatch(ctx context.Context, now time.Time) (bool, error) {
	cutoff := now.Add(-time.Duration(alertLogRetentionDays()) * 24 * time.Hour).UnixMilli()
	// Replay can start seven days ago and include two one-day traffic windows.
	trafficCutoff := now.Add(-9 * 24 * time.Hour).UnixMilli()
	full := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := LockAlertOwner(tx, 0); err != nil {
			return err
		}
		var facts []AlertObservation
		if err := tx.Where("occurred_at < ?", cutoff).Order("occurred_at, id").Limit(alertRetentionBatch).Find(&facts).Error; err != nil {
			return err
		}
		if len(facts) > 0 {
			full = len(facts) == alertRetentionBatch
			if err := compactAlertObservations(tx, facts, trafficCutoff); err != nil {
				return err
			}
		}
		var traffic []string
		if err := tx.Model(&AlertMetricHistory{}).Where("kind = ? AND started_at < ?", "traffic_start", trafficCutoff).Limit(alertRetentionBatch).Pluck("id", &traffic).Error; err != nil {
			return err
		}
		if len(traffic) > 0 {
			full = full || len(traffic) == alertRetentionBatch
			if err := tx.Where("id IN ?", traffic).Delete(&AlertMetricHistory{}).Error; err != nil {
				return err
			}
		}
		for _, log := range []any{&AlertJobAttempt{}, &AlertAudit{}} {
			var ids []int64
			if err := tx.Model(log).Where("created_at < ?", cutoff).Limit(alertRetentionBatch).Pluck("id", &ids).Error; err != nil {
				return err
			}
			if len(ids) > 0 {
				full = full || len(ids) == alertRetentionBatch
				if err := tx.Where("id IN ?", ids).Delete(log).Error; err != nil {
					return err
				}
			}
		}
		var dead []string
		if err := tx.Model(&AlertDeadLetter{}).Where("created_at < ?", cutoff).Limit(alertRetentionBatch).Pluck("id", &dead).Error; err != nil {
			return err
		}
		if len(dead) > 0 {
			full = full || len(dead) == alertRetentionBatch
			if err := tx.Where("id IN ?", dead).Delete(&AlertDeadLetter{}).Error; err != nil {
				return err
			}
		}
		more, err := expireAlertEvents(tx, cutoff)
		full = full || more
		return err
	})
	return full, err
}

func compactAlertObservations(tx *gorm.DB, facts []AlertObservation, trafficCutoff int64) error {
	ids := make([]string, 0, len(facts))
	receipts := make([]AlertObservationReceipt, 0, len(facts))
	var terminals []string
	var metrics []AlertMetricHistory
	var usageIDs []string
	traffic := make(map[string]AlertMetricHistory)
	for _, f := range facts {
		ids = append(ids, f.ID)
		receipt := f.receipt()
		receipt.Archived = true
		receipts = append(receipts, receipt)
		if f.Namespace == "usage" {
			usageIDs = append(usageIDs, f.ID)
			continue
		}
		m := AlertMetricHistory{
			ID: f.ID, Namespace: f.Namespace, Kind: f.Kind, OccurredAt: f.OccurredAt,
			UserID: f.UserID, TokenID: f.TokenID, ChannelID: f.ChannelID, ModelHash: f.ModelHash,
			Protocol: f.Protocol, Stream: f.Stream, Layer: f.Layer, ConfigVersion: f.ConfigVersion,
			SampleClass: f.SampleClass, Samples: 1,
		}
		if f.Kind == "finished" || f.SampleClass == "unsupported" {
			m.ModelKey, m.Outcome = f.ModelKey, f.Outcome
			m.DurationMS, m.TTFTMS, m.AttributionCovered = f.DurationMS, f.TTFTMS, f.AttributionCovered
			metrics = append(metrics, m)
		}
		if f.Kind == "finished" {
			terminals = append(terminals, f.SourceID)
		}
		if f.SampleClass == "production" && f.UserID > 0 && f.StartedAt >= trafficCutoff {
			key := AlertIdentity("traffic_start", f.SourceID, f.StartedAt, f.Layer, f.UserID, f.TokenID, f.ChannelID, f.ModelHash, f.Protocol, f.Stream, f.ConfigVersion)
			if _, exists := traffic[key]; !exists { // the batch is ordered by occurrence
				m.ID, m.Kind, m.SourceID, m.StartedAt = key, "traffic_start", f.SourceID, f.StartedAt
				traffic[key] = m
			}
		}
	}
	// Match the ingestion lock order: lifecycle rows, then receipts by ID.
	if len(terminals) > 0 {
		var retired []string
		if err := lockForUpdate(tx).Model(&AlertLifecycle{}).Where("id IN ? AND finished_at > 0", terminals).Order("id").Pluck("id", &retired).Error; err != nil {
			return err
		}
		if len(retired) > 0 {
			if err := tx.Where("id IN ?", retired).Delete(&AlertLifecycle{}).Error; err != nil {
				return err
			}
		}
	}
	slices.SortFunc(receipts, func(a, b AlertObservationReceipt) int { return strings.Compare(a.ID, b.ID) })
	// Rows from before the retention migration have no separate receipt yet.
	archive := clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.Assignments(map[string]any{"archived": true})}
	if err := tx.Clauses(archive).CreateInBatches(receipts, 100).Error; err != nil {
		return err
	}
	if len(usageIDs) > 0 {
		// Settlements have second-resolution timestamps. Group on the exact time
		// and every supported filter so a mid-period migration or refund stays exact.
		const dimensions = "namespace, occurred_at, user_id, token_id, channel_id, model_hash, protocol, stream"
		var totals []AlertMetricHistory
		err := tx.Model(&AlertObservation{}).Where("id IN ?", usageIDs).Group(dimensions).
			Select(dimensions + ", MIN(id) AS id, COUNT(*) AS samples, SUM(quota) AS quota, SUM(request_count) AS request_count, SUM(input_tokens) AS input_tokens, SUM(output_tokens) AS output_tokens, SUM(cached_tokens) AS cached_tokens, SUM(cache_write5m_tokens) AS cache_write5m_tokens, SUM(cache_write1h_tokens) AS cache_write1h_tokens").Scan(&totals).Error
		if err != nil {
			return err
		}
		metrics = append(metrics, totals...)
	}
	if len(traffic) > 0 {
		// Keep the first qualifying metadata for each set of dimensions, even
		// if a long stream spans batches or earlier metadata arrives late.
		var previous []AlertMetricHistory
		if err := tx.Select("id", "occurred_at").Where("id IN ?", slices.Collect(maps.Keys(traffic))).Find(&previous).Error; err != nil {
			return err
		}
		for _, row := range previous {
			if earlier := traffic[row.ID].OccurredAt; earlier < row.OccurredAt {
				if err := tx.Model(&row).Update("occurred_at", earlier).Error; err != nil {
					return err
				}
			}
			delete(traffic, row.ID)
		}
		for _, row := range traffic {
			metrics = append(metrics, row)
		}
	}
	if len(metrics) > 0 {
		if err := tx.CreateInBatches(metrics, 25).Error; err != nil {
			return err
		}
	}
	if err := tx.Where("kind = ? AND reference IN ?", "projection", ids).Delete(&AlertOutbox{}).Error; err != nil {
		return err
	}
	return tx.Where("id IN ?", ids).Delete(&AlertObservation{}).Error
}

// LockAlertEvent serializes manual retargeting with expiry of the event and its jobs.
func LockAlertEvent(tx *gorm.DB, id int64) error {
	return lockForUpdate(tx).Select("id").First(&AlertEvent{}, id).Error
}

func expireAlertEvents(tx *gorm.DB, cutoff int64) (bool, error) {
	// An open incident and a delivery in progress can still need the event evidence.
	inUse := tx.Model(&AlertJob{}).Select("1").Where("event_id = alert_events.id AND (status IN ? OR created_at >= ? OR updated_at >= ?)", []string{"pending", "retry_wait", "running"}, cutoff, cutoff)
	open := tx.Model(&AlertIncident{}).Select("1").Where("id = alert_events.incident_id AND closed_at = 0 AND (status = ? OR severity IN ?)", "firing", []string{"P0", "P1"})
	held := tx.Model(&AlertDisableHold{}).Select("1").Where("alert_events.incident_id > 0 AND incident_id = alert_events.incident_id AND active = ?", true)
	var events []AlertEvent
	if err := lockForUpdate(tx).Model(&AlertEvent{}).Where("created_at < ?", cutoff).
		Where("NOT EXISTS (?) AND NOT EXISTS (?) AND NOT EXISTS (?)", inUse, open, held).
		Select("id, dedup_key, rule_id, kind, created_at, CASE WHEN kind IN ? THEN evidence ELSE '' END AS evidence", []string{"report", "report_revision"}).Order("created_at, id").Limit(alertRetentionBatch).Find(&events).Error; err != nil || len(events) == 0 {
		return false, err
	}
	ids := make([]int64, 0, len(events))
	for _, row := range events {
		ids = append(ids, row.ID)
	}
	// Recheck under the job locks in case a manual retry won the race.
	var jobs []AlertJob
	if err := lockForUpdate(tx).Select("id", "event_id", "kind", "accepted_at", "status", "created_at", "updated_at").Where("event_id IN ?", ids).Find(&jobs).Error; err != nil {
		return false, err
	}
	protected := map[int64]bool{}
	accepted := map[int64]bool{}
	for _, job := range jobs {
		if job.Kind == "notify" && job.AcceptedAt > 0 {
			accepted[job.EventID] = true
		}
		if slices.Contains([]string{"pending", "retry_wait", "running"}, job.Status) || job.CreatedAt >= cutoff || job.UpdatedAt >= cutoff {
			protected[job.EventID] = true
		}
	}
	ids = slices.DeleteFunc(ids, func(id int64) bool { return protected[id] })
	if len(ids) == 0 {
		return false, nil
	}
	var jobIDs []int64
	var refs []string
	for _, job := range jobs {
		if !protected[job.EventID] {
			jobIDs = append(jobIDs, job.ID)
			refs = append(refs, strconv.FormatInt(job.ID, 10))
		}
	}
	for chunk := range slices.Chunk(jobIDs, alertRetentionBatch) {
		if err := tx.Where("job_id IN ?", chunk).Delete(&AlertJobAttempt{}).Error; err != nil {
			return false, err
		}
		if err := tx.Where("id IN ?", chunk).Delete(&AlertJob{}).Error; err != nil {
			return false, err
		}
	}
	for chunk := range slices.Chunk(refs, alertRetentionBatch) {
		if err := tx.Where("kind IN ? AND reference IN ?", []string{"action", "notify"}, chunk).Delete(&AlertOutbox{}).Error; err != nil {
			return false, err
		}
	}
	// Keep the unique event identity to prevent a replay from sending a second notification.
	receipts := make([]AlertEventReceipt, 0, len(ids))
	for _, event := range events {
		if protected[event.ID] {
			continue
		}
		r := AlertEventReceipt{DedupKey: event.DedupKey, EventID: event.ID}
		if accepted[event.ID] && (event.Kind == "report" || event.Kind == "report_revision") {
			var evidence struct {
				Measurement struct {
					WindowStart int64 `json:"window_start"`
					WindowEnd   int64 `json:"window_end"`
				} `json:"measurement"`
			}
			r.ReportRuleID, r.ReportCreatedAt = event.RuleID, event.CreatedAt
			if common.UnmarshalJsonStr(event.Evidence, &evidence) != nil {
				r.ReportStart = -1
			} else {
				r.ReportStart, r.ReportEnd = evidence.Measurement.WindowStart, evidence.Measurement.WindowEnd
			}
		}
		receipts = append(receipts, r)
	}
	if err := tx.CreateInBatches(receipts, 100).Error; err != nil {
		return false, err
	}
	err := tx.Where("id IN ?", ids).Delete(&AlertEvent{}).Error
	return len(ids) == alertRetentionBatch, err
}
