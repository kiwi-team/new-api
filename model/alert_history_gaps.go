package model

import (
	"cmp"
	"context"
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"math"
	"slices"
	"strconv"
	"time"
)

// RecordAlertCollectionGap is called off the request path after a sealed
// minute receives a late fact. The minute of the first affected window fixes
// the durable identity. Within that minute all boots can only extend its end.
func RecordAlertCollectionGap(ctx context.Context, start, end int64) error {
	if start < 0 || end <= start || end > math.MaxInt64-59999 {
		return errors.New("invalid alert coverage interval")
	}
	start = start / 60000 * 60000
	end = (end + 59999) / 60000 * 60000
	db := historyStateDB()
	if db == nil {
		return ErrAlertHistoryUnavailable
	}
	id := AlertIdentity("late_input", start)
	key := AlertRedisKey("confirmed-gap:" + id)
	if common.RDB != nil {
		if covered, err := common.RDB.Get(ctx, key).Int64(); err == nil && covered >= end {
			return nil
		}
	}
	pending := AlertRedisKey("uncommitted-coverage-gaps")
	if common.RDB != nil {
		// A failed or ambiguous SQL write must not turn a known gap back into
		// a zero-traffic window. Leave the Redis hint until durable confirmation.
		_ = redis.NewScript(`local old=tonumber(redis.call('ZSCORE',KEYS[1],ARGV[1]) or 0);if tonumber(ARGV[2])>old then redis.call('ZADD',KEYS[1],ARGV[2],ARGV[1]) end;return 1`).Run(ctx, common.RDB, []string{pending}, start, end).Err()
	}
	work, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	t := AlertCleanupTask{ID: id, Kind: "collection_gap", Status: "done", GapStart: start, GapEnd: end}
	// The backing state store is relational, including for ClickHouse where
	// this persisted safety state survives TTL and background mutations.
	err := db.WithContext(work).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.Assignments(map[string]any{"gap_end": gorm.Expr("CASE WHEN alert_cleanup_tasks.gap_end < ? THEN ? ELSE alert_cleanup_tasks.gap_end END", end, end)})}).Create(&t).Error
	if err != nil {
		return err
	}
	if common.RDB != nil {
		_ = redis.NewScript(`local watermark=tonumber(redis.call('ZSCORE',KEYS[1],ARGV[1]) or 0);if watermark<=tonumber(ARGV[2]) then redis.call('ZREM',KEYS[1],ARGV[1]) end;return 1`).Run(work, common.RDB, []string{pending}, start, end).Err()
		_ = common.RDB.Set(work, key, end, time.Hour).Err()
	}
	return nil
}

func AlertHistoryGap(ctx context.Context, start, end int64) (bool, error) {
	db := historyStateDB()
	if db == nil {
		return true, nil
	}
	if common.RDB != nil {
		hints, err := common.RDB.ZRangeByScore(ctx, AlertRedisKey("uncommitted-coverage-gaps"), &redis.ZRangeBy{Min: "(" + strconv.FormatInt(start, 10), Max: "+inf", Count: 129}).Result()
		if err != nil {
			return true, err
		}
		if len(hints) > 128 {
			return true, nil
		}
		for _, hint := range hints {
			since, e := strconv.ParseInt(hint, 10, 64)
			if e != nil || since < end {
				return true, nil
			}
		}
	}
	var ids []string
	err := db.WithContext(ctx).Model(&AlertCleanupTask{}).Where("gap_end > ? AND gap_start < ?", start, end).Limit(1).Pluck("id", &ids).Error
	return len(ids) > 0, err
}

type alertGapView struct {
	StartAt int64  `json:"start_at"`
	EndAt   int64  `json:"end_at"`
	Reason  string `json:"reason"`
}

func recentAlertHistoryGaps(ctx context.Context, state, history *gorm.DB) ([]alertGapView, bool) {
	gaps := []alertGapView{}
	if state == nil || history == nil {
		return gaps, true
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	policy, err := LoadAlertPolicy(ctx)
	if err != nil {
		return gaps, true
	}
	now := time.Now()
	end := now.UnixMilli()
	start := now.Add(-time.Duration(policy.RetentionHours) * time.Hour).UnixMilli()
	var markers []AlertCleanupTask
	partial := false
	err = state.WithContext(ctx).Select("kind,gap_start,gap_end").Where("gap_end > ? AND gap_start < ?", start, end).Order("gap_end DESC").Limit(20).Find(&markers).Error
	if err != nil {
		partial = true
	} else {
		for _, r := range markers {
			reason := "history_cleanup"
			if r.Kind == "collection_gap" {
				reason = "late_input"
			}
			gaps = append(gaps, alertGapView{max(start, r.GapStart), min(end, r.GapEnd), reason})
		}
	}
	var minutes []int64
	query := "SELECT DISTINCT occurred_at FROM alert_coverage_minutes WHERE complete = ? AND occurred_at >= ? AND occurred_at < ? ORDER BY occurred_at DESC LIMIT 20"
	if history.Dialector.Name() == "clickhouse" {
		query += " SETTINGS max_threads=1,max_execution_time=1,max_rows_to_read=65536"
	}
	if err = history.WithContext(ctx).Raw(query, false, start, end).Scan(&minutes).Error; err != nil {
		partial = true
	} else {
		for _, at := range minutes {
			gaps = append(gaps, alertGapView{at, min(end, at+60000), "partial_coverage"})
		}
	}
	if common.RDB != nil {
		hits, e := common.RDB.ZRevRangeByScoreWithScores(ctx, AlertRedisKey("uncommitted-coverage-gaps"), &redis.ZRangeBy{Min: "(" + strconv.FormatInt(start, 10), Max: "+inf", Count: 20}).Result()
		if e != nil {
			partial = true
		} else {
			for _, h := range hits {
				key, ok := h.Member.(string)
				if !ok {
					continue
				}
				at, e := strconv.ParseInt(key, 10, 64)
				if e == nil && at < end {
					gaps = append(gaps, alertGapView{max(start, at), min(end, int64(h.Score)), "pending_gap"})
				}
			}
		}
	}
	slices.SortFunc(gaps, func(a, b alertGapView) int {
		if c := cmp.Compare(b.EndAt, a.EndAt); c != 0 {
			return c
		}
		if c := cmp.Compare(b.StartAt, a.StartAt); c != 0 {
			return c
		}
		return cmp.Compare(a.Reason, b.Reason)
	})
	gaps = slices.Compact(gaps)
	return gaps[:min(20, len(gaps))], partial
}
