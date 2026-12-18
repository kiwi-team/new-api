package common

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

// All fields are protected by RequestTiming.mu. Only raw HTTP reads reach this
// collector, before decompression, storage and any replay for another attempt.
type ingressTiming struct {
	protocol, encoding, storage string
	port                        int
	started, lastReturn         time.Time
	calls                       int64
	read, gap                   readInterval
	readError, failure          string
	bodyMilestones
}

type readInterval struct {
	sum, longest time.Duration
	at, bytes    int64
}

func (i *readInterval) observe(elapsed time.Duration, start, bytes int64) {
	i.sum += elapsed
	if elapsed > i.longest {
		i.longest, i.at, i.bytes = elapsed, start, bytes
	}
}

type bodyProgress struct {
	AtMS  int64 `json:"at_ms"`
	Bytes int64 `json:"bytes"`
}

const maxBodyProgress = 16

type bodyMilestones struct {
	length, next int64
	progress     []bodyProgress
}

func (b *bodyMilestones) init(length int64) {
	b.length, b.next = length, 1
	if length <= 0 {
		b.next = 64 << 10
	}
}

func (b *bodyMilestones) sample(at, bytes int64, final bool) {
	// Coalesce milestones passed by one Read. Reserve space for a partial
	// final sample even when the sender did not declare a content length.
	if !final {
		if len(b.progress) >= maxBodyProgress-1 {
			return
		}
		if b.length > 0 {
			// Round each decile up without overflowing on a large Content-Length.
			next := b.next
			for next <= 10 && bytes >= b.length/10*next+(b.length%10*next+9)/10 {
				next++
			}
			if next == b.next {
				return
			}
			b.next = next
		} else {
			if bytes < b.next {
				return
			}
			for b.next <= bytes && b.next < 1<<62 {
				b.next *= 2
			}
		}
	}
	if n := len(b.progress); n == 0 || b.progress[n-1].Bytes != bytes {
		b.progress = append(b.progress, bodyProgress{at, bytes})
	}
}

// RequestServerPort is the local listener, independent of the proxy's Host header.
func RequestServerPort(ctx context.Context) int {
	if addr, ok := ctx.Value(http.LocalAddrContextKey).(*net.TCPAddr); ok {
		return addr.Port
	}
	return 0
}

func (t *RequestTiming) TrackRequestBody(r *http.Request) {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := &t.ingress
	b.protocol = r.Proto
	b.init(r.ContentLength)
	b.port = RequestServerPort(r.Context())
	switch enc := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))); enc {
	case "", "identity":
		b.encoding = "identity"
	case "gzip", "br", "zstd":
		b.encoding = enc
	default:
		b.encoding = "other"
	}
	if r.Body == nil || r.Body == http.NoBody {
		return
	}
	t.metrics["has_body"] = 1
	r.Body = &timingRequestBody{ReadCloser: r.Body, timing: t}
}

type timingRequestBody struct {
	io.ReadCloser
	timing *RequestTiming
}

func (body *timingRequestBody) Read(p []byte) (int, error) {
	t := body.timing
	t.mu.Lock()
	if t.bodyComplete != nil {
		t.mu.Unlock()
		return body.ReadCloser.Read(p)
	}
	b := &t.ingress
	start := time.Now()
	if b.started.IsZero() {
		b.started = start
		t.offsets["body_read_started_at_ms"] = start.Sub(t.started).Milliseconds()
	} else if !b.lastReturn.IsZero() {
		b.gap.observe(start.Sub(b.lastReturn), b.lastReturn.Sub(t.started).Milliseconds(), t.metrics["body_bytes"])
	}
	t.mu.Unlock()

	n, err := body.ReadCloser.Read(p)
	end := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.bodyComplete != nil {
		return n, err
	}
	b.calls++
	b.read.observe(end.Sub(start), start.Sub(t.started).Milliseconds(), t.metrics["body_bytes"])
	b.lastReturn = end
	at := end.Sub(t.started).Milliseconds()
	if n > 0 {
		if t.metrics["body_bytes"] == 0 {
			t.offsets["body_first_byte_at_ms"] = at
		}
		t.offsets["body_last_byte_at_ms"] = at
		t.metrics["body_bytes"] += int64(n)
	}
	total := t.metrics["body_bytes"]
	complete := err == io.EOF || b.length > 0 && total >= b.length
	finished := complete || err != nil
	if finished {
		if err != nil && err != io.EOF {
			b.readError = RequestBodyErrorClass(err)
			complete = false
		}
		t.bodyComplete = new(complete)
		t.offsets["body_read_ended_at_ms"] = at
	}
	if n > 0 || finished {
		b.sample(at, total, finished)
	}
	return n, err
}

func (body *timingRequestBody) Close() error {
	err := body.ReadCloser.Close()
	t := body.timing
	t.mu.Lock()
	defer t.mu.Unlock()
	b := &t.ingress
	if !b.started.IsZero() && t.bodyComplete == nil {
		t.bodyComplete = new(bool)
		at := t.offset()
		t.offsets["body_read_ended_at_ms"] = at
		b.sample(at, t.metrics["body_bytes"], true)
	}
	return err
}

func (b *ingressTiming) snapshot(result, request map[string]any) {
	if b.protocol != "" {
		result["node_name"], result["build_version"] = NodeName, Version
		result["process_id"], result["http_protocol"] = os.Getpid(), b.protocol
		if b.port > 0 {
			result["server_port"] = b.port
		}
		request["body_content_length"], request["body_content_encoding"] = b.length, b.encoding
	}
	if b.storage != "" {
		request["body_storage_type"] = b.storage
	}
	if b.failure != "" {
		request["request_error_class"] = b.failure
	}
	if b.readError != "" {
		request["body_read_error_class"] = b.readError
	}
	if b.started.IsZero() {
		return
	}
	request["body_read_calls"] = b.calls
	for prefix, interval := range map[string]readInterval{"body_read_call": b.read, "body_read_gap": b.gap} {
		request[prefix+"_sum_ms"] = float64(interval.sum) / float64(time.Millisecond)
		request[prefix+"_max_ms"] = float64(interval.longest) / float64(time.Millisecond)
		if interval.longest > 0 {
			request[prefix+"_max_started_at_ms"], request[prefix+"_max_at_bytes"] = interval.at, interval.bytes
		}
	}
	if duration := b.lastReturn.Sub(b.started); duration > 0 {
		bytes, _ := request["body_bytes"].(int64)
		request["body_read_avg_kib_s"] = float64(bytes) / 1024 / duration.Seconds()
	}
	request["body_read_progress"] = slices.Clone(b.progress)
}
