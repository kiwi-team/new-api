package model

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type AlertCleanupTask struct {
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
	RetryAt    int64  `json:"retry_at"`
	ID         string `json:"id" gorm:"primaryKey;size:64"`
	Actor      int    `json:"actor"`
	Kind       string `json:"kind" gorm:"size:16"`
	Scope      string `json:"scope" gorm:"size:40"`
	Status     string `json:"status" gorm:"size:16;index"`
	StartAt    int64  `json:"start_at"`
	EndAt      int64  `json:"end_at"`
	CreatedAt  int64  `json:"created_at" gorm:"autoCreateTime:milli;index"`
	Target     int64  `json:"target"`
	Removed    int64  `json:"removed"`
	Error      string `json:"error" gorm:"size:96"`
	Revision   int64  `json:"revision"`
	Plan       string `json:"-" gorm:"type:text"`
	GapStart   int64  `json:"-"`
	GapEnd     int64  `json:"-" gorm:"index"`
	Mutation   string `json:"-" gorm:"type:text"`
}
type alertCleanupControl struct {
	ID                         string `gorm:"primaryKey;size:64"`
	Owner                      string `gorm:"size:64"`
	Epoch, Expires, Batches    int64
	NextRun, Interval, Skipped int64
	TTL                        int64
	TTLRebuild                 bool
	TTLTable                   int
	TTLPartition               string `gorm:"size:24"`
	LastCleaned                int64
}
type alertCleanupBound struct {
	Seals        []string
	Removed      int64
	MutationDone bool
}
type alertCleanupPlan map[string]*alertCleanupBound

func historyStateDB() *gorm.DB {
	if AlertLogDB() == nil {
		return nil
	}
	db := alertMaintenanceDB.Load()
	if db != nil && db.Dialector.Name() == "clickhouse" {
		return DB
	}
	return db
}
func RequestAlertCleanup(ctx context.Context, actor int, requestID string, start, end time.Time) (*AlertCleanupTask, error) {
	if actor <= 0 || requestID == "" || len(requestID) > 128 || start.IsZero() || end.IsZero() || start.UnixMilli() < 0 || end.UnixMilli() <= start.UnixMilli() {
		return nil, errors.New("invalid alert cleanup request")
	}
	db := historyStateDB()
	if db == nil {
		return nil, errHistoryUnavailable
	}
	t := AlertCleanupTask{ID: AlertIdentity("manual", actor, requestID), Actor: actor, Kind: "manual", Scope: "total", StartAt: start.UnixMilli(), EndAt: end.UnixMilli(), Status: "waiting"}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&t)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			var existing AlertCleanupTask
			if err := tx.Take(&existing, "id = ?", t.ID).Error; err != nil {
				return err
			}
			if existing.StartAt != t.StartAt || existing.EndAt != t.EndAt {
				return ErrAlertConflict
			}
			t = existing
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	WakeAlertHistory()
	if common.RDB != nil {
		_ = common.RDB.Publish(ctx, AlertRedisKey("history-wake"), "manual").Err()
	}
	return &t, nil
}
func AlertHistoryStatus(ctx context.Context) (map[string]any, error) {
	tasks := []AlertCleanupTask{}
	status := map[string]any{"tasks": tasks, "next_run_at": int64(0), "gaps": []alertGapView{}}
	if common.RDB != nil {
		if raw, err := common.RDB.Get(ctx, AlertRedisKey("history-status")).Bytes(); err == nil {
			// A rolling upgrade can temporarily see a status written by an old
			// leader. Expose only the current scheduler's progress fields.
			var cached struct {
				NextRun   int64            `json:"next_run_at"`
				Skipped   int64            `json:"skipped"`
				ExpiryLag map[string]int64 `json:"expiry_lag_ms"`
			}
			if common.Unmarshal(raw, &cached) == nil {
				status["next_run_at"], status["skipped"], status["expiry_lag_ms"] = cached.NextRun, cached.Skipped, cached.ExpiryLag
			}
		}
	}
	db := historyStateDB()
	if db == nil {
		return status, nil
	}
	err := db.WithContext(ctx).Where("kind NOT IN ?", []string{"coverage_floor", "collection_gap"}).Omit("plan", "mutation").Order("created_at DESC").Limit(50).Find(&tasks).Error
	status["tasks"] = tasks
	var meta []alertCleanupControl
	if err == nil {
		err = db.WithContext(ctx).Select("id,last_cleaned").Where("id IN ?", AlertHistoryTables[:]).Find(&meta).Error
	}
	last := map[string]int64{}
	for _, r := range meta {
		last[r.ID] = r.LastCleaned
	}
	status["last_cleaned_at"] = last
	if err == nil {
		status["gaps"], status["gaps_incomplete"] = recentAlertHistoryGaps(ctx, db, AlertLogDB())
	}
	return status, err
}

type historyFence struct {
	Owner string
	Epoch int64
}

func dbEpoch(db *gorm.DB) string {
	switch db.Dialector.Name() {
	case "postgres":
		return "CAST(EXTRACT(EPOCH FROM clock_timestamp()) AS BIGINT)"
	case "mysql":
		return "UNIX_TIMESTAMP()"
	default:
		return "CAST(strftime('%s','now') AS INTEGER)"
	}
}
func claimHistoryFence(ctx context.Context, db *gorm.DB, owner string) (historyFence, error) {
	db = db.WithContext(ctx)
	key := alertCleanupControl{ID: "fence"}
	err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&key).Error
	if err != nil {
		return historyFence{}, err
	}
	clock := dbEpoch(db)
	r := db.Model(&alertCleanupControl{}).Where("id = ? AND (owner = ? OR expires <= "+clock+")", "fence", owner).Updates(map[string]any{"owner": owner, "epoch": gorm.Expr("epoch + 1"), "expires": gorm.Expr(clock + "+ 12")})
	if r.Error != nil {
		return historyFence{}, r.Error
	}
	if r.RowsAffected != 1 {
		return historyFence{}, errHistoryUnavailable
	}
	if err = db.Take(&key, "id = ? AND owner = ?", "fence", owner).Error; err != nil {
		return historyFence{}, err
	}
	return historyFence{owner, key.Epoch}, nil
}
func (f historyFence) transaction(ctx context.Context, db *gorm.DB, fn func(*gorm.DB) error) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if db == alertMaintenanceDB.Load() {
			switch tx.Dialector.Name() {
			case "sqlite":
				if err := tx.Exec("PRAGMA busy_timeout=0").Error; err != nil {
					return err
				}
			case "mysql":
				if err := tx.Exec("SET SESSION innodb_lock_wait_timeout=1").Error; err != nil {
					return err
				}
			}
		}
		if tx.Dialector.Name() == "postgres" {
			if err := tx.Exec("SET LOCAL lock_timeout = '250ms'").Error; err != nil {
				return err
			}
			if err := tx.Exec("SET LOCAL statement_timeout = '1800ms'").Error; err != nil {
				return err
			}
		}
		clock := dbEpoch(tx)
		r := tx.Model(&alertCleanupControl{}).Where("id=? AND owner=? AND epoch=? AND expires > "+clock, "fence", f.Owner, f.Epoch).Updates(map[string]any{"expires": gorm.Expr(clock + "+12"), "batches": gorm.Expr("batches+1")})
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != 1 {
			return errHistoryUnavailable
		}
		return fn(tx)
	})
}

func candidateRange(db *gorm.DB, t AlertCleanupTask, table string, bound *alertCleanupBound) *gorm.DB {
	start, end := t.StartAt, t.EndAt
	if (table == AlertHistoryTables[1] || table == AlertHistoryTables[2]) && t.Kind == "manual" {
		start = (start + 59999) / 60000 * 60000
		end = end / 60000 * 60000
	}
	q := db.Table(table).Where("occurred_at >= ? AND occurred_at < ?", start, end)
	if bound == nil || t.Kind == "expiry" {
		return q
	}
	if len(bound.Seals) == 0 {
		return q.Where("1=0")
	}
	if len(bound.Seals) > 32 {
		// Encode a larger rollout roster as one bind. An OR per historical
		// boot can exceed SQLite expression depth and driver parameter limits.
		fences := make(map[string]string, len(bound.Seals))
		for _, seal := range bound.Seals {
			boot, _, ok := strings.Cut(seal, ":")
			if ok {
				fences[boot] = seal
			}
		}
		raw, _ := common.Marshal(fences)
		switch db.Dialector.Name() {
		case "postgres":
			q = q.Where("batch_id <= (CAST(? AS jsonb) ->> substr(batch_id,1,32))", string(raw))
		case "mysql":
			q = q.Where(`BINARY batch_id <= BINARY JSON_UNQUOTE(JSON_EXTRACT(?, CONCAT('$."', substr(batch_id,1,32), '"')))`, string(raw))
		case "clickhouse":
			q = q.Where("batch_id <= JSONExtractString(?,substring(batch_id,1,32))", string(raw))
		default:
			q = q.Where(`batch_id <= json_extract(?, '$."' || substr(batch_id,1,32) || '"')`, string(raw))
		}
	} else {
		var conditions []string
		var args []any
		for _, seal := range bound.Seals {
			boot, _, ok := strings.Cut(seal, ":")
			if ok {
				conditions = append(conditions, "batch_id BETWEEN ? AND ?")
				args = append(args, boot+":", seal)
			}
		}
		if len(conditions) == 0 {
			return q.Where("1=0")
		}
		q = q.Where("("+strings.Join(conditions, " OR ")+")", args...)
	}
	return q
}

// Indexed per-boot watermarks freeze the eligible append batches. Each writer
// serializes its own appends. Late observations have larger batch suffixes.
func snapshotHistory(ctx context.Context, db *gorm.DB, t *AlertCleanupTask) (alertCleanupPlan, error) {
	if db.Dialector.Name() == "clickhouse" || t.Kind == "expiry" {
		return historyBatchBoundaries(ctx, db, t)
	}
	// Freeze the manual request's upper batch boundaries without holding a
	// read transaction open while deleting the matching rows.
	scope, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	options := &sql.TxOptions{ReadOnly: true}
	if db.Dialector.Name() != "sqlite" {
		options.Isolation = sql.LevelRepeatableRead
	}
	var result alertCleanupPlan
	err := db.WithContext(scope).Transaction(func(tx *gorm.DB) error { var e error; result, e = historyBatchBoundaries(scope, tx, t); return e }, options)
	return result, err
}
func historyBatchBoundaries(ctx context.Context, db *gorm.DB, t *AlertCleanupTask) (alertCleanupPlan, error) {
	plan := alertCleanupPlan{}
	for _, table := range AlertHistoryTables {
		if t.Scope != "total" && t.Scope != table {
			continue
		}
		b := &alertCleanupBound{}
		plan[table] = b
		if t.Kind == "expiry" {
			continue
		}
		if db.Dialector.Name() == "clickhouse" {
			// MergeTree stores these columns compactly, and the group count is bounded.
			if err := db.WithContext(ctx).Raw("SELECT max(batch_id) FROM " + table + " GROUP BY substring(batch_id,1,32) LIMIT 4097 SETTINGS max_threads=1, max_execution_time=2, max_memory_usage=33554432").Scan(&b.Seals).Error; err != nil {
				return nil, err
			}
		} else {
			for {
				if len(b.Seals) == 32 {
					var older []string
					boot, _, _ := strings.Cut(b.Seals[31], ":")
					if err := db.WithContext(ctx).Table(table).Select("MAX(batch_id)").Where("batch_id < ?", boot+":").Group("substr(batch_id,1,32)").Limit(4065).Scan(&older).Error; err != nil {
						return nil, err
					}
					b.Seals = append(b.Seals, older...)
					break
				}
				q := db.WithContext(ctx).Table(table)
				if len(b.Seals) > 0 {
					boot, _, _ := strings.Cut(b.Seals[len(b.Seals)-1], ":")
					q = q.Where("batch_id < ?", boot+":")
				}
				var high []string
				if err := q.Order("batch_id DESC").Limit(1).Pluck("batch_id", &high).Error; err != nil {
					return nil, err
				}
				if len(high) == 0 {
					break
				}
				if len(high[0]) != 49 || high[0][32] != ':' {
					return nil, errors.New("invalid alert history batch")
				}
				b.Seals = append(b.Seals, high[0])
			}
		}
		if len(b.Seals) > 4096 {
			return nil, errHistoryWriterLimit
		}
	}
	return plan, nil
}

const historyScheduleCheckInterval = 2 * time.Minute

var historyWake = make(chan struct{}, 1)

func WakeAlertHistory() {
	select {
	case historyWake <- struct{}{}:
	default:
	}
}

var historyLeadership = redis.NewScript(`if redis.call('GET',KEYS[1]) == ARGV[1] then redis.call('PEXPIRE',KEYS[1],15000);return 1 end;if redis.call('SET',KEYS[1],ARGV[1],'NX','PX',15000) then return 1 end;return 0`)

func ownsHistory(ctx context.Context, owner string) bool {
	if common.RDB == nil {
		return false
	}
	v, e := historyLeadership.Run(ctx, common.RDB, []string{AlertRedisKey("history-leader")}, owner).Int()
	return e == nil && v == 1
}
func RunAlertHistoryMaintenance() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var hints <-chan *redis.Message
	if common.RDB != nil {
		sub := common.RDB.Subscribe(context.Background(), AlertRedisKey("history-wake"))
		defer sub.Close()
		hints = sub.Channel()
	}
	var nextScheduleCheck time.Time
	var idle bool
	for {
		force := false
		select {
		case <-ticker.C:
		case <-historyWake:
			force = true
		case msg, ok := <-hints:
			if !ok {
				hints = nil
				continue
			}
			if msg.Payload != "manual" && msg.Payload != "policy" {
				continue
			}
			force = true
		}
		db := alertMaintenanceDB.Load()
		if db == nil || AlertLogDB() == nil || common.RDB == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		// Keep the lease on idle ticks so only one replica schedules cleanup.
		if !ownsHistory(ctx, common.AlertingBootID) {
			nextScheduleCheck = time.Time{}
			cancel()
			continue
		}
		if !idle || force || !time.Now().Before(nextScheduleCheck) {
			p, err := LoadAlertPolicy(ctx)
			if err == nil && p.IsolatedLogStorage {
				state := historyStateDB()
				f, e := claimHistoryFence(ctx, state, common.AlertingBootID)
				if e == nil {
					now := time.Now()
					if force || !now.Before(nextScheduleCheck) {
						_ = scheduleHistory(ctx, db, state, f, p, now)
						if !now.Before(nextScheduleCheck) {
							nextScheduleCheck = now.Add(historyScheduleCheckInterval)
						}
					}
					err := advanceHistory(ctx, db, state, f, p, now)
					idle = errors.Is(err, errHistoryIdle)
				}
			}
		}
		cancel()
	}
}
func scheduleHistory(ctx context.Context, db, state *gorm.DB, f historyFence, p AlertPolicy, now time.Time) error {
	_ = common.RDB.ZRemRangeByScore(ctx, AlertRedisKey("uncommitted-coverage-gaps"), "-inf", strconv.FormatInt(now.Add(-time.Duration(p.RetentionHours)*time.Hour).UnixMilli(), 10)).Err()
	ctrl := alertCleanupControl{ID: "schedule"}
	if err := state.WithContext(ctx).Where("id=?", "schedule").Limit(1).Find(&ctrl).Error; err != nil {
		return err
	}
	previous := ctrl
	if db.Dialector.Name() == "clickhouse" && ctrl.TTL != p.RetentionHours {
		for _, table := range AlertHistoryTables {
			if !ownsHistory(ctx, f.Owner) {
				return errHistoryUnavailable
			}
			if err := db.WithContext(ctx).Exec(fmt.Sprintf("ALTER TABLE %s MODIFY TTL toDateTime(intDiv(occurred_at,1000)) + INTERVAL %d HOUR SETTINGS materialize_ttl_after_modify=0", table, p.RetentionHours)).Error; err != nil {
				return err
			}
		}
		ctrl.TTLRebuild = ctrl.TTL != 0
		ctrl.TTLTable = 0
		ctrl.TTLPartition = ""
		ctrl.TTL = p.RetentionHours
	}
	if db.Dialector.Name() == "clickhouse" && ctrl.TTLRebuild {
		// Recalculate existing parts one partition at a time. Leave normal
		// merges and other history mutations their background I/O budget.
		var busy uint64
		if err := db.WithContext(ctx).Raw("SELECT count() FROM system.mutations WHERE database=currentDatabase() AND table IN ? AND is_done=0", AlertHistoryTables[:]).Scan(&busy).Error; err != nil {
			return err
		}
		for busy == 0 && ctrl.TTLTable < len(AlertHistoryTables) {
			table := AlertHistoryTables[ctrl.TTLTable]
			var ids []string
			if err := db.WithContext(ctx).Raw("SELECT partition_id FROM system.parts WHERE database=currentDatabase() AND table=? AND active AND partition_id>? ORDER BY partition_id LIMIT 1", table, ctrl.TTLPartition).Scan(&ids).Error; err != nil {
				return err
			}
			if len(ids) == 0 {
				ctrl.TTLTable++
				ctrl.TTLPartition = ""
				continue
			}
			if !ownsHistory(ctx, f.Owner) {
				return errHistoryUnavailable
			}
			if err := db.WithContext(ctx).Exec("ALTER TABLE "+table+" MATERIALIZE TTL IN PARTITION ID ? SETTINGS mutations_sync=0", ids[0]).Error; err != nil {
				return err
			}
			ctrl.TTLPartition = ids[0]
			break
		}
		ctrl.TTLRebuild = ctrl.TTLTable < len(AlertHistoryTables)
	}

	err := f.transaction(ctx, state, func(tx *gorm.DB) error {
		var active []string
		if err := tx.Model(&AlertCleanupTask{}).Where("kind IN ? AND status IN ?", []string{"manual", "expiry"}, []string{"pending", "waiting", "planning", "running"}).Limit(1).Pluck("id", &active).Error; err != nil {
			return err
		}
		interval := (time.Duration(p.CleanupIntervalMinutes) * time.Minute).Milliseconds()
		if ctrl.Interval != p.CleanupIntervalMinutes || ctrl.NextRun == 0 {
			ctrl.Interval = p.CleanupIntervalMinutes
			ctrl.NextRun = now.UnixMilli() + interval
		} else if ctrl.NextRun <= now.UnixMilli() {
			due := (now.UnixMilli()-ctrl.NextRun)/interval + 1
			if len(active) > 0 {
				ctrl.Skipped += due
			} else {
				ctrl.Skipped += due - 1
				task := AlertCleanupTask{ID: AlertIdentity("expiry", ctrl.NextRun), Kind: "expiry", Scope: "total", EndAt: now.Add(-time.Duration(p.RetentionHours) * time.Hour).UnixMilli(), Revision: p.Revision, Status: "waiting"}
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&task).Error; err != nil {
					return err
				}
			}
			ctrl.NextRun += due * interval
		}
		// The floor preserves historical gaps when automatic job metadata
		// ages out and a later policy extends the visible retention window.
		var retired []AlertCleanupTask
		cutoff := now.Add(-time.Duration(max(p.RetentionHours, 72)) * time.Hour).UnixMilli()
		if err := tx.Select("id,gap_end").Where("kind IN ? AND status IN ? AND created_at < ? AND gap_end < ?", []string{"expiry", "capacity", "collection_gap"}, []string{"done", "superseded", "failed"}, cutoff, cutoff).Order("created_at").Limit(64).Find(&retired).Error; err != nil {
			return err
		}
		if len(retired) > 0 {
			ids := make([]string, 0, len(retired))
			var floor int64
			for _, r := range retired {
				ids = append(ids, r.ID)
				floor = max(floor, r.GapEnd)
			}
			if floor > 0 {
				row := AlertCleanupTask{ID: "retention-floor", Kind: "coverage_floor", Status: "done", GapEnd: floor}
				if e := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; e != nil {
					return e
				}
				if e := tx.Model(&row).Where("gap_end < ?", floor).Update("gap_end", floor).Error; e != nil {
					return e
				}
			}
			if err := tx.Where("id IN ?", ids).Delete(&AlertCleanupTask{}).Error; err != nil {
				return err
			}
		}
		if previous != ctrl {
			if err := tx.Save(&ctrl).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	overdue := map[string]int64{}
	retentionStart := now.Add(-time.Duration(p.RetentionHours) * time.Hour).UnixMilli()
	for _, table := range AlertHistoryTables {
		var oldest []int64
		if err := db.WithContext(ctx).Table(table).Order("occurred_at,id").Limit(1).Pluck("occurred_at", &oldest).Error; err == nil {
			lag := int64(0)
			if len(oldest) > 0 {
				lag = max(0, retentionStart-oldest[0])
			}
			overdue[table] = lag
		}
	}
	status := map[string]any{"expiry_lag_ms": overdue, "next_run_at": ctrl.NextRun, "skipped": ctrl.Skipped}
	data, _ := common.Marshal(status)
	_ = common.RDB.Set(ctx, AlertRedisKey("history-status"), data, 2*historyScheduleCheckInterval).Err()
	return nil
}

var errHistoryWriterLimit = errors.New("alert history snapshot exceeds writer budget")
var errHistoryIdle = errors.New("no alert history job due")

func advanceHistory(ctx context.Context, db, state *gorm.DB, f historyFence, p AlertPolicy, now time.Time) (workErr error) {
	var t AlertCleanupTask
	r := state.WithContext(ctx).Where("kind IN ? AND status IN ?", []string{"expiry", "manual", "capacity"}, []string{"pending", "waiting", "planning", "running"}).Order("CASE WHEN kind='capacity' THEN 0 WHEN status IN ('waiting','pending') THEN 2 ELSE 1 END, created_at, id").Limit(1).Find(&t)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected == 0 {
		return errHistoryIdle
	}
	if t.Kind == "capacity" {
		// The previous version committed the data gap (and any ClickHouse
		// submission marker) before deleting. Stop under the same fence as
		// deletion and retain that evidence even when the outcome is unknown.
		return f.transaction(ctx, state, func(tx *gorm.DB) error {
			return tx.Model(&t).Where("kind=? AND status=?", "capacity", t.Status).Updates(map[string]any{
				"status": "superseded", "finished_at": now.UnixMilli(),
				"error": "capacity_cleanup_retired", "plan": "", "retry_at": 0,
			}).Error
		})
	}
	pressure, err := common.RDB.Exists(ctx, AlertRedisKey("history-write-pressure")).Result()
	if err != nil {
		return err
	}
	if pressure > 0 {
		if t.Error != "write_latency_backoff" {
			if err = f.transaction(ctx, state, func(tx *gorm.DB) error { return tx.Model(&t).Update("error", "write_latency_backoff").Error }); err != nil {
				return err
			}
		}
		return errHistoryIdle
	}
	if t.RetryAt > now.UnixMilli() {
		return errHistoryIdle
	}
	defer func() {
		if workErr != nil && !errors.Is(workErr, errHistoryIdle) {
			contextForStatus, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			if ownsHistory(contextForStatus, f.Owner) {
				_ = f.transaction(contextForStatus, state, func(tx *gorm.DB) error {
					return tx.Model(&t).Updates(map[string]any{"error": "cleanup_retry", "retry_at": time.Now().Add(30 * time.Second).UnixMilli()}).Error
				})
			}
		}
	}()
	if t.Kind == "expiry" && t.Revision != p.Revision {
		return f.transaction(ctx, state, func(tx *gorm.DB) error {
			return tx.Model(&t).Updates(map[string]any{"status": "superseded", "finished_at": now.UnixMilli()}).Error
		})
	}
	// Stop bounded expiry passes on budget exhaustion. Manual tasks keep
	// their explicitly requested interval and can span multiple passes.
	if t.Kind == "expiry" && (t.Removed >= 8192 || now.UnixMilli()-t.CreatedAt > 60000) {
		// A busy log store may exhaust every automatic pass. Reserve one
		// bounded batch for management history even when log rows remain.
		if _, err := CleanAlertManagementHistory(ctx, t.ID, t.StartAt, t.EndAt, true); err != nil {
			return err
		}
		return f.transaction(ctx, state, func(tx *gorm.DB) error {
			return tx.Model(&t).Updates(map[string]any{"status": "done", "finished_at": now.UnixMilli()}).Error
		})
	}
	var plan alertCleanupPlan
	if t.Plan == "" {
		var err error
		if db.Dialector.Name() == "clickhouse" && t.Kind == "expiry" {
			plan = alertCleanupPlan{}
		} else {
			plan, err = snapshotHistory(ctx, db, &t)
		}
		if errors.Is(err, errHistoryWriterLimit) {
			// An oversized roster must not prevent ordinary expiry from
			// reclaiming old boots or block later administrative requests.
			return f.transaction(ctx, state, func(tx *gorm.DB) error {
				return tx.Model(&t).Updates(map[string]any{"status": "failed", "finished_at": now.UnixMilli(), "error": "snapshot_writer_budget"}).Error
			})
		}
		if err != nil {
			return err
		}
		t.StartedAt = now.UnixMilli()
	} else if err := common.UnmarshalJsonStr(t.Plan, &plan); err != nil {
		return err
	}
	if plan == nil {
		return errors.New("invalid alert cleanup plan")
	}
	if t.Status != "running" || t.Plan == "" {
		t.Status = "running"
		data, err := common.Marshal(plan)
		if err != nil {
			return err
		}
		t.Plan = string(data)
		if err = f.transaction(ctx, state, func(tx *gorm.DB) error {
			return tx.Model(&t).Updates(map[string]any{"plan": t.Plan, "started_at": t.StartedAt, "status": t.Status, "error": ""}).Error
		}); err != nil {
			return err
		}
	}
	if db.Dialector.Name() == "clickhouse" {
		return advanceHistoryMutation(ctx, db, state, f, &t, plan)
	}
	// Up to four short transactions in one scheduling slice. Release SQLite's
	// write lock and the connection between batches.
	for range 4 {
		if !ownsHistory(ctx, f.Owner) {
			return errHistoryUnavailable
		}
		current, err := LoadAlertPolicy(ctx)
		if err != nil || current.Revision != p.Revision || !current.IsolatedLogStorage {
			return errHistoryUnavailable
		}
		didWork := false
		for _, table := range AlertHistoryTables {
			b := plan[table]
			if b == nil || t.Kind == "manual" && len(b.Seals) == 0 {
				continue
			}
			var rows []AlertHistoryRow
			if err := candidateRange(db.WithContext(ctx), t, table, b).Select("id,occurred_at").Order("occurred_at,id").Limit(256).Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) == 0 {
				continue
			}
			ids := make([]string, len(rows))
			for i := range rows {
				ids[i] = rows[i].ID
			}
			err := f.transaction(ctx, state, func(tx *gorm.DB) error {
				result := candidateRange(tx, t, table, b).Where("id IN ?", ids).Delete(&AlertHistoryRow{})
				if result.Error != nil {
					return result.Error
				}
				t.Removed += result.RowsAffected
				b.Removed += result.RowsAffected
				if table == AlertHistoryTables[1] || table == AlertHistoryTables[2] {
					includeAlertGap(&t, rows[0].OccurredAt, rows[len(rows)-1].OccurredAt+60000)
				}
				raw, e := common.Marshal(plan)
				if e != nil {
					return e
				}
				return tx.Model(&t).Updates(map[string]any{"removed": t.Removed, "gap_start": t.GapStart, "gap_end": t.GapEnd, "plan": string(raw), "error": ""}).Error
			})
			if err != nil {
				return err
			}
			didWork = true
			break
		}
		if !didWork {
			return finishHistory(ctx, state, f, &t, plan)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(75 * time.Millisecond):
		}
	}
	return nil
}
func includeAlertGap(t *AlertCleanupTask, a, b int64) {
	if t.GapEnd == 0 || a < t.GapStart {
		t.GapStart = a
	}
	if b > t.GapEnd {
		t.GapEnd = b
	}
}
func finishHistory(ctx context.Context, state *gorm.DB, f historyFence, t *AlertCleanupTask, plan alertCleanupPlan) error {
	if t.Kind == "manual" || t.Kind == "expiry" {
		more, err := CleanAlertManagementHistory(ctx, t.ID, t.StartAt, t.EndAt, t.Kind == "expiry")
		if err != nil || more {
			return err
		}
	}
	err := f.transaction(ctx, state, func(tx *gorm.DB) error {
		for table, b := range plan {
			if b.Removed > 0 {
				row := alertCleanupControl{ID: table, LastCleaned: time.Now().UnixMilli()}
				if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"last_cleaned"})}).Create(&row).Error; err != nil {
					return err
				}
			}
		}
		return tx.Model(t).Updates(map[string]any{"status": "done", "finished_at": time.Now().UnixMilli(), "plan": "", "mutation": "", "error": ""}).Error
	})
	if err == nil {
		WakeAlertHistory()
	}
	return err
}

type alertHistoryMutation struct {
	Table, Marker string
	Rows          int64
}

func advanceHistoryMutation(ctx context.Context, db, state *gorm.DB, f historyFence, t *AlertCleanupTask, plan alertCleanupPlan) error {
	if t.Kind == "expiry" {
		// Retention of the ClickHouse history tables is owned by their TTL.
		return finishHistory(ctx, state, f, t, plan)
	}
	if t.Kind != "manual" {
		return ErrAlertConflict
	}
	if t.Mutation != "" {
		var m alertHistoryMutation
		if err := common.UnmarshalJsonStr(t.Mutation, &m); err != nil {
			return err
		}
		b := plan[m.Table]
		if b == nil || m.Marker == "" || m.Rows < 0 {
			return errors.New("invalid alert cleanup mutation")
		}
		var rows []struct {
			MutationID string
			Done       uint8
			Failure    string
		}
		err := db.WithContext(ctx).Raw("SELECT mutation_id, is_done AS done, latest_fail_reason AS failure FROM system.mutations WHERE database=currentDatabase() AND table=? AND position(command,?)>0 ORDER BY create_time DESC LIMIT 1", m.Table, m.Marker).Scan(&rows).Error
		if err != nil {
			return err
		}
		if len(rows) == 0 || rows[0].Done == 0 {
			reason := ""
			if len(rows) == 0 {
				reason = "mutation_submission_unconfirmed"
			} else if rows[0].Failure != "" {
				reason = "mutation_failed"
			}
			if reason != "" && reason != t.Error {
				return f.transaction(ctx, state, func(tx *gorm.DB) error { return tx.Model(t).Update("error", reason).Error })
			}
			return nil
		}
		b.MutationDone = true
		b.Removed = m.Rows
		t.Removed += m.Rows
		raw, _ := common.Marshal(plan)
		return f.transaction(ctx, state, func(tx *gorm.DB) error {
			return tx.Model(t).Updates(map[string]any{"mutation": "", "removed": t.Removed, "plan": string(raw)}).Error
		})
	}
	// A mutation submitted by the retired worker can continue on the server.
	// Never issue a second application delete while it is still working.
	var busy []string
	if err := db.WithContext(ctx).Raw("SELECT mutation_id FROM system.mutations WHERE database=currentDatabase() AND table IN ? AND is_done=0 AND position(command,'alert_cleanup_')>0 LIMIT 1", AlertHistoryTables[:]).Scan(&busy).Error; err != nil {
		return err
	}
	if len(busy) > 0 {
		return nil
	}
	for _, table := range AlertHistoryTables {
		b := plan[table]
		if b == nil || b.MutationDone || len(b.Seals) == 0 {
			continue
		}
		var n int64
		q := candidateRange(db.WithContext(ctx), *t, table, b)
		if err := q.Session(&gorm.Session{}).Count(&n).Error; err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		marker := "alert_cleanup_" + common.GetUUID()
		m := alertHistoryMutation{table, marker, n}
		raw, _ := common.Marshal(m)
		if table == AlertHistoryTables[1] || table == AlertHistoryTables[2] {
			var bounds struct{ First, Last int64 }
			if err := q.Session(&gorm.Session{}).Select("min(occurred_at) AS first,max(occurred_at) AS last").Scan(&bounds).Error; err != nil {
				return err
			}
			includeAlertGap(t, bounds.First, bounds.Last+60000)
		}
		// Reserve the operation before submission. On an unknown outcome the new
		// owner reconciles system.mutations and never submits a second mutation.
		if err := f.transaction(ctx, state, func(tx *gorm.DB) error {
			return tx.Model(t).Updates(map[string]any{"mutation": string(raw), "gap_start": t.GapStart, "gap_end": t.GapEnd}).Error
		}); err != nil {
			return err
		}
		stmt := q.Session(&gorm.Session{DryRun: true}).Select("id").Find(&AlertHistoryRow{}).Statement
		_, predicate, ok := strings.Cut(stmt.SQL.String(), " WHERE ")
		if !ok {
			return errors.New("invalid alert cleanup predicate")
		}
		sql := "ALTER TABLE " + table + " DELETE WHERE (" + predicate + ") AND '" + marker + "' != '' SETTINGS mutations_sync=0"
		return db.WithContext(ctx).Exec(sql, stmt.Vars...).Error
	}
	return finishHistory(ctx, state, f, t, plan)
}
