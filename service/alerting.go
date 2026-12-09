package service

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/alerting"

	"github.com/go-redis/redis/v8"
)

var AlertEngine = &alerting.Engine{BootID: common.AlertingBootID}
var AlertTargetVault *alerting.TargetVault
var alertingStartOnce sync.Once
var alertPolicy atomic.Pointer[model.AlertPolicy]
var alertStatus atomic.Value // local readiness reason
var alertSampleSequence atomic.Uint64
var alertLocalNode atomic.Pointer[alertNodeStatus]
var lastAlertCollected atomic.Int64

type alertNodeStatus struct {
	Node          string `json:"node_id"`
	Boot          string `json:"boot_id"`
	Mode          string `json:"mode"`
	Revision      int64  `json:"revision"`
	Confirmed     int64  `json:"confirmed_at"`
	LastCollected int64  `json:"last_collected_at"`
	Reason        string `json:"reason,omitempty"`
}

var alertPolicyMu sync.Mutex
var alertFlushMu sync.Mutex
var alertingClockStart = time.Now()
var alertClockMu sync.Mutex
var workerClock alertClock

type alertClock struct {
	offset     int64
	lastWall   time.Time
	validSince time.Time
}

// A rollback can revisit minutes already written by this boot. Resume on
// a fresh minute beyond both sides of the jump; never count the gap as a hold.
func (c *alertClock) observe(now time.Time, elapsed time.Duration) bool {
	offset := now.UnixMilli() - elapsed.Milliseconds()
	if c.lastWall.IsZero() {
		c.offset = offset
	}
	drift := offset - c.offset
	jumped := drift < -5000 || drift > 5000
	if jumped {
		latest := max(now.UnixMilli(), c.lastWall.UnixMilli())
		boundary := time.UnixMilli(latest).Truncate(time.Minute).Add(time.Minute)
		if boundary.After(c.validSince) {
			c.validSince = boundary
		}
		c.offset = offset
	}
	c.lastWall = now
	return jumped
}

func sampleAlertClock() (time.Time, time.Time) {
	alertClockMu.Lock()
	defer alertClockMu.Unlock()
	now := time.Now()
	if workerClock.observe(now, now.Sub(alertingClockStart)) {
		common.InvalidateAlertWindow()
		lastAlertCollected.Store(0)
	}
	return now, workerClock.validSince
}

// The first safe minute closes after 60s and the engine watermark trails by 35s.
func alertClockWarming(now, validSince time.Time) bool {
	return !validSince.IsZero() && alerting.AcceptedMinuteEnd(now).Before(validSince.Add(time.Minute))
}

func StartAlerting() {
	alertingStartOnce.Do(func() {
		common.SetAlertRuntime(common.AlertRuntime{Mode: "off"})
		var keys map[string]string
		if raw := os.Getenv("ALERTING_ENCRYPTION_KEYS"); raw != "" && common.UnmarshalJsonStr(raw, &keys) == nil {
			vault, err := alerting.NewTargetVault(os.Getenv("ALERTING_ACTIVE_KEY_ID"), keys)
			if err == nil {
				AlertTargetVault = vault
				AlertEngine.Deliver = vault.Deliver
			}
		}
		model.SetAlertInputFilter(func(f model.AlertObservation) bool {
			return f.ID != "" && f.Namespace == "health" || alerting.WantsMinute(f)
		})
		common.SetAlertHealthSink(recordAlertHealth)
		go func() {
			for {
				// Online indexes on an existing receipt or job backlog can take minutes.
				// This worker runs after startup; the schema lock has its own short wait.
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
				err := model.EnsureAlertSchema(ctx)
				cancel()
				if err != nil {
					alertStatus.Store("schema_initializing")
				} else {
					ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
					err = model.InitializeAlertNamespace(ctx)
					cancel()
					if err == nil {
						break
					}
					alertStatus.Store("deployment_namespace_unavailable")
				}
				time.Sleep(30 * time.Second)
			}
			go model.RunAlertAdmissionRefresh()
			go model.RetireAlertTransport(context.Background())
			go runAlertPolicy()
			go runAlertMinutes()
			go runAlertWorkers()
			go runIndependentAlertWatchdog()
			model.RunAlertHistoryMaintenance()
		}()
	})
}

func RefreshAlertPolicy(ctx context.Context) error {
	alertPolicyMu.Lock()
	defer alertPolicyMu.Unlock()
	p, err := model.LoadAlertPolicy(ctx)
	if err != nil {
		return err
	}
	alertPolicy.Store(&p)
	mode := p.Mode
	if mode == "off" || !p.IsolatedLogStorage {
		common.SetAlertRuntime(common.AlertRuntime{Mode: "off", ValidUntil: time.Now().Add(120 * time.Second)})
		model.AlertIngress.Discard()
		alertFlushMu.Lock()
		alertFlushMu.Unlock()
	}

	reason := ""
	if !p.IsolatedLogStorage {
		mode = "off"
		if p.Mode != "off" {
			reason = "isolated_log_storage_required"
		}
	} else if err = model.PrepareAlertLog(ctx, true, p.RetentionHours); err != nil {
		mode = "off"
		reason = "log_storage_unavailable"
	} else if mode != "off" {
		if err = alerting.RefreshMinutePlan(ctx); err != nil {
			mode = "off"
			reason = "rule_snapshot_unavailable"
		}
	}
	common.SetAlertRuntime(common.AlertRuntime{Mode: mode, ValidUntil: time.Now().Add(120 * time.Second)})
	if mode == "off" {
		model.AlertIngress.Discard()
	}
	now, validSince := sampleAlertClock()
	status := alertNodeStatus{Node: common.NodeName, Boot: common.AlertingBootID, Mode: mode, Revision: p.Revision, Confirmed: now.UnixMilli(), LastCollected: lastAlertCollected.Load()}
	if mode != "off" && alertClockWarming(now, validSince) {
		status.Reason = "clock_warming_up"
	}
	alertLocalNode.Store(&status)
	if common.RDB != nil {
		if raw, e := common.Marshal(status); e == nil {
			_ = common.RDB.Set(ctx, model.AlertRedisKey("status:"+common.NodeName), raw, 120*time.Second).Err()
		}
	}
	alertStatus.Store(reason)
	return err
}
func runAlertPolicy() {
	ticker := time.NewTicker(45 * time.Second)
	defer ticker.Stop()
	var hints <-chan *redis.Message
	if common.RedisEnabled && common.RDB != nil {
		sub := common.RDB.Subscribe(context.Background(), model.AlertRedisKey("policy"))
		defer sub.Close()
		hints = sub.Channel()
	}
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = RefreshAlertPolicy(ctx)
		cancel()
		select {
		case <-ticker.C:
		case _, ok := <-hints:
			if !ok {
				hints = nil
			}
		}
	}
}
func recordAlertHealth(ctx context.Context, event common.AlertHealthEvent) error {
	f := model.AlertObservation{Namespace: "health", Kind: event.Kind, Layer: event.Layer, OccurredAt: event.OccurredAt, UserID: event.UserID, TokenID: event.TokenID, ChannelID: event.ChannelID, ModelKey: event.Model, Protocol: event.Protocol, Stream: event.Stream, Outcome: event.Outcome, SampleClass: event.SampleClass, DurationMS: event.DurationMS, TTFTMS: event.TTFTMS, RequestID: event.RequestID, ConfigVersion: event.ConfigVersion, AttributionCovered: event.AttributionCovered}
	if f.SampleClass == "" {
		f.SampleClass = "production"
	}

	if event.Kind == "admission" {
		alerting.CountAdmission(f)
		return nil
	}
	if p := alertPolicy.Load(); p != nil && p.SampleBPS > 0 && f.Kind == "finished" && slices.Contains(p.SampleChannelIDs, f.ChannelID) {
		f.ID = fmt.Sprintf("%s-%x", common.AlertingBootID, alertSampleSequence.Add(1))
	}
	return model.EnqueueAlertObservation(ctx, f)
}
func runAlertMinutes() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	var c alerting.MinuteCollector
	for range t.C {
		alertFlushMu.Lock()
		now, validSince := sampleAlertClock()
		if !validSince.IsZero() && now.Before(validSince.Add(-time.Minute)) {
			// An earlier incarnation of these wall-clock minutes already exists.
			model.AlertIngress.Discard()
			c = alerting.MinuteCollector{}
			alertFlushMu.Unlock()
			continue
		}
		p := alertPolicy.Load()
		if p == nil {
			alertFlushMu.Unlock()
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if c.Tick(ctx, *p, now) == nil && c.LastSealed > 0 && common.AlertCollectionEnabled() {
			lastAlertCollected.Store(c.LastSealed)
		}
		cancel()
		alertFlushMu.Unlock()
	}
}

var renewAlertLease = redis.NewScript(`if redis.call('GET',KEYS[1]) == ARGV[1] then return redis.call('EXPIRE',KEYS[1],ARGV[2]) end; if redis.call('SET',KEYS[1],ARGV[1],'NX','EX',ARGV[2]) then return 1 end; return 0`)

func runAlertWorkers() {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	actionsFirst := false
	for range t.C {
		now, validSince := sampleAlertClock()
		if !common.AlertCollectionEnabled() || alertClockWarming(now, validSince) || !common.RedisEnabled || common.RDB == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		ok, err := renewAlertLease.Run(ctx, common.RDB, []string{model.AlertRedisKey("leader")}, common.AlertingBootID, 20).Int()
		if err == nil && ok == 1 {
			notify := common.AlertNotificationsEnabled()
			if notify {
				_ = AlertEngine.ReconcileJobs(ctx, now)
			}
			if alerting.HasEnabledRules() {
				if notify {
					// Leave dispatch time even when many rules are due together.
					evaluation, done := context.WithTimeout(ctx, 4*time.Second)
					_ = AlertEngine.EvaluateSince(evaluation, now, validSince)
					done()
				} else {
					_ = AlertEngine.EvaluateSince(ctx, now, validSince)
				}
			}
			kinds := [2]string{"notify", "action"}
			if common.AlertActionsAllowed() {
				// Slow external sends can exhaust a tick. Give actions the first
				// turn on alternate ticks when both kinds are enabled.
				if actionsFirst {
					kinds[0], kinds[1] = kinds[1], kinds[0]
				}
				actionsFirst = !actionsFirst
			}
			for _, kind := range kinds {
				if !common.AlertNotificationsEnabled() || kind == "action" && !common.AlertActionsAllowed() {
					continue
				}
				_ = AlertEngine.RunUrgentJobs(ctx, kind, now)
				_ = AlertEngine.RunJobs(ctx, kind, now)
				if kind == "action" && common.AlertActionsAllowed() {
					_ = AlertEngine.RecoverHolds(ctx, now)
				}
			}
		}
		cancel()
	}
}
func runIndependentAlertWatchdog() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		targets := alerting.WatchdogTargets()
		if len(targets) == 0 || !common.AlertCollectionEnabled() || common.RDB == nil {
			continue
		}
		now, validSince := sampleAlertClock()
		if alertClockWarming(now, validSince) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		ok, e := renewAlertLease.Run(ctx, common.RDB, []string{model.AlertRedisKey("watchdog-leader")}, common.AlertingBootID, 65).Int()
		if e == nil && ok == 1 {
			_ = AlertEngine.Watchdog(ctx, targets, now)
		}
		cancel()
	}
}
func AlertEngineHealth(ctx context.Context) (map[string]any, error) {
	p, err := model.LoadAlertPolicy(ctx)
	if err != nil {
		return nil, err
	}
	status, _ := alertStatus.Load().(string)
	now, validSince := sampleAlertClock()
	if status == "" && common.AlertCollectionEnabled() && alertClockWarming(now, validSince) {
		status = "clock_warming_up"
	}
	var nodes []model.SystemInstance
	if err = model.DB.WithContext(ctx).Select("node_name").Where("last_seen_at >= ?", time.Now().Unix()-model.SystemInstanceStaleAfterSeconds).Limit(101).Find(&nodes).Error; err != nil {
		return nil, err
	}
	sources := make([]alertNodeStatus, 0, len(nodes))
	missing := []string{}
	keys := make([]string, len(nodes))
	for i, n := range nodes {
		keys[i] = model.AlertRedisKey("status:" + n.NodeName)
	}
	var statuses []any
	if common.RDB != nil && len(keys) > 0 {
		statuses, _ = common.RDB.MGet(ctx, keys...).Result()
	}
	for i, node := range nodes {
		var n alertNodeStatus
		if v := alertLocalNode.Load(); v != nil && node.NodeName == v.Node {
			n = *v
		} else if i < len(statuses) {
			raw, _ := statuses[i].(string)
			_ = common.UnmarshalJsonStr(raw, &n)
		}
		if n.Node == "" {
			missing = append(missing, node.NodeName)
		} else {
			sources = append(sources, n)
		}
	}
	if len(nodes) == 0 {
		if n := alertLocalNode.Load(); n != nil {
			sources = append(sources, *n)
		}
	}
	return map[string]any{"enabled": common.AlertCollectionEnabled(), "paused": !common.AlertCollectionEnabled(), "actions_enabled": common.AlertActionsAllowed(), "shadow_mode": !common.AlertNotificationsEnabled(), "encryption_configured": AlertTargetVault != nil, "reason": status, "mode": p.Mode, "revision": p.Revision, "dropped": model.AlertIngress.Dropped(), "receive_mode": "memory_queue", "sources": sources, "uncovered_nodes": missing}, nil
}
