package model

import (
	"context"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const alertEventReplayFloor = "event-replay-floor"

// A new log-store lease owner must also win this primary-store fence before
// touching summaries. Neither a delivery nor an open incident loses its event.
func CleanAlertManagementHistory(ctx context.Context, requestID string, start, end int64, automatic bool) (more bool, err error) {
	if requestID == "" || end <= start || start < 0 {
		return false, ErrAlertConflict
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if common.RDB == nil {
		return false, errHistoryUnavailable
	}
	leader, err := common.RDB.Get(ctx, AlertRedisKey("history-leader")).Result()
	if err != nil || leader != common.AlertingBootID {
		return false, errHistoryUnavailable
	}
	err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "postgres" {
			if e := tx.Exec("SET LOCAL lock_timeout = '250ms'").Error; e != nil {
				return e
			}
			if e := tx.Exec("SET LOCAL statement_timeout = '1500ms'").Error; e != nil {
				return e
			}
		}
		clock := dbEpoch(tx)
		key := alertCleanupControl{ID: "management-fence"}
		if e := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&key).Error; e != nil {
			return e
		}
		r := tx.Model(&key).Where("id = ? AND (owner = ? OR expires <= "+clock+")", key.ID, leader).Updates(map[string]any{"owner": leader, "expires": gorm.Expr(clock + " + 3"), "epoch": gorm.Expr("epoch + 1")})
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != 1 {
			return errHistoryUnavailable
		}
		// Consume a single table per transaction. A surviving sibling job or
		// event outside the selected range protects its parent across retries.
		// Recheck after taking the primary fence. A delayed former owner cannot
		// regain write permission by passing an earlier Redis check.
		fencedCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		current, leaseErr := common.RDB.Get(fencedCtx, AlertRedisKey("history-leader")).Result()
		cancel()
		if leaseErr != nil || current != leader {
			return errHistoryUnavailable
		}
		// A clock bucket must be entirely expired before removing its receipts:
		// watchdog evaluations in the same five-minute bucket share one identity.
		var floor alertCleanupControl
		if err := tx.Select("last_cleaned").Where("id = ?", alertEventReplayFloor).Limit(1).Find(&floor).Error; err != nil {
			return err
		}
		if automatic {
			// The shortest configurable retention is one hour. A fast
			// scheduler clock must never persist a cutoff in live DB time.
			var dbSeconds int64
			if err := tx.Raw("SELECT " + clock).Scan(&dbSeconds).Error; err != nil {
				return err
			}
			end = min(end, time.Unix(dbSeconds, 0).Add(-time.Hour).UnixMilli())
			cutoff := time.UnixMilli(end).Truncate(5 * time.Minute).UnixMilli()
			if cutoff > floor.LastCleaned {
				floor.ID, floor.LastCleaned = alertEventReplayFloor, cutoff
				if err := tx.Clauses(clause.OnConflict{
					Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"last_cleaned"}),
				}).Create(&floor).Error; err != nil {
					return err
				}
			}
			var err error
			more, err = reclaimAlertEventReceipts(tx, floor.LastCleaned)
			if more || err != nil {
				return err
			}
		}
		finished := []string{"succeeded", "failed", "expired", "unknown", "canceled", "shadow", "blocked"}
		jobs := tx.Model(&AlertJob{}).Where("created_at >= ? AND created_at < ? AND (status IN ? OR (expires_at <= ? AND locked_until <= ?))", start, end, finished, time.Now().UnixMilli(), time.Now().UnixMilli())
		activeIncident := tx.Table("alert_events").Select("1").Joins("JOIN alert_incidents ON alert_incidents.id = alert_events.incident_id").Where("alert_events.id = alert_jobs.event_id AND alert_incidents.closed_at = 0 AND (alert_incidents.status = ? OR alert_incidents.severity IN ?)", "firing", []string{"P0", "P1"})
		jobs = jobs.Where("NOT EXISTS (?)", activeIncident)
		unfinished := tx.Model(&AlertJob{}).Select("1").Where("event_id = alert_events.id")
		open := tx.Model(&AlertIncident{}).Select("1").Where("id = alert_events.incident_id AND closed_at = 0 AND (status = ? OR severity IN ?)", "firing", []string{"P0", "P1"})
		hold := tx.Model(&AlertDisableHold{}).Select("1").Where("alert_events.incident_id > 0 AND incident_id = alert_events.incident_id AND active = ?", true)
		events := tx.Model(&AlertEvent{}).Where("created_at >= ? AND created_at < ? AND NOT EXISTS (?) AND NOT EXISTS (?) AND NOT EXISTS (?)", start, end, unfinished, open, hold)
		incidents := tx.Model(&AlertIncident{}).Where("((closed_at >= ? AND closed_at < ? AND closed_at > 0) OR (closed_at = 0 AND resolved_at >= ? AND resolved_at < ? AND resolved_at > 0 AND severity NOT IN ?)) AND status <> ? AND NOT EXISTS (?) AND NOT EXISTS (?)", start, end, start, end, []string{"P0", "P1"}, "firing", tx.Model(&AlertDisableHold{}).Select("1").Where("incident_id = alert_incidents.id AND active = ?", true), tx.Model(&AlertEvent{}).Select("1").Where("incident_id = alert_incidents.id"))
		for i, q := range []*gorm.DB{jobs, events, incidents} {
			var ids []int64
			if e := q.Session(&gorm.Session{}).Order("id").Limit(256).Pluck("id", &ids).Error; e != nil {
				return e
			}
			if len(ids) == 0 {
				continue
			}
			if i == 1 {
				var rows []AlertEvent
				if e := lockForUpdate(tx).Select("id", "dedup_key", "created_at").Where("id IN ?", ids).Find(&rows).Error; e != nil {
					return e
				}
				receipts := make([]AlertEventReceipt, 0, len(rows))
				for _, v := range rows {
					if v.CreatedAt < floor.LastCleaned {
						continue
					}
					receipts = append(receipts, AlertEventReceipt{DedupKey: v.DedupKey, EventID: v.ID, EventAt: v.CreatedAt})
				}
				if len(receipts) > 0 {
					if e := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(receipts, 100).Error; e != nil {
						return e
					}
				}
			}
			row := []any{&AlertJob{}, &AlertEvent{}, &AlertIncident{}}[i]
			del := q.Where("id IN ?", ids).Delete(row)
			more = del.RowsAffected > 0
			return del.Error
		}
		return nil
	})
	return more, err
}

// Legacy receipts record only an opaque hash and the ID of an already deleted
// event. Give them a full retention window from adoption before reclamation.
func reclaimAlertEventReceipts(tx *gorm.DB, cutoff int64) (bool, error) {
	var keys []string
	if err := tx.Model(&AlertEventReceipt{}).Where("event_at < ?", cutoff).
		Order("event_at").Limit(256).Pluck("dedup_key", &keys).Error; err != nil {
		return false, err
	}
	if len(keys) > 0 {
		r := tx.Where("dedup_key IN ? AND event_at < ?", keys, cutoff).Delete(&AlertEventReceipt{})
		return r.RowsAffected > 0, r.Error
	}
	if err := tx.Model(&AlertEventReceipt{}).Where("event_at IS NULL").
		Limit(256).Pluck("dedup_key", &keys).Error; err != nil {
		return false, err
	}
	if len(keys) == 0 {
		return false, nil
	}
	r := tx.Model(&AlertEventReceipt{}).Where("dedup_key IN ? AND event_at IS NULL", keys).Update("event_at", time.Now().UnixMilli())
	return r.RowsAffected > 0, r.Error
}
