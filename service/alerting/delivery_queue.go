package alerting

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
)

type pendingAlertEffects struct {
	jobs     []model.AlertJob
	evidence []model.AlertEventEvidence
}
type effectsKey struct{}

func stagedEffects(ctx context.Context) (context.Context, *pendingAlertEffects) {
	e := &pendingAlertEffects{}
	return context.WithValue(ctx, effectsKey{}, e), e
}
func (e *pendingAlertEffects) publish(ctx context.Context, result *error) {
	if *result != nil {
		return
	}
	if len(e.evidence) > 0 {
		_ = model.WriteAlertHistory(ctx, "alert_event_evidence", &e.evidence)
	}
	for _, j := range e.jobs {
		_ = QueueJob(ctx, j)
	}
}

// Apply bounded hints in one Redis call per lane. A repeated hint can refresh
// an existing member even when the lane is full.
var offerJobs = redis.NewScript(`
local remaining = tonumber(ARGV[1]) - redis.call('ZCARD',KEYS[1])
local offered = 0
for i = 2, #ARGV, 2 do
  local present = redis.call('ZSCORE',KEYS[1],ARGV[i])
  if present or remaining > 0 then
    redis.call('ZADD',KEYS[1],ARGV[i+1],ARGV[i]); offered = offered + 1
    if not present then remaining = remaining - 1 end
  end
end
if offered > 0 then redis.call('EXPIRE',KEYS[1],86400) end
return offered`)

const claimedBeforeDispatch = "claimed_before_dispatch"

// Only the deployment leader may start one recovery pass per minute. The gate
// survives a change of leader, and the work has a much shorter deadline.
var beginJobRecovery = redis.NewScript(`
if redis.call('GET',KEYS[1]) ~= ARGV[1] then return 0 end
if redis.call('SET',KEYS[2],ARGV[1],'NX','EX',60) then return 1 end
return 0`)

var takeJob = redis.NewScript(`if redis.call('GET',KEYS[2])~=ARGV[1] then return '' end local ids=redis.call('ZRANGEBYSCORE',KEYS[1],'-inf',ARGV[2],'LIMIT',0,1);if #ids==0 then return '' end redis.call('ZREM',KEYS[1],ids[1]);return ids[1]`)

func queueKey(kind string, urgent bool) string {
	return model.AlertRedisKey("due:" + kind + ":" + strconv.FormatBool(urgent))
}
func QueueJob(ctx context.Context, job model.AlertJob) error {
	if !common.AlertNotificationsEnabled() || job.Status == "shadow" {
		return nil
	}
	if common.RDB == nil || job.ID <= 0 || job.Kind != "notify" && job.Kind != "action" {
		return errors.New("alert queue unavailable")
	}
	urgent := job.Platform && job.Priority <= 1
	ok, err := offerJobs.Run(ctx, common.RDB, []string{queueKey(job.Kind, urgent)}, queueCapacity(urgent), job.ID, job.AvailableAt).Int()
	if err == nil && ok == 0 {
		return errors.New("alert queue full")
	}
	return err
}
func queueCapacity(urgent bool) int {
	if urgent {
		return 512
	}
	return 4096
}

func (e *Engine) claimQueuedJob(ctx context.Context, kind string, urgent bool, now time.Time) (*model.AlertJob, bool, error) {
	if common.RDB == nil {
		return nil, false, nil
	}
	id, err := takeJob.Run(ctx, common.RDB, []string{queueKey(kind, urgent), model.AlertRedisKey("leader")}, e.BootID, now.UnixMilli()).Text()
	if id == "" || err != nil {
		return nil, false, err
	}
	stamp := now.UnixMilli()
	var job model.AlertJob
	err = model.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&model.AlertJob{}).Where("id = ? AND kind = ? AND status IN ? AND expires_at > ? AND available_at <= ?", id, kind, []string{"pending", "retry_wait"}, stamp, stamp).Updates(map[string]any{"status": "running", "last_error": claimedBeforeDispatch, "locked_by": e.BootID, "locked_until": stamp + 45000, "attempts": gorm.Expr("attempts + 1"), "updated_at": stamp})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return tx.Model(&model.AlertJob{}).Where("id=? AND kind=? AND status IN ? AND expires_at<=?", id, kind, []string{"pending", "retry_wait"}, stamp).Updates(map[string]any{"status": "expired", "last_error": "job_expired", "updated_at": stamp}).Error
		}
		return tx.Take(&job, "id = ?", id).Error
	})
	if err != nil || job.ID == 0 {
		return nil, true, err
	}
	return &job, true, nil
}

func (e *Engine) canDispatch(ctx context.Context, action bool) bool {
	if ctx.Err() != nil || common.RDB == nil || !common.AlertNotificationsEnabled() || action && !common.AlertActionsAllowed() {
		return false
	}
	owner, err := common.RDB.Get(ctx, model.AlertRedisKey("leader")).Result()
	return err == nil && owner == e.BootID
}

// ReconcileJobs recovers committed jobs whose Redis hint was lost. The
// recovery index bounds each lane independently. Cursors keep a full normal queue
// or a long run of unexpired leases from starving the rest of the keyspace.
func (e *Engine) ReconcileJobs(ctx context.Context, now time.Time) error {
	if !common.AlertNotificationsEnabled() || common.RDB == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	gate, err := beginJobRecovery.Run(ctx, common.RDB, []string{model.AlertRedisKey("leader"), model.AlertRedisKey("job-recovery")}, e.BootID).Int()
	if err != nil || gate == 0 {
		return err
	}
	key := model.AlertRedisKey("job-recovery-cursors")
	cursors, err := common.RDB.HGetAll(ctx, key).Result()
	if err != nil {
		return err
	}
	for _, kind := range []string{"notify", "action"} {
		for _, status := range []string{"running", "retry_wait", "pending"} {
			if !e.canDispatch(ctx, false) {
				return model.ErrSystemTaskLockLost
			}
			const limit = 16
			lane := kind + ":" + status
			q := model.DB.WithContext(ctx).Select("id,kind,status,available_at,expires_at,locked_until,last_error,attempts,platform,priority").Where("kind=? AND status=?", kind, status)
			lastID, _ := strconv.ParseInt(cursors[lane], 10, 64)
			if lastID > 0 {
				q = q.Where("id > ?", lastID)
			}
			var page []model.AlertJob
			if err = q.Order("id").Limit(limit).Find(&page).Error; err != nil {
				return err
			}
			if err = e.reconcileJobPage(ctx, page, now.UnixMilli()); err != nil {
				return err
			}
			if len(page) == limit {
				last := page[len(page)-1]
				err = common.RDB.HSet(ctx, key, lane, last.ID).Err()
			} else if lastID > 0 {
				err = common.RDB.HDel(ctx, key, lane).Err()
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) reconcileJobPage(ctx context.Context, page []model.AlertJob, stamp int64) error {
	if len(page) == 0 {
		return nil
	}
	kind, status := page[0].Kind, page[0].Status
	var expired, unknown, failed, retry []int64
	lanes := [2][]any{{queueCapacity(false)}, {queueCapacity(true)}}
	for _, job := range page {
		if status == "running" {
			if job.LockedUntil > stamp {
				continue
			}
			// Older workers left no marker before issuing an external request.
			// An unconfirmed send is never replayed, even after its job expires.
			if job.LastError != claimedBeforeDispatch {
				unknown = append(unknown, job.ID)
				continue
			}
		}
		if job.ExpiresAt <= stamp {
			expired = append(expired, job.ID)
			continue
		}
		if status == "running" {
			if job.Attempts >= 8 {
				failed = append(failed, job.ID)
				continue
			}
			retry = append(retry, job.ID)
			job.AvailableAt = stamp
		}
		if kind == "action" && !common.AlertActionsAllowed() {
			continue
		}
		lane := 0
		if job.Platform && job.Priority <= 1 {
			lane = 1
		}
		lanes[lane] = append(lanes[lane], job.ID, job.AvailableAt)
	}
	for _, change := range []struct {
		ids          []int64
		status, code string
	}{{expired, "expired", "job_expired"}, {unknown, "unknown", "dispatch_unconfirmed"}, {failed, "failed", "claim_attempt_limit"}, {retry, "retry_wait", "claim_interrupted"}} {
		if len(change.ids) == 0 {
			continue
		}
		q := model.DB.WithContext(ctx).Model(&model.AlertJob{}).Where("kind=? AND status=? AND id IN ?", kind, status, change.ids)
		if status == "running" {
			q = q.Where("locked_until<=?", stamp)
			if change.status == "unknown" {
				q = q.Where("COALESCE(last_error,'')<>?", claimedBeforeDispatch)
			} else {
				q = q.Where("last_error=?", claimedBeforeDispatch)
			}
		}
		updates := map[string]any{"status": change.status, "last_error": change.code, "locked_by": "", "locked_until": 0, "updated_at": stamp}
		if change.status == "expired" {
			q = q.Where("expires_at<=?", stamp)
		}
		if change.status == "retry_wait" {
			updates["available_at"] = stamp
		}
		if err := q.Updates(updates).Error; err != nil {
			return err
		}
	}
	for lane, args := range lanes {
		if len(args) > 1 {
			if err := offerJobs.Run(ctx, common.RDB, []string{queueKey(kind, lane == 1)}, args...).Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// Record the dispatch boundary while the SQL claim is still current. A dead
// process before this point can be retried. After this point it may have sent.
func (e *Engine) beginDispatch(ctx context.Context, job model.AlertJob) error {
	if !e.canDispatch(ctx, job.Kind == "action") {
		return model.ErrSystemTaskLockLost
	}
	now := time.Now().UnixMilli()
	r := model.DB.WithContext(ctx).Model(&model.AlertJob{}).Where("id=? AND status=? AND last_error=? AND locked_by=? AND locked_until=? AND attempts=? AND locked_until>? AND expires_at>?", job.ID, "running", claimedBeforeDispatch, e.BootID, job.LockedUntil, job.Attempts, now, now).Update("last_error", "dispatch_started")
	if r.Error != nil {
		return r.Error
	}
	// A slow database acknowledgement can outlive the Redis leader lease.
	if r.RowsAffected != 1 || !e.canDispatch(ctx, job.Kind == "action") {
		return model.ErrSystemTaskLockLost
	}
	return nil
}
