package relay

import (
	"encoding/base64"
	"encoding/binary"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/internal/testutil"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gen2brain/vpx/vp8"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenAIRealtimeConsumeLogBodies(t *testing.T) {
	requests := []string{
		`{"type":"session.update","session":{"type":"realtime"}}`,
		`{"type":"input_audio_buffer.append","audio":"AAECAw=="}`,
	}
	responses := []string{
		`{"type":"session.updated","session":{"type":"realtime"}}`,
		`{"type":"response.output_audio.delta","delta":"` + strings.Repeat("AAEC", 17<<10) + `"}`,
		`{"type":"response.done","response":{"status":"completed","usage":{"total_tokens":5,"input_tokens":2,"output_tokens":3}}}`,
	}

	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			mainDB, logDB := setupRelayLogDatabases(t, dialect, "upgrade previous")
			user := model.User{Username: "realtime-listener", AffCode: "rtlog", Group: "default"}
			require.NoError(t, mainDB.Create(&user).Error)
			channel := model.Channel{Name: "voice", Type: constant.ChannelTypeAdvancedCustom}
			require.NoError(t, mainDB.Create(&channel).Error)
			for _, save := range []string{"true", "false"} {
				t.Run("save="+save, func(t *testing.T) {
					testutil.SetLogOption(t, common.SaveRequestResponse, save == "true")
					runRealtimeLogSession(t, user.Id, channel.Id, requests, responses)

					var entry model.Log
					require.NoError(t, logDB.Where("request_id = ?", t.Name()).Take(&entry).Error)
					assert.Equal(t, 2, entry.PromptTokens)
					assert.Equal(t, 3, entry.CompletionTokens)
					if save == "true" {
						assert.Equal(t, "[client→upstream] "+strings.Join(requests, "\n[client→upstream] "), entry.Request)
						assert.Equal(t, "[upstream→client] "+strings.Join(responses, "\n[upstream→client] "), entry.Response)
					} else {
						assert.Empty(t, entry.Request)
						assert.Empty(t, entry.Response)
					}
				})
			}
		})
	}
}

func runRealtimeLogSession(t *testing.T, userID, channelID int, requests, responses []string) {
	t.Helper()
	const modelName = "gpt-realtime-2.1"
	const path = "/v1/realtime"
	client, gateway, cleanup := newTestWebSocketPair(t)
	t.Cleanup(cleanup)
	accepted := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if assert.NoError(t, err) {
			accepted <- conn
		}
	}))
	t.Cleanup(upstream.Close)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, path+"?model="+modelName, nil)
	c.Set(common.RequestIdKey, t.Name())
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeAdvancedCustom)
	common.SetContextKey(c, constant.ContextKeyChannelId, channelID)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, modelName)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
	common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{
		Routes: []dto.AdvancedCustomRoute{{IncomingPath: path, UpstreamPath: "/openai/v1/realtime?model=" + modelName}},
	}})
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeRealtime, RelayFormat: types.RelayFormatOpenAIRealtime,
		ClientWs: gateway, RequestURLPath: path, OriginModelName: modelName, InputAudioFormat: "pcm16",
		UserId: userID, IsPlayground: true, UsePrice: true, StartTime: time.Now(),
	}
	done := make(chan *types.NewAPIError, 1)
	go func() { done <- WssHelper(c, info) }()
	var peer *websocket.Conn
	select {
	case peer = <-accepted:
	case err := <-done:
		t.Fatalf("relay ended before WebSocket handshake: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream handshake")
	}
	t.Cleanup(func() { _ = peer.Close() })
	deadline := time.Now().Add(5 * time.Second)
	require.NoError(t, peer.SetReadDeadline(deadline))
	require.NoError(t, client.SetReadDeadline(deadline))
	for _, message := range requests {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(message)))
		_, got, err := peer.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, message, string(got))
	}
	for _, message := range responses {
		require.NoError(t, peer.WriteMessage(websocket.TextMessage, []byte(message)))
		_, got, err := client.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, message, string(got))
	}
	require.NoError(t, client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), deadline))
	select {
	case err := <-done:
		require.Nil(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the consume log")
	}
}

func TestReactorVideoRTP(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dep        rtp.Depacketizer
		head, tail byte
	}{
		{"vp8", &codecs.VP8Packet{}, 0x10, 0},
		{"vp9", &codecs.VP9Packet{}, 0x08, 0x04},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var q reactorRTPQueue
			frame := reactorVideoFrame{dep: tc.dep}
			now := time.Now()
			// The marker arrives before the padding-only packet, over a
			// sequence wrap. No next frame is required to release it.
			q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 65534, Timestamp: 12}, Payload: []byte{tc.head, 1}})
			q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 0, Timestamp: 12, Marker: true}, Payload: []byte{tc.tail, 2}})
			p, lost := q.pop(now, false)
			require.NotNil(t, p)
			require.Nil(t, frame.appendPacket(p, lost))
			p, _ = q.pop(now, false)
			require.Nil(t, p)
			q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 65535, Padding: true, PaddingSize: 255}})
			p, lost = q.pop(now, false)
			require.NotNil(t, p)
			assert.Zero(t, lost)
			require.Nil(t, frame.appendPacket(p, lost))
			p, lost = q.pop(now, false)
			require.NotNil(t, p)
			assert.Zero(t, lost)
			got := frame.appendPacket(p, lost)
			require.NotNil(t, got)
			assert.Equal(t, []byte{1, 2}, got.Data)
			// Padding between two pictures must not absorb the next marker.
			q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 1, Timestamp: 12, Padding: true, PaddingSize: 255}})
			q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 2, Timestamp: 18012, Marker: true}, Payload: []byte{tc.head | tc.tail, 3}})
			p, lost = q.pop(now, false)
			require.NotNil(t, p)
			require.Nil(t, frame.appendPacket(p, lost))
			p, lost = q.pop(now, false)
			require.NotNil(t, p)
			assert.Zero(t, lost)
			got = frame.appendPacket(p, lost)
			require.NotNil(t, got)
			assert.Equal(t, []byte{3}, got.Data)
			next := frame.appendPacket(&rtp.Packet{Header: rtp.Header{Timestamp: 22000, Marker: true}, Payload: []byte{tc.head | tc.tail, 4}}, 1)
			require.NotNil(t, next)
			assert.False(t, frame.needsKeyframe)
		})
	}
}

func TestReactorRetransmission(t *testing.T) {
	var q reactorRTPQueue
	start := time.Now()
	q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 40}})
	q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 42}})
	p, _ := q.pop(start, false)
	require.NotNil(t, p)
	p, _ = q.pop(start, false)
	require.Nil(t, p)
	afterRTT := start.Add(350 * time.Millisecond)
	p, _ = q.pop(afterRTT, false)
	require.Nil(t, p)
	q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 41}})
	for _, want := range []uint16{41, 42} {
		p, lost := q.pop(afterRTT, false)
		require.NotNil(t, p)
		assert.Equal(t, want, p.SequenceNumber)
		assert.Zero(t, lost)
	}
}

func TestReactorRTPGap(t *testing.T) {
	var q reactorRTPQueue
	frame := reactorVideoFrame{dep: &codecs.VP9Packet{}}
	now := time.Now()
	q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 100, Timestamp: 1}, Payload: []byte{8, 11}})
	p, lost := q.pop(now, false)
	require.NotNil(t, p)
	require.Nil(t, frame.appendPacket(p, lost))
	q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 103, Timestamp: 1, Marker: true}, Payload: []byte{4, 13}})
	q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 104, Timestamp: 2, Marker: true}, Payload: []byte{12, 14}})
	p, _ = q.pop(now, false)
	require.Nil(t, p)
	p, lost = q.pop(now.Add(time.Second), false)
	require.NotNil(t, p)
	assert.Equal(t, uint16(2), lost)
	assert.Nil(t, frame.appendPacket(p, lost))
	assert.True(t, frame.needsKeyframe)
	assert.EqualValues(t, 1, frame.damaged)
	q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 102}})
	q.push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 104}})
	p, lost = q.pop(now.Add(time.Second), false)
	require.NotNil(t, p)
	assert.Zero(t, lost)
	got := frame.appendPacket(p, lost)
	require.NotNil(t, got)
	assert.Equal(t, []byte{14}, got.Data)
	p, _ = q.pop(now, true)
	assert.Nil(t, p)
}

// Simulate a blocked socket deterministically. The reader can still observe
// the model's terminal response before the client accepts the first JPEG.
type stalledWorldClient struct {
	failure   error
	writing   chan struct{}
	resume    chan struct{}
	sequences []uint32
	payloads  []byte
}

func (c *stalledWorldClient) SetWriteDeadline(time.Time) error { return nil }
func (c *stalledWorldClient) Close() error                     { return nil }
func (c *stalledWorldClient) WriteMessage(_ int, data []byte) error {
	if len(c.sequences) == 0 {
		close(c.writing)
		<-c.resume
		if c.failure != nil {
			return c.failure
		}
	}
	c.sequences = append(c.sequences, binary.BigEndian.Uint32(data[4:8]))
	c.payloads = append(c.payloads, data[16])
	return nil
}

func TestReactorSlowDownload(t *testing.T) {
	r, err := newReactorWorld(t.Context(), &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: "http://127.0.0.1"}})
	require.NoError(t, err)
	defer r.cancel()
	r.setLive(true)
	client := &stalledWorldClient{writing: make(chan struct{}), resume: make(chan struct{})}
	w := newWorldWriter(client, r, "test", "binary")
	w.spool.dir = t.TempDir()
	start := time.Now()
	// A full 120-second backlog must fit even when the socket stalls.
	// The payload marker also catches incorrect file offsets.
	const frames = 120 * 24
	for i := range frames {
		packet := []byte{byte(i)}
		r.emitMedia("video", &media.Sample{Timestamp: start.Add(time.Duration(i) * time.Second / 24), PacketTimestamp: uint32(i * 3750)}, packet)
		require.Zero(t, r.video.dropped.Load())
		frame, err := r.receive()
		require.NoError(t, err)
		require.NoError(t, w.send(worldWrite{kind: 1, data: frame.Data, seq: frame.mediaSequence, started: start}))
		if i == 0 {
			<-client.writing
		}
	}
	r.end(worldProviderEvent{Type: "ended", Reason: "max_duration"})
	terminal, err := r.receive()
	require.NoError(t, err)
	assert.Equal(t, "ended", terminal.Type)
	assert.Zero(t, r.video.dropped.Load())
	close(client.resume)
	var stats worldMediaStats
	require.NoError(t, w.finish(&stats, false))
	assert.EqualValues(t, frames, stats.VideoFrames)
	assert.Positive(t, stats.SpooledBytes)
	assert.Zero(t, stats.DroppedVideo)
	assert.Zero(t, r.queuedBytes.Load())
	require.Len(t, client.sequences, frames)
	for i, v := range client.sequences {
		require.EqualValues(t, i, v)
		require.Equal(t, byte(i), client.payloads[i])
	}
	files, err := os.ReadDir(w.spool.dir)
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestReactorSpoolFailures(t *testing.T) {
	for _, scenario := range []string{"unwritable", "read error", "disconnect", "limit"} {
		t.Run(scenario, func(t *testing.T) {
			r, err := newReactorWorld(t.Context(), &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: "http://127.0.0.1"}})
			require.NoError(t, err)
			defer r.cancel()
			r.setLive(true)
			client := &stalledWorldClient{writing: make(chan struct{}), resume: make(chan struct{})}
			w := newWorldWriter(client, r, "test", "binary")
			dir := t.TempDir()
			w.spool.dir = filepath.Join(dir, "cache")
			if scenario == "unwritable" {
				require.NoError(t, os.WriteFile(w.spool.dir, []byte("keep"), 0600))
			}
			if scenario == "limit" {
				w.spool.size = worldSpoolLimit
			}
			start := time.Now()
			// Reuse immutable media, exceeding the memory budget by bytes,
			// long before reaching the packet count limit.
			packet := make([]byte, 1<<20)
			submitted := 0
			for i := range 65 {
				r.emitMedia("video", &media.Sample{Timestamp: start.Add(time.Duration(i) * time.Second / 24), PacketTimestamp: uint32(i * 3750)}, packet)
				require.Zero(t, r.video.dropped.Load())
				e, err := r.receive()
				require.NoError(t, err)
				submitted++
				if err = w.send(worldWrite{kind: 1, data: e.Data, seq: e.mediaSequence, started: start}); err != nil {
					require.ErrorIs(t, err, errWorldSpool)
					break
				}
				if i == 0 {
					<-client.writing
				}
			}
			file := w.spool.file
			if scenario == "read error" {
				require.NotNil(t, file)
				require.NoError(t, file.Truncate(0))
			}
			if scenario == "disconnect" {
				require.NotNil(t, file)
				client.failure = os.ErrDeadlineExceeded
			}
			close(client.resume)
			var stats worldMediaStats
			err = w.finish(&stats, false)
			if scenario == "disconnect" {
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
				assert.Equal(t, "write_timeout", stats.WriteError)
			} else {
				require.ErrorIs(t, err, errWorldSpool)
				assert.Equal(t, "media_cache_failed", stats.WriteError)
			}
			assert.EqualValues(t, submitted, uint64(stats.VideoFrames)+stats.DroppedVideo)
			assert.Positive(t, stats.DroppedVideo)
			assert.Zero(t, r.queuedBytes.Load())
			if file != nil {
				_, err = file.Stat()
				assert.ErrorIs(t, err, os.ErrClosed)
				assert.NoFileExists(t, file.Name())
			}
		})
	}
}

func TestWorldSpoolIsolationAndCleanup(t *testing.T) {
	dir := t.TempDir()
	a, b := worldSpool{dir: dir}, worldSpool{dir: dir}
	defer b.close()
	require.NoError(t, a.store(&worldWrite{data: []byte("first")}))
	require.NoError(t, b.store(&worldWrite{data: []byte("second")}))
	assert.NotEqual(t, a.file.Name(), b.file.Name())
	a.close()
	stale := filepath.Join(dir, ".world-media-123.tmp")
	recent := filepath.Join(dir, ".world-media-456.tmp")
	log := filepath.Join(dir, "oneapi.log")
	for _, path := range []string{stale, recent, log} {
		require.NoError(t, os.WriteFile(path, []byte("x"), 0600))
	}
	now := time.Now()
	for _, path := range []string{stale, log} {
		require.NoError(t, os.Chtimes(path, now.Add(-2*time.Hour), now.Add(-2*time.Hour)))
	}
	cleanWorldSpools(dir, now)
	assert.NoFileExists(t, stale)
	assert.FileExists(t, recent)
	assert.FileExists(t, log)
	data := make([]byte, 6)
	_, err := b.file.ReadAt(data, 0)
	require.NoError(t, err)
	assert.Equal(t, "second", string(data))
}

func TestReactorWriteTimeout(t *testing.T) {
	r, err := newReactorWorld(t.Context(), &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: "http://127.0.0.1"}})
	require.NoError(t, err)
	defer r.cancel()
	r.setLive(true)
	client := &stalledWorldClient{writing: make(chan struct{}), resume: make(chan struct{}), failure: os.ErrDeadlineExceeded}
	w := newWorldWriter(client, r, "test", "binary")
	start := time.Now()
	for i, name := range []string{"video", "audio"} {
		r.emitMedia(name, &media.Sample{Timestamp: start}, []byte{1})
		frame, err := r.receive()
		require.NoError(t, err)
		require.NoError(t, w.send(worldWrite{kind: byte(i + 1), data: frame.Data, started: start}))
	}
	<-client.writing
	close(client.resume)
	var stats worldMediaStats
	require.ErrorIs(t, w.finish(&stats, false), os.ErrDeadlineExceeded)
	assert.Equal(t, "write_timeout", stats.WriteError)
	assert.Zero(t, stats.VideoFrames)
	assert.Zero(t, stats.AudioChunks)
	assert.EqualValues(t, 1, stats.DroppedVideo)
	assert.EqualValues(t, 1, stats.DroppedAudio)
}

func TestReactorPredictionRecovery(t *testing.T) {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer pc.Close()
	im := image.NewYCbCr(image.Rect(0, 0, 832, 480), image.YCbCrSubsampleRatio420)
	enc := vp8.Encoder{}
	key8, err := enc.Encode(&vp8.Picture{Width: 832, Height: 480, YStride: im.YStride, UVStride: im.CStride, Y: im.Y, U: im.Cb, V: im.Cr}, vp8.EncodeOptions{Quality: 40})
	require.NoError(t, err)
	// One 832x480 neutral VP9 picture and its inter frame from libvpx.
	key9, err := base64.StdEncoding.DecodeString("gkmDQgAz8B32ADgkHBhKEABQYfI7JoBc0e4AAAAAABUTuBuSSg6I8iPIjx48ePH2vRHmvAATuBuSO/MNESRHjx48eHHjx53OO0VDIA==")
	require.NoError(t, err)
	inter9, err := base64.StdEncoding.DecodeString("hgBAkpwAUAEAA4AmrKI3mgAAAAAABVkLEs0AWQsJ1lA=")
	require.NoError(t, err)
	for _, tc := range []struct {
		codec      string
		key, inter []byte
	}{
		{webrtc.MimeTypeVP8, key8, []byte{1, 0, 0}},
		{webrtc.MimeTypeVP9, key9, inter9},
	} {
		t.Run(tc.codec, func(t *testing.T) {
			r := &reactorWorld{ctx: t.Context(), events: make(chan worldProviderEvent, 10), coordinator: reactorCoordinator{model: constant.ReactorHaloModel}}
			r.setLive(true)
			start := time.Now()
			frames := make(chan reactorPicture, 8)
			// First lose a reference in assembly. After recovering, inject
			// a decoder failure and verify that predictions are gated again.
			for i, b := range [][]byte{tc.key, tc.inter, tc.key, {0xff}, tc.inter, tc.key} {
				frames <- reactorPicture{brokenReference: i == 1, sample: &media.Sample{Timestamp: start.Add(time.Duration(i) * time.Second / 24), PacketTimestamp: uint32(i * 3750), Data: b}}
			}
			close(frames)
			r.decodeVideo(pc, 1, tc.codec, frames)
			require.Len(t, r.events, 3)
			for _, want := range []uint64{0, 83333, 208333} {
				e := <-r.events
				assert.Equal(t, want, e.mediaTimeUS)
			}
			assert.EqualValues(t, 2, r.videoRecovered.Load())
			assert.EqualValues(t, 2, r.videoSkipped.Load())
			assert.EqualValues(t, 1, r.videoErrors.Load())
		})
	}
}

func TestReactorDurationDrain(t *testing.T) {
	// Emulate in-flight media while the provider is releasing the session.
	// Only frames inside the requested window may precede the terminal event.
	r := &reactorWorld{ctx: t.Context(), events: make(chan worldProviderEvent, 8), done: make(chan struct{}), lost: make(chan struct{})}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	r.peer = pc
	r.setLive(true)
	start := time.Now()
	r.emitMedia("video", &media.Sample{Timestamp: start}, []byte{1})
	r.drain.Store(&reactorMediaDrain{limitUS: 1_000_000, deadline: start.Add(3 * time.Second), caughtUp: make(chan struct{}, 1)})
	r.end(worldProviderEvent{Type: "ended", Reason: "max_duration"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, http.MethodDelete, req.Method)
		assert.Equal(t, "/sessions/test", req.URL.Path)
		r.emitMedia("video", &media.Sample{PacketTimestamp: 86250, Timestamp: start.Add(time.Second)}, []byte{2})
		r.emitMedia("video", &media.Sample{PacketTimestamp: 90000, Timestamp: start.Add(time.Second)}, []byte{3})
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	r.coordinator = reactorCoordinator{http: server.Client(), base: server.URL, session: "test"}
	r.closeTransport(true)
	close(r.done)
	for _, want := range []string{"video", "video", "ended"} {
		e, err := r.receive()
		require.NoError(t, err)
		require.Equal(t, want, e.Type)
	}
	_, err = r.receive()
	require.Error(t, err)
}

func TestReactorMediaTimeline(t *testing.T) {
	r := &reactorWorld{ctx: t.Context(), events: make(chan worldProviderEvent, 16), done: make(chan struct{})}
	r.setLive(true)
	start := time.Now()
	// The RTP video clock wraps during a 200 ms receive stall. Preserve
	// the subsequent two-frame gap and the independent 48 kHz audio clock.
	for _, f := range []struct {
		kind string
		ms   int
		rtp  uint32
	}{
		{"audio", 0, 9000}, // before first video
		{"video", 0, 1<<32 - 3750},
		{"audio", 7, 9960},
		{"video", 242, 0},
		{"audio", 243, 10920},
		{"video", 244, 3750},
		{"video", 245, 3750}, // duplicate
		{"video", 246, 0},    // late
		{"video", 247, 11250},
	} {
		r.emitMedia(f.kind, &media.Sample{PacketTimestamp: f.rtp, Timestamp: start.Add(time.Duration(f.ms) * time.Millisecond)}, []byte{1})
	}
	r.setLive(false)
	r.emitMedia("video", &media.Sample{PacketTimestamp: 15000, Timestamp: start.Add(time.Second)}, []byte{1})
	r.setLive(true)
	r.emitMedia("video", &media.Sample{PacketTimestamp: 15000, Timestamp: start.Add(2 * time.Second)}, []byte{1})
	r.emitMedia("audio", &media.Sample{PacketTimestamp: 11880, Timestamp: start.Add(2010 * time.Millisecond)}, []byte{1})
	close(r.done)
	var video, audio []uint64
	for {
		e, err := r.receive()
		if err != nil {
			break
		}
		if e.Type == "video" {
			video = append(video, e.mediaTimeUS)
		} else {
			audio = append(audio, e.mediaTimeUS)
		}
	}
	assert.Equal(t, []uint64{0, 41_666, 83_333, 166_666, 2_000_000}, video)
	assert.Equal(t, []uint64{7_000, 27_000, 2_010_000}, audio)
}

func TestReactorMediaBackpressure(t *testing.T) {
	r, err := newReactorWorld(t.Context(), &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: "http://127.0.0.1"}})
	require.NoError(t, err)
	t.Cleanup(r.cancel)
	r.setLive(true)
	start := time.Now()
	// A stalled consumer can recover ten full seconds of both tracks. Only
	// the extra half second should overflow, with room left for control events.
	for i := range 252 {
		r.emitMedia("video", &media.Sample{PacketTimestamp: uint32(i * 3750), Timestamp: start.Add(time.Duration(i) * time.Second / 24)}, []byte{1})
	}
	for i := range 525 {
		r.emitMedia("audio", &media.Sample{PacketTimestamp: uint32(i * 960), Timestamp: start.Add(time.Duration(i) * 20 * time.Millisecond)}, []byte{2})
	}
	r.emit(worldProviderEvent{Type: "chunk_complete"})
	var video, audio uint32
	for {
		e, err := r.receive()
		require.NoError(t, err)
		if e.Type == "chunk_complete" {
			break
		}
		if e.Type == "video" {
			r.releaseMedia(1, len(e.Data))
			assert.Equal(t, video, e.mediaSequence)
			video++
		} else {
			r.releaseMedia(2, len(e.Data))
			assert.Equal(t, audio, e.mediaSequence)
			audio++
		}
	}
	assert.Equal(t, uint32(240), video)
	assert.Equal(t, uint32(500), audio)
	assert.Equal(t, uint64(12), r.video.dropped.Load())
	assert.Equal(t, uint64(25), r.audio.dropped.Load())
	resumed := start.Add(10500 * time.Millisecond)
	r.emitMedia("video", &media.Sample{PacketTimestamp: 945000, Timestamp: resumed}, []byte{1})
	r.emitMedia("audio", &media.Sample{PacketTimestamp: 504000, Timestamp: resumed}, []byte{2})
	r.emit(worldProviderEvent{Type: "ended"})
	close(r.done)
	for _, want := range []uint32{252, 525} {
		e, err := r.receive()
		require.NoError(t, err)
		assert.Equal(t, want, e.mediaSequence)
		assert.Equal(t, uint64(10_500_000), e.mediaTimeUS)
	}
	end, err := r.receive()
	require.NoError(t, err)
	assert.Equal(t, "ended", end.Type)
}

func TestReactorPendingWorldMeterUpgrade(t *testing.T) {
	const created = "2026-12-09T16:32:17.407402905Z"
	const closed = "2026-12-09T16:32:33.41131018Z"
	for _, tc := range []struct {
		name, start, end string
		valid            bool
	}{
		{"both recorded", created, closed, true},
		{"legacy ready and close without creation", "", closed, false},
		{"missing close", created, "", false},
		{"close before creation", closed, created, false},
		{"impossible duration", created, "2026-12-10T14:43:49Z", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meter := map[string]any{"RateUSD": "0.1", "ReadyObservedAt": "2026-12-09T16:32:25.737975Z", "ObservedSeconds": 1, "Bill": map[string]string{"amount_usd": "0.10"}}
			if tc.start != "" {
				meter["CreatedAt"] = tc.start
			}
			if tc.end != "" {
				meter["ClosedAt"] = tc.end
			}
			raw, err := common.Marshal(map[string]any{"Reactor": meter, "Seconds": 1, "MaxSeconds": 1, "ProviderID": "original", "Status": "pending"})
			require.NoError(t, err)
			var journal worldJournal
			require.NoError(t, common.Unmarshal(raw, &journal))
			seconds, amount, ok := journal.billableUsage()
			require.Equal(t, tc.valid, ok)
			if tc.valid {
				assert.Equal(t, 16.003907275, seconds)
				require.NotNil(t, amount)
				assert.Equal(t, "1.6003907275", amount.String())
			} else {
				assert.Nil(t, amount)
			}
		})
	}
}
