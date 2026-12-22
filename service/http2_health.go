package service

import (
	"context"
	"errors"
	"net"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
)

// A watch exists only while this physical connection has pending uploads.
// All streams share its clock and TCP counters. Removing the last sender
// discards the baseline, including any partial or suspect windows.
type h2Watch struct {
	id             string
	channel, shard int
	timer          *time.Timer
	pendingWrite   func() <-chan struct{}
	sample         func() (common.HTTP2WriteSample, bool)
	sends          map[*h2Send]time.Time
	window         h2Window
	isolated       bool
}

type h2Window struct {
	samples                    [8]common.HTTP2WriteSample
	count                      int
	severe, normal, strong     int
	suspect                    bool
	busyPercent                int64
	ackPerSecond, retransBytes uint64
}

// add checks a rolling five-second interval until the first bad window.
// Subsequent decisions consume disjoint windows. Gaps, counter resets and
// incomplete TCP_INFO never contribute to either isolation threshold.
func (w *h2Window) add(v common.HTTP2WriteSample, valid bool, oldest time.Time) string {
	if w.count > 0 {
		last := w.samples[w.count-1]
		if v.At.Sub(last.At) > 2*time.Second || !v.At.After(last.At) || v.Busy < last.Busy || v.Sent < last.Sent || v.Acked < last.Acked || v.Retrans < last.Retrans {
			w.count, w.severe, w.normal, w.strong = 0, 0, 0, 0
		}
	}
	if !valid {
		w.count, w.severe, w.normal, w.strong = 0, 0, 0, 0
		return ""
	}
	if w.count == len(w.samples) {
		copy(w.samples[:], w.samples[1:])
		w.count--
	}
	w.samples[w.count] = v
	w.count++
	first := w.samples[0]
	elapsed := v.At.Sub(first.At)
	if elapsed < 5*time.Second {
		return ""
	}
	var small, queued int
	for _, s := range w.samples[1:w.count] {
		if s.Cwnd > 0 && s.Cwnd <= 4 {
			small++
		}
		if s.NotSent > 0 {
			queued++
		}
	}
	sent, retrans, ack := v.Sent-first.Sent, v.Retrans-first.Retrans, v.Acked-first.Acked
	w.busyPercent = int64((v.Busy - first.Busy) * 100 / elapsed)
	w.ackPerSecond = uint64(float64(ack) / elapsed.Seconds())
	w.retransBytes = retrans
	reason := ""
	if !oldest.IsZero() && v.At.Sub(oldest) >= 3*time.Second && v.Busy-first.Busy >= elapsed*4/5 {
		switch {
		case sent >= 32<<10 && float64(retrans)/float64(sent) >= 0.05 && small >= 3 && w.ackPerSecond < 64<<10:
			reason = "retransmit"
		case !v.WritingSince.IsZero() && !v.WritingSince.After(first.At) && queued >= 3 && ack < 1024:
			reason = "no_ack_progress"
		case sent > 0 && float64(retrans)/float64(sent) >= 0.10 && small >= 3 && queued >= 3 && w.ackPerSecond < 8<<10:
			reason = "slow_retransmit"
		}
	}
	if reason != "" {
		w.severe++
		w.normal = 0
		// A low-volume ratio needs 30s of sustained evidence. Never let
		// one slow window shorten the two-window fast isolation path.
		if reason == "slow_retransmit" {
			w.strong = 0
		} else {
			w.strong++
		}
		if w.strong > 0 || w.severe >= 6 {
			w.suspect = true
		} else {
			reason = ""
		}
	} else {
		w.severe, w.strong = 0, 0
		w.normal++
		if w.normal >= 2 {
			w.suspect = false
		}
	}
	if w.suspect || w.severe > 0 {
		w.samples[0] = v
		w.count = 1
	} else {
		copy(w.samples[:], w.samples[1:w.count])
		w.count--
	}
	return reason
}

// The same atomic word orders successful writes, response headers, local
// cancellation and the single replay handoff. Late trace callbacks still
// record evidence after cancellation, even after RoundTrip has returned.
const (
	h2Written uint32 = 1 << iota
	h2ResponseSeen
	h2Canceled
	h2Replayed
)

type h2Send struct {
	group            *h2Group
	gen              *h2Generation
	trial, extra     bool
	skipped, channel int
	firstHeader      atomic.Bool
	parent           context.Context
	cancel           context.CancelCauseFunc
	attempt          *h2Attempt
	headers          atomic.Bool
	state            atomic.Uint32
	// Protected by group.mu, including late callbacks after RoundTrip returns.
	watch        *h2Watch
	finished     bool
	canceledAt   time.Time
	cancelReason string
	cancelGrace  time.Duration
	cancelStage  string
}

func (s *h2Send) detachLocked() {
	if s.watch == nil {
		return
	}
	w := s.watch
	s.watch = nil
	delete(w.sends, s)
	if len(w.sends) == 0 {
		if w.timer != nil {
			w.timer.Stop()
		}
		delete(s.gen.conns, w.id)
		if w.window.suspect {
			s.group.signalLocked()
		}
	}
}

func (s *h2Send) gotConn(info httptrace.GotConnInfo) {
	conn := common.HTTP2Connection(info.Conn)
	g := s.group
	g.mu.Lock()
	defer g.mu.Unlock()
	s.detachLocked()
	if s.finished || g.closed || conn == nil || s.state.Load() != 0 {
		return
	}
	now := time.Now()
	w := s.gen.conns[conn.ID()]
	if w == nil {
		w = &h2Watch{id: conn.ID(), channel: s.channel, shard: conn.Shard(), sample: conn.WriteSample, pendingWrite: conn.PendingWrite, sends: make(map[*h2Send]time.Time)}
		s.gen.conns[w.id] = w
		gen := s.gen
		w.timer = time.AfterFunc(0, func() { g.sampleConnection(gen, w) })
	}
	s.watch = w
	w.sends[s] = now
}

func (g *h2Group) sampleConnection(gen *h2Generation, w *h2Watch) {
	v, ok := w.sample()
	g.mu.Lock()
	if g.closed || gen.conns[w.id] != w {
		g.mu.Unlock()
		return
	}
	// Anchor each tick to the last actual sample. A slightly early tick
	// must not stretch a five-second window into six sampling periods.
	w.timer = time.AfterFunc(time.Second, func() { g.sampleConnection(gen, w) })
	g.applySampleLocked(gen, w, v, ok)
}

// Caller holds g.mu. Release it before cancellation, logging or idle cleanup.
func (g *h2Group) applySampleLocked(gen *h2Generation, w *h2Watch, v common.HTTP2WriteSample, valid bool) {
	var oldest time.Time
	for _, start := range w.sends {
		if oldest.IsZero() || start.Before(oldest) {
			oldest = start
		}
	}
	reason := w.window.add(v, valid, oldest)
	if reason == "" || (w.window.strong < 2 && w.window.severe < 6) {
		g.mu.Unlock()
		return
	}
	now := v.At
	enforce := g.pool.key.mode == "enforce"
	event := !w.isolated && g.slots[gen.slot].current == gen
	if event {
		w.isolated = true
		if enforce {
			gen.pendingWrite = w.pendingWrite
			g.retireLocked(gen, now, reason)
			gen.drainWarning = time.AfterFunc(10*time.Minute, func() {
				g.mu.Lock()
				outstanding := gen.refs
				g.mu.Unlock()
				if outstanding > 0 {
					logger.LogWarn(context.Background(), common.LogText("HTTP/2 shard still draining channel=%d shard=%d generation=%d active=%d", g.pool.key.channel, gen.slot+1, gen.number, outstanding))
				}
			})
		}
	}
	var candidates []*h2Send
	if enforce && w.isolated && !gen.retiredAt.IsZero() && now.Sub(gen.retiredAt) >= h2DrainGrace && w.window.severe >= 6 {
		for s, start := range w.sends {
			if s.attempt != nil && s.attempt.allowed && !start.After(gen.retiredAt) {
				candidates = append(candidates, s)
			}
		}
	}
	refs, pending, windows := gen.refs, len(w.sends), w.window.severe
	busy, ack, retrans := w.window.busyPercent, w.window.ackPerSecond, w.window.retransBytes
	live := len(g.live)
	if !enforce {
		refs = pending
	}
	g.mu.Unlock()
	canceled := 0
	for _, s := range candidates {
		if s.cancelStalled(w, now, reason) {
			canceled++
		}
	}
	if event || canceled > 0 {
		logger.LogWarn(context.Background(), common.LogText("HTTP/2 isolation mode=%s channel=%d shard=%d generation=%d conn=%s reason=%s windows=%d active=%d pending=%d canceled=%d cwnd=%d queued=%d write_pct=%d ack_bytes_per_sec=%d retrans_bytes=%d transports=%d process_transports=%d transport_limit=%d",
			g.pool.key.mode, w.channel, w.shard, gen.number, w.id, reason, windows, refs, pending, canceled, v.Cwnd, v.NotSent, busy, ack, retrans, live, h2TransportCount.Load(), h2TransportLimit(true)))
	}
	if event && enforce {
		closeIdleConnections(gen.transport)
	}
}

// A stream can move to a different socket, finish or receive headers while
// the sampler is processing other streams. Claim cancellation only at handoff.
// Never block the pool on timing collection or context cancellation.
func (s *h2Send) cancelStalled(w *h2Watch, now time.Time, reason string) bool {
	g := s.group
	g.mu.Lock()
	start, attached := w.sends[s]
	stage := "waiting_for_header_write"
	if s.headers.Load() {
		stage = "uploading_body"
	} else if s.firstHeader.Load() {
		stage = "writing_headers"
	}
	if g.closed || s.finished || !attached || s.watch != w || start.After(s.gen.retiredAt) ||
		w.window.severe < 6 || s.attempt == nil || !s.attempt.allowed || s.attempt.calls.Load() != 1 || s.parent.Err() != nil ||
		!s.state.CompareAndSwap(0, h2Canceled) {
		g.mu.Unlock()
		return false
	}
	s.canceledAt = time.Now()
	s.cancelReason = reason
	s.cancelGrace = now.Sub(s.gen.retiredAt)
	s.cancelStage = stage
	g.mu.Unlock()
	s.cancel(errH2Stalled)
	return true
}

func (s *h2Send) progress(response bool) {
	if response {
		s.state.Or(h2ResponseSeen)
	} else {
		s.state.Or(h2Written)
	}
	g := s.group
	g.mu.Lock()
	defer g.mu.Unlock()
	if s.finished {
		return
	}
	s.detachLocked()
	gen := s.gen
	if gen.trial && gen.retiredAt.IsZero() && !gen.suspect() {
		gen.trial, gen.probing = false, false
		gen.healthySince = time.Now()
		g.signalLocked()
	}
}

func (s *h2Send) finish(err error) {
	g, gen := s.group, s.gen
	g.mu.Lock()
	if s.finished {
		g.mu.Unlock()
		return
	}
	s.finished = true
	s.detachLocked()
	if g == observationGroup {
		g.mu.Unlock()
		return
	}
	gen.refs--
	g.refs--
	g.lastUse = time.Now()
	if s.extra {
		gen.extra = false
	}
	if s.trial && gen.trial {
		gen.probing = false
		var op *net.OpError
		if s.parent.Err() == nil && errors.As(err, &op) && op.Op == "dial" {
			g.retireLocked(gen, g.lastUse, "dial_failed")
		}
	}
	cleanup := gen.refs == 0 && (g.closed || !gen.retiredAt.IsZero())
	if cleanup && gen.pendingWrite != nil {
		if done := gen.pendingWrite(); done != nil {
			// One reference per retired transport, never one waiter per stream.
			// Do not hold up channel failover or close a shared socket.
			gen.refs++
			g.refs++
			cleanup = false
			go g.finishPendingWrite(gen, done)
		}
	}
	if cleanup {
		g.releaseLocked(gen)
	}
	if s.extra || s.trial {
		g.signalLocked()
	}
	g.mu.Unlock()
	s.cancel(nil)
	if cleanup && g.pool.key.mode == "enforce" {
		closeIdleConnections(gen.transport)
	}
}

func (g *h2Group) finishPendingWrite(gen *h2Generation, done <-chan struct{}) {
	<-done
	g.mu.Lock()
	gen.refs--
	g.refs--
	g.releaseLocked(gen)
	g.mu.Unlock()
	closeIdleConnections(gen.transport)
}
