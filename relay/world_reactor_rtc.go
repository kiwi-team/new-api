package relay

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/pkg/reactorwire"
	"github.com/gen2brain/vpx/vp8"
	"github.com/gen2brain/vpx/vp9"
	"github.com/pion/interceptor"
	"github.com/pion/opus"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/samplebuilder"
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
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000, RTCPFeedback: feedback}, PayloadType: 96},
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP9, ClockRate: 90000, SDPFmtpLine: "profile-id=0", RTCPFeedback: feedback}, PayloadType: 98},
	} {
		if err = engine.RegisterCodec(codec, webrtc.RTPCodecTypeVideo); err != nil {
			return "codec_setup_failed", err
		}
	}
	err = engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, PayloadType: 111}, webrtc.RTPCodecTypeAudio)
	if err != nil {
		return "codec_setup_failed", err
	}
	registry := &interceptor.Registry{}
	if err = webrtc.RegisterDefaultInterceptors(engine, registry); err != nil {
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
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { r.readMedia(pc, track) })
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

func (r *reactorWorld) emitMedia(kind string, data []byte) {
	if !r.live.Load() {
		return
	}
	select {
	case r.events <- worldProviderEvent{Type: kind, Data: data}:
	default:
	}
}

func (r *reactorWorld) readMedia(pc *webrtc.PeerConnection, t *webrtc.TrackRemote) {
	var dep rtp.Depacketizer
	switch t.Codec().MimeType {
	case webrtc.MimeTypeOpus:
		dep = &codecs.OpusPacket{}
	case webrtc.MimeTypeVP8:
		dep = &codecs.VP8Packet{}
	case webrtc.MimeTypeVP9:
		dep = &codecs.VP9Packet{}
	default:
		return
	}
	builder := samplebuilder.New(512, dep, t.Codec().ClockRate, samplebuilder.WithMaxTimeDelay(250*time.Millisecond))
	decoder := opus.NewDecoder()
	pcm := make([]int16, 5760)
	v8 := vp8.Decoder{FrameSizeLimit: 1280 * 720}
	v9 := vp9.Decoder{FrameSizeLimit: 1280 * 720}
	defer v9.Flush()
	var lastPLI time.Time
	for {
		packet, _, err := t.ReadRTP()
		if err != nil {
			return
		}
		builder.Push(packet)
		for sample := builder.Pop(); sample != nil; sample = builder.Pop() {
			switch t.Codec().MimeType {
			case webrtc.MimeTypeOpus:
				n, e := decoder.DecodeToInt16(sample.Data, pcm)
				if e != nil || !r.live.Load() {
					continue
				}
				out := make([]byte, n*2)
				for i, v := range pcm[:n] {
					binary.LittleEndian.PutUint16(out[2*i:], uint16(v))
				}
				r.emitMedia("audio", out)
			case webrtc.MimeTypeVP8:
				p, e := v8.DecodeFrame(sample.Data)
				err = e
				if e == nil && p != nil {
					r.videoFrame(p.Width, p.Height, p.YStride, p.UVStride, p.Y, p.U, p.V)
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
						r.videoFrame(p.Width, p.Height, p.Stride[0], p.Stride[1], p.Data[0], p.Data[1], p.Data[2])
					}
					p.Release()
				}
			}
			if t.Kind() == webrtc.RTPCodecTypeVideo && (err != nil || sample.PrevDroppedPackets > 0) && time.Since(lastPLI) > time.Second {
				_ = pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(t.SSRC())}})
				lastPLI = time.Now()
			}
		}
	}
}

func (r *reactorWorld) videoFrame(w, h, yStride, uvStride int, y, u, v []byte) {
	width, height := worldVideoSize(r.coordinator.model)
	if w != width || h != height || !r.live.Load() {
		return
	}
	img := &image.YCbCr{Y: y, Cb: u, Cr: v, YStride: yStride, CStride: uvStride, SubsampleRatio: image.YCbCrSubsampleRatio420, Rect: image.Rect(0, 0, w, h)}
	var buf bytes.Buffer
	if jpeg.Encode(&buf, img, &jpeg.Options{Quality: 82}) == nil {
		r.emitMedia("video", buf.Bytes())
	}
}
