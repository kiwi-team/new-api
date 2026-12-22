package relay

import (
	"encoding/binary"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

const worldDownloadTimeout = 10 * time.Minute

type worldWriteConn interface {
	SetWriteDeadline(time.Time) error
	WriteMessage(int, []byte) error
	Close() error
}

// One writer owns every data message between world.created and the terminal
// event. In-memory media stays charged until sent or copied to the spool.
// A slow client must never hold up model stop, GPU release or terminal capture.
type worldWriter struct {
	client        worldWriteConn
	reactor       *reactorWorld
	id, transport string
	queue         chan worldWrite
	done          chan struct{}
	deadline      atomic.Int64
	spool         worldSpool
	enqueueErr    error // producer only
	rejected      [3]uint64

	// Writer-owned until done is closed.
	err                       error
	sent                      [3]uint32
	bytes, peakLag, peakWrite int64
	tail                      uint32
	discarded                 [3]uint64
}

type worldWrite struct {
	kind    byte // 0 control JSON, 1 JPEG, 2 PCM
	data    []byte
	seq     uint32
	ts      uint64
	started time.Time
	tail    bool
	offset  int64
	size    int // nonzero for spooled frames
}

func newWorldWriter(client worldWriteConn, r *reactorWorld, id, transport string) *worldWriter {
	w := &worldWriter{client: client, reactor: r, id: id, transport: transport}
	if r != nil {
		// Descriptors only for spooled data. Cover 120 s of both tracks
		// plus the bounded control stream without retaining JPEG/PCM slices.
		w.queue = make(chan worldWrite, 120*(24+50+40)+128)
		w.spool.dir = worldSpoolDir()
		w.done = make(chan struct{})
		go w.run()
	}
	return w
}

func (w *worldWriter) event(v any) error {
	data, err := common.Marshal(v)
	if err != nil {
		return err
	}
	return w.send(worldWrite{data: data})
}

func (w *worldWriter) send(frame worldWrite) error {
	if w.queue == nil {
		return w.write(frame)
	}
	if w.enqueueErr != nil {
		w.discard(frame)
		return w.enqueueErr
	}
	// Spill before the inbound FIFO fills, leaving room for RTP bursts.
	r := w.reactor
	if frame.kind != 0 && (r.queuedBytes.Load() >= reactorBufferBytes*3/4 ||
		r.video.queued.Load() >= reactorVideoBuffer*3/4 || r.audio.queued.Load() >= reactorAudioBuffer*3/4) {
		if err := w.spool.store(&frame); err != nil {
			w.enqueueErr = err
			w.discard(frame)
			return err
		}
		r.releaseMedia(frame.kind, frame.size)
	}
	select {
	case w.queue <- frame:
		return nil
	case <-w.done:
		w.enqueueErr = w.err
	default:
		w.enqueueErr = errors.New("world downstream queue full")
	}
	w.discard(frame)
	return w.enqueueErr
}

// Called by the producer on enqueue failure, or after the writer has stopped.
func (w *worldWriter) discard(frame worldWrite) {
	if frame.kind != 0 {
		if frame.size == 0 {
			w.reactor.releaseMedia(frame.kind, len(frame.data))
		}
		w.rejected[frame.kind]++
	}
}

func (w *worldWriter) run() {
	defer close(w.done)
	for frame := range w.queue {
		if deadline := w.deadline.Load(); deadline < 0 {
			// The client already left. Count the unsent suffix without
			// fabricating a transport timeout or reading it back from disk.
			w.discarded[frame.kind]++
		} else if deadline != 0 && time.Now().UnixMilli() >= deadline {
			w.err = os.ErrDeadlineExceeded
		} else {
			if frame.size != 0 {
				frame.data = make([]byte, frame.size)
				if _, err := w.spool.file.ReadAt(frame.data, frame.offset); err != nil {
					w.err = errWorldSpool
				}
			}
			if w.err == nil {
				w.err = w.write(frame)
			}
		}
		if frame.kind != 0 && frame.size == 0 {
			w.reactor.releaseMedia(frame.kind, len(frame.data))
		}
		if w.err != nil {
			w.discarded[frame.kind]++
			return
		}
	}
}

func (w *worldWriter) write(frame worldWrite) error {
	data, opcode := frame.data, websocket.TextMessage
	if frame.kind != 0 {
		if w.transport == "binary" {
			opcode = websocket.BinaryMessage
			data = make([]byte, 16+len(frame.data))
			data[0], data[1], data[2] = 1, frame.kind, frame.kind
			binary.BigEndian.PutUint32(data[4:8], frame.seq)
			binary.BigEndian.PutUint64(data[8:16], frame.ts)
			copy(data[16:], frame.data)
		} else {
			name, codec := "video", "jpeg"
			if frame.kind == 2 {
				name, codec = "audio", "pcm_s16le"
			}
			var err error
			data, err = common.Marshal(gin.H{"type": "world." + name + ".delta", "world_id": w.id, "sequence": frame.seq, "timestamp_us": frame.ts, "format": codec, "data": frame.data})
			if err != nil {
				return err
			}
		}
	}
	start := time.Now()
	timeout := 2 * time.Second
	if w.reactor != nil {
		timeout = 10 * time.Second
	}
	until := start.Add(timeout)
	if end := w.deadline.Load(); end > 0 && until.After(time.UnixMilli(end)) {
		until = time.UnixMilli(end)
	}
	if err := w.client.SetWriteDeadline(until); err != nil {
		return err
	}
	err := w.client.WriteMessage(opcode, data)
	w.peakWrite = max(w.peakWrite, time.Since(start).Milliseconds())
	if err != nil || frame.kind == 0 {
		return err
	}
	w.sent[frame.kind]++
	w.bytes += int64(len(frame.data))
	if frame.kind == 1 && w.reactor != nil {
		w.peakLag = max(w.peakLag, time.Since(frame.started).Milliseconds()-int64(frame.ts/1000))
		if frame.tail {
			w.tail++
		}
	}
	return nil
}

// A journal error or panic must not strand an open spool or sender.
func (w *worldWriter) abort() {
	if w.queue != nil {
		_ = w.finish(&worldMediaStats{}, true)
	}
}

func (w *worldWriter) finish(m *worldMediaStats, gone bool) error {
	if w.queue != nil {
		// Start the downstream grace period only once the upstream result
		// is known. Never send the terminal event ahead of queued media.
		if gone {
			w.deadline.Store(-1)
		} else {
			w.deadline.Store(time.Now().Add(worldDownloadTimeout).UnixMilli())
		}
		close(w.queue)
		<-w.done
		w.spool.close()
		m.SpooledBytes = w.spool.size
		if w.err != nil {
			for frame := range w.queue {
				w.discard(frame)
			}
		}
		w.queue = nil
		if w.err == nil {
			w.err = w.enqueueErr
		}
		if w.err != nil {
			m.WriteError = "write_failed"
			if errors.Is(w.err, errWorldSpool) {
				m.WriteError = "media_cache_failed"
			} else {
				if n, ok := errors.AsType[net.Error](w.err); ok && n.Timeout() {
					m.WriteError = "write_timeout"
				}
				_ = w.client.Close()
			}
		}
	}
	m.VideoFrames, m.AudioChunks = w.sent[1], w.sent[2]
	m.MediaBytes, m.VideoPeakLagMS, m.VideoTailFrames = w.bytes, w.peakLag, w.tail
	m.PeakWriteMS = w.peakWrite
	m.DroppedVideo += w.discarded[1] + w.rejected[1]
	m.DroppedAudio += w.discarded[2] + w.rejected[2]
	return w.err
}
