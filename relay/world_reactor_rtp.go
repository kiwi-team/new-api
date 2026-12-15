package relay

import (
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4/pkg/media"
)

const (
	reactorReorderPackets = 512
	reactorReorderDelay   = 250 * time.Millisecond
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
}

func (q *reactorRTPQueue) push(p *rtp.Packet) {
	seq := p.SequenceNumber
	if q.pending == nil {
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
		if !flush && q.highest-q.next < reactorReorderPackets && now.Sub(q.waiting) < reactorReorderDelay {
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
	dep       rtp.Depacketizer
	timestamp uint32
	data      []byte
}

func (f *reactorVideoFrame) appendPacket(p *rtp.Packet, lost uint16) *media.Sample {
	if lost != 0 {
		f.data = nil // never submit a partial prediction reference
	}
	if len(p.Payload) == 0 {
		return nil
	}
	if f.timestamp != p.Timestamp {
		f.timestamp = p.Timestamp
		f.data = nil
	}
	if f.data == nil {
		if !f.dep.IsPartitionHead(p.Payload) {
			return nil
		}
		// VP8 also marks the start of noninitial partitions with S=1.
		if _, vp8 := f.dep.(*codecs.VP8Packet); vp8 && p.Payload[0]&7 != 0 {
			return nil
		}
	}
	payload, err := f.dep.Unmarshal(p.Payload)
	if err != nil || len(payload) == 0 || len(f.data)+len(payload) > reactorMaxFrameBytes {
		f.data = nil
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
