package common

import (
	"context"
	"slices"
	"time"
)

type timingTCPInfo struct {
	sent, retrans, acked uint64
	complete             bool
	rtt, cwnd, notSent   uint32
}

// Read progress is what net/http pulled from the body. It can run ahead of
// both the socket and the peer, especially while waiting for HTTP/2 flow control.
type uploadTiming struct {
	bodyMilestones
	enabled, stopped       bool
	lastRead, readingSince time.Time
	read, gap              readInterval
	bytes                  int64
}

func (call *TimingCall) stopUploadLocked() {
	u, c := &call.upload, &call.connection
	if !u.enabled || u.stopped {
		return
	}
	u.stopped = true
	if _, ok := call.offsets["request_headers_written_at_ms"]; !ok {
		return
	}
	now := time.Now()
	at := now.Sub(call.owner.started).Milliseconds()
	call.offsets["upload_observation_ended_at_ms"] = at
	u.sample(at, u.bytes, true)
	if !u.readingSince.IsZero() {
		u.read.observe(now.Sub(u.readingSince), u.readingSince.Sub(call.owner.started).Milliseconds(), u.bytes)
	} else if !u.lastRead.IsZero() {
		u.gap.observe(now.Sub(u.lastRead), u.lastRead.Sub(call.owner.started).Milliseconds(), u.bytes)
	}
	if c.stats != nil {
		c.duringBody = c.stats.sample() - c.writeSample
		c.finalTCP = readTimingTCP(c.tcp)
	}
	c.tcp = nil
}

func (call *TimingCall) snapshotUploadLocked(m map[string]any) {
	u, c := &call.upload, &call.connection
	if !u.enabled {
		return
	}
	if c.peerIP != "" {
		m["connection_peer_ip"] = c.peerIP
	}
	if u.length > 0 {
		m["request_body_content_length"] = u.length
	}
	m["request_body_read_progress"] = slices.Clone(u.progress)
	m["request_body_read_sum_ms"] = float64(u.read.sum) / 1e6
	m["request_body_read_max_ms"] = float64(u.read.longest) / 1e6
	if !u.stopped {
		return
	}
	elapsed := timingDuration(call.offsets, "upload_observation_ended_at_ms", "request_headers_written_at_ms")
	if elapsed == nil {
		return
	}
	m["upload_observed_ms"] = elapsed
	m["request_body_read_gap_max_ms"] = float64(u.gap.longest) / 1e6
	m["request_body_read_gap_max_at_bytes"] = u.gap.bytes
	m["request_body_read_gap_max_started_at_ms"] = u.gap.at
	if c.stats != nil {
		m["connection_write_during_body_ms"] = float64(c.duringBody) / 1e6
	}
	// Counters cover every stream on this TCP connection, never a per-call
	// retransmission rate. An unavailable sample is different from zero.
	if f := c.finalTCP; f != nil {
		m["connection_tcp_rtt_ms"] = float64(f.rtt) / 1000
		m["connection_tcp_cwnd_segments"] = f.cwnd
		m["connection_tcp_notsent_bytes"] = f.notSent
		if i := c.initialTCP; i != nil && f.sent >= i.sent && f.retrans >= i.retrans {
			m["connection_tcp_sent_bytes"] = f.sent - i.sent
			m["connection_tcp_retrans_bytes"] = f.retrans - i.retrans
		}
	}
}

// ObserveTimingCancellation freezes progress as soon as the gateway sees a
// downstream cancellation. The HTTP error path can win the race with AfterFunc.
func ObserveTimingCancellation(ctx context.Context) {
	t := TimingFromContext(ctx)
	if t == nil || ctx.Err() == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, seen := t.offsets["context_done_observed_at_ms"]; seen {
		return
	}
	t.offsets["context_done_observed_at_ms"] = t.offset()
	for _, call := range t.calls {
		if call.ended || !call.primary || call.kind == "sdk_opaque" {
			continue
		}
		stage := "connection"
		if _, ok := call.offsets["response_headers_ready_at_ms"]; ok {
			stage = "response_body"
		} else if call.state["request_write_succeeded"] == true {
			stage = "response_headers"
		} else if _, ok := call.offsets["request_headers_written_at_ms"]; ok && call.upload.enabled {
			stage = "request_body"
			call.metrics["request_body_bytes_at_cancel"] = call.metrics["request_body_bytes"]
		} else if _, ok := call.offsets["got_conn_at_ms"]; ok {
			stage = "request_headers"
		}
		call.state["downstream_cancel_stage"] = stage
	}
}
