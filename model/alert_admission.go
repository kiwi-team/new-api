package model

import (
	"context"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Once a token or channel can be restricted, its final admission check uses
// the primary authority. The common unrestricted path reads local memory.
type AlertAdmissionGuard struct {
	Subject   string `gorm:"size:80;primaryKey"`
	Revision  int64
	ExpiresAt int64
}
type alertAdmissionSnapshot struct {
	db              *gorm.DB
	until           time.Time
	guarded         map[string]bool
	version         int64
	nextReap        int64
	readLease       time.Duration
	nextRosterCheck time.Time
}

// AlertAdmissionLease bounds how long a gateway can admit an unguarded target
// using an earlier snapshot. A new restriction must outlive that snapshot.
const AlertAdmissionLease = 30 * time.Second
const previousAdmissionLease = 3 * time.Second

var admissions atomic.Pointer[alertAdmissionSnapshot]

func guardSubject(channel, token int) string {
	if token > 0 {
		return "token/" + strconv.Itoa(token)
	}
	return "channel/" + strconv.Itoa(channel)
}
func alertAdmissionRequired(subject string) bool {
	s := admissions.Load()
	return s == nil || s.db != DB || !time.Now().Before(s.until) || s.guarded[subject]
}

const admissionRevisionSubject = "@revision"

// A certificate can only be issued by the reader that acquired the refresh
// lease before its SQL read. Redis sets expiry relative to that acquisition,
// even when the network or issuer stalls before publishing the result.
var admissionCertificate = redis.NewScript(`local v = redis.call('GET', KEYS[1])
if not v then return {'', -1} end
return {v, redis.call('PTTL', KEYS[1])}`)
var publishAdmissionCertificate = redis.NewScript(`if redis.call('GET', KEYS[2]) ~= ARGV[1] then return 0 end
local ttl = redis.call('PTTL', KEYS[2])
if ttl < 1 then return 0 end
redis.call('PSETEX', KEYS[1], ttl + ARGV[3], ARGV[2])
return 1`)

const admissionRefreshAhead = 1200 * time.Millisecond

// During a rolling upgrade the oldest active writer determines how long it is
// safe to cache a negative result. Keep the old bound until this boot and its
// peers have advertised the new protocol. Only probe again during the rollout.
func admissionRosterLease(ctx context.Context, previous *alertAdmissionSnapshot, now time.Time) (time.Duration, time.Time) {
	if previous != nil && previous.db == DB && (previous.readLease == AlertAdmissionLease || now.Before(previous.nextRosterCheck)) {
		return previous.readLease, previous.nextRosterCheck
	}
	var infos []string
	if err := DB.WithContext(ctx).Model(&SystemInstance{}).Where("last_seen_at >= ?", now.Unix()-SystemInstanceStaleAfterSeconds).
		Limit(101).Pluck("info", &infos).Error; err == nil && len(infos) <= 100 {
		local := false
		compatible := true
		for _, raw := range infos {
			var info struct {
				Runtime struct {
					BootID       string `json:"alerting_boot_id"`
					LeaseSeconds int64  `json:"alert_admission_lease_seconds"`
				} `json:"runtime"`
			}
			if common.UnmarshalJsonStr(raw, &info) != nil || info.Runtime.BootID == "" || info.Runtime.LeaseSeconds < int64(AlertAdmissionLease/time.Second) {
				compatible = false
				break
			}
			local = local || info.Runtime.BootID == common.AlertingBootID
		}
		if local && compatible {
			return AlertAdmissionLease, time.Time{}
		}
	}
	return previousAdmissionLease, now.Add(AlertAdmissionLease)
}

func refreshAdmission(ctx context.Context) error {
	start := time.Now()
	last := admissions.Load()
	if last != nil && last.db == DB && last.nextReap > 0 && start.UnixMilli() >= last.nextReap {
		// A crashed writer cannot leave its target on the SQL path forever.
		// Deleting the ticket fences any writer that resumes later.
		if err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var expired []string
			if err := tx.Model(&AlertAdmissionGuard{}).Where("expires_at > 0 AND expires_at <= ?", start.UnixMilli()).Limit(64).Pluck("subject", &expired).Error; err != nil || len(expired) == 0 {
				return err
			}
			r := tx.Where("subject IN ? AND expires_at > 0 AND expires_at <= ?", expired, start.UnixMilli()).Delete(&AlertAdmissionGuard{})
			if r.Error != nil || r.RowsAffected == 0 {
				return r.Error
			}
			return bumpAlertAdmissionRevision(tx)
		}); err != nil {
			return err
		}
		last = nil
	}
	if last != nil && last.db == DB && last.until.Sub(start) > admissionRefreshAhead {
		return nil
	}
	readLease, nextRosterCheck := admissionRosterLease(ctx, last, start)
	until := start.Add(readLease)
	db := DB.WithContext(ctx)
	version := int64(-1)
	prefix, _ := alertRedisPrefix.Load().(string)
	key := prefix + "{admission}:revision"
	issuer := ""
	if common.RedisEnabled && common.RDB != nil && prefix != "" {
		// Leave time for the local authority on a Redis outage.
		rctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		result, err := admissionCertificate.Run(rctx, common.RDB, []string{key}).Slice()
		if err == nil && len(result) == 2 {
			raw, ok := result[0].(string)
			ttl, hasTTL := result[1].(int64)
			if ok && hasTTL && ttl > 0 && ttl <= readLease.Milliseconds() {
				if v, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil && v >= 0 {
					version = v
					until = start.Add(time.Duration(ttl) * time.Millisecond)
				}
			}
			if version < 0 || until.Sub(start) <= admissionRefreshAhead {
				id := common.GetUUID()
				acquired, lockErr := common.RDB.SetNX(rctx, key+":refresh", id, admissionRefreshAhead).Result()
				if lockErr == nil && acquired {
					issuer = id
					version = -1
				} else if lockErr == nil && version < 0 {
					cancel()
					return ErrAlertConflict
				}
			}
		}
		cancel()
	}
	if version < 0 {
		until = time.Now().Add(readLease)
		var row AlertAdmissionGuard
		if err := db.Select("revision").Where("subject = ?", admissionRevisionSubject).Limit(1).Find(&row).Error; err != nil {
			return err
		}
		version = row.Revision
		if issuer != "" {
			rctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			// A lost publication only affects reuse by other replicas.
			_ = publishAdmissionCertificate.Run(rctx, common.RDB, []string{key, key + ":refresh"}, issuer, version, (readLease - admissionRefreshAhead).Milliseconds()).Err()
			cancel()
		}
	}
	next := &alertAdmissionSnapshot{db: DB, until: until, version: version, readLease: readLease, nextRosterCheck: nextRosterCheck}
	if last != nil && last.db == DB && last.version == version {
		next.guarded, next.nextReap = last.guarded, last.nextReap
	} else {
		var guards []AlertAdmissionGuard
		if err := db.Select("subject", "expires_at").Where("subject <> ?", admissionRevisionSubject).Limit(10001).Find(&guards).Error; err != nil {
			return err
		}
		var holds []AlertDisableHold
		if err := db.Select("channel_id", "token_id").Where("active = ?", true).Limit(10001).Find(&holds).Error; err != nil {
			return err
		}
		var manual []int
		if err := db.Model(&AlertChannelModelControl{}).Distinct("channel_id").Where("manual_paused = ?", true).Limit(10001).Pluck("channel_id", &manual).Error; err != nil {
			return err
		}
		if len(guards) > 10000 || len(holds) > 10000 || len(manual) > 10000 {
			return ErrAlertConflict
		}
		next.guarded = map[string]bool{}
		for _, guard := range guards {
			subject, _, _ := strings.Cut(guard.Subject, "#")
			next.guarded[subject] = true
			if guard.ExpiresAt > 0 && (next.nextReap == 0 || guard.ExpiresAt < next.nextReap) {
				next.nextReap = guard.ExpiresAt
			}
		}
		for _, h := range holds {
			next.guarded[guardSubject(h.ChannelID, h.TokenID)] = true
		}
		for _, id := range manual {
			next.guarded[guardSubject(id, 0)] = true
		}
	}
	admissions.Store(next)
	return nil
}
func RunAlertAdmissionRefresh() {
	ticker := time.NewTicker(750 * time.Millisecond)
	defer ticker.Stop()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = refreshAdmission(ctx)
		cancel()
		<-ticker.C
	}
}

func bumpAlertAdmissionRevision(tx *gorm.DB) error {
	row := AlertAdmissionGuard{Subject: admissionRevisionSubject}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return err
	}
	return tx.Model(&AlertAdmissionGuard{}).Where("subject = ?", admissionRevisionSubject).UpdateColumn("revision", gorm.Expr("revision + 1")).Error
}

func actionTicketSubject(jobID int64, channelID, tokenID int) string {
	return guardSubject(channelID, tokenID) + "#job/" + strconv.FormatInt(jobID, 10)
}

// DiscardAlertActionTicket releases the extra admission checks when the job
// terminates without isolating its target. The caller commits its terminal
// state in this same transaction.
func DiscardAlertActionTicket(tx *gorm.DB, jobID int64, channelID, tokenID int) error {
	if jobID <= 0 || (channelID > 0) == (tokenID > 0) {
		return nil
	}
	subject := actionTicketSubject(jobID, channelID, tokenID)
	r := tx.Where("subject = ?", subject).Delete(&AlertAdmissionGuard{})
	if r.Error != nil || r.RowsAffected == 0 {
		return r.Error
	}
	return bumpAlertAdmissionRevision(tx)
}

// Hold the action claim until the surrounding transaction commits. A worker
// that lost its attempt cannot prepare a ticket or use one to restrict traffic.
func lockAlertActionClaim(tx *gorm.DB, job AlertJob, phase string) error {
	if job.ID <= 0 || job.LockedBy == "" {
		return ErrSystemTaskLockLost
	}
	var current AlertJob
	now := time.Now().UnixMilli()
	r := lockForUpdate(tx).Select("id").Where("id = ? AND kind = ? AND status = ? AND last_error = ? AND locked_by = ? AND attempts = ? AND locked_until = ? AND locked_until > ? AND expires_at > ?",
		job.ID, "action", "running", phase, job.LockedBy, job.Attempts, job.LockedUntil, now, now).Limit(1).Find(&current)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected == 0 {
		return ErrSystemTaskLockLost
	}
	return nil
}

// PrepareAlertActionTicket returns how long the worker must defer the job.
// Only the @revision row holds the snapshot version. On a job ticket Revision
// holds its earliest commit time, in milliseconds on the primary database clock.
func PrepareAlertActionTicket(ctx context.Context, job AlertJob, channelID, tokenID int) (time.Duration, error) {
	if (channelID > 0) == (tokenID > 0) {
		return 0, ErrAlertConflict
	}
	db := DB.WithContext(ctx)
	subject := actionTicketSubject(job.ID, channelID, tokenID)
	var ready, now int64
	clock := "(" + dbEpoch(db) + " * 1000)"
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockAlertActionClaim(tx, job, "claimed_before_dispatch"); err != nil {
			return err
		}
		var row AlertAdmissionGuard
		r := lockForUpdate(tx).Where("subject = ?", subject).Limit(1).Find(&row)
		if r.Error != nil {
			return r.Error
		}
		if err := tx.Raw("SELECT " + clock).Scan(&now).Error; err != nil {
			return err
		}
		if r.RowsAffected == 1 && row.ExpiresAt > now {
			ready = row.Revision
			return nil
		}
		row = AlertAdmissionGuard{Subject: subject, ExpiresAt: job.ExpiresAt}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "subject"}},
			DoUpdates: clause.AssignmentColumns([]string{"revision", "expires_at"})}).Create(&row).Error; err != nil {
			return err
		}
		return bumpAlertAdmissionRevision(tx)
	})
	if err != nil {
		return 0, err
	}
	if ready > 0 {
		return time.Duration(max(ready-now, 0)) * time.Millisecond, nil
	}
	// Start counting only after the ticket and version bump are visible. If
	// this worker crashed between the two commits, the next one starts here.
	// dbEpoch has one-second resolution, so allow a full extra tick.
	delay := AlertAdmissionLease + time.Second
	r := db.Model(&AlertAdmissionGuard{}).Where("subject = ? AND revision = 0 AND expires_at > "+clock, subject).
		UpdateColumn("revision", gorm.Expr(clock+" + ?", delay.Milliseconds()))
	if r.Error != nil {
		return 0, r.Error
	}
	if r.RowsAffected != 1 {
		return 0, ErrAlertConflict
	}
	return delay, nil
}

// A separate ticket for each concurrent writer guards an object from before
// the expiry fence until the transaction has established the actual control.
// Removing its own ticket and publishing the resulting control are atomic.
func withAlertAdmissionChange(ctx context.Context, channel, token int, restrict bool, change func(*gorm.DB) error) error {
	db := DB.WithContext(ctx)
	var ticket AlertAdmissionGuard
	if restrict {
		ticket = AlertAdmissionGuard{Subject: guardSubject(channel, token) + "#" + common.GetUUID(), ExpiresAt: time.Now().Add(time.Minute).UnixMilli()}
		if err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&ticket).Error; err != nil {
				return err
			}
			return bumpAlertAdmissionRevision(tx)
		}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(AlertAdmissionLease):
		}
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if restrict {
			r := tx.Delete(&ticket)
			if r.Error != nil {
				return r.Error
			}
			if r.RowsAffected != 1 {
				return ErrAlertConflict
			}
		}
		if err := change(tx); err != nil {
			return err
		}
		return bumpAlertAdmissionRevision(tx)
	})
}
