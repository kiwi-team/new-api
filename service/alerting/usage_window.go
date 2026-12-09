package alerting

import (
	"context"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

// quota_data stores hour-aligned settled buckets. Refuse an unrepresentable
// boundary and cap the number of buckets fetched for a single target.
func authoritativeUsage(ctx context.Context, s model.AlertRuleSpec, t MonitoredTarget, start, end int64) (ReportUsage, []ReportUsage, bool, error) {
	var total ReportUsage
	if !common.DataExportEnabled || start%3600000 != 0 || end%3600000 != 0 || s.Condition.Protocol != "" || s.Condition.Stream != nil {
		return total, nil, false, nil
	}
	if start > 0 {
		ready, err := model.AlertStatisticsReady(ctx, start)
		if err != nil || !ready {
			return total, nil, false, err
		}
	}
	var db *gorm.DB
	switch t.Type {
	case "account", "api_key_set":
		db = model.DB.WithContext(ctx).Where("user_id = ?", t.ID)
	case "api_key":
		if t.OwnerUserID <= 0 {
			return total, nil, false, nil
		}
		db = model.DB.WithContext(ctx).Where("user_id = ? AND token_id = ?", t.OwnerUserID, t.ID)
	default:
		return total, nil, false, nil
	}
	if t.Type == "api_key_set" && (!s.Scope.IncludeFuture || s.Scope.Selector != "all_owned") {
		db = db.Where("token_id IN ?", s.Scope.EntityIDs)
	}
	if start > 0 {
		db = db.Where("created_at >= ?", start/1000)
	}
	if end > 0 {
		db = db.Where("created_at < ?", end/1000)
	}
	var rows []model.QuotaData
	if err := db.Select("token_id", "quota", "count", "prompt_tokens", "completion_tokens", "cached_tokens", "claude_cache_creation5m_tokens", "claude_cache_creation1h_tokens").Limit(10001).Find(&rows).Error; err != nil {
		return total, nil, false, err
	}
	if len(rows) > 10000 {
		return total, nil, false, nil
	}
	keys := map[int]*ReportUsage{}
	for _, r := range rows {
		x := keys[r.TokenId]
		if x == nil {
			x = &ReportUsage{TokenID: r.TokenId}
			keys[r.TokenId] = x
		}
		for _, v := range []*ReportUsage{&total, x} {
			for _, pair := range []struct {
				dst *int64
				add int
			}{{&v.Quota, r.Quota}, {&v.Requests, r.Count}, {&v.InputTokens, r.PromptTokens}, {&v.OutputTokens, r.CompletionTokens}, {&v.CachedTokens, r.CachedTokens}, {&v.CacheWrite5mTokens, r.ClaudeCacheCreation5mTokens}, {&v.CacheWrite1hTokens, r.ClaudeCacheCreation1hTokens}} {
				a := int64(pair.add)
				if a > 0 && *pair.dst > math.MaxInt64-a || a < 0 && *pair.dst < math.MinInt64-a {
					return ReportUsage{}, nil, false, ErrInvalid
				}
				*pair.dst += a
			}
		}
	}
	detail := make([]ReportUsage, 0, len(keys))
	for _, key := range keys {
		detail = append(detail, *key)
	}
	return total, detail, true, nil
}
func confirmedSpend(ctx context.Context, rule model.AlertRule, s model.AlertRuleSpec, t MonitoredTarget, now time.Time) (int64, bool, error) {
	start, end, _, err := WindowBounds(rule, s.Condition, now)
	if err != nil {
		return 0, false, err
	}
	var offset int64
	if s.Condition.Window.Type == "cumulative" {
		var state model.AlertRuleState
		err = model.DB.WithContext(ctx).Select("cumulative_base_quota").Where("id = ?", model.AlertIdentity("state", rule.ID, rule.Generation, t.Type, t.ID, t.Model)).Limit(1).Find(&state).Error
		if err != nil {
			return 0, false, err
		}
		if state.CumulativeBaseQuota == nil && t.Type == "api_key" && s.Scope.IncludeFuture {
			var token model.Token
			if err := model.DB.WithContext(ctx).Select("id", "created_time").Where("id = ? AND user_id = ?", t.ID, t.OwnerUserID).Take(&token).Error; err != nil {
				return 0, false, err
			}
			if token.CreatedTime >= rule.EffectiveAt/1000 {
				start = 0
			}
		}
		if state.CumulativeBaseQuota != nil {
			offset = *state.CumulativeBaseQuota
			start = 0
		}
	}
	ready, e := model.AlertStatisticsReady(ctx, rule.EffectiveAt)
	if e != nil || !ready {
		return 0, false, e
	}
	// End at the currently committed balance. Start must match a bucket.
	if end != now.UnixMilli() {
		return 0, false, nil
	}
	v, _, ok, err := authoritativeUsage(ctx, s, t, start, 0)
	if err != nil || !ok {
		return 0, false, err
	}
	if offset > 0 && v.Quota > math.MaxInt64-offset || offset < 0 && v.Quota < math.MinInt64-offset {
		return 0, false, ErrInvalid
	}
	return v.Quota + offset, true, nil
}
