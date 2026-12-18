package common

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

var timingConnSequence atomic.Uint64

// One clock per physical connection. No lock spans network reads or writes.
type timingConnStats struct {
	id                string
	shard, shardCount int
	active            atomic.Int64
	mu                sync.Mutex
	writers           int
	writeIdle         chan struct{}
	writeStarted      time.Time
	writeTime         time.Duration
}

type timingConn struct {
	net.Conn
	stats *timingConnStats
}

// Owned by one call, under RequestTiming.mu. Only stats is shared by streams.
type timingConnTrace struct {
	stats        *timingConnStats
	active       int64
	writeSample  time.Duration
	beforeHeader time.Duration
	duringHeader time.Duration
	peerIP       string
	tcp          *net.TCPConn // Only while the upload is in flight.
	initialTCP   *timingTCPInfo
	finalTCP     *timingTCPInfo
	duringBody   time.Duration
}

func (c *timingConnTrace) release() {
	c.tcp = nil
	if c.stats != nil {
		c.stats.active.Add(-1)
	}
}

// TrackHTTPConnections wraps the configured dialer before the transport's
// first use. Leave TLS, proxy selection and HTTP/2 negotiation to net/http.
func TrackHTTPConnections(transport *http.Transport, shard, count int) {
	dial := transport.DialContext
	if (!RequestTimingEnabled && RelayHTTP2IsolationMode == "off") || dial == nil {
		return
	}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil || conn == nil {
			return conn, err
		}
		if _, tracked := conn.(*timingConn); tracked {
			return conn, nil
		}
		stats := &timingConnStats{
			id:         "conn-" + strconv.FormatUint(timingConnSequence.Add(1), 10),
			shard:      shard,
			shardCount: count,
		}
		return &timingConn{Conn: conn, stats: stats}, nil
	}
}

func (c *timingConn) Write(p []byte) (int, error) {
	s := c.stats
	s.mu.Lock()
	if s.writers == 0 {
		s.writeStarted = time.Now()
	}
	s.writers++
	s.mu.Unlock()

	n, err := c.Conn.Write(p)

	s.mu.Lock()
	s.writers--
	if s.writers == 0 {
		s.writeTime += time.Since(s.writeStarted)
		if s.writeIdle != nil {
			close(s.writeIdle)
			s.writeIdle = nil
		}
	}
	s.mu.Unlock()
	return n, err
}

// PendingWrite is used only when the last stream of a retired generation
// exits. HTTP/2 can return a context error while its shared writer is still
// blocked inside net.Conn.Write. A nil signal means no write is in flight.
func (c *timingConn) PendingWrite() <-chan struct{} {
	s := c.stats
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writers == 0 {
		return nil
	}
	if s.writeIdle == nil {
		s.writeIdle = make(chan struct{})
	}
	return s.writeIdle
}

// Include the unfinished part of a write that straddles a trace boundary.
// Deltas measure overlapping connection activity across all streams.
func (s *timingConnStats) sample() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writers > 0 {
		return s.writeTime + time.Since(s.writeStarted)
	}
	return s.writeTime
}

// HTTP2Connection returns only an actually negotiated h2 stream, never a
// configured protocol preference. An HTTPS CONNECT proxy may add a TLS layer.
func HTTP2Connection(conn net.Conn) *timingConn {
	tlsConn, ok := conn.(*tls.Conn)
	if !ok || tlsConn.ConnectionState().NegotiatedProtocol != "h2" {
		return nil
	}
	conn = tlsConn.NetConn()
	if proxy, ok := conn.(*tls.Conn); ok {
		conn = proxy.NetConn()
	}
	c, _ := conn.(*timingConn)
	return c
}

type HTTP2WriteSample struct {
	At                   time.Time
	Busy                 time.Duration
	WritingSince         time.Time
	Acked, Sent, Retrans uint64
	NotSent, Cwnd        uint32
}

func (c *timingConn) Shard() int { return c.stats.shard }

func (c *timingConn) ID() string { return c.stats.id }

func (c *timingConn) WriteSample() (HTTP2WriteSample, bool) {
	conn, _ := c.Conn.(*net.TCPConn)
	tcp := readTimingTCP(conn)
	if tcp == nil || !tcp.complete {
		return HTTP2WriteSample{}, false
	}
	s := c.stats
	s.mu.Lock()
	defer s.mu.Unlock()
	v := HTTP2WriteSample{At: time.Now(), Busy: s.writeTime, Acked: tcp.acked, Sent: tcp.sent,
		Retrans: tcp.retrans, Cwnd: tcp.cwnd, NotSent: tcp.notSent}
	if s.writers > 0 {
		v.WritingSince = s.writeStarted
		v.Busy += v.At.Sub(s.writeStarted)
	}
	return v, true
}

func (call *TimingCall) gotConn(info httptrace.GotConnInfo) {
	conn := info.Conn
	var protocol string
	if secure, ok := conn.(*tls.Conn); ok {
		switch secure.ConnectionState().NegotiatedProtocol {
		case "h2":
			protocol = "HTTP/2.0"
		case "http/1.1":
			protocol = "HTTP/1.1"
		}
		conn = secure.NetConn()
		if proxy, ok := conn.(*tls.Conn); ok {
			conn = proxy.NetConn() // TLS to an HTTPS proxy, below the upstream TLS session.
		}
	}

	t := call.owner
	t.mu.Lock()
	defer t.mu.Unlock()
	if call.ended {
		return
	}
	call.metrics["got_conn_count"]++
	call.connection.release()
	call.connection = timingConnTrace{}
	if observed, ok := conn.(*timingConn); ok {
		s := observed.stats
		call.connection.stats = s
		call.connection.writeSample = s.sample()
		// Includes this call and other traced calls that haven't ended yet.
		call.connection.active = s.active.Add(1)
		if call.upload.enabled {
			call.connection.tcp, _ = observed.Conn.(*net.TCPConn)
			// The actual peer may be a proxy. Never record the URL, host,
			// source address, credentials or port.
			if addr, ok := observed.RemoteAddr().(*net.TCPAddr); ok && addr.IP != nil {
				call.connection.peerIP = addr.IP.String()
			}
		}
	}
	if call.metrics["got_conn_count"] > 1 {
		delete(call.state, "upstream_http_protocol")
		delete(call.state, "connection_was_idle")
		delete(call.state, "connection_idle_ms")
		return
	}
	call.offsets["got_conn_at_ms"] = t.offset()
	call.state["connection_reused"] = info.Reused
	call.state["connection_was_idle"] = info.WasIdle
	if info.WasIdle {
		call.state["connection_idle_ms"] = info.IdleTime.Milliseconds()
	}
	if protocol != "" {
		call.state["upstream_http_protocol"] = protocol
	}
}

// Go's HTTP/2 encoder calls WroteHeaderField under the connection write
// lock, before flushing HEADERS. The preceding window also includes stream
// admission and scheduling. Neither interval is a direct lock measurement.
func (call *TimingCall) markHeader(name string) {
	t := call.owner
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := call.offsets[name]; exists || call.ended {
		return
	}
	call.offsets[name] = t.offset()
	c := &call.connection
	if name == "request_headers_written_at_ms" && call.upload.enabled {
		call.upload.lastRead = time.Now()
		c.initialTCP = readTimingTCP(c.tcp)
	}
	if c.stats == nil {
		return
	}
	now := c.stats.sample()
	if name == "first_header_field_at_ms" {
		c.beforeHeader = now - c.writeSample
	} else {
		c.duringHeader = now - c.writeSample
	}
	c.writeSample = now
}

func (call *TimingCall) snapshotHeadersLocked(m map[string]any) {
	m["first_header_field_at_ms"] = timingValue(call.offsets, "first_header_field_at_ms")
	m["upstream_before_header_field_ms"] = timingDuration(call.offsets, "first_header_field_at_ms", "got_conn_at_ms")
	m["upstream_header_write_ms"] = timingDuration(call.offsets, "request_headers_written_at_ms", "first_header_field_at_ms")
	c := &call.connection
	if c.stats == nil {
		return
	}
	m["connection_id"] = c.stats.id
	m["connection_shard"] = c.stats.shard
	m["connection_shard_count"] = c.stats.shardCount
	m["connection_active_requests"] = c.active
	if m["upstream_before_header_field_ms"] != nil {
		m["connection_write_before_header_ms"] = float64(c.beforeHeader) / 1e6
	}
	if m["upstream_header_write_ms"] != nil {
		m["connection_write_during_header_ms"] = float64(c.duringHeader) / 1e6
	}
}
