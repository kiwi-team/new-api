package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/wsmanager"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"
)

const WorldMessageLimit = 3 << 20

func ValidateWorld(w *dto.WorldCreate) error {
	return validateWorld(w, false)
}

func validateWorld(w *dto.WorldCreate, halo bool) error {
	if halo && (w == nil || w.ReferenceImage == nil || w.Prompt == nil) {
		return errors.New(i18n.MsgHaloInputs)
	}
	if w == nil {
		return errors.New(i18n.MsgWorldPrompt)
	}
	if w.MaxDurationSeconds != nil && (*w.MaxDurationSeconds < 1 || *w.MaxDurationSeconds > min(120, relaycommon.MaxTaskDurationSeconds)) {
		return errors.New(i18n.MsgWorldDuration)
	}
	if halo {
		if len(w.CharacterImages) > 5 || w.Seed != nil && (*w.Seed < -1 || *w.Seed > math.MaxInt32) {
			return errors.New(i18n.MsgHaloSettings)
		}
	} else {
		if w.Seed != nil || w.CharacterImages != nil {
			return errors.New(i18n.MsgWorldControl)
		}
		prompt := ""
		if w.Prompt != nil {
			prompt = *w.Prompt
		}
		if strings.TrimSpace(prompt) == "" && w.ReferenceImage == nil || utf8.RuneCountInString(prompt) > 2000 {
			return errors.New(i18n.MsgWorldPrompt)
		}
	}
	if w.ReferenceImage == nil {
		return nil
	}
	total := len(w.ReferenceImage.Data)
	for _, img := range w.CharacterImages {
		total += len(img.Data)
	}
	if total > 2<<20 {
		if halo {
			return errors.New(i18n.MsgHaloImageBudget)
		}
		return errors.New(i18n.MsgWorldImageType)
	}
	images := append([]dto.WorldImage{*w.ReferenceImage}, w.CharacterImages...)
	for i, img := range images {
		if len(img.Data) == 0 || img.MimeType != "image/jpeg" && img.MimeType != "image/png" {
			return errors.New(i18n.MsgWorldImageType)
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(img.Data))
		if err != nil || img.MimeType != "image/"+format || cfg.Width <= 0 || cfg.Height <= 0 {
			return errors.New(i18n.MsgWorldImageInvalid)
		}
		if halo {
			long, short := max(cfg.Width, cfg.Height), min(cfg.Width, cfg.Height)
			if long > 4096 || long*short > 4096*2304 || i > 0 && long > 2*short {
				return errors.New(i18n.MsgHaloImageSize)
			}
		} else if cfg.Width > 4096 || cfg.Height > 2304 || cfg.Width*9 != cfg.Height*16 {
			return errors.New(i18n.MsgWorldImageSize)
		}
		if _, _, err = image.Decode(bytes.NewReader(img.Data)); err != nil {
			return errors.New(i18n.MsgWorldImageInvalid)
		}
	}
	return nil
}

func worldVideoSize(model string) (int, int) {
	if model == constant.ReactorHaloModel {
		return 832, 480
	}
	return 1280, 720
}

func worldAPIError(c *gin.Context, status int, msg string) *types.NewAPIError {
	return types.NewErrorWithStatusCode(errors.New(i18n.T(c, msg)), types.ErrorCodeInvalidRequest, status, types.ErrOptionWithSkipRetry())
}

type worldJournal struct {
	WorldID               string
	RequestID             string
	Model                 string
	UpstreamModel         string `json:",omitempty"`
	ProviderID            string
	CredentialFingerprint string
	Status                string
	DeliveryUntil         int64 `json:",omitempty"`
	UserID                int
	TokenID               int
	ChannelID             int
	KeyIndex              int
	ProjectID             int
	PlanID                int
	MaxSeconds            int
	ReservedQuota         int
	SubscriptionID        int
	TokenName             string
	UID                   string
	Scenario              string
	ProjectName           string
	Group                 string
	Funding               string
	Started               time.Time
	Snapshot              *billingexpr.BillingSnapshot
	Reactor               *reactorSessionMeter `json:",omitempty"`
	Seconds               *float64
	ProviderUsage         any
	CreationRejected      bool
	Media                 worldMediaStats
}

type worldMediaStats struct {
	PeakWriteMS        int64  `json:"ws_peak_write_ms"`
	WriteError         string `json:"ws_write_error,omitempty"`
	VideoFrames        uint32 `json:"video_frames"`
	AudioChunks        uint32 `json:"audio_chunks"`
	MediaBytes         int64  `json:"media_bytes"`
	SpooledBytes       int64  `json:"spooled_bytes,omitempty"`
	DroppedVideo       uint64 `json:"gateway_dropped_video"`
	DroppedAudio       uint64 `json:"gateway_dropped_audio"`
	VideoRTX           uint64 `json:"video_rtx_received_packets"`
	VideoRTPDrops      uint64 `json:"video_rtp_dropped_packets"`
	VideoRTPPadding    uint64 `json:"video_rtp_padding_packets"`
	VideoAssemblyLagMS int64  `json:"video_assembly_peak_lag_ms"`
	VideoDamaged       uint64 `json:"video_incomplete_frames"`
	VideoSkipped       uint64 `json:"video_skipped_until_keyframe"`
	VideoRecovered     uint64 `json:"video_keyframe_recoveries"`
	VideoPLI           uint64 `json:"video_pli_requests"`
	RecoveryPeakMS     int64  `json:"video_recovery_peak_ms"`
	VideoErrors        uint64 `json:"video_decode_errors"`
	VideoPeakLagMS     int64  `json:"video_peak_lag_ms"`
	VideoTailFrames    uint32 `json:"video_tail_frames"`
	ControlMessages    uint32 `json:"control_messages"`
	FirstFrameMS       int64  `json:"first_frame_ms"`
	StreamMS           int64  `json:"stream_ms"`
	StopLatencyMS      int64  `json:"stop_latency_ms"`
	EndReason          string `json:"end_reason"`
}

func worldAccountFingerprint(info *relaycommon.RelayInfo) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", info.ChannelType, info.ChannelBaseUrl, info.ApiKey))))
}

func (j *worldJournal) path() string {
	return filepath.Join(common.GetEnvOrDefaultString("WORLD_JOURNAL_DIR", "world-journal"), j.WorldID+".json")
}
func (j *worldJournal) save() error {
	path := j.path()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := common.Marshal(j)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".world-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func RunWorld(c *gin.Context, client *websocket.Conn, create dto.WorldCommand, input <-chan dto.WorldCommand, transport string) *types.NewAPIError {
	ctx, cancelAdmission := context.WithCancel(c.Request.Context())
	defer cancelAdmission()
	info := relaycommon.GenRelayInfoWs(c, client)
	info.RelayFormat = types.RelayFormatWorld
	info.IsStream = true
	info.ClientIsStream = true
	info.ForcePreConsume = true
	info.InitChannelMeta(c)
	if info.ChannelBaseUrl == "" {
		info.ChannelBaseUrl = constant.GetChannelBaseURL(info.ChannelType)
	}
	unregister := wsmanager.Register(info.ChannelId, "world", func(string) { cancelAdmission() })
	defer unregister()
	if err := helper.ModelMappedHelper(c, info, nil); err != nil {
		return worldAPIError(c, 400, i18n.MsgWorldMapping)
	}
	limit := 120
	switch info.ChannelType {
	case constant.ChannelTypeReactor:
		limit = min(120, max(1, common.GetEnvOrDefault("REACTOR_WORLD_MAX_SECONDS", 120)))
		if info.ChannelSetting.Proxy != "" {
			return worldAPIError(c, 400, i18n.MsgWorldDirectWebrtc)
		}
		switch info.UpstreamModelName {
		case constant.ReactorGenieModel, "genie-4":
			info.UpstreamModelName = constant.ReactorGenieModel
		case constant.ReactorHaloModel, constant.ABotWorldHaloModel:
			info.UpstreamModelName = constant.ReactorHaloModel
		default:
			return worldAPIError(c, 400, i18n.MsgWorldReactorModel)
		}
	case constant.ChannelTypeGemini:
		if info.UpstreamModelName != "genie-4" {
			return worldAPIError(c, 400, i18n.MsgWorldGoogleModel)
		}
	default:
		return worldAPIError(c, 400, i18n.MsgWorldChannel)
	}
	halo := info.UpstreamModelName == constant.ReactorHaloModel
	if err := validateWorld(create.World, halo); err != nil {
		return worldAPIError(c, 400, err.Error())
	}
	world := *create.World
	if v := info.ChannelSetting.WorldMaxSeconds; v != nil {
		if *v < 1 || *v > 120 {
			return worldAPIError(c, 400, i18n.MsgWorldChannelDuration)
		}
		limit = *v
	}
	seconds := min(60, limit)
	if world.MaxDurationSeconds != nil {
		seconds = *world.MaxDurationSeconds
	}
	if seconds < 1 || seconds > limit {
		return worldAPIError(c, 400, i18n.MsgWorldDurationLimit)
	}
	world.MaxDurationSeconds = &seconds
	info.WorldMaxSeconds = seconds
	id := "world_" + info.RequestId
	// Release on return, with enough headroom for startup, generation and
	// the bounded download even if a different instance takes new requests.
	leaseLifetime := 5 * time.Minute
	if info.ChannelType == constant.ChannelTypeReactor {
		leaseLifetime += worldDownloadTimeout
	}
	for _, bucket := range []struct {
		key       string
		id, limit int
	}{{"user", info.UserId, common.GetEnvOrDefault("WORLD_USER_CONCURRENCY", 2)}, {"token", info.TokenId, common.GetEnvOrDefault("WORLD_TOKEN_CONCURRENCY", 2)}, {"channel", info.ChannelId, common.GetEnvOrDefault("WORLD_CHANNEL_CONCURRENCY", 8)}} {
		acquired := false
		for i := range min(max(1, bucket.limit), 256) {
			key := fmt.Sprintf("world:%s:%d:%d", bucket.key, bucket.id, i)
			ok, err := model.AcquireResourceLease(ctx, key, id, time.Now().Add(leaseLifetime).Unix())
			if err != nil {
				return worldAPIError(c, 503, i18n.MsgWorldConcurrencyCheck)
			}
			if ok {
				defer model.ReleaseResourceLease(context.Background(), key, id)
				acquired = true
				break
			}
		}
		if !acquired {
			return worldAPIError(c, 429, i18n.MsgWorldConcurrencyLimit)
		}
	}
	var err error
	s := &worldUpstream{google: info.ChannelType == constant.ChannelTypeGemini}
	if s.google {
		if _, err = worldBaseURL(info.ChannelBaseUrl); err != nil {
			return worldAPIError(c, 400, i18n.MsgWorldGoogleUrl)
		}
	} else {
		s, err = openWorldTransport(context.WithoutCancel(ctx), info)
		if err != nil {
			logger.LogWarn(c, common.LogText("failed to configure Reactor transport for channel %d: %v", info.ChannelId, err))
			return types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgWorldUpstream)), types.ErrorCodeDoRequestFailed, http.StatusBadGateway)
		}
	}
	defer s.close()
	j := worldJournal{
		WorldID: id, RequestID: info.RequestId, Model: info.OriginModelName, UpstreamModel: info.UpstreamModelName,
		ChannelID: info.ChannelId, KeyIndex: info.ChannelMultiKeyIndex, CredentialFingerprint: worldAccountFingerprint(info),
		UserID: info.UserId, TokenID: info.TokenId, TokenName: c.GetString("token_name"),
		UID: common.GetContextKeyString(c, constant.ContextKeyClientUserId), Scenario: common.GetContextKeyString(c, constant.ContextKeyClientScenairo),
		ProjectName: common.GetContextKeyString(c, constant.ContextKeyProjectName), ProjectID: common.GetContextKeyInt(c, constant.ContextKeyProjectId),
		PlanID: common.GetContextKeyInt(c, constant.ContextKeyProjectPlanId), Group: info.UsingGroup,
		MaxSeconds: seconds, Started: info.StartTime, Status: "reserving",
	}
	if !s.google {
		priceCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		rate, priceErr := s.reactor.coordinator.sessionRate(priceCtx)
		cancel()
		if priceErr != nil {
			return worldAPIError(c, http.StatusBadGateway, i18n.MsgWorldPrice)
		}
		info.ReactorRateUSD = rate
		j.Reactor = &reactorSessionMeter{RateUSD: rate}
	}
	if err = j.save(); err != nil {
		return worldAPIError(c, 503, i18n.MsgWorldJournal)
	}
	if apiErr := PrepareRequestBilling(c, info); apiErr != nil {
		os.Remove(j.path())
		return apiErr
	}
	if info.TieredBillingSnapshot == nil || info.BillingRequestInput == nil {
		return RefundFailedRequestBilling(c, info, worldAPIError(c, 400, i18n.MsgWorldPrice))
	}
	j.Status = "starting"
	firstFrameTimeout := 30 * time.Second
	if s.reactor != nil && world.ReferenceImage != nil {
		j.Status = "uploading"
		firstFrameTimeout = 70 * time.Second
	}
	j.ReservedQuota = info.FinalPreConsumedQuota
	j.Funding = info.BillingSource
	j.SubscriptionID = info.SubscriptionId
	j.Snapshot = info.TieredBillingSnapshot
	if err = j.save(); err != nil {
		return RefundFailedRequestBilling(c, info, worldAPIError(c, 503, i18n.MsgWorldJournal))
	}
	startCtx, endStart := context.WithTimeout(ctx, 20*time.Second)
	rejected, err := s.start(startCtx, info, &world, func(ref string) error {
		j.ProviderID = ref
		return j.save()
	})
	endStart()
	if err != nil {
		if rejected {
			j.CreationRejected = true
			j.Seconds = common.GetPointer(0.)
			j.Status = "pending"
			c.Request = c.Request.WithContext(context.WithoutCancel(ctx))
			if err := j.save(); err != nil {
				return worldAPIError(c, 503, i18n.MsgWorldJournal)
			}
			if _, err := j.settle(c, info); err != nil {
				return worldAPIError(c, 503, i18n.MsgWorldRefund)
			}
			return worldAPIError(c, 502, i18n.MsgWorldRejected)
		}
		if s.conn != nil {
			_ = s.control(dto.WorldCommand{Type: "world.stop"})
		}
		j.Status = "pending"
		_ = j.save()
		return worldAPIError(c, 502, i18n.MsgWorldStartPending)
	}
	c.Set(common.UpstreamRequestIdKey, s.id)
	created := gin.H{"id": id, "status": "starting"}
	if j.Reactor != nil {
		created["billing"] = gin.H{"rate_usd_per_second": j.Reactor.RateUSD, "session_limit_seconds": seconds + relaycommon.ReactorSessionGraceSeconds}
	}
	err = WriteWorldEvent(client, gin.H{"type": "world.created", "event_id": create.EventID, "world": created})
	readerCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		event worldProviderEvent
		err   error
	}
	events := make(chan result, 2)
	var googleDroppedVideo atomic.Uint64
	go func() {
		haveVideo := false
		for {
			e, err := s.receive()
			// Reactor already bounds each track in its own media buffer. Let
			// pressure reach that FIFO instead of dropping again here.
			if s.google && err == nil && e.Type == "video" && haveVideo {
				select {
				case <-readerCtx.Done():
					return
				case events <- result{event: e}:
				default:
					googleDroppedVideo.Add(1)
				}
				continue
			}
			haveVideo = haveVideo || e.Type == "video"
			select {
			case events <- result{e, err}:
			case <-readerCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	timer := time.NewTimer(firstFrameTimeout)
	defer timer.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	done := ctx.Done()
	var started time.Time
	var stopTime time.Time
	writer := newWorldWriter(client, s.reactor, id, transport)
	defer writer.abort()
	writerDone := writer.done
	var lastVideoUS uint64
	limitUS := uint64(seconds) * 1_000_000
	var terminal *worldProviderEvent
	reason := "upstream_ended"
	stopping := false
	gone := err != nil
	liveStatus := "live"
	stop := func(why string) {
		if stopping {
			return
		}
		stopping = true
		stopTime = time.Now()
		reason = why
		if r := s.reactor; r != nil && why == "max_duration" && liveStatus == "live" && lastVideoUS+41_667 < limitUS {
			r.drain.Store(&reactorMediaDrain{
				limitUS:  limitUS,
				deadline: stopTime.Add(2 * time.Second),
				caughtUp: make(chan struct{}, 1),
			})
		}
		_ = s.control(dto.WorldCommand{Type: "world.stop"})
		timer.Reset(8 * time.Second)
	}
	downstreamFailed := func(writeErr error) {
		if errors.Is(writeErr, errWorldSpool) {
			stop("media_cache_failed")
			return
		}
		gone = true
		stop("client_disconnected")
	}
	sendEvent := func(event gin.H) {
		if err := writer.event(event); err != nil {
			downstreamFailed(err)
		}
	}
	if gone {
		stop("client_disconnected")
	}
	width, height := worldVideoSize(info.UpstreamModelName)
	channels := 1
	if s.google {
		channels = 2
	}
session:
	for {
		select {
		case <-writerDone:
			writerDone = nil
			downstreamFailed(writer.err)
		case <-done:
			done = nil
			if c.Request.Context().Err() != nil {
				gone = true
				stop("client_disconnected")
			} else {
				stop("channel_unavailable")
			}
		case <-timer.C:
			if stopping {
				break session
			}
			if started.IsZero() {
				stop("start_timeout")
			} else {
				stop("max_duration")
			}
		case <-tick.C:
			if started.IsZero() || gone || stopping {
				continue
			}
			elapsed := min(float64(seconds), time.Since(started).Seconds())
			sendEvent(gin.H{"type": "world.status", "world_id": id, "status": liveStatus, "elapsed_seconds": elapsed, "remaining_seconds": float64(seconds) - elapsed})
		case cmd := <-input:
			if cmd.WorldID != id || cmd.Type != "world.stop" && (started.IsZero() || stopping || !validWorldControl(cmd, halo)) {
				code := "invalid_request"
				if halo && cmd.WorldID == id && started.IsZero() && !stopping && cmd.Type == "world.instruct" && cmd.Text != nil {
					code = "not_ready"
				}
				if !gone {
					sendEvent(gin.H{"type": "error", "event_id": cmd.EventID, "error": gin.H{"code": code, "message": i18n.T(c, i18n.MsgWorldControl)}})
				}
				continue
			}
			if cmd.Type == "world.stop" {
				stop("client_stopped")
			} else if err := s.control(cmd); err != nil {
				stop("upstream_interrupted")
			} else {
				j.Media.ControlMessages++
			}
		case result := <-events:
			if result.err != nil {
				stop("upstream_interrupted")
				break session
			}
			e := result.event
			switch e.Type {
			case "creating":
				if stopping {
					continue
				}
				j.Status = "starting"
				if j.save() != nil {
					stop("journal_unavailable")
				} else {
					timer.Reset(30 * time.Second)
					close(s.reactor.allowCreate)
				}
			case "bound":
				s.id = e.ID
				j.ProviderID = e.ID
				c.Set(common.UpstreamRequestIdKey, e.ID)
				if j.save() != nil {
					stop("journal_unavailable")
				} else if !stopping {
					close(s.reactor.ack)
				}
			case "ready":
				if j.Reactor != nil && j.Reactor.ReadyObservedAt == nil {
					j.Reactor.ReadyObservedAt = &e.ReadyAt
					if j.save() != nil {
						stop("journal_unavailable")
					}
				}
			case "paused", "live":
				liveStatus = e.Type
				if !started.IsZero() && !gone && !stopping {
					sendEvent(gin.H{"type": "world.status", "world_id": id, "status": liveStatus})
				}
			case "chunk_complete":
				if !gone && !stopping {
					sendEvent(gin.H{"type": "world.chunk_complete", "world_id": id, "chunk": e.Chunk})
				}
			case "control_error":
				if !gone {
					sendEvent(gin.H{"type": "error", "world_id": id, "event_id": e.EventID, "error": gin.H{"code": e.ErrorCode, "message": i18n.T(c, i18n.MsgWorldControl) + " (" + e.ErrorCode + ")"}})
				}
			case "uncertain":
				terminal = &e
				reason = "start_failed"
				break session
			case "rejected":
				j.CreationRejected = j.ProviderID == ""
				zero := 0.
				e.Type, e.Seconds, e.Failed = "ended", &zero, true
				terminal = &e
				reason = "start_failed"
				break session
			case "ended":
				terminal = &e
				if e.Reason != "" && !stopping {
					reason = e.Reason
				}
				break session
			case "audio", "video":
				media := byte(1)
				if e.Type == "audio" {
					media = 2
				}
				if gone || stopping && (s.google || reason != "max_duration") || s.reactor != nil && e.mediaTimeUS >= limitUS {
					if s.reactor != nil {
						s.reactor.releaseMedia(media, len(e.Data))
					}
					continue
				}
				if started.IsZero() {
					if e.Type != "video" {
						if s.reactor != nil {
							s.reactor.releaseMedia(media, len(e.Data))
						}
						continue
					}
					started = time.Now()
					j.Media.FirstFrameMS = started.Sub(info.StartTime).Milliseconds()
					if j.Reactor != nil && j.Reactor.ReadyObservedAt != nil {
						logger.LogInfo(c, common.LogText("Reactor first video frame elapsed_ms=%d after_ready_ms=%d", j.Media.FirstFrameMS, started.Sub(*j.Reactor.ReadyObservedAt).Milliseconds()))
					}
					timer.Reset(time.Duration(seconds) * time.Second)
					info.SetFirstResponseTime()
					err = writer.event(gin.H{"type": "world.started", "world_id": id, "video": gin.H{"codec": "jpeg", "width": width, "height": height, "fps": 24}, "audio": gin.H{"codec": "pcm_s16le", "sample_rate": 48000, "channels": channels}})
					if err != nil {
						gone = true
						stop("client_disconnected")
						continue
					}
				}
				seq, ts := e.mediaSequence, e.mediaTimeUS
				if s.google {
					seq, ts = writer.sent[media], uint64(time.Since(started).Microseconds())
				}
				err = writer.send(worldWrite{kind: media, data: e.Data, seq: seq, ts: ts, started: started, tail: stopping})
				if err != nil {
					downstreamFailed(err)
				} else if media == 1 {
					lastVideoUS = ts
				}
			}
		}
	}
	cancel()
	if s.reactor != nil && terminal == nil && reason == "max_duration" {
		// Hitting the time limit is a stop trigger, not proof of completion.
		terminal = &worldProviderEvent{Type: "ended", Failed: true, ErrorCode: "upstream_terminal_missing"}
	}
	// Preserve the reservation on an uncertain close. Never replay a world or
	// invent an authoritative meter from delivered media or client wall time.
	if terminal != nil {
		if j.Reactor == nil || j.CreationRejected {
			j.Seconds = terminal.Seconds
		}
		j.ProviderUsage = terminal.Usage
		if terminal.Failed && terminal.ErrorCode != "" {
			code := terminal.ErrorCode
			if terminal.ErrorDetail != "" {
				code += " · " + terminal.ErrorDetail
			}
			logger.LogWarn(c, common.LogText("Reactor world %s failed (%s): %s", id, reason, code))
		}
	}
	if r := s.reactor; r != nil {
		j.Media.DroppedVideo = r.video.dropped.Load()
		j.Media.DroppedAudio = r.audio.dropped.Load()
		j.Media.VideoRTPDrops = r.videoRTPDrops.Load()
		j.Media.VideoRTX = r.videoRTX.Load()
		j.Media.VideoRTPPadding = r.videoRTPPadding.Load()
		j.Media.VideoAssemblyLagMS = r.videoAssemblyLagMS.Load()
		j.Media.VideoErrors = r.videoErrors.Load()
		j.Media.VideoDamaged = r.videoDamaged.Load()
		j.Media.VideoSkipped = r.videoSkipped.Load()
		j.Media.VideoRecovered = r.videoRecovered.Load()
		j.Media.VideoPLI = r.videoPLI.Load()
		j.Media.RecoveryPeakMS = r.recoveryPeakMS.Load()
	} else {
		j.Media.DroppedVideo = googleDroppedVideo.Load()
	}
	j.Media.EndReason = reason
	if !started.IsZero() {
		j.Media.StreamMS = time.Since(started).Milliseconds()
	}
	if !stopTime.IsZero() {
		j.Media.StopLatencyMS = time.Since(stopTime).Milliseconds()
	}
	if s.reactor != nil {
		s.close()
	}
	finishDelivery := func() {
		if writeErr := writer.finish(&j.Media, gone); writeErr != nil {
			if errors.Is(writeErr, errWorldSpool) {
				reason = "media_cache_failed"
				j.Media.EndReason = reason
				terminal = &worldProviderEvent{Type: "ended", Failed: true, ErrorCode: reason}
			} else {
				gone = true
			}
			logger.LogWarn(c, common.LogText("World %s downstream failed code=%s peak_write_ms=%d", id, j.Media.WriteError, j.Media.PeakWriteMS))
		}
		j.Status = "pending"
		j.DeliveryUntil = 0
	}
	// A pending download must not delay the independent GPU closure check.
	// With an empty FIFO only the bounded in-flight write can still be active.
	if j.Reactor != nil && !j.CreationRejected && !gone && len(writer.queue) > 0 {
		j.Status = "delivering"
		j.DeliveryUntil = time.Now().Add(worldDownloadTimeout + time.Minute).Unix()
	} else {
		finishDelivery()
	}
	if err = j.save(); err != nil {
		return worldAPIError(c, 503, i18n.MsgWorldJournal)
	}
	if j.Reactor != nil && !j.CreationRejected {
		<-s.reactor.done
		checkCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		checkErr := j.confirmReactorClosure(checkCtx, &s.reactor.coordinator, info.ApiKey)
		cancelCheck()
		if checkErr != nil {
			logger.LogWarn(c, fmt.Sprintf("Reactor billing pending for %s: %v", id, checkErr))
		}
		if j.Status == "delivering" {
			finishDelivery()
			if err = j.save(); err != nil {
				return worldAPIError(c, 503, i18n.MsgWorldJournal)
			}
		}
		if checkErr != nil || !j.confirmed() {
			if !gone {
				event := gin.H{"type": "world.failed", "world_id": id, "reason": reason, "settlement": "pending", "media": j.Media}
				if terminal != nil {
					if !terminal.Failed {
						event["type"] = "world.completed"
					}
					if terminal.ErrorCode != "" {
						event["error_code"] = terminal.ErrorCode
					}
					if terminal.ErrorDetail != "" {
						event["error_detail"] = terminal.ErrorDetail
					}
				}
				_ = WriteWorldEvent(client, event)
			}
			return nil
		}
	}
	if !j.confirmed() {
		logger.LogWarn(c, "world pending reconciliation: "+id)
		if !gone {
			_ = WriteWorldEvent(client, gin.H{"type": "world.failed", "world_id": id, "reason": reason, "settlement": "pending", "media": j.Media})
		}
		return worldAPIError(c, http.StatusBadGateway, i18n.MsgWorldUsagePending)
	}
	c.Request = c.Request.WithContext(context.WithoutCancel(ctx))
	actual, err := j.settle(c, info)
	if err != nil {
		return worldAPIError(c, 503, i18n.MsgWorldSettlement)
	}
	if !gone {
		eventType := "world.completed"
		if terminal == nil || terminal.Failed {
			eventType = "world.failed"
		}
		usage := gin.H{"duration_seconds": actual, "estimated": false}
		if info.ReactorSessionCostUSD != nil {
			usage["amount_usd"] = info.ReactorSessionCostUSD.String()
			usage["source"] = info.LiveUsageSource
		}
		event := gin.H{"type": eventType, "world_id": id, "reason": reason, "settlement": "settled", "usage": usage}
		if terminal != nil && terminal.Failed && terminal.ErrorCode != "" {
			event["error_code"] = terminal.ErrorCode
			if terminal.ErrorDetail != "" {
				event["error_detail"] = terminal.ErrorDetail
			}
		}
		if j.Reactor != nil {
			event["media"] = j.Media
		}
		_ = WriteWorldEvent(client, event)
	}
	return nil
}

func (j *worldJournal) billableUsage() (float64, *decimal.Decimal, bool) {
	if j.Reactor != nil {
		if j.CreationRejected {
			return 0, nil, j.ProviderID == "" && j.Seconds != nil && *j.Seconds == 0
		}
		if !validReactorID(j.ProviderID) {
			return 0, nil, false
		}
		return j.Reactor.usage()
	}
	if j.Seconds == nil || !(*j.Seconds >= 0 && *j.Seconds <= 130) {
		return 0, nil, false
	}
	return min(*j.Seconds, float64(j.MaxSeconds)), nil, true
}

func (j *worldJournal) confirmed() bool {
	_, _, ok := j.billableUsage()
	return ok
}

// Persist the intent before the first monetary write. On an interrupted settle,
// funding and token adjustments may already have committed independently.
func (j *worldJournal) settle(c *gin.Context, info *relaycommon.RelayInfo) (float64, error) {
	actual, amount, confirmed := j.billableUsage()
	if !confirmed {
		return 0, errors.New("world billing evidence unavailable")
	}
	info.LiveUsageSeconds = &actual
	info.LiveUsageSource = "provider_final"
	info.WorldProviderUsage = j.ProviderUsage
	info.WorldID = j.WorldID
	if common.SaveRequestResponse.Enabled() && common.LogConsumeEnabled {
		req, _ := common.Marshal(map[string]any{"type": "world.create", "max_duration_seconds": j.MaxSeconds})
		resp, _ := common.Marshal(j.Media)
		info.WsRequestMessages = []string{string(req)}
		info.WsResponseMessages = []string{string(resp)}
	}
	info.BillingRequestInput.Usage = map[string]any{"seconds": actual}
	if amount != nil {
		info.ReactorSessionCostUSD = amount
		ok, _, result := service.TryTieredSettle(info, billingexpr.TokenParams{})
		if !ok || result == nil || result.Clamp != nil {
			return 0, errors.New("invalid Reactor GPU session charge")
		}
		info.LiveUsageSource = "reactor_created_to_close"
		info.WorldClosedAt = *j.Reactor.ClosedAt
		if j.Media.FirstFrameMS > 0 {
			info.FirstResponseTime = j.Started.Add(time.Duration(j.Media.FirstFrameMS) * time.Millisecond)
		}
		facts := map[string]any{
			"session_id": j.ProviderID, "amount_usd": amount.String(),
			"rate_usd_per_second": j.Reactor.RateUSD, "closed_at": j.Reactor.ClosedAt,
			"created_at": j.Reactor.CreatedAt, "observed_seconds": actual,
		}
		if modelUsage, ok := j.ProviderUsage.(map[string]any); ok {
			maps.Copy(facts, modelUsage)
		}
		if j.Reactor.ReadyObservedAt != nil {
			facts["ready_observed_at"] = j.Reactor.ReadyObservedAt
		}
		info.WorldProviderUsage = facts
		// Permanent cross-node claim. Funding writes are independent; ambiguous
		// partial writes require ledger review and must never be replayed.
		digest := sha256.Sum256([]byte("reactor/session/" + j.ProviderID))
		claimed, err := model.AcquireResourceLease(c.Request.Context(), fmt.Sprintf("reactor:bill:%x", digest[:20]), j.RequestID, math.MaxInt64)
		if err != nil || !claimed {
			return 0, errors.New("Reactor settlement claim unavailable; requires ledger review")
		}
	}
	j.Status = "settling"
	if err := j.save(); err != nil {
		return 0, err
	}
	var err error
	if j.CreationRejected {
		err = service.SettleBilling(c, info, 0)
	} else {
		err = service.PostWssConsumeQuota(c, info, info.OriginModelName, &dto.RealtimeUsage{}, nil)
	}
	if err != nil {
		return 0, err
	}
	if err := os.Remove(j.path()); err != nil {
		logger.LogWarn(c, "world journal cleanup failed: "+j.WorldID)
	}
	return actual, nil
}

func validWorldControl(cmd dto.WorldCommand, halo bool) bool {
	switch cmd.Type {
	case "world.instruct":
		return cmd.Text != nil && (halo || strings.TrimSpace(*cmd.Text) != "" && utf8.RuneCountInString(*cmd.Text) <= 2000)
	case "world.pause":
		return halo && cmd.Paused != nil
	case "world.action":
		if !halo {
			return false
		}
		if cmd.Name == "custom" {
			return cmd.Text != nil && strings.TrimSpace(*cmd.Text) != ""
		}
		return (cmd.Text == nil || *cmd.Text == "") && slices.Contains([]string{"none", "sprint", "jump", "crouch", "shield", "energy_projectile", "repeated_casting"}, cmd.Name)
	case "world.control":
		if cmd.Keys == nil || len(cmd.Keys) > 8 {
			return false
		}
		for i, k := range cmd.Keys {
			if !slices.Contains([]string{"w", "a", "s", "d", "arrowup", "arrowdown", "arrowleft", "arrowright"}, k) || slices.Contains(cmd.Keys[:i], k) {
				return false
			}
		}
		return true
	}
	return false
}
