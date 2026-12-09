package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
)

// Histories from one boot are appended serially. A visible batch is immutable
// and every later successful append from this boot has a larger suffix.
var historyAppend sync.Mutex
var historySequence uint64
var historyBatchEpoch = common.AlertingBootID
var ErrAlertHistoryUnavailable = errors.New("alert history unavailable")
var errHistoryUnavailable = ErrAlertHistoryUnavailable

const (
	alertHistoryWriteLimit  = 4 << 20
	alertHistoryWriteWindow = 2 * time.Minute
)

// The first accepted batch starts the shared window. Optional history yields
// to slow writes and leaves most of the budget for metrics and coverage.
var limitAlertHistoryWrite = redis.NewScript(`
local used = tonumber(redis.call('GET', KEYS[1]) or '0')
local cost = tonumber(ARGV[1])
local limit = tonumber(ARGV[2])
if ARGV[4] == 'optional' then
  if redis.call('EXISTS', KEYS[2]) == 1 then return 0 end
  limit = math.floor(limit / 4)
end
if used + cost > limit then return 0 end
redis.call('INCRBY', KEYS[1], cost)
if used == 0 then redis.call('PEXPIRE', KEYS[1], ARGV[3]) end
return 1`)

func WriteAlertHistory(ctx context.Context, table string, rows any) error {
	db := AlertLogDB()
	if db == nil || common.RDB == nil || !common.AlertCollectionEnabled() || !slices.Contains(AlertHistoryTables[:], table) {
		return errHistoryUnavailable
	}
	// Writers never acquire the cleanup lease or check deletion progress.
	historyAppend.Lock()
	defer historyAppend.Unlock()
	historySequence++
	batch := fmt.Sprintf("%s:%016x", historyBatchEpoch, historySequence)
	n := 0
	switch rr := rows.(type) {
	case *[]AlertSample:
		if table != AlertHistoryTables[0] {
			return errHistoryUnavailable
		}
		n = len(*rr)
		for i := range *rr {
			(*rr)[i].BatchID = batch
		}
	case *[]AlertMetricMinute:
		if table != AlertHistoryTables[1] {
			return errHistoryUnavailable
		}
		n = len(*rr)
		for i := range *rr {
			(*rr)[i].BatchID = batch
		}
	case *[]AlertCoverageMinute:
		if table != AlertHistoryTables[2] {
			return errHistoryUnavailable
		}
		n = len(*rr)
		for i := range *rr {
			(*rr)[i].BatchID = batch
		}
	case *[]AlertEventEvidence:
		if table != AlertHistoryTables[3] {
			return errHistoryUnavailable
		}
		n = len(*rr)
		for i := range *rr {
			(*rr)[i].BatchID = batch
		}
	case *[]AlertDeliverySummary:
		if table != AlertHistoryTables[4] {
			return errHistoryUnavailable
		}
		n = len(*rr)
		for i := range *rr {
			(*rr)[i].BatchID = batch
		}
	default:
		return errHistoryUnavailable
	}
	if n == 0 {
		return nil
	}
	if n > 500 {
		return errors.New("alert history batch too large")
	}
	data, err := common.Marshal(rows)
	if err != nil {
		return err
	}
	if len(data) > 1<<20 {
		return errors.New("alert history batch too large")
	}
	class := "optional"
	if table == AlertHistoryTables[1] || table == AlertHistoryTables[2] {
		class = "metrics"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cost := 4*len(data) + 128*n
	allowed, err := limitAlertHistoryWrite.Run(ctx, common.RDB,
		[]string{AlertRedisKey("history-write-volume"), AlertRedisKey("history-write-pressure")},
		cost, alertHistoryWriteLimit, alertHistoryWriteWindow.Milliseconds(), class,
	).Int()
	if err != nil {
		return err
	}
	if allowed == 0 {
		return errors.New("alert history write rate limited")
	}
	start := time.Now()
	// One submitted database block has exactly one seal. A timed-out
	// commit may become visible after the driver returns. Retire its epoch
	// before another append so a snapshot never subsumes that late block.
	err = db.WithContext(ctx).Table(table).CreateInBatches(rows, 500).Error
	if err != nil {
		historyBatchEpoch = common.GetUUID()
		historySequence = 0
	}
	if err != nil || time.Since(start) >= 200*time.Millisecond {
		report, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_ = common.RDB.SetNX(report, AlertRedisKey("history-write-pressure"), 1, 30*time.Second).Err()
	}
	return err
}
