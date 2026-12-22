package service

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// The existing client cache owns the proxy, TLS and protocol identity. Never
// mutate a cached client or replace an entry in its shared shard array.
type h2PoolKey struct {
	base    *http.Client
	channel int
	mode    string
}

var h2Pools = struct {
	sync.RWMutex
	sweeping          bool
	lastPressureSweep time.Time
	pools             map[h2PoolKey]*h2Pool
}{pools: make(map[h2PoolKey]*h2Pool)}

const (
	maxH2Waiters       = 128
	h2AdmissionTimeout = 3 * time.Second
	h2DrainGrace       = 120 * time.Second
)

var h2TransportCount atomic.Int64

// In observation mode the original client still owns all scheduling. The
// same physical connection may serve multiple channels, so deduplicate by
// connection ID across the whole process. There is no admission queue.
var observationGroup = func() *h2Group {
	gen := &h2Generation{conns: make(map[string]*h2Watch)}
	return &h2Group{pool: &h2Pool{key: h2PoolKey{mode: "observe"}}, slots: []h2Slot{{current: gen}}}
}()

type h2Pool struct {
	key     h2PoolKey
	client  *http.Client
	factory func(int) http.RoundTripper
	n       int
	// Lock order is registry, pool, group. Admissions never take the registry lock.
	mu      sync.Mutex
	retired bool
	groups  map[string]*h2Group
}

// GetChannelHTTPClient preserves proxy, timeout and redirect policy, and
// never mutates the transport used by disabled or unrelated channels.
func GetChannelHTTPClient(id int, settings dto.ChannelSettings) (*http.Client, error) {
	base, err := GetHttpClientWithProxySettings(settings.Proxy, settings)
	if err != nil || settings.PublicHTTPSOnly || id <= 0 || base == http.DefaultClient {
		return base, err
	}
	mode := common.RelayHTTP2IsolationMode
	policy := NormalizeHTTPTransportPolicy(settings)
	if mode == "off" || settings.DisableHTTP2Isolation || policy.Protocol == dto.HTTPProtocolHTTP1 ||
		(common.RelayHTTP2IsolationChannels != nil && !common.RelayHTTP2IsolationChannels[id]) {
		return base, nil
	}
	key := h2PoolKey{base, id, mode}
	h2Pools.RLock()
	cached := h2Pools.pools[key]
	h2Pools.RUnlock()
	if cached != nil {
		return cached.client, nil
	}
	h2Pools.Lock()
	defer h2Pools.Unlock()
	if pool := h2Pools.pools[key]; pool != nil {
		return pool.client, nil
	}
	client := *base
	pool := &h2Pool{key: key, n: policy.Shards, client: &client, groups: make(map[string]*h2Group)}
	if mode == "enforce" {
		switch t := base.Transport.(type) {
		case *shardedRoundTripper:
			if t.factory == nil {
				return base, nil
			}
			pool.factory = t.factory
		case *http.Transport:
			// Clone copies the configured dialer (including its timing wrapper), TLS,
			// proxy and negotiated protocol policy but never the connection pool.
			pool.factory = func(int) http.RoundTripper { return t.Clone() }
		default:
			return base, nil
		}
	}
	client.Transport = pool
	h2Pools.pools[key] = pool
	if !h2Pools.sweeping {
		h2Pools.sweeping = true
		time.AfterFunc(time.Minute, sweepH2Pools)
	}
	return &client, nil
}

func sweepH2Pools() {
	pruneH2Pools(nil, 5*time.Minute)
	h2Pools.Lock()
	h2Pools.sweeping = len(h2Pools.pools) > 0
	if h2Pools.sweeping {
		time.AfterFunc(time.Minute, sweepH2Pools)
	}
	h2Pools.Unlock()
}

// Hold locks only to remove admissions. Existing streams retain their own
// generation references until their response bodies finish.
func pruneH2Pools(match func(h2PoolKey) bool, idle time.Duration) {
	var closeList []http.RoundTripper
	h2Pools.Lock()
	if match == nil && idle < time.Minute {
		if time.Since(h2Pools.lastPressureSweep) < time.Second {
			h2Pools.Unlock()
			return
		}
		h2Pools.lastPressureSweep = time.Now()
	}
	for key, p := range h2Pools.pools {
		if match != nil && !match(key) {
			continue
		}
		p.mu.Lock()
		for origin, g := range p.groups {
			g.mu.Lock()
			if match != nil || (g.refs == 0 && g.waiting == 0 && time.Since(g.lastUse) >= idle) {
				g.closed = true
				delete(p.groups, origin)
				for gen := range g.live {
					if gen.refs == 0 {
						g.releaseLocked(gen)
					}
					if key.mode == "enforce" && gen.transport != nil {
						closeList = append(closeList, gen.transport)
					}
				}
				g.signalLocked()
			}
			g.mu.Unlock()
		}
		if match != nil {
			p.retired = true
			delete(h2Pools.pools, key)
		}
		p.mu.Unlock()
	}
	h2Pools.Unlock()
	for _, rt := range closeList {
		closeIdleConnections(rt)
	}
}

func InvalidateChannelHTTPClient(id int) {
	pruneH2Pools(func(k h2PoolKey) bool { return k.channel == id }, 0)
}

func (p *h2Pool) CloseIdleConnections() {
	if p.key.mode == "observe" {
		p.key.base.CloseIdleConnections()
		return
	}
	var all []http.RoundTripper
	p.mu.Lock()
	for _, g := range p.groups {
		g.mu.Lock()
		for gen := range g.live {
			if gen.transport != nil {
				all = append(all, gen.transport)
			}
		}
		g.mu.Unlock()
	}
	p.mu.Unlock()
	for _, rt := range all {
		closeIdleConnections(rt)
	}
}

type h2Slot struct {
	current    *h2Generation
	generation uint64
	failures   int
	retryAt    time.Time
}

type h2Generation struct {
	slot                    int
	number                  uint64
	transport               http.RoundTripper
	build                   func() http.RoundTripper
	drainWarning            *time.Timer
	refs                    int
	trial, probing, extra   bool
	healthySince, retiredAt time.Time
	cause                   string
	pendingWrite            func() <-chan struct{}
	conns                   map[string]*h2Watch
}

type h2Group struct {
	mu                    sync.Mutex
	pool                  *h2Pool
	slots                 []h2Slot
	live                  map[*h2Generation]bool
	refs, cursor, waiting int
	changed               chan struct{}
	closed                bool
	lastUse               time.Time
}

func (g *h2Group) signalLocked() {
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

func (g *h2Group) releaseLocked(gen *h2Generation) {
	if !g.live[gen] {
		return
	}
	delete(g.live, gen)
	if gen.drainWarning != nil {
		gen.drainWarning.Stop()
	}
	if g.pool.key.mode == "enforce" {
		h2TransportCount.Add(-1)
	}
	g.signalLocked()
}

// Regular allocations leave one slot in sixteen for replacing a failed
// shard while its old streams drain. Both kinds count against the hard cap.
func h2TransportLimit(replacement bool) int64 {
	limit := int64(common.RelayHTTP2MaxTransports)
	if !replacement {
		limit -= limit / 16
	}
	return limit
}

// Allocate only the slot selected by the cursor. Concurrent admissions see
// the same generation and build it once, outside the group lock.
func (g *h2Group) allocateLocked(idx int) *h2Generation {
	slot := &g.slots[idx]
	if len(g.live) >= 2*len(g.slots) {
		return nil
	}
	if g.pool.key.mode == "enforce" {
		limit := h2TransportLimit(slot.generation > 0)
		for {
			used := h2TransportCount.Load()
			if used >= limit {
				return nil
			}
			if h2TransportCount.CompareAndSwap(used, used+1) {
				break
			}
		}
	}
	slot.generation++
	gen := &h2Generation{slot: idx, number: slot.generation, trial: slot.generation > 1, conns: make(map[string]*h2Watch)}
	gen.build = sync.OnceValue(func() http.RoundTripper { return g.pool.factory(idx) })
	slot.current = gen
	g.live[gen] = true
	return gen
}

func (g *h2Group) retireLocked(gen *h2Generation, now time.Time, cause string) {
	s := &g.slots[gen.slot]
	if s.current != gen || g.closed {
		return
	}
	gen.retiredAt, gen.cause = now, cause
	s.current = nil
	if !gen.healthySince.IsZero() && now.Sub(gen.healthySince) >= time.Minute {
		s.failures = 0
	}
	if gen.trial || s.failures > 0 || (!gen.healthySince.IsZero() && now.Sub(gen.healthySince) < time.Minute) {
		delay := min(time.Second<<min(s.failures, 5), 30*time.Second)
		s.retryAt = now.Add(delay + time.Duration(rand.Int64N(int64(delay/5))))
		s.failures++
	}
	g.signalLocked()
}

func (gen *h2Generation) suspect() bool {
	for _, w := range gen.conns {
		if w.window.suspect {
			return true
		}
	}
	return false
}

func (g *h2Group) pickLocked(now time.Time) *h2Send {
	probes := 0
	for _, s := range g.slots {
		if s.current != nil && s.current.probing {
			probes++
		}
	}
	for _, fallback := range []bool{false, true} {
		for offset := range g.slots {
			i := (g.cursor + offset) % len(g.slots)
			slot := &g.slots[i]
			gen := slot.current
			if gen == nil && !fallback && !now.Before(slot.retryAt) && (slot.generation == 0 || probes < 2) {
				gen = g.allocateLocked(i)
			}
			if gen == nil || gen.suspect() != fallback || gen.probing || (gen.trial && probes >= 2) || (fallback && gen.extra) {
				continue
			}
			g.cursor = (i + 1) % len(g.slots)
			gen.probing = gen.trial
			if fallback {
				gen.extra = true
			}
			gen.refs++
			g.refs++
			g.lastUse = now
			return &h2Send{group: g, gen: gen, trial: gen.trial, extra: fallback, skipped: offset}
		}
	}
	return nil
}

func (p *h2Pool) acquire(ctx context.Context, origin string) (*h2Send, error) {
	until := time.Now().Add(h2AdmissionTimeout)
	p.mu.Lock()
	if p.retired {
		p.mu.Unlock()
		return nil, errH2Capacity
	}
	g := p.groups[origin]
	if g == nil {
		g = &h2Group{pool: p, slots: make([]h2Slot, p.n), live: make(map[*h2Generation]bool), lastUse: time.Now()}
		p.groups[origin] = g
	}
	g.mu.Lock()
	p.mu.Unlock()
	queued := false
	defer func() {
		if queued {
			g.waiting--
		}
		g.mu.Unlock()
	}()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		now := time.Now()
		if g.closed || !now.Before(until) {
			return nil, errH2Capacity
		}
		if send := g.pickLocked(now); send != nil {
			if send.gen.transport == nil {
				g.mu.Unlock()
				rt := send.gen.build()
				g.mu.Lock()
				if send.gen.transport == nil {
					send.gen.transport = rt
				}
			}
			return send, nil
		}
		if !queued {
			if g.waiting >= maxH2Waiters {
				return nil, errH2Capacity
			}
			g.waiting++
			queued = true
		}
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		wake := g.changed
		g.mu.Unlock()
		if h2TransportCount.Load() >= h2TransportLimit(false) {
			pruneH2Pools(nil, time.Second)
		}
		timer := time.NewTimer(min(time.Until(until), 100*time.Millisecond))
		select {
		case <-ctx.Done():
		case <-wake:
		case <-timer.C:
		}
		timer.Stop()
		g.mu.Lock()
	}
}

func (p *h2Pool) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		return p.key.base.Transport.RoundTrip(req)
	}
	return p.roundTrip(req, nil)
}

func (p *h2Pool) roundTrip(req *http.Request, beforeSend func(*http.Request) error) (*http.Response, error) {
	port := req.URL.Port()
	if port == "" {
		port = "443"
	}
	origin := net.JoinHostPort(strings.ToLower(req.URL.Hostname()), port)
	started := time.Now()
	if p.key.mode == "observe" {
		send := &h2Send{group: observationGroup, gen: observationGroup.slots[0].current, channel: p.key.channel, parent: req.Context()}
		defer send.finish(nil)
		common.RecordShardTiming(req.Context(), map[string]any{"isolation_mode": "observe"})
		return p.key.base.Transport.RoundTrip(send.trace(req, req.Context()))
	}
	send, err := p.acquire(req.Context(), origin)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		if errors.Is(err, errH2Capacity) {
			common.RecordShardTiming(req.Context(), map[string]any{"shard_wait_ms": time.Since(started).Milliseconds(), "isolation_reason": "unavailable", "shard_state": "not_dispatched", "isolation_transports": h2TransportCount.Load(), "isolation_transport_limit": h2TransportLimit(true)})
			a, _ := req.Context().Value(h2AttemptKey{}).(*h2Attempt)
			return nil, &h2Failure{kind: errH2Capacity, attempt: a}
		}
		return nil, err
	}
	gen := send.gen
	send.channel = p.key.channel
	state := "healthy"
	if send.trial {
		state = "trial"
	} else if send.extra {
		state = "suspect"
	}
	common.RecordShardTiming(req.Context(), map[string]any{"shard_wait_ms": time.Since(started).Milliseconds(), "shard_generation": gen.number, "shard_state": state, "isolation_mode": p.key.mode, "skipped_shards": send.skipped, "isolation_shard": gen.slot + 1})
	ctx, cancel := context.WithCancelCause(req.Context())
	send.cancel = cancel
	send.parent = req.Context()
	send.attempt, _ = ctx.Value(h2AttemptKey{}).(*h2Attempt)
	traced := send.trace(req, ctx)
	if beforeSend != nil {
		if err := beforeSend(traced); err != nil {
			send.finish(err)
			return nil, err
		}
	}
	resp, err := common.TimedRoundTrip(gen.transport, traced)
	if resp != nil {
		send.progress(true)
	}
	if err != nil || resp == nil || resp.Body == nil {
		send.finish(err)
		if req.Context().Err() == nil && errors.Is(context.Cause(ctx), errH2Stalled) {
			state := send.state.Load()
			common.RecordShardTiming(req.Context(), map[string]any{
				"isolation_cancel_cause": "send_stalled", "isolation_cancel_exit_ms": time.Since(send.canceledAt).Milliseconds(),
				"request_headers_complete": send.headers.Load(), "isolation_write_complete": state&h2Written != 0, "isolation_response_seen": state&h2ResponseSeen != 0,
				"isolation_send_stage": send.cancelStage, "isolation_reason": send.cancelReason, "isolation_grace_ms": send.cancelGrace.Milliseconds(),
			})
			return nil, &h2Failure{kind: errH2Stalled, send: send, attempt: send.attempt}
		}
		return resp, err
	}
	resp.Body = &h2ResponseBody{ReadCloser: resp.Body, release: sync.OnceFunc(func() { send.finish(nil) })}
	return resp, nil
}

func (send *h2Send) trace(req *http.Request, ctx context.Context) *http.Request {
	trace := &httptrace.ClientTrace{
		GotConn:          send.gotConn,
		WroteHeaderField: func(string, []string) { send.firstHeader.Store(true) },
		WroteHeaders:     func() { send.headers.Store(true) },
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				send.progress(false)
			}
		},
		// The first HEADERS can be 100/103. Keep sampling the upload until
		// WroteRequest succeeds or RoundTrip returns a final response.
		// Any response evidence still vetoes cancellation and replay.
		GotFirstResponseByte: func() { send.state.Or(h2ResponseSeen) },
	}
	return req.WithContext(httptrace.WithClientTrace(ctx, trace))
}

type h2ResponseBody struct {
	io.ReadCloser
	release func()
}

func (b *h2ResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.release()
	}
	return n, err
}
func (b *h2ResponseBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}
