package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/pkg/reactorwire"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/pion/webrtc/v4"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
)

type reactorWorld struct {
	coordinator        reactorCoordinator
	ctx                context.Context
	cancel             context.CancelFunc
	ack                chan struct{}
	allowCreate        chan struct{}
	stop               chan struct{}
	stopOnce           sync.Once
	commands           chan dto.WorldCommand
	responses          chan *reactorwire.DataResponse
	events             chan worldProviderEvent
	done               chan struct{}
	lost               chan struct{}
	lostOnce           sync.Once
	mediaMu            sync.Mutex
	mediaReaders       sync.WaitGroup
	closingMedia       bool
	drain              atomic.Pointer[reactorMediaDrain]
	pendingEnd         *worldProviderEvent // owned by the signaling goroutine
	liveSince          time.Time
	firstVideo         time.Time
	video, audio       reactorMediaTrack
	queuedBytes        atomic.Int64
	videoRTPDrops      atomic.Uint64
	videoRTX           atomic.Uint64
	videoRTPPadding    atomic.Uint64
	videoAssemblyLagMS atomic.Int64
	lastPLI            atomic.Int64
	videoErrors        atomic.Uint64
	videoDamaged       atomic.Uint64
	videoSkipped       atomic.Uint64
	videoRecovered     atomic.Uint64
	videoPLI           atomic.Uint64
	recoveryPeakMS     atomic.Int64
	peer               *webrtc.PeerConnection
	data, control      *webrtc.DataChannel
	nextID             int
}

// A duration stop can race with the final packets of a frame. Delay the
// client notification until the decoder has drained, without delaying DELETE.
type reactorMediaDrain struct {
	limitUS  uint64
	deadline time.Time
	caughtUp chan struct{}
}

func (r *reactorWorld) end(e worldProviderEvent) {
	if !e.Failed && r.drain.Load() != nil {
		r.pendingEnd = &e
		return
	}
	r.setLive(false)
	r.emit(e)
}

func (r *reactorWorld) deleteSession() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, _ = r.coordinator.request(ctx, http.MethodDelete, "/sessions/"+r.coordinator.session, nil, nil, "")
}

func (r *reactorWorld) closeTransport(terminate bool) {
	if terminate && r.pendingEnd != nil {
		// Release the GPU immediately. Receive remaining packets in parallel
		// with DELETE, bounded from the original stop, then join the decoder.
		released := make(chan struct{})
		go func() {
			defer close(released)
			r.deleteSession()
		}()
		drain := r.drain.Load()
		select {
		case <-drain.caughtUp:
		case <-r.lost:
		case <-r.ctx.Done():
		case <-time.After(time.Until(drain.deadline)):
		}
		r.mediaMu.Lock()
		r.closingMedia = true
		r.mediaMu.Unlock()
		_ = r.peer.Close()
		r.mediaReaders.Wait()
		r.setLive(false)
		r.emit(*r.pendingEnd)
		<-released
		return
	}
	r.setLive(false)
	if r.peer != nil {
		_ = r.peer.Close()
	}
	if terminate {
		r.deleteSession()
	}
}

func newReactorWorld(parent context.Context, info *relaycommon.RelayInfo) (*reactorWorld, error) {
	base, err := worldBaseURL(info.ChannelBaseUrl)
	if err != nil {
		return nil, err
	}
	settings := info.ChannelSetting
	settings.Proxy = "" // This coordinator uses the direct transport.
	client, err := service.GetChannelHTTPClient(info.GetChannelID(), settings)
	if err != nil {
		return nil, err
	}
	httpClient := *client
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithCancel(context.WithValue(parent, common.RequestIdKey, info.RequestId))
	return &reactorWorld{
		coordinator: reactorCoordinator{model: info.UpstreamModelName, base: strings.TrimRight(base.String(), "/"), http: &httpClient},
		ctx:         ctx,
		cancel:      cancel,
		ack:         make(chan struct{}),
		allowCreate: make(chan struct{}),
		stop:        make(chan struct{}),
		commands:    make(chan dto.WorldCommand, 16),
		responses:   make(chan *reactorwire.DataResponse, 64),
		// Keep capacity for control and terminal events when both tracks are full.
		events: make(chan worldProviderEvent, reactorVideoBuffer+reactorAudioBuffer+8),
		done:   make(chan struct{}),
		lost:   make(chan struct{}),
	}, nil
}

func (r *reactorWorld) emit(e worldProviderEvent) {
	select {
	case r.events <- e:
	case <-r.ctx.Done():
	}
}

func (r *reactorWorld) receive() (worldProviderEvent, error) {
	var e worldProviderEvent
	select {
	case e = <-r.events:
	case <-r.done:
		select {
		case e = <-r.events:
		default:
			return worldProviderEvent{}, errors.New("Reactor session closed")
		}
	case <-r.ctx.Done():
		return worldProviderEvent{}, r.ctx.Err()
	}
	return e, nil
}

func (r *reactorWorld) sendControl(cmd dto.WorldCommand) error {
	if cmd.Type == "world.stop" {
		r.stopOnce.Do(func() { close(r.stop) })
		return nil
	}
	select {
	case r.commands <- cmd:
		return nil
	case <-r.done:
		return errors.New("Reactor session closed")
	default:
		return errors.New("Reactor command queue full")
	}
}

func (r *reactorWorld) command(name string, args map[string]any, uploads map[string]*reactorwire.FileRef) (string, error) {
	body, err := structpb.NewStruct(args)
	if err != nil {
		return "", err
	}
	command := &reactorwire.Command{Type: name, Data: body, Uploads: uploads}
	r.nextID++
	id := "data_" + strconv.Itoa(r.nextID)
	b, err := proto.Marshal(&reactorwire.DataRequest{RequestId: id, Kind: reactorwire.Kind_REQUEST, Command: command})
	if err == nil {
		err = r.data.Send(b)
	}
	return id, err
}

func (r *reactorWorld) notify(msg *reactorwire.Control) error {
	msg.Kind = reactorwire.Kind_NOTIFICATION
	data, err := proto.Marshal(msg)
	if err != nil {
		return err
	}
	return r.control.Send(data)
}

func reactorHTTPCode(stage string, status int) string {
	if status >= 400 && status <= 599 {
		return fmt.Sprintf("%s_http_%d", stage, status)
	}
	return stage + "_failed"
}

// This goroutine owns signaling, model commands and their correlation. The gateway must
// persist the provider session before generation can start. Recovery binds only that ID.
func (r *reactorWorld) run(key, existing string, world *dto.WorldCreate) {
	defer close(r.done)
	startup, cancel := context.WithCancel(r.ctx)
	defer cancel()
	go func() {
		select {
		case <-r.stop:
			cancel()
		case <-startup.Done():
		}
	}()
	seconds := 60
	if world != nil && world.MaxDurationSeconds != nil {
		seconds = *world.MaxDurationSeconds
	}
	var refs []*reactorwire.FileRef
	if existing == "" && world.ReferenceImage != nil {
		var detail string
		refs, detail = r.coordinator.preupload(startup, key, world)
		if detail != "" {
			r.emit(worldProviderEvent{Type: "rejected", ErrorCode: "image_upload_failed", ErrorDetail: detail})
			return
		}
	}
	setup, finishSetup := context.WithTimeout(startup, 26*time.Second)
	defer finishSetup()
	at := time.Now()
	status, err := r.coordinator.authorize(setup, key, existing, seconds)
	logger.LogInfo(r.ctx, common.LogText("Reactor token status=%d elapsed_ms=%d", status, time.Since(at).Milliseconds()))
	if err != nil {
		event := worldProviderEvent{Type: "rejected", ErrorCode: reactorHTTPCode("token", status)}
		if denial, ok := errors.AsType[reactorTokenDenial](err); ok {
			event.ErrorDetail = string(denial)
		}
		r.emit(event)
		return
	}
	recovering := existing != ""
	if recovering {
		if !validReactorID(existing) {
			return
		}
		r.coordinator.session = existing
	} else {
		var session struct {
			ID string `json:"session_id"`
		}
		body := map[string]any{
			"model": map[string]string{"name": r.coordinator.model}, "client_info": reactorClientInfo,
			"supported_transports": []map[string]string{{"protocol": "webrtc", "version": "1.0"}},
		}
		if len(refs) > 0 {
			ids := make([]string, len(refs))
			for i, ref := range refs {
				ids[i] = ref.UploadId
			}
			encoded, err := common.Marshal(ids)
			if err != nil {
				r.emit(worldProviderEvent{Type: "rejected", ErrorCode: "image_upload_failed"})
				return
			}
			body["extra_configs"] = map[string]string{"file_ids": string(encoded)}
			// Leave durable proof that no session could exist until the journal
			// has crossed the create boundary. Never retry POST /sessions.
			r.emit(worldProviderEvent{Type: "creating"})
			select {
			case <-r.allowCreate:
			case <-setup.Done():
				r.emit(worldProviderEvent{Type: "rejected", ErrorCode: "start_cancelled"})
				return
			}
		}
		if setup.Err() != nil {
			r.emit(worldProviderEvent{Type: "rejected", ErrorCode: "start_cancelled"})
			return
		}
		at = time.Now()
		status, err = r.coordinator.request(setup, http.MethodPost, "/sessions", body, &session, "")
		logger.LogInfo(r.ctx, common.LogText("Reactor session create status=%d elapsed_ms=%d", status, time.Since(at).Milliseconds()))
		if err != nil || !validReactorID(session.ID) {
			kind := "uncertain"
			if status >= 400 && status < 500 && status != http.StatusRequestTimeout {
				kind = "rejected"
			}
			r.emit(worldProviderEvent{Type: kind, Failed: true, ErrorCode: reactorHTTPCode("session_create", status)})
			return
		}
		r.coordinator.session = session.ID
	}
	// Terminate every owned GPU session, even when the model channel was lost.
	// Older recovery journals still need the terminal model snapshot.
	terminateSession := !recovering
	defer func() { r.closeTransport(terminateSession) }()
	if !recovering {
		r.emit(worldProviderEvent{Type: "bound", ID: r.coordinator.session})
		select {
		case <-r.ack:
		case <-r.stop:
			r.emit(worldProviderEvent{Type: "rejected", ErrorCode: "start_cancelled"})
			return
		case <-setup.Done():
			return
		}
	}
	at = time.Now()
	code, err := r.connect(setup)
	logger.LogInfo(r.ctx, common.LogText("Reactor WebRTC ready=%t elapsed_ms=%d", err == nil, time.Since(at).Milliseconds()))
	if err != nil {
		if !recovering {
			r.emit(worldProviderEvent{Type: "rejected", ErrorCode: code})
		}
		return
	}
	var startID, stateID string
	if recovering {
		stateID, err = r.command("get_state", nil, nil)
	} else {
		r.emit(worldProviderEvent{Type: "ready", ReadyAt: time.Now().UTC()})
		// Reactor starts outbound tracks paused, even after SDP negotiation.
		// Resume both on the control channel before asking the model to generate.
		for _, name := range []string{"main_video", "main_audio"} {
			if err := r.notify(&reactorwire.Control{ResumeTrack: &reactorwire.ResumeTrack{Name: name}}); err != nil {
				r.emit(worldProviderEvent{Type: "rejected", ErrorCode: "track_resume_failed"})
				return
			}
		}
		if r.coordinator.model == constant.ReactorHaloModel {
			r.runHalo(setup, world, refs)
			return
		}
		var uploads map[string]*reactorwire.FileRef
		if len(refs) > 0 {
			uploads = map[string]*reactorwire.FileRef{"reference_image": refs[0]}
		}
		select {
		case <-r.stop:
			r.emit(worldProviderEvent{Type: "rejected", ErrorCode: "start_cancelled"})
			return
		default:
		}
		prompt := ""
		if world.Prompt != nil {
			prompt = *world.Prompt
		}
		startID, err = r.command("start_world", map[string]any{"prompt": prompt}, uploads)
	}
	if err != nil {
		return
	}
	cancel()
	beat := time.NewTicker(3 * time.Second)
	defer beat.Stop()
	stop := r.stop
	commands := r.commands
	var endID string
	var endTimeout <-chan time.Time
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.lost:
			return
		case <-beat.C:
			if r.notify(&reactorwire.Control{Ping: &emptypb.Empty{}}) != nil {
				return
			}
		case <-endTimeout:
			return
		case <-stop:
			stop = nil
			commands = nil
			endTimeout = time.After(6 * time.Second)
			endID, err = r.command("end_world", nil, nil)
			if err != nil {
				return
			}
		case cmd := <-commands:
			if cmd.Type == "world.instruct" {
				_, err = r.command("instruct", map[string]any{"text": *cmd.Text}, nil)
			} else {
				keys := make([]any, len(cmd.Keys))
				for i, k := range cmd.Keys {
					keys[i] = k
				}
				_, err = r.command("set_keys", map[string]any{"keys": keys}, nil)
			}
			if err != nil {
				return
			}
		case reply := <-r.responses:
			if reply.Error != nil {
				if reply.RequestId == startID && startID != "" && reply.Kind == reactorwire.Kind_RESPONSE {
					switch reply.Error.Code {
					case "invalid_image", "busy", "invalid_command", "invalid_input":
						r.emit(worldProviderEvent{Type: "rejected", ErrorCode: reply.Error.Code})
						return
					}
				}
				if reply.RequestId != "" && (reply.RequestId == endID || reply.RequestId == stateID) {
					return
				}
				// A rejected control or an ambiguous start can leave a live world.
				// Ask it to stop once and await its authoritative terminal snapshot.
				r.stopOnce.Do(func() { close(r.stop) })
				continue
			}
			if reply.GetMessage().GetType() != "session_state" {
				continue
			}
			state := reply.Message.Data.AsMap()
			phase, _ := state["phase"].(string)
			elapsed, hasSeconds := state["elapsed_seconds"].(float64)
			idle := recovering && reply.RequestId == stateID && phase == "idle" && hasSeconds && elapsed == 0
			if idle || phase == "ended" || phase == "failed" {
				reason, _ := state["end_reason"].(string)
				event := worldProviderEvent{Type: "ended", Reason: reason, Failed: phase == "failed"}
				if hasSeconds {
					event.Seconds = &elapsed
				}
				event.Usage = map[string]any{"elapsed_seconds": event.Seconds, "end_reason": reason}
				if failure, ok := state["last_error"].(map[string]any); ok {
					switch code, _ := failure["code"].(string); code {
					case "upstream_capacity", "upstream_unavailable", "upstream_rejected", "upstream_interrupted",
						"upstream_auth", "upstream_protocol", "content_policy", "no_stream", "media_stalled", "platform_failed":
						event.ErrorCode = code
					}
				}
				if recovering {
					terminateSession = hasSeconds && elapsed >= 0 && elapsed <= 130
				}
				r.end(event)
				return
			}
			if r.drain.Load() == nil {
				r.setLive(phase == "live" && !recovering)
			}
			if recovering && reply.RequestId == stateID && (phase == "live" || phase == "starting") {
				r.stopOnce.Do(func() { close(r.stop) })
			}
		}
	}
}
