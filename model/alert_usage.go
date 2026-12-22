package model

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AlertUsageObservation copies settled facts. It never derives usage or writes
// wallet, token quota, UID budget, or quota_data counters.
func AlertUsageObservation(event QuotaDataEvent) AlertObservation {
	d := event.Delta
	return AlertObservation{
		Namespace: "usage", SourceID: event.EventID,
		Kind: "settlement", OccurredAt: event.OccurredAt * 1000,
		UserID: d.UserID, TokenID: d.TokenId, ChannelID: d.ChannelId, ModelKey: d.ModelName,
		Quota: int64(d.Quota), RequestCount: int64(d.Count), InputTokens: int64(d.PromptTokens), OutputTokens: int64(d.CompletionTokens),
		CachedTokens: int64(d.CachedTokens), CacheWrite5mTokens: int64(d.ClaudeCacheCreation5mTokens),
		CacheWrite1hTokens: int64(d.ClaudeCacheCreation1hTokens), NodeID: d.NodeName,
		ClientUserID: d.ClientUserId, ClientScenario: d.ClientScenairo, ProjectName: d.ProjectName, PlanID: d.PlanId,
	}
}

func AcceptAlertUsage(event QuotaDataEvent) error {
	if !common.AlertCollectionEnabled() {
		return nil
	}
	return EnqueueAlertObservation(context.Background(), AlertUsageObservation(event))
}

// AlertStatisticsReady checks bounded unsettled inputs before an authoritative
// balance is used to send a spending alert or disable a key.
func AlertStatisticsReady(ctx context.Context, since int64) (bool, error) {
	if !common.DataExportEnabled {
		return false, nil
	}
	var option Option
	r := DB.WithContext(ctx).Where(map[string]any{"key": alertStatisticsBoundary}).Limit(1).Find(&option)
	if r.Error != nil {
		return false, r.Error
	}
	if r.RowsAffected > 0 {
		boundary, e := strconv.ParseInt(option.Value, 10, 64)
		if e != nil || since < boundary {
			return false, e
		}
	}
	if !LocalAlertStatisticsReady() {
		return false, nil
	}
	// A rolling upgrade can leave v1 consumers working alongside v2.
	// Read their progress only for authoritative decisions. Never acknowledge
	// old messages or let a legacy backlog prevent the API from starting.
	db := DB.WithContext(ctx)
	if quotaQueue == nil || db.Migrator().HasTable(&QuotaDataEventRecord{}) {
		var pending []string
		err := db.Model(&QuotaDataEventRecord{}).
			Where("state IN ? OR (state = ? AND (source = ? OR created_at >= ? OR created_at IS NULL OR created_at = 0))",
				[]string{"pending", quotaSQLPending}, "quarantined", quotaSQLSource, since/1000).
			Limit(1).Pluck("event_id", &pending).Error
		if err != nil || len(pending) != 0 {
			return false, err
		}
	}
	if common.RedisEnabled && common.RDB != nil {
		const oldStream = "quota_data:v1:events"
		n, err := common.RDB.XLen(ctx, oldStream).Result()
		if err != nil || n != 0 {
			return false, err
		}
		group, err := common.RDB.XPending(ctx, oldStream, "quota-data-writers-v1").Result()
		if err != nil && !strings.HasPrefix(err.Error(), "NOGROUP") {
			return false, err
		}
		if err == nil && group.Count != 0 {
			return false, nil
		}
	}
	if q := quotaQueue; q != nil {
		// Capture once, so newly arriving traffic cannot move the target.
		var through [quotaPartitions]int64
		for i := range through {
			_, last, err := q.freeze(ctx, i+1, true)
			if err != nil {
				return false, err
			}
			through[i] = last
		}
		wait, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			var rows []QuotaDataBatchCheckpoint
			if err := DB.WithContext(wait).Where("epoch = ?", q.epoch).Order("partition_id").Find(&rows).Error; err != nil {
				return false, err
			}
			if len(rows) != quotaPartitions {
				return false, nil
			}
			ready := true
			for i, row := range rows {
				if row.PartitionID != i+1 || row.LastSeq < through[i] {
					ready = false
					break
				}
			}
			if ready {
				return true, nil
			}
			select {
			case <-wait.Done():
				return false, ctx.Err()
			case <-tick.C:
			}
		}
	}
	return true, nil
}

const alertStatisticsBoundary = "AlertStatisticsBoundary"

func LocalAlertStatisticsReady() bool {
	if quotaInitializing.Load() || quotaSpoolFailed.Load() {
		return false
	}
	f, err := os.Open(quotaDataSpoolDir())
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	defer f.Close()
	entries, e := f.ReadDir(256)
	if len(entries) == 256 || e != nil && !errors.Is(e, io.EOF) {
		return false
	}
	for _, entry := range entries {
		if (entry.IsDir() && entry.Name() == "quarantine") || strings.HasPrefix(entry.Name(), ".pending-") || strings.HasSuffix(entry.Name(), ".json") || strings.HasSuffix(entry.Name(), quotaSpoolSuffix) || strings.HasSuffix(entry.Name(), ".quarantined") {
			return false
		}
	}
	return true
}

func saveAlertStatisticsBoundary(tx *gorm.DB) error {
	row := Option{Key: alertStatisticsBoundary, Value: strconv.FormatInt(time.Now().UnixMilli(), 10)}
	return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoUpdates: clause.AssignmentColumns([]string{"value"})}).Create(&row).Error
}

// Seed lifetime counters from the same settled hourly buckets used for later
// confirmations. The fixed offset excludes spending before a rule generation.
func seedAlertSpending(tx *gorm.DB, rule AlertRule, s AlertRuleSpec) error {
	if !common.DataExportEnabled || s.Condition.Metric != "spend_net" || s.Condition.Window.Type != "cumulative" || s.Scope.Type != "account" && s.Scope.Type != "api_key" {
		return nil
	}
	var tokens []int
	q := tx.Model(&QuotaData{}).Where("user_id = ?", rule.OwnerUserID)
	switch s.Scope.Type {
	case "api_key":
		keys := tx.Model(&Token{}).Where("user_id = ?", rule.OwnerUserID)
		if !s.Scope.IncludeFuture || s.Scope.Selector != "all_owned" {
			keys = keys.Where("id IN ?", s.Scope.EntityIDs)
		}
		if err := keys.Order("id").Limit(501).Pluck("id", &tokens).Error; err != nil {
			return err
		}
		if len(tokens) == 0 || len(tokens) > 500 {
			return nil
		}
		q = q.Where("token_id IN ?", tokens)
	}
	var buckets []struct {
		TokenId int
		Quota   int64
	}
	if err := q.Select("token_id", "quota").Limit(10001).Find(&buckets).Error; err != nil {
		return err
	}
	if len(buckets) > 10000 {
		return nil
	}
	baselines := map[int]int64{}
	kind := s.Scope.Type
	switch {
	case kind == "account":
		baselines[rule.OwnerUserID] = 0
	case s.Scope.GroupMode == "aggregate":
		kind = "api_key_set"
		baselines[rule.OwnerUserID] = 0
	default:
		for _, id := range tokens {
			baselines[id] = 0
		}
	}
	for _, b := range buckets {
		id := rule.OwnerUserID
		if kind == "api_key" {
			id = b.TokenId
		}
		v := baselines[id]
		if b.Quota > 0 && v < math.MinInt64+b.Quota || b.Quota < 0 && v > math.MaxInt64+b.Quota {
			return ErrAlertConflict
		}
		baselines[id] = v - b.Quota
	}
	states := make([]AlertRuleState, 0, len(baselines))
	for id, offset := range baselines {
		states = append(states, AlertRuleState{ID: AlertIdentity("state", rule.ID, rule.Generation, kind, id, ""), RuleID: rule.ID, Generation: rule.Generation, TargetType: kind, TargetID: id, Status: "normal", CumulativeBaseQuota: &offset})
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(states, 24).Error
}
