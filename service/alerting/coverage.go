package alerting

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

// Bound each history query by event time, independently of the number of replicas.
// Each active producer can seal at most one row per minute and dimension.
const (
	maxAlertProducers = 100
	historyReadSpanMS = int64(4 * time.Hour / time.Millisecond)
)

func activeAlertBoots(ctx context.Context, at time.Time) ([]string, error) {
	var nodes []model.SystemInstance
	err := model.DB.WithContext(ctx).Select("info", "started_at").Where("last_seen_at >= ?", at.Unix()-model.SystemInstanceStaleAfterSeconds).Limit(maxAlertProducers + 1).Find(&nodes).Error
	if err != nil || len(nodes) == 0 || len(nodes) > maxAlertProducers {
		return nil, err
	}
	boots := make([]string, 0, len(nodes))
	for _, node := range nodes {
		// A new boot may have replaced a node-name row between closing the
		// minute and flushing it. Its predecessor cannot safely be excluded.
		if node.StartedAt >= at.Add(time.Minute).Unix() {
			return nil, nil
		}
		var v struct {
			Runtime struct {
				BootID string `json:"alerting_boot_id"`
			} `json:"runtime"`
		}
		if common.UnmarshalJsonStr(node.Info, &v) != nil || v.Runtime.BootID == "" || len(v.Runtime.BootID) > 64 || strings.Contains(v.Runtime.BootID, ",") {
			return nil, nil
		}
		boots = append(boots, v.Runtime.BootID)
	}
	slices.Sort(boots)
	return boots, nil
}

const minuteAcceptanceDelay = 35 * time.Second

// AcceptedMinuteEnd is the exclusive end of the newest sealed evaluation window.
func AcceptedMinuteEnd(now time.Time) time.Time {
	return now.Add(-minuteAcceptanceDelay).Truncate(time.Minute)
}

func SourceWatermark(ctx context.Context, now time.Time) (int64, string, string, error) {
	end := AcceptedMinuteEnd(now).UnixMilli()
	status, reason, err := WindowCoverage(ctx, end-60000, end, now)
	return end, status, reason, err
}

type coverageCacheKey struct{}
type coverageWindow struct {
	start, end, revision int64
	plan                 string
}

func WindowCoverage(ctx context.Context, start, end int64, now time.Time) (string, string, error) {
	db := model.AlertLogDB()
	if db == nil || start >= end || start%60000 != 0 || end%60000 != 0 {
		return "partial", "window_coverage", nil
	}
	policy, err := model.LoadAlertPolicy(ctx)
	if err != nil {
		return "unknown", "configuration_unavailable", err
	}
	if start < now.Add(-time.Duration(policy.RetentionHours)*time.Hour).UnixMilli() {
		return "partial", "history_expired", nil
	}
	gap, err := model.AlertHistoryGap(ctx, start, end)
	if err != nil || gap {
		return "partial", "history_removed", err
	}
	plan := activeMinutes.Load()
	if plan == nil {
		return "partial", "rule_snapshot_unavailable", nil
	}
	// Recheck cleanup and pending loss above on every evaluation. Complete sealed
	// rosters can be shared among rules evaluated during the same worker tick.
	cache, _ := ctx.Value(coverageCacheKey{}).(map[coverageWindow]bool)
	if fresh, _ := ctx.Value(freshMetricKey{}).(bool); fresh {
		cache = nil
	}
	w := coverageWindow{start, end, policy.Revision, plan.version}
	if cache[w] {
		return "complete", "", nil
	}
	for at := start; at < end; {
		until := at + min(end-at, historyReadSpanMS)
		reason, err := verifyCoverageMinutes(db.WithContext(ctx), at, until, policy.Revision, plan.version)
		if err != nil || reason != "" {
			return "partial", reason, err
		}
		at = until
	}
	if cache != nil && len(cache) < 128 {
		cache[w] = true
	}
	return "complete", "", nil
}

// Verify every expected boot in every sealed minute. Stream the rows so a large
// deployment needs neither an unbounded result slice nor a fixed window row cap.
func verifyCoverageMinutes(db *gorm.DB, start, end, revision int64, plan string) (string, error) {
	rows, err := db.Model(&model.AlertCoverageMinute{}).
		Select("occurred_at,boot_id,members,plan,revision,complete").
		Where("occurred_at >= ? AND occurred_at < ?", start, end).
		Order("occurred_at,boot_id").Rows()
	if err != nil {
		return "coverage_unavailable", err
	}
	defer rows.Close()
	expected := start
	var members string
	var roster []string
	index := 0
	for rows.Next() {
		var r model.AlertCoverageMinute
		if err := rows.Scan(&r.OccurredAt, &r.BootID, &r.Members, &r.Plan, &r.Revision, &r.Complete); err != nil {
			return "coverage_unavailable", err
		}
		if r.OccurredAt != expected {
			return "producer_not_covered", nil
		}
		if index == 0 && (roster == nil || r.Members != members) {
			members = r.Members
			roster = strings.Split(members, ",")
			if members == "" || len(roster) > maxAlertProducers {
				return "producer_not_covered", nil
			}
		}
		if !r.Complete || r.Revision != revision || r.Plan != plan || r.Members != members || roster[index] != r.BootID || index > 0 && roster[index-1] == r.BootID {
			return "window_coverage", nil
		}
		index++
		if index == len(roster) {
			expected += 60000
			index = 0
		}
	}
	if err := rows.Err(); err != nil {
		return "coverage_unavailable", err
	}
	if expected != end || index != 0 {
		return "producer_not_covered", nil
	}
	return "", nil
}
func UsageCoverage(ctx context.Context, now time.Time) (string, string, error) {
	end := AcceptedMinuteEnd(now).UnixMilli()
	return usageCoverageRange(ctx, end-60000, end)
}
func usageCoverageRange(ctx context.Context, start, end int64) (string, string, error) {
	db := model.AlertLogDB()
	if db == nil {
		return "partial", "usage_source_unavailable", nil
	}
	var records []string
	if err := db.WithContext(ctx).Model(&model.AlertCoverageMinute{}).Where("occurred_at >= ? AND occurred_at < ? AND usage_ready = ?", start, end, false).Limit(1).Pluck("id", &records).Error; err != nil {
		return "partial", "usage_source_unavailable", err
	}
	if len(records) > 0 {
		return "partial", "usage_input_backlog", nil
	}
	return "complete", "", nil
}
