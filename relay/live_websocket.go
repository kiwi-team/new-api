package relay

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

// Hosted Responses, Decisions and transcript triggers can start separately
// billable work. Only client-handled delegation is covered by Live duration.
func validateLiveSession(session map[string]common.RawMessage) error {
	if session == nil {
		return errors.New("expected a Live session object")
	}
	if raw, ok := session["triggers"]; ok {
		var triggers []common.RawMessage
		if common.Unmarshal(raw, &triggers) != nil || len(triggers) > 0 {
			return errors.New("hosted decision triggers require separate billing")
		}
	}
	raw := session["delegation"]
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var config map[string]common.RawMessage
	if err := common.Unmarshal(raw, &config); err != nil {
		return errors.New("invalid Live delegation")
	}
	for key := range config {
		if key != "type" && key != "acknowledgement_delay_ms" {
			return errors.New("Live supports client delegation only")
		}
	}
	if raw, ok := config["type"]; ok {
		var kind string
		if common.Unmarshal(raw, &kind) != nil || kind != "client" {
			return errors.New("Live supports client delegation only")
		}
	}
	session["delegation"], _ = common.Marshal(config)
	return nil
}

func ParseLiveSessionStart(kind int, message []byte) (*relaycommon.LiveSessionStart, error) {
	var start relaycommon.LiveSessionStart
	if kind != websocket.TextMessage || common.Unmarshal(message, &start) != nil || start.Type != "session.start" {
		return nil, errors.New("expected session.start as the first Live WebSocket event")
	}
	var model string
	if common.Unmarshal(start.Session["model"], &model) != nil || strings.TrimSpace(model) == "" {
		return nil, errors.New("session.start requires session.model")
	}
	if err := validateLiveSession(start.Session); err != nil {
		return nil, err
	}
	return &start, nil
}

// Preserve audio frames byte-for-byte. Routing-sensitive control frames are
// decoded and re-encoded so all peers see the exact session options we checked.
func liveClientEvent(kind int, body []byte) (string, []byte, error) {
	if kind != websocket.TextMessage || !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
		return "", nil, errors.New("Live requires a JSON text event")
	}
	var event string
	var count int
	gjson.ParseBytes(body).ForEach(func(key, value gjson.Result) bool {
		if key.Str == "type" {
			count++
			event = value.Str
		}
		return true
	})
	if count != 1 || event == "" {
		return "", nil, errors.New("expected one Live event type")
	}
	switch {
	case event == "session.start":
		return "", nil, errors.New("the Live session has already started")
	case strings.HasPrefix(event, "response."), strings.HasPrefix(event, "decision."):
		return "", nil, errors.New("hosted model calls require separate billing")
	case event == "session.update":
		var envelope map[string]common.RawMessage
		var session map[string]common.RawMessage
		if common.Unmarshal(body, &envelope) != nil || common.Unmarshal(envelope["session"], &session) != nil {
			return "", nil, errors.New("invalid session.update")
		}
		if _, ok := session["model"]; ok {
			return "", nil, errors.New("the Live session model is fixed at startup")
		}
		if err := validateLiveSession(session); err != nil {
			return "", nil, err
		}
		envelope["session"], _ = common.Marshal(session)
		body, _ = common.Marshal(envelope)
	}
	return event, body, nil
}

// Bound each direction of a long-running voice call independently. Preserve
// whole frames, an omission count, and the terminal event in the consume log.
type liveTranscript struct {
	messages *[]string
	left     int
	omitted  int
}

func (t *liveTranscript) record(prefix string, frame []byte) {
	if t.messages == nil {
		return
	}
	size := len(prefix) + len(frame) + 1
	if size > t.left {
		t.omitted++
		return
	}
	t.left -= size
	*t.messages = append(*t.messages, prefix+string(frame))
}

func (t *liveTranscript) finish(prefix string, terminal []byte) {
	if t.messages == nil {
		return
	}
	if t.omitted > 0 {
		*t.messages = append(*t.messages, fmt.Sprintf("[capture limit: %d events omitted]", t.omitted))
	}
	if len(terminal) > 0 {
		// session.closed can echo a large startup history. Its authoritative
		// usage is also stored independently in logs.usage.
		if len(terminal) > max(64<<10, t.left) {
			terminal, _ = common.Marshal(gin.H{"type": "session.closed", "capture_truncated": true})
		}
		*t.messages = append(*t.messages, prefix+string(terminal))
	}
}

type liveFrame struct {
	fromClient bool
	kind       int
	body       []byte
	err        error
}

// Single owner for writes, accounting and transcripts. After a caller leaves,
// explicitly close the upstream session and drain its authoritative final usage.
func relayLiveSession(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	client, target := info.ClientWs, info.TargetWs
	if client == nil || target == nil || info.TieredBillingSnapshot == nil || info.BillingRequestInput == nil {
		return types.NewError(errors.New("missing Live connection or billing state"), types.ErrorCodeBadResponse)
	}
	if info.LiveStart == nil {
		return types.NewError(errors.New("missing Live startup event"), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	start := *info.LiveStart
	start.Session = maps.Clone(start.Session)
	start.Session["model"], _ = common.Marshal(info.UpstreamModelName)
	first, err := common.Marshal(start)
	if err != nil {
		return types.NewError(err, types.ErrorCodeInvalidRequest)
	}
	var requests, responses liveTranscript
	if os.Getenv("SAVE_REQUEST_RESPONSE") == "true" && common.LogConsumeEnabled {
		limit := common.GetEnvOrDefault("LIVE_LOG_MAX_BYTES", 1<<20)
		requests = liveTranscript{messages: &info.WsRequestMessages, left: limit}
		responses = liveTranscript{messages: &info.WsResponseMessages, left: limit}
	}
	write := func(conn *websocket.Conn, payload []byte) error {
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(websocket.TextMessage, payload)
	}
	if err := write(target, first); err != nil {
		return types.NewError(err, types.ErrorCodeDoRequestFailed, types.ErrOptionWithSkipRetry())
	}
	requests.record("[client→upstream] ", first)

	limit := constant.MaxRequestBodyMB
	if limit <= 0 {
		limit = 128
	}
	target.SetReadLimit(int64(limit) << 20)
	frames := make(chan liveFrame)
	done := make(chan struct{})
	var readers sync.WaitGroup
	for _, conn := range []*websocket.Conn{client, target} {
		readers.Go(func() {
			for {
				kind, body, err := conn.ReadMessage()
				select {
				case frames <- liveFrame{conn == client, kind, body, err}:
				case <-done:
					return
				}
				if err != nil {
					return
				}
			}
		})
	}
	defer func() {
		close(done)
		_ = target.Close()
		_ = client.UnderlyingConn().SetReadDeadline(time.Now())
		readers.Wait()
	}()

	var started time.Time
	var closeStarted time.Time
	var confirmed *float64
	clientGone := false
	final := false
	timer := time.NewTimer(15 * time.Second) // startup, then the terminal-usage drain
	defer timer.Stop()
	reserve := time.NewTicker(relaycommon.LiveReserveInterval)
	defer reserve.Stop()
	ctxDone := c.Request.Context().Done()

	closeUpstream := func() error {
		if !closeStarted.IsZero() {
			return nil
		}
		closeStarted = time.Now()
		timer.Reset(10 * time.Second)
		const closing = `{"type":"session.close"}`
		requests.record("[client→upstream] ", []byte(closing))
		return write(target, []byte(closing))
	}
	sendError := func(code string, message string, clientEventID string) {
		if clientGone {
			return
		}
		detail := gin.H{"type": "live_session_error", "code": code, "message": message}
		if clientEventID != "" {
			detail["client_event_id"] = clientEventID
		}
		payload, _ := common.Marshal(gin.H{"type": "error", "event_id": "event_" + common.GetUUID(), "error": detail})
		responses.record("[gateway→client] ", payload)
		if write(client, payload) != nil {
			clientGone = true
		}
	}
	var terminal []byte
	var sessionErr error
session:
	for {
		select {
		case <-ctxDone:
			ctxDone = nil
			clientGone = true
			if closeUpstream() != nil {
				break session
			}
		case <-timer.C:
			sessionErr = errors.New("timed out waiting for Live session acknowledgment or final usage")
			break session
		case <-reserve.C:
			if started.IsZero() || !closeStarted.IsZero() {
				continue
			}
			seconds := time.Since(started).Seconds()
			if confirmed != nil {
				seconds = max(seconds, *confirmed)
			}
			info.BillingRequestInput.Usage = map[string]any{"seconds": seconds + relaycommon.LiveReserveInterval.Seconds()}
			if err := service.ReserveWssUsage(c, info, &dto.RealtimeUsage{}); err != nil {
				sendError("insufficient_quota", "unable to reserve quota for the next Live interval", "")
				if closeUpstream() != nil {
					break session
				}
			}
		case frame := <-frames:
			if frame.fromClient {
				if frame.err != nil {
					clientGone = true
					if closeUpstream() != nil {
						break session
					}
					continue
				}
				if !closeStarted.IsZero() {
					continue
				}
				event, payload, err := liveClientEvent(frame.kind, frame.body)
				if err != nil {
					requests.record("[client→gateway] ", frame.body)
					sendError("invalid_request", err.Error(), gjson.GetBytes(frame.body, "event_id").Str)
					continue
				}
				frame.body = payload
				requests.record("[client→upstream] ", frame.body)
				if err := write(target, frame.body); err != nil {
					sessionErr = errors.New("Live upstream write failed")
					break session
				}
				if event == "session.close" {
					closeStarted = time.Now()
					timer.Reset(10 * time.Second)
				}
				continue
			}
			if frame.err != nil {
				if !final {
					sessionErr = errors.New("Live upstream disconnected before final usage")
				}
				break session
			}
			if frame.kind != websocket.TextMessage || !gjson.ValidBytes(frame.body) {
				sessionErr = errors.New("invalid Live upstream event")
				break session
			}
			info.SetFirstResponseTime()
			event := gjson.GetBytes(frame.body, "type").Str
			if event == "session.closed" {
				terminal = frame.body
			} else {
				responses.record("[upstream→client] ", frame.body)
			}
			switch event {
			case "session.started":
				if started.IsZero() {
					started = time.Now()
					if closeStarted.IsZero() {
						timer.Stop()
					}
				}
			case "session.usage.updated", "session.closed":
				n := gjson.GetBytes(frame.body, "usage.seconds")
				seconds := n.Float()
				valid := n.Type == gjson.Number && seconds >= 0 && seconds <= math.MaxInt32 && (confirmed == nil || seconds >= *confirmed)
				if valid {
					confirmed = &seconds
					final = event == "session.closed"
					info.BillingRequestInput.Usage = map[string]any{"seconds": seconds}
					if !final && closeStarted.IsZero() {
						if err := service.ReserveWssUsage(c, info, &dto.RealtimeUsage{}); err != nil {
							sendError("insufficient_quota", "unable to reserve reported Live usage", "")
							if closeUpstream() != nil {
								break session
							}
						}
					}
				}
			}
			if !clientGone {
				if err := write(client, frame.body); err != nil {
					clientGone = true
					if event != "session.closed" && closeUpstream() != nil {
						break session
					}
				}
			}
			if event == "session.closed" || event == "error" && started.IsZero() {
				break session
			}
		}
	}

	info.RealtimeUsageIncomplete = !final
	switch {
	case final:
		info.LiveUsageSource = "session.closed"
	case confirmed != nil:
		info.LiveUsageSource = "session.usage.updated"
	case !started.IsZero():
		end := closeStarted
		if end.IsZero() {
			end = time.Now()
		}
		seconds := max(0, end.Sub(started).Seconds())
		confirmed = &seconds
		info.LiveUsageSource = "estimated_elapsed"
	default:
		info.LiveUsageSource = "not_started"
	}
	info.LiveUsageSeconds = confirmed
	seconds := 0.0
	if confirmed != nil {
		seconds = *confirmed
	}
	info.BillingRequestInput.Usage = map[string]any{"seconds": seconds}
	if sessionErr != nil && !clientGone {
		sendError("live_session_error", sessionErr.Error(), "")
	}
	requests.finish("", nil)
	responses.finish("[upstream→client] ", terminal)
	service.PostWssConsumeQuota(c, info, info.OriginModelName, &dto.RealtimeUsage{}, nil)
	return nil // A submitted session has settled and must never be replayed.
}
