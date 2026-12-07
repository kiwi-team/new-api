package alerting

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"maps"
	"math/bits"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

// A dimension is shared by rules with identical input filters. Notification
// destinations and evaluation thresholds do not duplicate the source counts.
type minuteDimension struct {
	id            string
	target        MonitoredTarget
	spec          model.AlertRuleSpec
	source, layer string
	metrics       minuteMetrics
}

type minuteMetrics struct {
	sequence, duration, ttft, slow, starts, terminal bool
}

func dimensionID(t MonitoredTarget, s model.AlertRuleSpec) string {
	stream := "any"
	if s.Condition.Stream != nil {
		if *s.Condition.Stream {
			stream = "stream"
		} else {
			stream = "nonstream"
		}
	}
	keys := slices.Clone(s.Scope.EntityIDs)
	slices.Sort(keys)
	return model.AlertIdentity("series", metricNamespace(s), t.Key(), t.ConfigVersion, t.OwnerUserID, s.Scope.IncludeFuture, keys, s.Condition.LatencyBasis, s.Condition.Protocol, stream, s.Condition.SlowThresholdMS)
}

type seriesTarget struct {
	kind  string
	id    int
	model string
}
type ruleRevision struct{ id, revision int64 }

type minutePlan struct {
	sourceDB   *gorm.DB
	snapshotAt time.Time
	targets    map[ruleRevision][]MonitoredTarget
	metrics    map[string]minuteMetrics
	indexed    map[seriesTarget][]minuteDimension
	ids        map[string]bool

	systemTargets []int64
	hasRules      bool
	channels      map[int]model.Channel

	dims    []minuteDimension
	version string
}

var activeMinutes atomic.Pointer[minutePlan]

func RefreshMinutePlan(ctx context.Context) error {
	var rules []model.AlertRule
	if err := model.DB.WithContext(ctx).Where("enabled = ?", true).Order("id").Limit(1001).Find(&rules).Error; err != nil {
		return err
	}
	if len(rules) > 1000 {
		return errors.New("alert rule limit exceeded")
	}
	p := &minutePlan{sourceDB: model.DB, snapshotAt: time.Now(), targets: map[ruleRevision][]MonitoredTarget{}, channels: map[int]model.Channel{}, indexed: map[seriesTarget][]minuteDimension{}, ids: map[string]bool{}}
	channelIDs := map[int]bool{}
	flags := map[string]minuteMetrics{}
	resolved := map[string][]MonitoredTarget{}
	cachedTargetCount := 0
	seen := p.ids
	for _, r := range rules {
		s, err := model.AlertRuleConfig(r)
		if err != nil {
			continue
		}
		p.hasRules = true
		if systemMetric(s.Condition.Metric) && r.OwnerUserID == 0 {
			for _, id := range s.Notify.TargetIDs {
				if len(p.systemTargets) < 10 && !slices.Contains(p.systemTargets, id) {
					p.systemTargets = append(p.systemTargets, id)
				}
			}
		}
		if systemMetric(s.Condition.Metric) || s.Condition.Metric == "balance_remaining" || s.Condition.Metric == "budget_remaining_ratio" || !slices.Contains(Metrics, s.Condition.Metric) {
			continue
		}
		scopeKey := model.AlertIdentity(r.OwnerUserID, s.Scope)
		targets, cached := resolved[scopeKey]
		if !cached {
			targets, err = ResolveTargets(ctx, r, s)
			if err == nil && len(resolved) < 1024 {
				resolved[scopeKey] = targets
			}
		}
		if errors.Is(err, ErrInvalid) || errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if cachedTargetCount+len(targets) <= 2048 {
			p.targets[ruleRevision{r.ID, r.Revision}] = targets
			cachedTargetCount += len(targets)
		}
		for _, t := range targets {
			k := dimensionID(t, s)
			if !seen[k] && len(seen) >= 1024 {
				continue
			}
			f := flags[k]
			if !trafficMetric(s.Condition.Metric) {
				f.terminal = true
			}
			switch s.Condition.Metric {
			case "duration_ms":
				f.duration = true
			case "slow_request_rate", "slow_request_count":
				f.slow = true
			case "ttft_ms":
				f.ttft = true
			case "consecutive_failures":
				f.sequence = true
			case "request_started_count", "request_volume_change":
				f.starts = true
			}
			flags[k] = f
			if seen[k] {
				continue
			}
			seen[k] = true
			if t.Type == "channel" || t.Type == "channel_model" {
				channelIDs[t.ID] = true
			}
			layer := "request"
			if s.Condition.LatencyBasis == "channel_attempt" {
				layer = "channel_attempt"
			}
			p.dims = append(p.dims, minuteDimension{id: k, target: t, spec: s, source: metricNamespace(s), layer: layer})
		}
		p.version = model.AlertIdentity(p.version, r.ID, r.Revision)
	}
	if len(channelIDs) > 0 {
		ids := make([]int, 0, len(channelIDs))
		for id := range channelIDs {
			ids = append(ids, id)
		}
		var rows []model.Channel
		if err := model.DB.WithContext(ctx).Select("id", "name", "type", "base_url", "models", "model_mapping", "group", "settings").Where("id IN ?", ids).Find(&rows).Error; err != nil {
			return err
		}
		for _, ch := range rows {
			p.channels[ch.Id] = ch
		}
	}
	for _, d := range p.dims {
		d.metrics = flags[d.id]
		group := seriesTarget{d.target.Type, d.target.ID, d.target.Model}
		p.indexed[group] = append(p.indexed[group], d)
	}
	p.metrics = flags
	p.version = model.AlertIdentity(p.version, slices.Sorted(maps.Keys(p.ids)))
	activeMinutes.Store(p)
	return nil
}

func HasEnabledRules() bool { p := activeMinutes.Load(); return p != nil && p.hasRules }
func WatchdogTargets() []int64 {
	p := activeMinutes.Load()
	if p == nil {
		return nil
	}
	return p.systemTargets
}

func ChannelIdentity(id int, raw string) (key, version string) {
	p := activeMinutes.Load()
	if p != nil {
		if ch, ok := p.channels[id]; ok {
			key, _, version = model.ResolveChannelModelIdentity(&ch, raw)
			return key, version
		}
	}
	return raw, ""
}
func (d minuteDimension) matches(f model.AlertObservation) bool {
	if f.Kind == "admission" && !d.metrics.starts || f.Kind == "finished" && !d.metrics.terminal {
		return false
	}
	if f.Namespace != d.source || (f.Namespace == "health" && (f.Layer != d.layer || f.SampleClass != "production" && f.SampleClass != "unsupported")) {
		return false
	}
	s, t := d.spec, d.target
	if s.Condition.Protocol != "" && f.Protocol != s.Condition.Protocol || s.Condition.Stream != nil && f.Stream != *s.Condition.Stream || t.ConfigVersion != "" && t.ConfigVersion != f.ConfigVersion {
		return false
	}
	switch t.Type {
	case "account":
		return f.UserID == t.ID
	case "api_key":
		return f.TokenID == t.ID && (t.OwnerUserID == 0 || f.UserID == t.OwnerUserID)
	case "api_key_set":
		return f.UserID == t.ID && (s.Scope.IncludeFuture && s.Scope.Selector == "all_owned" || slices.Contains(s.Scope.EntityIDs, f.TokenID))
	case "channel":
		return f.ChannelID == t.ID
	case "channel_model":
		return f.ChannelID == t.ID && f.ModelKey == t.Model
	case "model":
		return f.ModelKey == t.Model
	}
	return false
}

func (p *minutePlan) matching(f model.AlertObservation, visit func(minuteDimension) bool) bool {
	groups := [...]seriesTarget{{"account", f.UserID, ""}, {"api_key_set", f.UserID, ""}, {"api_key", f.TokenID, ""}, {"channel", f.ChannelID, ""}, {"channel_model", f.ChannelID, f.ModelKey}, {"model", 0, f.ModelKey}}
	for _, group := range groups {
		for _, d := range p.indexed[group] {
			if d.matches(f) && visit(d) {
				return true
			}
		}
	}
	return false
}
func WantsMinute(f model.AlertObservation) bool {
	p := activeMinutes.Load()
	return p != nil && p.matching(f, func(minuteDimension) bool { return true })
}

type latencyBin struct{ Count, Min, Max int64 }
type minuteDistribution struct {
	Count, Sum int64
	Bins       map[int]latencyBin `json:",omitempty"`
}

func (d *minuteDistribution) record(bin int, v latencyBin) {
	if d.Bins == nil {
		d.Bins = map[int]latencyBin{}
	}
	old := d.Bins[bin]
	if old.Count > 0 {
		v.Min = min(v.Min, old.Min)
		v.Max = max(v.Max, old.Max)
		v.Count += old.Count
	}
	d.Bins[bin] = v
}
func (d *minuteDistribution) add(v int64) {
	if v < 0 {
		return
	}
	d.Count++
	d.Sum += v
	shift := max(bits.Len64(uint64(v))-3, 0)
	d.record(int((v>>shift)<<shift), latencyBin{1, v, v})
}
func (d *minuteDistribution) merge(src minuteDistribution) {
	d.Count += src.Count
	d.Sum += src.Sum
	for k, v := range src.Bins {
		d.record(k, v)
	}
}
func (d minuteDistribution) bounds(aggregation string) (int64, int64) {
	if d.Count == 0 {
		return 0, 0
	}
	if aggregation == "mean" {
		v := d.Sum / d.Count
		return v, v
	}
	if len(d.Bins) == 0 {
		return 0, 0
	}
	keys := make([]int, 0, len(d.Bins))
	for k := range d.Bins {
		keys = append(keys, k)
	}
	p := int64(95)
	switch aggregation {
	case "min":
		v := d.Bins[slices.Min(keys)].Min
		return v, v
	case "max":
		v := d.Bins[slices.Max(keys)].Max
		return v, v
	case "p50":
		p = 50
	case "p75":
		p = 75
	case "p90":
		p = 90
	case "p99":
		p = 99
	}
	slices.Sort(keys)
	rank := (p*d.Count + 99) / 100
	for _, k := range keys {
		v := d.Bins[k]
		rank -= v.Count
		if rank <= 0 {
			return v.Min, v.Max
		}
	}
	return 0, 0
}

// Only disjoint failure runs can be ordered unambiguously across instances.
// A later success clears older uncertainty. No individual requests are retained.
type failureRun struct{ Success, First, Last, Count, Uncertain int64 }

func (r failureRun) merge(other failureRun) failureRun {
	out := failureRun{Success: max(r.Success, other.Success)}
	for _, v := range [...]failureRun{r, other} {
		if v.Uncertain > 0 && v.Uncertain >= out.Success {
			out.Uncertain = max(out.Uncertain, v.Uncertain)
		}
		if v.Count == 0 || v.Last < out.Success {
			continue
		}
		if v.First <= out.Success {
			out.Uncertain = max(out.Uncertain, v.Last)
			continue
		}
		if out.Count == 0 || v.First < out.First {
			out.First = v.First
		}
		out.Last = max(out.Last, v.Last)
		out.Count += v.Count
	}
	return out
}

type minuteCounts struct {
	Run                                                           *failureRun        `json:",omitempty"`
	Unattributed                                                  int64              `json:",omitempty"`
	Started, Requests, Success, Failures, Timeouts, Slow, Unknown int64              `json:",omitempty"`
	Quota, UsageRequests, Input, Output, Cached, Write5m, Write1h int64              `json:",omitempty"`
	Duration, FirstOutput                                         minuteDistribution `json:",omitzero"`
}

func (c *minuteCounts) add(f model.AlertObservation, slow int64, metrics minuteMetrics) {
	if f.SampleClass == "unsupported" {
		c.Unknown++
		return
	}
	if f.Namespace == "usage" {
		c.Quota += f.Quota
		c.UsageRequests += f.RequestCount
		c.Input += f.InputTokens
		c.Output += f.OutputTokens
		c.Cached += f.CachedTokens
		c.Write5m += f.CacheWrite5mTokens
		c.Write1h += f.CacheWrite1hTokens
		return
	}
	if f.Kind == "admission" {
		c.Started++
		return
	}
	if f.Kind != "finished" {
		return
	}
	c.Requests++
	if !f.AttributionCovered {
		c.Unattributed++
	}
	switch f.Outcome {
	case "success":
		c.Success++
	case "failure":
		c.Failures++
	case "timeout":
		c.Timeouts++
		c.Failures++
	case "ignored":
		return
	default:
		c.Unknown++
		return
	}
	if metrics.sequence {
		v := failureRun{Success: f.OccurredAt}
		if f.Outcome != "success" {
			v = failureRun{First: f.OccurredAt, Last: f.OccurredAt, Count: 1}
		}
		if c.Run != nil {
			v = c.Run.merge(v)
		}
		c.Run = &v
	}
	if (metrics.duration || metrics.slow) && f.DurationMS != nil && *f.DurationMS >= 0 {
		if metrics.duration {
			c.Duration.add(*f.DurationMS)
		} else {
			c.Duration.Count++
		}
		if metrics.slow && *f.DurationMS > slow {
			c.Slow++
		}
	}
	if metrics.ttft && f.TTFTMS != nil {
		c.FirstOutput.add(*f.TTFTMS)
	}
}
func (c *minuteCounts) merge(v minuteCounts) {
	c.Started += v.Started
	c.Requests += v.Requests
	c.Success += v.Success
	c.Failures += v.Failures
	c.Timeouts += v.Timeouts
	c.Slow += v.Slow
	c.Unknown += v.Unknown
	c.Unattributed += v.Unattributed
	if v.Run != nil {
		x := *v.Run
		if c.Run != nil {
			x = c.Run.merge(x)
		}
		c.Run = &x
	}
	c.Quota += v.Quota
	c.UsageRequests += v.UsageRequests
	c.Input += v.Input
	c.Output += v.Output
	c.Cached += v.Cached
	c.Write5m += v.Write5m
	c.Write1h += v.Write1h
	c.Duration.merge(v.Duration)
	c.FirstOutput.merge(v.FirstOutput)
}

type admissionKey struct {
	minute    int64
	dimension string
}

var admissionsMu sync.Mutex
var localStarts = map[admissionKey]int64{}
var lostStarts atomic.Uint64

func CountAdmission(f model.AlertObservation) {
	p := activeMinutes.Load()
	if p == nil {
		return
	}
	if !admissionsMu.TryLock() {
		lostStarts.Add(1)
		return
	}
	defer admissionsMu.Unlock()
	minute := f.OccurredAt / 60000 * 60000
	p.matching(f, func(d minuteDimension) bool {
		k := admissionKey{minute, d.id}
		if _, exists := localStarts[k]; !exists && len(localStarts) >= 2048 {
			lostStarts.Add(1)
			return false
		}
		localStarts[k]++
		return false
	})
}

type minuteBuffer struct {
	minute   int64
	version  string
	revision int64
	partial  bool
	counts   map[string]*minuteCounts
	samples  []model.AlertSample
	sampled  map[string]int
}
type MinuteCollector struct {
	epoch            uint64
	buffers          map[int64]*minuteBuffer
	started          int64
	sealed           int64
	LastSealed       int64
	drops            uint64
	gapStart, gapEnd int64
}

func (c *MinuteCollector) Tick(ctx context.Context, p model.AlertPolicy, now time.Time) error {
	plan := activeMinutes.Load()
	admissionsMu.Lock()
	starts := localStarts
	localStarts = map[admissionKey]int64{}
	admissionsMu.Unlock()
	if plan == nil || !common.AlertCollectionEnabled() || !plan.hasRules && (p.SampleBPS == 0 || len(p.SampleChannelIDs) == 0) {
		model.AlertIngress.Discard()
		*c = MinuteCollector{}
		return nil
	}
	epoch := common.AlertCollectionGeneration()
	if c.epoch != epoch {
		*c = MinuteCollector{epoch: epoch}
		starts = nil
	}
	current := now.Truncate(time.Minute).UnixMilli()
	if c.buffers == nil {
		c.buffers = map[int64]*minuteBuffer{}
		c.started = current
		c.sealed = current - 60000
	}
	if current < c.started || current-c.sealed > 3*60000 {
		c.buffers = map[int64]*minuteBuffer{}
		c.started = current
		c.sealed = current - 60000
	}
	for at := max(c.started, c.sealed+60000); at <= current; at += 60000 {
		b := c.buffers[at]
		if b == nil {
			b = &minuteBuffer{minute: at, version: plan.version, revision: p.Revision, partial: at == c.started, counts: map[string]*minuteCounts{}, sampled: map[string]int{}}
			c.buffers[at] = b
		}
		if b.version != plan.version || b.revision != p.Revision {
			b.partial = true
		}
	}
	// Billing observations can arrive after their original event minute was sealed.
	// Coalesce invalidations in memory and persist once per collector tick.
	noteLate := func(at int64) {
		if at < current-int64(p.RetentionHours)*3600000 || at > c.sealed {
			return
		}
		if c.gapEnd == 0 || at < c.gapStart {
			c.gapStart = at
		}
		c.gapEnd = max(c.gapEnd, at+60000)
	}
	for k, n := range starts {
		if b := c.buffers[k.minute]; b != nil {
			b.bucket(k.dimension).Started += n
		} else {
			noteLate(k.minute)
		}
	}
	model.AlertIngress.Drain(time.Now(), func(f model.AlertObservation) {
		at := f.OccurredAt / 60000 * 60000
		b := c.buffers[at]
		if b == nil {
			if WantsMinute(f) {
				noteLate(at)
			}
			return
		}
		plan.matching(f, func(d minuteDimension) bool {
			b.bucket(d.id).add(f, d.spec.Condition.SlowThresholdMS, d.metrics)
			return false
		})

		if p.SampleBPS > 0 && b.sampled[f.Outcome] < 16 && len(b.samples) < 64 && f.Kind == "finished" && slices.Contains(p.SampleChannelIDs, f.ChannelID) && int(stableSample(f.ID)) < p.SampleBPS {
			r := model.AlertSample{AlertHistoryRow: model.AlertHistoryRow{ID: f.ID, OccurredAt: f.OccurredAt}, RequestID: f.RequestID, Layer: f.Layer, UserID: f.UserID, TokenID: f.TokenID, ChannelID: f.ChannelID, ModelKey: f.ModelKey, Outcome: f.Outcome, DurationMS: f.DurationMS, TTFTMS: f.TTFTMS}
			if raw, e := common.Marshal(r); e == nil && len(raw) <= 1024 {
				b.samples = append(b.samples, r)
				b.sampled[f.Outcome]++
			}
		}
	})
	if c.gapEnd > 0 {
		if err := model.RecordAlertCollectionGap(ctx, c.gapStart, c.gapEnd); err != nil {
			return err
		}
		c.gapStart, c.gapEnd = 0, 0
	}
	dropped := lostStarts.Load() + model.AlertIngress.Dropped()
	if dropped != c.drops {
		for _, b := range c.buffers {
			b.partial = true
		}
		c.drops = dropped
	}
	// Allow the full ingress lifetime for delayed producers. Seal in ascending
	// order. An uncertain write leaves a missing minute and is never replayed.
	until := now.Add(-30 * time.Second).Truncate(time.Minute).UnixMilli()
	for at := c.sealed + 60000; at < until; at += 60000 {
		b := c.buffers[at]
		delete(c.buffers, at)
		c.sealed = at
		if b != nil {
			if err := b.flush(ctx, p); err != nil {
				return err
			}
			c.LastSealed = at + 60000
		}
	}
	return nil
}
func (b *minuteBuffer) bucket(k string) *minuteCounts {
	v := b.counts[k]
	if v == nil {
		v = &minuteCounts{}
		b.counts[k] = v
	}
	return v
}
func stableSample(id string) uint32 {
	// Adjacent request sequence numbers must not cluster in the same sample.
	sum := sha256.Sum256([]byte(id))
	return binary.BigEndian.Uint32(sum[:4]) % 10000
}
func (c *minuteBuffer) flush(ctx context.Context, p model.AlertPolicy) error {
	db := model.AlertLogDB()
	if db == nil {
		return errors.New("alert log unavailable")
	}
	batch := model.AlertIdentity(common.AlertingBootID, c.minute)
	rows := make([]model.AlertMetricMinute, 0, len(c.counts))
	for k, v := range c.counts {
		raw, err := common.Marshal(v)
		if err != nil {
			return err
		}
		rows = append(rows, model.AlertMetricMinute{AlertHistoryRow: model.AlertHistoryRow{ID: model.AlertIdentity(batch, k), OccurredAt: c.minute, BatchID: batch}, Dimension: k, Counts: string(raw)})
	}
	for i := range c.samples {
		c.samples[i].BatchID = batch
	}
	if len(rows) > 0 {
		for offset := 0; offset < len(rows); offset += 64 {
			batch := rows[offset:min(offset+64, len(rows))]
			if err := model.WriteAlertHistory(ctx, "alert_metric_minutes", &batch); err != nil {
				return err
			}
		}
	}
	members, err := activeAlertBoots(ctx, time.UnixMilli(c.minute))
	if err != nil {
		return err
	}
	coverage := []model.AlertCoverageMinute{{AlertHistoryRow: model.AlertHistoryRow{ID: batch, OccurredAt: c.minute, BatchID: batch}, Members: strings.Join(members, ","), Plan: c.version, BootID: common.AlertingBootID, NodeName: common.NodeName, Revision: p.Revision, UsageReady: model.LocalAlertStatisticsReady(), Complete: !c.partial}}
	if err := model.WriteAlertHistory(ctx, "alert_coverage_minutes", &coverage); err != nil {
		return err
	}
	if len(c.samples) > 0 {
		_ = model.WriteAlertHistory(ctx, "alert_observations", &c.samples)
	}
	return nil
}
func readMinutes(ctx context.Context, s model.AlertRuleSpec, t MonitoredTarget, start, end int64) (minuteCounts, bool, error) {
	var total minuteCounts
	db := model.AlertLogDB()
	if db == nil || start >= end || start%60000 != 0 || end%60000 != 0 {
		return total, false, nil
	}
	key := dimensionID(t, s)
	plan := activeMinutes.Load()
	if plan == nil || !plan.ids[key] {
		return total, false, nil
	}
	f := plan.metrics[key]
	switch s.Condition.Metric {
	case "duration_ms":
		if !f.duration {
			return total, false, nil
		}
	case "ttft_ms":
		if !f.ttft {
			return total, false, nil
		}
	case "slow_request_count", "slow_request_rate":
		if !f.slow {
			return total, false, nil
		}
	case "request_started_count", "request_volume_change":
		if !f.starts {
			return total, false, nil
		}
	case "consecutive_failures":
		if !f.sequence {
			return total, false, nil
		}
	default:
		if !f.terminal {
			return total, false, nil
		}
	}
	cache, _ := ctx.Value(minuteCacheKey{}).(map[minuteWindow]minuteCounts)
	if fresh, _ := ctx.Value(freshMetricKey{}).(bool); fresh {
		cache = nil
	}
	window := minuteWindow{key, start, end}
	if v, ok := cache[window]; ok {
		return v, v.Unknown == 0, nil
	}
	for at := start; at < end; {
		until := at + min(end-at, historyReadSpanMS)
		if err := total.readDimension(db.WithContext(ctx), key, at, until); err != nil {
			return total, false, err
		}
		at = until
	}
	if cache != nil && len(cache) < 256 {
		cache[window] = total
	}
	return total, total.Unknown == 0, nil
}

// Stream one time slice in the same deterministic order used for merging
// failure sequences. Coverage has independently verified the producer roster.
func (total *minuteCounts) readDimension(db *gorm.DB, key string, start, end int64) error {
	rows, err := db.Model(&model.AlertMetricMinute{}).Select("counts").
		Where("dimension = ? AND occurred_at >= ? AND occurred_at < ?", key, start, end).
		Order("occurred_at,id").Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var v minuteCounts
		if err := common.UnmarshalJsonStr(raw, &v); err != nil {
			return err
		}
		total.merge(v)
	}
	return rows.Err()
}

type minuteWindow struct {
	dim        string
	start, end int64
}
type minuteCacheKey struct{}
