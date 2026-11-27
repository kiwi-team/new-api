package model

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrAlertConflict = errors.New("alert revision conflict")

func SaveAlertRule(ctx context.Context, row *AlertRule, expectedRevision int64) error {
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		newGeneration := row.ID == 0
		if row.ID == 0 {
			if err := LockAlertOwner(tx, row.OwnerUserID); err != nil {
				return err
			}
			var count int64
			if err := tx.Model(&AlertRule{}).Where("owner_user_id = ?", row.OwnerUserID).Count(&count).Error; err != nil {
				return err
			}
			if count >= int64(AlertRuleOwnerLimit()) {
				return ErrAlertConflict
			}
			row.Revision, row.Generation = 1, 1
			if err := tx.Create(row).Error; err != nil {
				return err
			}
		} else {
			var old AlertRule
			if err := lockForUpdate(tx).First(&old, row.ID).Error; err != nil {
				return err
			}
			if old.Revision != expectedRevision {
				return ErrAlertConflict
			}
			newGeneration = row.Generation != old.Generation
			row.Revision = old.Revision + 1
			row.CreatedBy, row.CreatedAt = old.CreatedBy, old.CreatedAt
			result := tx.Model(&AlertRule{}).Where("id = ? AND revision = ?", row.ID, expectedRevision).
				Select("owner_user_id", "updated_by", "name", "enabled", "revision", "generation", "effective_at", "next_evaluation_at", "evaluation_cursor", "config", "updated_at").Updates(row)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrAlertConflict
			}
			// Pausing keeps approved notices. Removing their recipients withdraws
			// that approval, including ready work held by a different worker.
			spec, err := AlertRuleConfig(*row)
			if err != nil {
				return err
			}
			allowed := append([]int64(nil), spec.Notify.TargetIDs...)
			allowed = append(allowed, spec.Acknowledgement.EscalationTargetIDs...)
			jobs := tx.Model(&AlertJob{}).Where("rule_id = ? AND kind = ? AND status IN ?", row.ID, "notify", []string{"pending", "retry_wait", "running"})
			if len(allowed) > 0 {
				jobs = jobs.Where("target_id NOT IN ?", allowed)
			}
			if err := jobs.Updates(map[string]any{"status": "canceled", "last_error": "authorization_revoked", "locked_by": "", "locked_until": 0, "updated_at": row.UpdatedAt}).Error; err != nil {
				return err
			}
			if err := reauthorizeAlertActions(tx, old, *row, spec); err != nil {
				return err
			}
		}
		if newGeneration {
			spec, err := AlertRuleConfig(*row)
			if err != nil {
				return err
			}
			if err = seedAlertSpending(tx, *row, spec); err != nil {
				return err
			}
		}
		if err := tx.Create(&AlertRuleRevision{RuleID: row.ID, Revision: row.Revision, Config: row.Config, CreatedBy: row.UpdatedBy, CreatedAt: row.UpdatedAt}).Error; err != nil {
			return err
		}
		return tx.Create(&AlertAudit{ActorID: row.UpdatedBy, OwnerUserID: row.OwnerUserID, Operation: "rule.save", ObjectID: row.ID, Revision: row.Revision, CreatedAt: row.UpdatedAt}).Error
	})
}

// A presentation edit is a newly approved revision of the same action policy.
// Requeue its live work under that revision, fencing any previously claimed
// worker. Event identity, expiry and attempt history remain unchanged.
func reauthorizeAlertActions(tx *gorm.DB, old, current AlertRule, spec AlertRuleSpec) error {
	if !old.Enabled || !current.Enabled || old.OwnerUserID != current.OwnerUserID || old.Generation != current.Generation || len(spec.Actions) == 0 {
		return nil
	}
	previous, err := AlertRuleConfig(old)
	if err != nil {
		return err
	}
	previous.Name, previous.Notify, previous.Acknowledgement = spec.Name, spec.Notify, spec.Acknowledgement
	previous.Severity, previous.Category = spec.Severity, spec.Category
	if AlertIdentity(previous) != AlertIdentity(spec) {
		return nil
	}
	var ids []int64
	if err := lockForUpdate(tx).Model(&AlertJob{}).
		Where("rule_id = ? AND rule_revision = ? AND kind = ? AND expires_at > ? AND status IN ?", current.ID, old.Revision, "action", current.UpdatedAt, []string{"pending", "retry_wait", "running"}).
		Pluck("id", &ids).Error; err != nil {
		return err
	}
	for start := 0; start < len(ids); start += 200 {
		batch := ids[start:min(start+200, len(ids))]
		result := tx.Model(&AlertJob{}).Where("id IN ? AND rule_revision = ?", batch, old.Revision).Updates(map[string]any{
			"rule_revision": current.Revision,
			"status":        gorm.Expr("CASE WHEN status = ? THEN ? ELSE status END", "running", "pending"),
			"locked_by":     "", "locked_until": 0, "updated_at": current.UpdatedAt,
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(len(batch)) {
			return ErrAlertConflict
		}
		audits := make([]AlertAudit, 0, len(batch))
		for _, id := range batch {
			audits = append(audits, AlertAudit{ActorID: current.UpdatedBy, OwnerUserID: current.OwnerUserID, Operation: "action.reauthorize", ObjectID: id, Revision: current.Revision, CreatedAt: current.UpdatedAt})
		}
		if err := tx.Create(&audits).Error; err != nil {
			return err
		}
	}
	return nil
}

func AlertRuleAllowsNotification(spec AlertRuleSpec, targetID int64) bool {
	return slices.Contains(spec.Notify.TargetIDs, targetID) || slices.Contains(spec.Acknowledgement.EscalationTargetIDs, targetID)
}

// LockAlertOwner serializes bounded configuration creation within one account.
// Platform objects use the persisted deployment singleton instead of a fake user.
func LockAlertOwner(tx *gorm.DB, owner int) error {
	if owner == 0 {
		return lockForUpdate(tx).Select("id").First(&AlertDeployment{}, 1).Error
	}
	return lockForUpdate(tx).Select("id").First(&User{}, owner).Error
}

func AlertRuleConfig(row AlertRule) (AlertRuleSpec, error) {
	var spec AlertRuleSpec
	if err := common.UnmarshalJsonStr(row.Config, &spec); err != nil {
		return spec, fmt.Errorf("invalid stored alert rule: %w", err)
	}
	spec.AlignMinuteWindows()
	return spec, nil
}

// AlignMinuteWindows also makes previously saved second-valued requests
// readable by the sealed-minute store. Point-in-time and system metrics
// retain their original precision. Leave unsupported lengths for validation.
func (spec *AlertRuleSpec) AlignMinuteWindows() {
	c := &spec.Condition
	if spec.Scope.Type == "system" || c.Metric == "balance_remaining" || c.Metric == "budget_remaining_ratio" || c.Window.Type != "rolling" {
		return
	}
	if n := c.Window.DurationSeconds; n >= 60 && n <= 86400 {
		c.Window.DurationSeconds = (n + 59) / 60 * 60
	}
	if b := c.Baseline; c.Metric == "request_volume_change" && b != nil && b.Mode == "historical" && b.HistorySeconds >= 60 && b.HistorySeconds <= 86400 {
		b.HistorySeconds = (b.HistorySeconds + 59) / 60 * 60
	}
}

// InsertAlertEventOnce proves insertion independently of RowsAffected, whose
// no-op semantics differ when MySQL CLIENT_FOUND_ROWS is enabled.
func InsertAlertEventOnce(tx *gorm.DB, event *AlertEvent) (bool, error) {
	event.ReceiptNonce = common.GetUUID()
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(event).Error; err != nil {
		return false, err
	}
	var persisted AlertEvent
	if err := lockForUpdate(tx).Select("id", "receipt_nonce").Where("dedup_key = ?", event.DedupKey).First(&persisted).Error; err != nil {
		return false, err
	}
	event.ID = persisted.ID
	if persisted.ReceiptNonce != event.ReceiptNonce {
		return false, nil
	}
	// Read both forms of replay protection from one committed snapshot. The
	// expiry transaction publishes its watermark and retires receipts atomically.
	// Ordinary event creation takes no lock on the shared watermark.
	var prior []int64
	found := tx.Raw(`SELECT event_id FROM alert_event_receipts WHERE dedup_key = ?
		UNION ALL SELECT 0 AS event_id FROM alert_cleanup_controls WHERE id = ? AND last_cleaned > ? ORDER BY event_id DESC LIMIT 1`,
		event.DedupKey, alertEventReplayFloor, event.CreatedAt).Scan(&prior)
	if found.Error != nil {
		return false, found.Error
	}
	if len(prior) == 0 {
		return true, nil
	}
	if err := tx.Delete(event).Error; err != nil {
		return false, err
	}
	event.ID = prior[0]
	return false, nil
}

// CheckChannelModelAvailability uses primary-database holds, so a stale Redis
// candidate cannot admit a new inference after isolation has committed.
func CheckChannelModelAvailability(ctx context.Context, channelID int, modelKey string) error {
	if !alertControlsEnabled() {
		return nil
	}
	if !alertAdmissionRequired(guardSubject(channelID, 0)) {
		// Normal routing has already selected an enabled business channel.
		// Recheck the current cache entry in case it changed after selection.
		// Without the cache, routing used its ordinary business database read.
		if common.MemoryCacheEnabled {
			channelSyncLock.RLock()
			channel := channelsIDM[channelID]
			enabled := channel != nil && channel.Status == common.ChannelStatusEnabled
			channelSyncLock.RUnlock()
			if !enabled {
				return errors.New("channel is disabled")
			}
		}
		return nil
	}
	_, _, _, err := AdmitRealtimeChannel(ctx, channelID, modelKey)
	return err
}

// AdmitRealtimeChannel checks the channel currently bound to a long-lived
// connection and resolves its routing identity using that same database read.
// A changed endpoint or disabled channel requires reconnecting.
func AdmitRealtimeChannel(ctx context.Context, channelID int, requested string) (key, name, version string, err error) {
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var channel Channel
	if err = DB.WithContext(bounded).Select("id", "name", "type", "base_url", "models", "model_mapping", "group", "settings", "status").First(&channel, channelID).Error; err != nil {
		return
	}
	if channel.Status != common.ChannelStatusEnabled {
		return "", "", "", errors.New("channel is disabled")
	}
	key, _, version = ResolveChannelModelIdentity(&channel, requested)
	err = CheckResolvedAlertChannelControls(bounded, channelID, key)
	return key, channel.Name, version, err
}

// CheckResolvedAlertChannelControls uses the routing key from a channel the
// caller has just read from the business authority.
func CheckResolvedAlertChannelControls(ctx context.Context, channelID int, modelKey string) error {
	if !alertControlsEnabled() || !alertAdmissionRequired(guardSubject(channelID, 0)) {
		return nil
	}
	keys := []string{AlertIdentity("channel", channelID), AlertIdentity("channel_model", channelID, "routing", modelKey)}
	var hold AlertDisableHold
	r := DB.WithContext(ctx).Select("id").Where("target_key IN ? AND active = ?", keys, true).Limit(1).Find(&hold)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 0 {
		return errors.New("channel model is isolated by an alert rule")
	}
	var manual AlertChannelModelControl
	r = DB.WithContext(ctx).Select("target_key").Where("target_key = ? AND manual_paused = ?", keys[1], true).Limit(1).Find(&manual)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 0 {
		return errors.New("channel model is manually paused")
	}
	return nil
}

func AlertTokenHeld(ctx context.Context, tokenID int) (bool, error) {
	if !alertControlsEnabled() || !alertAdmissionRequired(guardSubject(0, tokenID)) {
		return false, nil
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var hold AlertDisableHold
	r := DB.WithContext(bounded).Select("id").Where("token_id = ? AND active = ?", tokenID, true).Limit(1).Find(&hold)
	return r.RowsAffected != 0, r.Error
}

// WithAlertEventTransaction uses a fresh snapshot for the replay check after
// acquiring the event's unique key. MySQL otherwise keeps an earlier snapshot
// even after a concurrent event deletion or receipt compaction has committed.
func WithAlertEventTransaction(ctx context.Context, apply func(*gorm.DB) error) error {
	db := DB.WithContext(ctx)
	if db.Dialector.Name() == "sqlite" {
		return db.Transaction(apply)
	}
	return db.Transaction(apply, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// WithAlertState commits condition progress, incident, event, and jobs together.
// The callback must not perform network I/O or mutate billing state.
func WithAlertState(ctx context.Context, rule AlertRule, targetType string, targetID int, modelKey string, apply func(*gorm.DB, *AlertRuleState) error) error {
	return WithAlertEventTransaction(ctx, func(tx *gorm.DB) error {
		var current AlertRule
		if err := lockForUpdate(tx).First(&current, rule.ID).Error; err != nil {
			return err
		}
		if !current.Enabled || current.Revision != rule.Revision || current.Generation != rule.Generation {
			return ErrAlertConflict
		}
		state := AlertRuleState{ID: AlertIdentity("state", rule.ID, rule.Generation, targetType, targetID, modelKey), RuleID: rule.ID, Generation: rule.Generation, TargetType: targetType, TargetID: targetID, ModelKey: modelKey, Status: "normal"}
		result := lockForUpdate(tx).Where("id = ?", state.ID).Limit(1).Find(&state)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			if err := tx.Create(&state).Error; err != nil {
				return err
			}
		}
		previous := state
		if err := apply(tx, &state); err != nil {
			return err
		}
		if previous == state {
			return nil
		}
		stamp := state.UpdatedAt
		state.UpdatedAt = previous.UpdatedAt
		// Pending deadlines need the last successful check even when a worker
		// revisits the target before its usual minute tick.
		timing := state.Status == "pending" && state.PendingAt > 0 || state.RecoveryAt > 0
		if previous == state && stamp >= previous.UpdatedAt && stamp-previous.UpdatedAt < 60000 && !timing {
			return nil
		}
		state.UpdatedAt = stamp
		return tx.Save(&state).Error
	})
}

// FilterAlertAvailableChannels checks a candidate batch with three bounded SQL
// reads rather than issuing three queries for every cached candidate. The final
// dispatch still calls CheckChannelModelAvailability against current authority.
func FilterAlertAvailableChannels(ctx context.Context, ids []int, requested string) ([]int, error) {
	if !alertControlsEnabled() || len(ids) == 0 {
		return ids, nil
	}
	allUnrestricted := true
	for _, id := range ids {
		if alertAdmissionRequired(guardSubject(id, 0)) {
			allUnrestricted = false
			break
		}
	}
	if allUnrestricted {
		return ids, nil
	}
	available := make([]int, 0, len(ids))
	for start := 0; start < len(ids); start += 200 {
		batch := ids[start:min(start+200, len(ids))]
		var channels []Channel
		if err := DB.WithContext(ctx).Select("id", "status", "models", "model_mapping").Where("id IN ?", batch).Find(&channels).Error; err != nil {
			return nil, err
		}
		var holds []AlertDisableHold
		if err := DB.WithContext(ctx).Select("target_key").Where("channel_id IN ? AND active = ?", batch, true).Find(&holds).Error; err != nil {
			return nil, err
		}
		blocked := make(map[string]bool, len(holds))
		for _, hold := range holds {
			blocked[hold.TargetKey] = true
		}
		var pauses []AlertChannelModelControl
		if err := DB.WithContext(ctx).Select("target_key").Where("channel_id IN ? AND manual_paused = ?", batch, true).Find(&pauses).Error; err != nil {
			return nil, err
		}
		for _, pause := range pauses {
			blocked[pause.TargetKey] = true
		}
		allowed := make(map[int]bool, len(channels))
		for _, channel := range channels {
			key, _, _ := ResolveChannelModelIdentity(&channel, requested)
			allowed[channel.Id] = channel.Status == common.ChannelStatusEnabled && !blocked[AlertIdentity("channel", channel.Id)] && !blocked[AlertIdentity("channel_model", channel.Id, "routing", key)]
		}
		for _, id := range batch {
			if allowed[id] {
				available = append(available, id)
			}
		}
	}
	return available, nil
}
