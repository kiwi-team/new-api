package relay

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/pkg/reactorwire"
	"github.com/gen2brain/vpx/vp8"
	"github.com/gen2brain/vpx/vp9"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/opus"
	"github.com/pion/rtcp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

var reactorClientInfo = map[string]string{"sdk_type": "go", "sdk_version": "1.0.0"}

type reactorTrack struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Direction string `json:"direction"`
	MID       string `json:"mid,omitempty"`
}

func (r *reactorWorld) connect(ctx context.Context) (string, error) {
	sessionPath := "/sessions/" + r.coordinator.session
	var session struct {
		ID        string `json:"session_id"`
		State     string `json:"state"`
		Transport struct {
			Protocol string `json:"protocol"`
			Version  string `json:"version"`
		} `json:"selected_transport"`
		Capabilities *struct {
			Tracks []reactorTrack `json:"tracks"`
		} `json:"capabilities"`
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		status, err := r.coordinator.request(ctx, http.MethodGet, sessionPath, nil, &session, "")
		if err != nil {
			return reactorHTTPCode("session_poll", status), err
		}
		if session.ID != r.coordinator.session || session.State == "CLOSED" || session.State == "INACTIVE" {
			return "session_unavailable", errors.New("Reactor session unavailable")
		}
		if session.Capabilities != nil && session.Transport.Protocol != "" {
			break
		}
		select {
		case <-ctx.Done():
			return "session_ready_timeout", ctx.Err()
		case <-tick.C:
		}
	}
	if session.Transport.Protocol != "webrtc" || session.Transport.Version != "1.0" {
		return "unsupported_transport", errors.New("unsupported Reactor transport")
	}
	path := sessionPath + "/transport/webrtc"
	var ice struct {
		Servers []struct {
			URIs        []string `json:"uris"`
			Credentials struct {
				Username string
				Password string
			} `json:"credentials"`
		} `json:"ice_servers"`
	}
	status, err := r.coordinator.request(ctx, http.MethodGet, path+"/ice_servers", nil, &ice, "")
	if err != nil {
		return reactorHTTPCode("ice_servers", status), err
	}
	cfg := webrtc.Configuration{}
	for _, s := range ice.Servers {
		cfg.ICEServers = append(cfg.ICEServers, webrtc.ICEServer{URLs: s.URIs, Username: s.Credentials.Username, Credential: s.Credentials.Password})
	}
	var registered struct {
		ID *uint32 `json:"connection_id"`
	}
	status, err = r.coordinator.request(ctx, http.MethodPost, path+"/connections", struct{}{}, &registered, "")
	if err != nil || registered.ID == nil {
		return reactorHTTPCode("connection_register", status), errors.New("invalid Reactor connection")
	}
	path += "/connections/" + strconv.FormatUint(uint64(*registered.ID), 10)
	engine := &webrtc.MediaEngine{}
	// Advertise only codecs we can decode in Go to the public JPEG/PCM format.
	feedback := []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}}
	for _, codec := range []webrtc.RTPCodecParameters{
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: reactorVideoRate, RTCPFeedback: feedback}, PayloadType: 96},
		// Negotiate retransmission for each primary payload. Pion restores
		// the original sequence number before handing RTX to ReadRTP.
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: reactorVideoRate, SDPFmtpLine: "apt=96"}, PayloadType: 97},
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP9, ClockRate: reactorVideoRate, SDPFmtpLine: "profile-id=0", RTCPFeedback: feedback}, PayloadType: 98},
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: reactorVideoRate, SDPFmtpLine: "apt=98"}, PayloadType: 99},
	} {
		if err = engine.RegisterCodec(codec, webrtc.RTPCodecTypeVideo); err != nil {
			return "codec_setup_failed", err
		}
	}
	err = engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: reactorAudioRate, Channels: 2}, PayloadType: 111}, webrtc.RTPCodecTypeAudio)
	if err != nil {
		return "codec_setup_failed", err
	}
	registry := &interceptor.Registry{}
	if err = webrtc.RegisterDefaultInterceptorsWithOptions(engine, registry, webrtc.WithNackGeneratorOptions(
		nack.GeneratorSize(reactorReorderPackets), nack.GeneratorInterval(50*time.Millisecond), nack.GeneratorMaxNacksPerPacket(5),
	)); err != nil {
		return "webrtc_setup_failed", err
	}
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(engine), webrtc.WithInterceptorRegistry(registry)).NewPeerConnection(cfg)
	if err != nil {
		return "webrtc_setup_failed", err
	}
	r.peer = pc
	lost := func() { r.lostOnce.Do(func() { close(r.lost) }) }
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			lost()
		}
	})
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		r.mediaMu.Lock()
		if r.closingMedia {
			r.mediaMu.Unlock()
			return
		}
		r.mediaReaders.Add(1)
		r.mediaMu.Unlock()
		defer r.mediaReaders.Done()
		r.readMedia(pc, track)
	})
	var mapping []reactorTrack
	var receivers []*webrtc.RTPTransceiver
	haveVideo, haveAudio := false, false
	for _, t := range session.Capabilities.Tracks {
		if t.Direction != "recvonly" {
			continue
		}
		var kind webrtc.RTPCodecType
		switch {
		case t.Name == "main_video" && t.Kind == "video" && !haveVideo:
			kind = webrtc.RTPCodecTypeVideo
			haveVideo = true
		case t.Name == "main_audio" && t.Kind == "audio" && !haveAudio:
			kind = webrtc.RTPCodecTypeAudio
			haveAudio = true
		default:
			continue
		}
		trans, err := pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		if err != nil {
			return "track_setup_failed", err
		}
		receivers = append(receivers, trans)
		mapping = append(mapping, t)
	}
	if !haveVideo || !haveAudio {
		return "missing_media_tracks", errors.New("Genie media tracks missing")
	}
	r.data, err = pc.CreateDataChannel("data", nil)
	if err != nil {
		return "data_channel_failed", err
	}
	r.control, err = pc.CreateDataChannel("control", nil)
	if err != nil {
		return "control_channel_failed", err
	}
	opened := make(chan struct{}, 2)
	for _, dc := range []*webrtc.DataChannel{r.data, r.control} {
		dc.OnOpen(func() { opened <- struct{}{} })
		dc.OnClose(lost)
	}
	r.data.OnMessage(func(msg webrtc.DataChannelMessage) {
		var response reactorwire.DataResponse
		// A runtime can push its legacy idle snapshot before our first v1
		// notification selects protobuf. It cannot acknowledge a v1 request.
		if msg.IsString {
			return
		}
		if len(msg.Data) > 256<<10 || proto.Unmarshal(msg.Data, &response) != nil {
			lost()
			return
		}
		select {
		case r.responses <- &response:
		case <-r.ctx.Done():
		default:
			lost()
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return "sdp_offer_failed", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err = pc.SetLocalDescription(offer); err != nil {
		return "sdp_offer_failed", err
	}
	for i, tr := range receivers {
		mapping[i].MID = tr.Mid()
	}
	// Non-trickle ICE: the SDP contains every collected host/STUN/TURN candidate.
	select {
	case <-gathered:
	case <-ctx.Done():
		return "ice_gather_timeout", ctx.Err()
	}
	status, err = r.coordinator.request(ctx, http.MethodPost, path+"/sdp_params", map[string]any{"sdp_offer": pc.LocalDescription().SDP, "client_info": reactorClientInfo, "track_mapping": mapping}, nil, "")
	if err != nil {
		return reactorHTTPCode("sdp_offer", status), err
	}
	status, err = r.coordinator.request(ctx, http.MethodPost, path+"/ice_candidates", map[string]any{"candidates": []any{}, "is_final": true, "client_info": reactorClientInfo}, nil, "")
	if err != nil {
		return reactorHTTPCode("ice_candidates", status), err
	}
	var answer struct {
		SDP string `json:"sdp_answer"`
	}
	for {
		status, err = r.coordinator.request(ctx, http.MethodGet, path+"/sdp_params", nil, &answer, "")
		if err != nil {
			return reactorHTTPCode("sdp_answer", status), err
		}
		if status != http.StatusAccepted {
			break
		}
		select {
		case <-ctx.Done():
			return "sdp_answer_timeout", ctx.Err()
		case <-tick.C:
		}
	}
	if err = pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer.SDP}); err != nil {
		return "invalid_sdp_answer", err
	}
	for range 2 {
		select {
		case <-opened:
		case <-r.lost:
			return "webrtc_connection_failed", errors.New("WebRTC connection failed")
		case <-ctx.Done():
			return "webrtc_ready_timeout", ctx.Err()
		}
	}
	return "control_channel_failed", r.notify(&reactorwire.Control{Ping: &emptypb.Empty{}})
}

const (
	reactorVideoRate uint32 = 90_000
	reactorAudioRate uint32 = 48_000

	// Buffer up to ten seconds per session at 24 fps and 20 ms per PCM chunk.
	// The writer drains immediately, without waiting for the buffers to fill.
	reactorBufferSeconds int32 = 10
	reactorBufferBytes         = 64 << 20
	reactorVideoBuffer         = reactorBufferSeconds * 24
	reactorAudioBuffer         = reactorBufferSeconds * 50
)

type reactorMediaTrack struct {
	queued  atomic.Int32
	dropped atomic.Uint64

	// Protected by mediaMu. Each RTP track has its own random clock origin.
	sequence         uint32
	anchored         bool
	baseRTP, lastRTP uint32
	baseUS, lastUS   uint64
}

func (r *reactorWorld) setLive(live bool) {
	r.mediaMu.Lock()
	defer r.mediaMu.Unlock()
	if !live {
		r.liveSince = time.Time{}
		return
	}
	if r.liveSince.IsZero() {
		r.liveSince = time.Now()
		// Halo may stop advancing its RTP clocks during a pause. Keep the
		// world's origin and sequence numbers across a resume.
		r.video.anchored, r.audio.anchored = false, false
	}
}

func (t *reactorMediaTrack) timestamp(rtp, rate uint32, elapsedUS uint64) (uint64, bool) {
	// Subtract before widening to handle uint32 wrap. Convert the full offset
	// once per frame so fractional microseconds don't accumulate at 24 fps.
	ts := t.baseUS + uint64(rtp-t.baseRTP)*1_000_000/uint64(rate)
	if t.anchored {
		delta := int32(rtp - t.lastRTP)
		if delta <= 0 && delta >= -int32(rate) {
			return 0, false // Duplicate or late sample.
		}
		// Preserve genuine gaps, but re-anchor a restarted RTP clock instead
		// of producing a huge timestamp or moving backwards.
		if delta < 0 || (delta > 2*int32(rate) && ts > elapsedUS+2_000_000) {
			t.anchored = false
		}
	}
	if !t.anchored {
		ts = elapsedUS
		if t.sequence != 0 {
			ts = max(ts, t.lastUS+1)
		}
		t.baseRTP, t.baseUS, t.anchored = rtp, ts, true
	}
	t.lastRTP, t.lastUS = rtp, ts
	return ts, true
}

func (r *reactorWorld) releaseMedia(kind byte, size int) {
	if kind == 1 {
		r.video.queued.Add(-1)
	} else {
		r.audio.queued.Add(-1)
	}
	r.queuedBytes.Add(-int64(size))
}

func (r *reactorWorld) emitMedia(kind string, sample *media.Sample, data []byte) {
	r.mediaMu.Lock()
	defer r.mediaMu.Unlock()
	if r.liveSince.IsZero() || sample.Timestamp.Before(r.liveSince) {
		return
	}
	if sample.Timestamp.Before(r.firstVideo) {
		return
	}
	track, rate, limit := &r.video, reactorVideoRate, reactorVideoBuffer
	if kind == "audio" {
		if r.firstVideo.IsZero() {
			return
		}
		track, rate, limit = &r.audio, reactorAudioRate, reactorAudioBuffer
	}
	var elapsedUS uint64
	if !r.firstVideo.IsZero() {
		elapsedUS = uint64(sample.Timestamp.Sub(r.firstVideo).Microseconds())
	}
	ts, ok := track.timestamp(sample.PacketTimestamp, rate, elapsedUS)
	if !ok {
		return
	}
	// Compare assembly time against the RTP clock before decoding and WS
	// delivery. These measurements are relative to the first live picture.
	if kind == "video" && elapsedUS > ts {
		lag := int64((elapsedUS - ts) / 1000)
		if lag > r.videoAssemblyLagMS.Load() {
			r.videoAssemblyLagMS.Store(lag)
		}
	}
	if drain := r.drain.Load(); drain != nil && ts >= drain.limitUS {
		if kind == "video" {
			select {
			case drain.caughtUp <- struct{}{}:
			default:
			}
		}
		return
	}
	e := worldProviderEvent{Type: kind, Data: data, mediaTimeUS: ts, mediaSequence: track.sequence}
	size := int64(len(data))
	buffered := r.queuedBytes.Add(size)
	if track.queued.Add(1) <= limit && buffered <= reactorBufferBytes {
		select {
		case r.events <- e:
			if r.firstVideo.IsZero() {
				r.firstVideo = sample.Timestamp
			}
			track.sequence++
			return
		default:
		}
	}
	track.queued.Add(-1)
	r.queuedBytes.Add(-size)
	track.dropped.Add(1)
	// Start each track at zero, then expose overflows as sequence gaps.
	if track.sequence == 0 {
		track.anchored = false
	} else {
		track.sequence++
	}
}

func (r *reactorWorld) readMedia(pc *webrtc.PeerConnection, t *webrtc.TrackRemote) {
	var queue reactorRTPQueue
	var frame reactorVideoFrame
	var video chan reactorPicture
	var decoder opus.Decoder
	var pcm []int16
	codec := t.Codec().MimeType
	switch codec {
	case webrtc.MimeTypeOpus:
		queue.delay = 250 * time.Millisecond
		decoder = opus.NewDecoder()
		pcm = make([]int16, 5760)
	case webrtc.MimeTypeVP8:
		frame.dep = &codecs.VP8Packet{}
	case webrtc.MimeTypeVP9:
		frame.dep = &codecs.VP9Packet{}
	default:
		return
	}
	if frame.dep != nil {
		// Drain RTP while decoding prediction references in order. Join the
		// decoder before publishing the terminal event on a duration stop.
		video = make(chan reactorPicture, 8)
		decoded := make(chan struct{})
		go func() {
			defer close(decoded)
			r.decodeVideo(pc, t.SSRC(), codec, video)
		}()
		defer func() {
			close(video)
			<-decoded
		}()
	}
	var deadline time.Time
	for {
		packet, attrs, readErr := t.ReadRTP()
		now := time.Now()
		netErr, isNetErr := errors.AsType[net.Error](readErr)
		timedOut := isNetErr && netErr.Timeout()
		if readErr == nil {
			if video != nil && attrs.Get(webrtc.AttributeRtxSequenceNumber) != nil {
				r.videoRTX.Add(1)
			}
			queue.push(packet)
		}
		for {
			p, lost := queue.pop(now, readErr != nil && !timedOut)
			if p == nil {
				break
			}
			if video != nil {
				if lost != 0 {
					r.videoRTPDrops.Add(uint64(lost))
					r.requestKeyframe(pc, t.SSRC())
				}
				if len(p.Payload) == 0 && p.Padding {
					r.videoRTPPadding.Add(1)
				}
				before := frame.damaged
				sample := frame.appendPacket(p, lost)
				if n := frame.damaged - before; n != 0 {
					r.videoDamaged.Add(n)
					if frame.needsKeyframe {
						r.requestKeyframe(pc, t.SSRC())
					}
				}
				if sample == nil {
					continue
				}
				sample.Timestamp = now
				select {
				case video <- reactorPicture{sample: sample, brokenReference: frame.needsKeyframe}:
					frame.needsKeyframe = false
				case <-r.ctx.Done():
					return
				case <-r.done:
					return
				}
				continue
			}
			// An Opus RTP payload is already a complete audio packet.
			if len(p.Payload) == 0 {
				continue
			}
			n, err := decoder.DecodeToInt16(p.Payload, pcm)
			if err != nil {
				continue
			}
			out := make([]byte, n*2)
			for i, v := range pcm[:n] {
				binary.LittleEndian.PutUint16(out[2*i:], uint16(v))
			}
			r.emitMedia("audio", &media.Sample{Timestamp: now, PacketTimestamp: p.Timestamp}, out)
		}
		if readErr != nil && !timedOut {
			return
		}
		// Wake a blocked read only when a missing packet needs a deadline.
		var next time.Time
		if !queue.waiting.IsZero() {
			next = queue.waiting.Add(queue.delay)
		}
		if next != deadline {
			if err := t.SetReadDeadline(next); err != nil {
				return
			}
			deadline = next
		}
	}
}

func (r *reactorWorld) requestKeyframe(pc *webrtc.PeerConnection, ssrc webrtc.SSRC) {
	now := time.Now().UnixMilli()
	last := r.lastPLI.Load()
	if now-last < 500 || !r.lastPLI.CompareAndSwap(last, now) {
		return
	}
	if pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(ssrc)}}) == nil {
		r.videoPLI.Add(1)
	}
}

func (r *reactorWorld) decodeVideo(pc *webrtc.PeerConnection, ssrc webrtc.SSRC, codec string, frames <-chan reactorPicture) {
	v8 := vp8.Decoder{FrameSizeLimit: 1280 * 720}
	v9 := vp9.Decoder{FrameSizeLimit: 1280 * 720}
	defer v9.Flush()
	var damagedAt time.Time
	for picture := range frames {
		sample := picture.sample
		if r.ctx.Err() != nil {
			return
		}
		// Loss markers travel with the next complete picture so a decoder
		// backlog never causes earlier good pictures to be thrown away.
		if picture.brokenReference && damagedAt.IsZero() {
			damagedAt = sample.Timestamp
		}
		recovering := !damagedAt.IsZero()
		if recovering {
			if !reactorKeyframe(codec, sample.Data) {
				r.videoSkipped.Add(1)
				r.requestKeyframe(pc, ssrc)
				continue
			}
			// Reset only at the independently decodable picture. A malformed
			// keyframe must not reopen the gate for dependent frames.
			v8 = vp8.Decoder{FrameSizeLimit: 1280 * 720}
			v9.Flush()
		}
		var err error
		switch codec {
		case webrtc.MimeTypeVP8:
			p, e := v8.DecodeFrame(sample.Data)
			err = e
			if e == nil && p != nil {
				r.videoFrame(sample, p.Width, p.Height, p.YStride, p.UVStride, p.Y, p.U, p.V)
			}
		case webrtc.MimeTypeVP9:
			err = v9.Send(sample.Data)
			for err == nil {
				p, e := v9.Receive()
				if e != nil || p == nil {
					err = e
					break
				}
				if p.Layout == 420 && p.BitDepth == 8 {
					r.videoFrame(sample, p.Width, p.Height, p.Stride[0], p.Stride[1], p.Data[0], p.Data[1], p.Data[2])
				}
				p.Release()
			}
		}
		if err != nil {
			r.videoErrors.Add(1)
			if damagedAt.IsZero() {
				damagedAt = sample.Timestamp
			}
			r.requestKeyframe(pc, ssrc)
		} else if recovering {
			r.videoRecovered.Add(1)
			elapsed := sample.Timestamp.Sub(damagedAt).Milliseconds()
			if elapsed > r.recoveryPeakMS.Load() {
				r.recoveryPeakMS.Store(elapsed)
			}
			damagedAt = time.Time{}
		}
	}
}

func (r *reactorWorld) videoFrame(sample *media.Sample, w, h, yStride, uvStride int, y, u, v []byte) {
	width, height := worldVideoSize(r.coordinator.model)
	r.mediaMu.Lock()
	live := !r.liveSince.IsZero() && !sample.Timestamp.Before(r.liveSince)
	r.mediaMu.Unlock()
	if w != width || h != height || !live {
		return
	}
	img := &image.YCbCr{Y: y, Cb: u, Cr: v, YStride: yStride, CStride: uvStride, SubsampleRatio: image.YCbCrSubsampleRatio420, Rect: image.Rect(0, 0, w, h)}
	var buf bytes.Buffer
	if jpeg.Encode(&buf, img, &jpeg.Options{Quality: 82}) == nil {
		r.emitMedia("video", sample, buf.Bytes())
	}
}
