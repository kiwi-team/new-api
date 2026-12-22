package relay

import (
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	vp9header "github.com/pion/rtp/codecs/vp9"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

const (
	reactorReorderPackets = 1024
	reactorReorderDelay   = 600 * time.Millisecond
	reactorMaxFrameBytes  = 4 << 20
)

// Order the original RTP sequence space, including padding. A padding-only
// packet occupies a sequence number but never belongs to a compressed frame.
// Skipping it before reordering would make it indistinguishable from loss.
type reactorRTPQueue struct {
	pending map[uint16]*rtp.Packet
	next    uint16
	highest uint16
	waiting time.Time
	delay   time.Duration
}

func (q *reactorRTPQueue) push(p *rtp.Packet) {
	seq := p.SequenceNumber
	if q.pending == nil {
		if q.delay == 0 {
			q.delay = reactorReorderDelay
		}
		q.pending = make(map[uint16]*rtp.Packet)
		q.next, q.highest = seq, seq
	}
	if int16(seq-q.next) < 0 || q.pending[seq] != nil {
		return // already delivered, expired or duplicated
	}
	if int16(seq-q.highest) > 0 {
		q.highest = seq
	}
	q.pending[seq] = p
}

// Count only absent sequence numbers, once, when the reorder window closes.
// The signed distance check in push keeps the window within half a cycle.
func (q *reactorRTPQueue) pop(now time.Time, flush bool) (*rtp.Packet, uint16) {
	if len(q.pending) == 0 {
		return nil, 0
	}
	var lost uint16
	if q.pending[q.next] == nil {
		if q.waiting.IsZero() {
			q.waiting = now
		}
		if !flush && q.highest-q.next < reactorReorderPackets && now.Sub(q.waiting) < q.delay {
			return nil, 0
		}
		lost = q.highest - q.next
		for seq := range q.pending {
			lost = min(lost, seq-q.next)
		}
		q.next += lost
	}
	p := q.pending[q.next]
	delete(q.pending, q.next)
	q.next++
	if len(q.pending) == 0 {
		q.waiting = time.Time{}
	}
	return p, lost
}

// VP8/VP9 use the RTP marker to finish a picture. Deliver it immediately,
// without waiting for the next timestamp (up to 200 ms on Genie startup).
type reactorVideoFrame struct {
	dep           rtp.Depacketizer
	timestamp     uint32
	data          []byte
	invalid       bool
	damaged       uint64
	needsKeyframe bool
}

func (f *reactorVideoFrame) discard() {
	if f.invalid {
		return
	}
	f.invalid = true
	f.damaged++
	// A lost disposable VP8 picture cannot corrupt later prediction.
	vp8, ok := f.dep.(*codecs.VP8Packet)
	if !ok || f.data == nil || vp8.N == 0 {
		f.needsKeyframe = true
	}
	f.data = nil
}

type reactorPicture struct {
	sample          *media.Sample
	brokenReference bool
}

func reactorKeyframe(codec string, data []byte) bool {
	switch codec {
	case webrtc.MimeTypeVP8:
		return len(data) >= 10 && data[0]&1 == 0 && data[3] == 0x9d && data[4] == 1 && data[5] == 0x2a
	case webrtc.MimeTypeVP9:
		var h vp9header.Header
		return h.Unmarshal(data) == nil && !h.ShowExistingFrame && !h.NonKeyFrame
	}
	return false
}

func (f *reactorVideoFrame) appendPacket(p *rtp.Packet, lost uint16) *media.Sample {
	// A gap *between* intact pictures could be lost padding. Only
	// invalidate reference state when a picture itself is incomplete.
	if f.data != nil && lost != 0 {
		f.discard()
	}
	if len(p.Payload) == 0 {
		return nil
	}
	if f.timestamp != p.Timestamp {
		if f.data != nil {
			f.discard()
		}
		f.timestamp = p.Timestamp
		f.invalid = false
	}
	if f.invalid {
		return nil
	}
	if f.data == nil {
		if !f.dep.IsPartitionHead(p.Payload) {
			f.discard()
			return nil
		}
		// VP8 also marks the start of noninitial partitions with S=1.
		if _, vp8 := f.dep.(*codecs.VP8Packet); vp8 && p.Payload[0]&7 != 0 {
			f.discard()
			return nil
		}
	}
	payload, err := f.dep.Unmarshal(p.Payload)
	if err != nil || len(payload) == 0 || len(f.data)+len(payload) > reactorMaxFrameBytes {
		f.discard()
		return nil
	}
	f.data = append(f.data, payload...)
	if !p.Marker {
		return nil
	}
	sample := &media.Sample{PacketTimestamp: f.timestamp, Data: f.data}
	f.data = nil
	return sample
}
