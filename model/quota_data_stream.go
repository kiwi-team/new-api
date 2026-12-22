package model

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	quotaDeliveryTimeout     = 5 * time.Second
	quotaDataMaxPayloadBytes = 32 * 1024
	quotaDataBatchBytes      = 1024 * 1024
)

// Never switch transports on timeout. A retry after an ambiguous reply must
// hit the same pending/seen index, even if a different node took the batch.
func enqueueQuotaDataEvent(event QuotaDataEvent) error {
	encoded, err := common.Marshal(event)
	if err != nil {
		return err
	}
	if len(encoded) > quotaDataMaxPayloadBytes {
		return fmt.Errorf("%w: payload too large", errInvalidQuotaDataEvent)
	}
	if quotaInitializing.Load() {
		// No delivery has been attempted yet. Start the finite retry window
		// only once the worker has selected and verified the destination.
		return spoolQuotaDataEvent(encoded, time.Time{}, false)
	}
	firstAttempt := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), quotaDeliveryTimeout)
	defer cancel()
	err = deliverQuotaDataEvent(ctx, event, encoded)
	if err == nil || errors.Is(err, errInvalidQuotaDataEvent) {
		return err
	}
	if spoolErr := spoolQuotaDataEvent(encoded, firstAttempt, false); spoolErr != nil {
		return errors.Join(err, fmt.Errorf("quota data spool: %w", spoolErr))
	}
	common.SysError(common.LogText("Quota data event saved for same-source retry: id=%s, error=%v", event.EventID, err))
	return nil
}

func deliverQuotaDataEvent(ctx context.Context, event QuotaDataEvent, encoded []byte) error {
	if quotaQueue != nil {
		return quotaQueue.append(ctx, event, encoded)
	}
	return persistQuotaDataEvent(ctx, event, string(encoded))
}

// Only v2 SQL-mode rows are eligible. Recheck every predicate at delete time.
func expireQuotaDataInbox(ctx context.Context) (int, error) {
	db := DB.WithContext(ctx)
	const filter = "source = ? AND state = ? AND next_attempt > 0 AND next_attempt <= ?"
	now := time.Now().Unix()
	var ids []string
	if err := db.Model(&QuotaDataEventRecord{}).Where(filter, quotaSQLSource, "applied", now).Order("next_attempt").Limit(quotaDataBatchSize*2).Pluck("event_id", &ids).Error; err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	return len(ids), db.Where(filter, quotaSQLSource, "applied", now).Where("event_id IN ?", ids).Delete(&QuotaDataEventRecord{}).Error
}

// StartQuotaDataWorkers also drains accepted work while new exports are off.
func StartQuotaDataWorkers(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for delay := time.Second; quotaInitializing.Load(); delay = min(30*time.Second, delay*2) {
			work, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := activateQuotaDataQueue(work)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				common.SysLog(common.LogText("Quota data processing ready"))
				break
			}
			common.SysError(common.LogText("Quota data initialization deferred, retaining events on disk and retrying in %v: %v", delay, err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
		var workers sync.WaitGroup
		if q := quotaQueue; q != nil {
			for i := range quotaPartitions {
				workers.Go(func() {
					tick := time.NewTicker(250 * time.Millisecond)
					defer tick.Stop()
					for ctx.Err() == nil {
						work, cancel := context.WithTimeout(ctx, 15*time.Second)
						err := q.drain(work, i+1, false)
						cancel()
						if err != nil && ctx.Err() == nil {
							common.SysError(common.LogText("Quota partition %d processing failed: %v", i+1, err))
						}
						select {
						case <-ctx.Done():
							return
						case <-tick.C:
						}
					}
				})
			}
		}
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for ctx.Err() == nil {
			work, cancel := context.WithTimeout(ctx, 15*time.Second)
			more, err := pollQuotaData(work, false)
			cancel()
			if err != nil && ctx.Err() == nil {
				common.SysError(common.LogText("Quota recovery failed: %v", err))
			}
			if more && err == nil {
				continue
			}
			select {
			case <-ctx.Done():
			case <-tick.C:
			}
		}
		workers.Wait()
	}()
	return done
}

func pollQuotaData(ctx context.Context, force bool) (bool, error) {
	spooled, err := replayQuotaDataSpool(ctx)
	more := spooled > 0
	if quotaQueue != nil {
		return more, err
	}
	count, inboxErr := consumeQuotaDataInbox(ctx, force)
	expired, cleanupErr := expireQuotaDataInbox(ctx)
	return more || count > 0 && force || count == quotaDataBatchSize || expired == 2*quotaDataBatchSize, errors.Join(err, inboxErr, cleanupErr)
}

// SaveQuotaDataCache takes a finite snapshot per partition. Later arrivals
// never extend the barrier and a failed commit leaves its original batch intact.
func SaveQuotaDataCache() error {
	if quotaInitializing.Load() {
		return errors.New("quota data queue not ready, events retained on disk")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	retried := false
	for {
		more, err := pollQuotaData(ctx, true)
		if q := quotaQueue; q != nil {
			blocked := errors.Is(err, errQuotaCapacity)
			var drainErr error
			for i := range quotaPartitions {
				drainErr = errors.Join(drainErr, q.drain(ctx, i+1, true))
			}
			if blocked && drainErr == nil && (more || !retried) {
				// A full partition may just have been released. Try the
				// blocked file once more without spinning on a window limit.
				retried = !more
				more, err = true, nil
			}
			err = errors.Join(err, drainErr)
		}
		if err != nil || !more {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func consumeQuotaDataInbox(ctx context.Context, force bool) (int, error) {
	query := pendingQuotaDataInbox(DB.WithContext(ctx))
	if !force {
		query = query.Where("next_attempt <= ?", time.Now().Unix())
	}
	var rows []QuotaDataEventRecord
	if err := query.Order("created_at, event_id").Limit(quotaDataBatchSize).Find(&rows).Error; err != nil {
		return 0, err
	}
	bytes := 0
	fetched := len(rows)
	for i, row := range rows {
		if i > 0 && bytes+len(row.Payload) > quotaDataBatchBytes {
			rows = rows[:i]
			break
		}
		bytes += len(row.Payload)
	}
	events := make([]QuotaDataEvent, 0, len(rows))
	for _, row := range rows {
		var event QuotaDataEvent
		err := common.UnmarshalJsonStr(row.Payload, &event)
		if err == nil {
			err = event.validate()
		}
		if err == nil && (row.EventID != event.EventID || row.PayloadHash != event.PayloadHash) {
			err = fmt.Errorf("%w: inbox identity mismatch", errInvalidQuotaDataEvent)
		}
		if err != nil {
			if updateErr := pendingQuotaDataInbox(DB.WithContext(ctx)).Where("event_id = ?", row.EventID).Updates(map[string]any{"state": "quarantined", "last_error": err.Error()}).Error; updateErr != nil {
				return fetched, updateErr
			}
			common.SysError(common.LogText("Quota data inbox event quarantined: id=%s", row.EventID))
			continue
		}
		events = append(events, event)
	}
	err := applyQuotaDataEvents(ctx, events)
	if !errors.Is(err, errInvalidQuotaDataEvent) {
		if err != nil && ctx.Err() == nil && len(events) > 0 {
			ids := make([]string, 0, len(events))
			for _, event := range events {
				ids = append(ids, event.EventID)
			}
			retryErr := pendingQuotaDataInbox(DB.WithContext(ctx)).Where("event_id IN ?", ids).
				Updates(map[string]any{"attempts": gorm.Expr("attempts + 1"), "next_attempt": time.Now().Unix() + 5, "last_error": err.Error()}).Error
			err = errors.Join(err, retryErr)
		}
		return fetched, err
	}
	// A malformed/conflicting event must not prevent independent valid events
	// from being applied. Ordinary transaction failures retry the whole batch.
	for _, event := range events {
		if err = applyQuotaDataEvents(ctx, []QuotaDataEvent{event}); err == nil {
			continue
		}
		if !errors.Is(err, errInvalidQuotaDataEvent) {
			return fetched, err
		}
		if err = pendingQuotaDataInbox(DB.WithContext(ctx)).Where("event_id = ?", event.EventID).Updates(map[string]any{"state": "quarantined", "last_error": err.Error()}).Error; err != nil {
			return fetched, err
		}
		common.SysError(common.LogText("Quota data inbox event quarantined: id=%s", event.EventID))
	}
	return fetched, nil
}
