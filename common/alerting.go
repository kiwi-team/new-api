package common

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Alert collection is independent of request/response logging and debug traces.
// The host installs the sink at startup; common never imports model or service.
var AlertingEnabled bool
var AlertingActionsEnabled bool
var AlertingControlsEnabled bool
var AlertingShadowMode bool
var AlertingBootID = GetUUID()

// AlertRuntime is published only after configuration and the storage target
// have been verified. Requests use one immutable, process-local snapshot.
type AlertRuntime struct {
	Mode       string
	ValidUntil time.Time
}

var alertRuntime atomic.Pointer[AlertRuntime]
var collectionEpoch atomic.Uint64

func AlertCollectionGeneration() uint64 { return collectionEpoch.Load() }

// InvalidateAlertWindow drops in-flight observations across a wall-clock jump.
func InvalidateAlertWindow() { collectionEpoch.Add(1) }

func SetAlertRuntime(state AlertRuntime) {
	prior := alertRuntime.Swap(&state)
	if prior == nil || prior.Mode == "off" && state.Mode != "off" || prior.Mode != "off" && state.Mode == "off" || time.Now().After(prior.ValidUntil) {
		collectionEpoch.Add(1)
	}
}

func AlertCollectionEnabled() bool {
	state := alertRuntime.Load()
	if state == nil {
		return AlertingEnabled
	}
	return state.Mode != "" && state.Mode != "off" && time.Now().Before(state.ValidUntil)
}

func AlertNotificationsEnabled() bool {
	state := alertRuntime.Load()
	if state == nil {
		return !AlertingShadowMode
	}
	return (state.Mode == "notify" || state.Mode == "actions") && time.Now().Before(state.ValidUntil)
}

func AlertActionsAllowed() bool {
	state := alertRuntime.Load()
	if state == nil {
		return AlertingActionsEnabled
	}
	return state.Mode == "actions" && time.Now().Before(state.ValidUntil)
}

type AlertHealthEvent struct {
	SourceID, RequestID, Layer, Kind, Model, Protocol            string
	ChannelID, UserID, TokenID                                   int
	ChannelName, Outcome                                         string
	ConfigVersion                                                string
	SampleClass                                                  string
	Sequence, StartedAt, OccurredAt, FirstOutputAt, LastOutputAt int64
	DurationMS, TTFTMS                                           *int64
	Stream, OutputCovered, AttributionCovered                    bool
}

type AlertHealthSink func(context.Context, AlertHealthEvent) error

var alertHealthSink atomic.Pointer[AlertHealthSink]

func SetAlertHealthSink(sink AlertHealthSink) { alertHealthSink.Store(&sink) }

func EmitAlertHealth(ctx context.Context, event AlertHealthEvent) {
	if !AlertCollectionEnabled() {
		return
	}
	sink := alertHealthSink.Load()
	if sink == nil || *sink == nil {
		return
	}
	if err := (*sink)(ctx, event); err != nil {
		SysError(LogText("alert health observation could not be accepted"))
	}
}

type alertSpanKey struct{}
type alertProbeKey struct{}

func WithAlertRecoveryProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, alertProbeKey{}, true)
}
func IsAlertRecoveryProbe(ctx context.Context) bool {
	value, _ := ctx.Value(alertProbeKey{}).(bool)
	return value
}

func (span *AlertSpan) Snapshot() AlertHealthEvent {
	if span == nil {
		return AlertHealthEvent{}
	}
	span.mu.Lock()
	defer span.mu.Unlock()
	return span.event
}

type AlertSpan struct {
	mu           sync.Mutex
	event        AlertHealthEvent
	started      time.Time
	ended        bool
	parent       *AlertSpan
	contributes  bool
	countedStart bool
	epoch        uint64
}

// Admission counts contain dimensions only. They never carry request identity.
func (span *AlertSpan) admission() (AlertHealthEvent, bool) {
	if span.countedStart || span.event.UserID == 0 || span.event.Model == "" {
		return AlertHealthEvent{}, false
	}
	span.countedStart = true
	count := span.event
	count.Kind, count.RequestID, count.SourceID = "admission", "", ""
	count.OccurredAt = span.started.UnixMilli()
	return count, true
}

func BeginAlertSpan(ctx context.Context, event AlertHealthEvent) (context.Context, *AlertSpan) {
	if !AlertCollectionEnabled() {
		return ctx, nil
	}
	now := time.Now()
	event.AttributionCovered = event.UserID > 0
	event.StartedAt = now.UnixMilli()
	span := &AlertSpan{event: event, started: now, contributes: true, epoch: collectionEpoch.Load()}
	if event.Layer == "channel_attempt" {
		span.parent = AlertSpanFromContext(ctx)
	}
	if count, ok := span.admission(); ok {
		EmitAlertHealth(ctx, count)
	}
	return context.WithValue(ctx, alertSpanKey{}, span), span
}

func (span *AlertSpan) Bind(event AlertHealthEvent) {
	if span == nil {
		return
	}
	span.mu.Lock()
	if span.ended || span.epoch != collectionEpoch.Load() {
		span.mu.Unlock()
		return
	}
	if event.UserID > 0 {
		span.event.UserID, span.event.TokenID = event.UserID, event.TokenID
		span.event.AttributionCovered = true
	}
	if event.Model != "" {
		span.event.Model, span.event.Protocol, span.event.Stream = event.Model, event.Protocol, event.Stream
		span.event.ChannelID, span.event.ChannelName = event.ChannelID, event.ChannelName
		span.event.ConfigVersion = event.ConfigVersion
	}
	span.event.OutputCovered = span.event.OutputCovered || event.OutputCovered
	if event.SampleClass != "" {
		span.event.SampleClass = event.SampleClass
	}
	count, publish := span.admission()
	span.mu.Unlock()
	if publish {
		EmitAlertHealth(context.Background(), count)
	}
}

func (span *AlertSpan) SetRaceParticipant() {
	if span != nil {
		span.mu.Lock()
		span.contributes = false
		span.mu.Unlock()
	}
}

// ConfirmRaceWinner starts request-level progress only after the race has
// committed a winner. Loser output must never hide a stalled winning response.
func (span *AlertSpan) ConfirmRaceWinner(ctx context.Context) {
	if span == nil {
		return
	}
	span.mu.Lock()
	span.contributes = true
	parent, hasOutput := span.parent, span.event.FirstOutputAt != 0
	span.mu.Unlock()
	if parent != nil && hasOutput {
		ObserveAlertOutput(context.WithValue(ctx, alertSpanKey{}, parent))
	}
}

func AlertSpanFromContext(ctx context.Context) *AlertSpan {
	if ctx == nil {
		return nil
	}
	span, _ := ctx.Value(alertSpanKey{}).(*AlertSpan)
	return span
}

// ObserveAlertOutput is called only after protocol decoding confirms real model
// output. A response header or SSE heartbeat never calls this method.
func ObserveAlertOutput(ctx context.Context) {
	span := AlertSpanFromContext(ctx)
	if span == nil {
		return
	}
	span.mu.Lock()
	if span.ended || span.event.FirstOutputAt != 0 {
		span.mu.Unlock()
		return
	}
	span.event.FirstOutputAt = span.event.StartedAt + time.Since(span.started).Milliseconds()
	parent, contributes := span.parent, span.contributes
	span.mu.Unlock()
	if parent != nil && contributes {
		ObserveAlertOutput(context.WithValue(ctx, alertSpanKey{}, parent))
	}
}

func (span *AlertSpan) End(ctx context.Context, outcome string) {
	if span == nil || !AlertCollectionEnabled() || span.epoch != collectionEpoch.Load() {
		return
	}
	span.mu.Lock()
	if span.ended || span.epoch != collectionEpoch.Load() {
		span.mu.Unlock()
		return
	}
	span.ended = true
	duration := max(time.Since(span.started).Milliseconds(), 0)
	span.event.Sequence++
	span.event.Kind, span.event.Outcome = "finished", outcome
	span.event.OccurredAt = span.event.StartedAt + duration
	span.event.DurationMS = &duration
	if span.event.FirstOutputAt > 0 {
		ttft := span.event.FirstOutputAt - span.event.StartedAt
		span.event.TTFTMS = &ttft
	}
	event := span.event
	span.mu.Unlock()
	EmitAlertHealth(ctx, event)
}

// MarkAlertCoverageUnverified preserves evidence for a protocol operation that
// cannot be correlated safely. It must not contribute a misleading healthy rate.
func (span *AlertSpan) MarkAlertCoverageUnverified(ctx context.Context) {
	if span == nil {
		return
	}
	span.mu.Lock()
	if span.ended || span.epoch != collectionEpoch.Load() {
		span.mu.Unlock()
		return
	}
	span.event.SampleClass, span.event.OutputCovered = "unsupported", false
	span.mu.Unlock()
}
