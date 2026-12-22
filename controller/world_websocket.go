package controller

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"golang.org/x/time/rate"
)

type worldTicket struct {
	model   string
	headers http.Header
	expires time.Time
}

var worldTickets = struct {
	sync.Mutex
	m map[[32]byte]worldTicket
}{m: make(map[[32]byte]worldTicket)}

var worldIdentityHeaders = []string{"Authorization", "Uid", "Scenairo", "Scenario", "Extra", "Project", "X-Project"}

var worldShutdown, stopWorldSockets = context.WithCancel(context.Background())
var worldAdmission sync.Mutex
var worldSockets sync.WaitGroup

// HTTP shutdown does not drain hijacked sockets. Close admission before waiting
// so every running world can explicitly stop its provider and settle.
func DrainWorldSockets(ctx context.Context) error {
	worldAdmission.Lock()
	stopWorldSockets()
	worldAdmission.Unlock()
	done := make(chan struct{})
	go func() {
		worldSockets.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func authorizedWorldModel(c *gin.Context) string {
	model := c.Query("model")
	if strings.TrimSpace(model) == "" || len(model) > 256 {
		c.AbortWithStatus(http.StatusBadRequest)
		return ""
	}
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		value, _ := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
		limit, _ := value.(map[string]bool)
		if !middleware.TokenModelLimitAllows(limit, model) {
			c.AbortWithStatus(http.StatusForbidden)
			return ""
		}
	}
	return model
}

func IssueWorldTicket(c *gin.Context) {
	model := authorizedWorldModel(c)
	if model == "" {
		return
	}
	if c.GetHeader("Authorization") == "" {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	headers := make(http.Header)
	for _, k := range worldIdentityHeaders {
		if v := c.GetHeader(k); v != "" {
			headers.Set(k, v)
		}
	}
	var secret [32]byte
	rand.Read(secret[:])
	token := base64.RawURLEncoding.EncodeToString(secret[:])
	hash := sha256.Sum256([]byte(token))
	worldTickets.Lock()
	if len(worldTickets.m) >= 8192 {
		worldTickets.Unlock()
		c.AbortWithStatus(http.StatusTooManyRequests)
		return
	}
	worldTickets.m[hash] = worldTicket{model, headers, time.Now().Add(30 * time.Second)}
	worldTickets.Unlock()
	time.AfterFunc(30*time.Second, func() {
		worldTickets.Lock()
		delete(worldTickets.m, hash)
		worldTickets.Unlock()
	})
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"ticket": token, "expires_in": 30})
}

func WorldTicketPreflight(c *gin.Context) {
	c.Writer.Header().Add("Vary", "Origin")
	if !worldOrigin(c.Request) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	c.Header("Access-Control-Allow-Origin", c.GetHeader("Origin"))
	c.Header("Access-Control-Allow-Methods", http.MethodPost)
	c.Header("Access-Control-Allow-Headers", strings.Join(worldIdentityHeaders, ", ")+", Content-Type")
	c.Status(http.StatusNoContent)
}

// Redeem before TokenAuth so that both the handshake and each world run current
// token, IP and project checks. The offered subprotocol never reaches a logger.
func RedeemWorldTicket(c *gin.Context) {
	protocols := websocket.Subprotocols(c.Request)
	if len(protocols) == 0 || (len(protocols) == 1 && protocols[0] == "world.v1" && c.GetHeader("Authorization") != "") {
		return
	}
	c.Request.Header.Del("Sec-WebSocket-Protocol")
	if len(protocols) != 2 || protocols[0] != "world.v1" || !strings.HasPrefix(protocols[1], "ticket.") {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	hash := sha256.Sum256([]byte(strings.TrimPrefix(protocols[1], "ticket.")))
	worldTickets.Lock()
	t, ok := worldTickets.m[hash]
	delete(worldTickets.m, hash)
	worldTickets.Unlock()
	if !ok || !time.Now().Before(t.expires) || t.model != c.Query("model") {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	for _, k := range worldIdentityHeaders {
		c.Request.Header.Del(k)
		if v := t.headers.Get(k); v != "" {
			c.Request.Header.Set(k, v)
		}
	}
	c.Request.Header.Set("Sec-WebSocket-Protocol", "world.v1")
}

func worldOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	u, err := url.Parse(origins[0])
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Path != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1")) {
		return false
	}
	return strings.EqualFold(u.Host, r.Host) || slices.Contains(strings.Fields(os.Getenv("WORLD_ALLOWED_ORIGINS")), origins[0])
}

func WorldWebSocket(c *gin.Context) {
	model := authorizedWorldModel(c)
	if model == "" {
		return
	}
	worldAdmission.Lock()
	if worldShutdown.Err() != nil {
		worldAdmission.Unlock()
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	worldSockets.Add(1)
	worldAdmission.Unlock()
	defer worldSockets.Done()
	up := websocket.Upgrader{CheckOrigin: worldOrigin, Subprotocols: []string{"world.v1"}}
	ws, err := up.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	removeShutdownHook := context.AfterFunc(worldShutdown, cancel)
	defer removeShutdownHook()
	// A single reader owns the connection across successive worlds. A bounded
	// control queue prevents an abandoned or flooded connection blocking Stop.
	input := make(chan dto.WorldCommand, 8)
	ws.SetReadLimit(relay.WorldMessageLimit)
	go func() {
		defer cancel()
		lim := rate.NewLimiter(40, 64)
		_ = ws.SetReadDeadline(time.Now().Add(90 * time.Second))
		ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(90 * time.Second)) })
		for {
			kind, p, err := ws.ReadMessage()
			if err != nil {
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) && ctx.Err() == nil {
					code := 0
					if closeErr, ok := errors.AsType[*websocket.CloseError](err); ok {
						code = closeErr.Code
					}
					logger.LogWarn(ctx, common.LogText("World WebSocket read failed type=%T close_code=%d", err, code))
				}
				return
			}
			var event dto.WorldCommand
			if kind != websocket.TextMessage || !lim.Allow() || common.Unmarshal(p, &event) != nil || len(event.EventID) > 128 || (event.Type != "world.create" && len(p) > 16<<10) {
				_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "invalid world event"), time.Now().Add(time.Second))
				return
			}
			select {
			case input <- event:
			case <-ctx.Done():
				return
			default:
				_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "world input queue full"), time.Now().Add(time.Second))
				return
			}
		}
	}()
	go func() {
		ping := time.NewTicker(25 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ping.C:
				if ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(12*time.Second)) != nil {
					logger.LogWarn(ctx, common.LogText("World WebSocket ping failed"))
					cancel()
					return
				}
			}
		}
	}()
	runner := newResponsesWSRequestRunner(c)
	transport := "binary"
	lastWorldID := ""
	if relay.WriteWorldEvent(ws, gin.H{"type": "session.created", "session": gin.H{"id": "sess_" + common.GetUUID(), "model": model, "status": "idle"}}) != nil {
		return
	}
	for {
		var cmd dto.WorldCommand
		select {
		case <-ctx.Done():
			return
		case <-time.After(90 * time.Second):
			_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "idle timeout"), time.Now().Add(time.Second))
			return
		case cmd = <-input:
		}
		var issue error
		code := "invalid_request"
		switch cmd.Type {
		case "session.configure":
			m := cmd.Media
			if m == nil || !slices.Contains([]string{"binary", "base64"}, m.Transport) || m.VideoCodec != "" && m.VideoCodec != "jpeg" || m.AudioCodec != "" && m.AudioCodec != "pcm_s16le" {
				issue = errors.New(i18n.T(c, i18n.MsgWorldMedia))
				break
			}
			transport = m.Transport
			if relay.WriteWorldEvent(ws, gin.H{"type": "session.configured", "media": m}) != nil {
				return
			}
		case "world.create":
			body, _ := common.Marshal(gin.H{"model": model})
			req := c.Request.Clone(ctx)
			req.URL.RawQuery = ""
			req.RequestURI = req.URL.Path
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			requestID := common.NewRequestId()
			apiErr := runner(req, requestID, func(inner *gin.Context) *types.NewAPIError {
				info := relaycommon.GenRelayInfoWs(inner, ws)
				plan := service.GetChannelRetryPlan(inner)
				retry := service.RetryParam{Ctx: inner, TokenGroup: info.TokenGroup, ModelName: info.OriginModelName, RequestPath: req.URL.Path, Retry: common.GetPointer(0), ChannelIds: plan.ChannelIds}
				for {
					channel, apiErr := getChannel(inner, info, &retry)
					if apiErr != nil {
						return apiErr
					}
					service.AppendUsedChannel(inner, channel.Id)
					apiErr = relay.RunWorld(inner, ws, cmd, input, transport)
					if apiErr == nil || apiErr.GetErrorCode() != types.ErrorCodeDoRequestFailed {
						return apiErr
					}
					decision := service.DecideRelayRetry(inner, apiErr, plan.MaxRetries-retry.GetRetry())
					service.RecordPolicyFailure(inner, channel.Id, apiErr, decision)
					if decision.Action != "retry" || retry.GetRetry() >= plan.MaxRetries {
						return apiErr
					}
					info.InitChannelMeta(inner)
					retry.IncreaseRetry()
				}
			})
			if apiErr == nil {
				lastWorldID = "world_" + requestID
			}
			if apiErr != nil {
				e := apiErr.ToOpenAIError(common.UpstreamAddresses(c)...)
				issue = errors.New(e.Message)
				code = string(apiErr.GetErrorCode())
			}
		case "world.stop":
			if cmd.WorldID == "" || cmd.WorldID != lastWorldID {
				issue = errors.New(i18n.T(c, i18n.MsgWorldUnknown))
			} else if relay.WriteWorldEvent(ws, gin.H{"type": "world.status", "world_id": lastWorldID, "status": "ended"}) != nil {
				return
			}
		default:
			issue = errors.New(i18n.T(c, i18n.MsgWorldIdleCommand))
		}
		if issue != nil && relay.WriteWorldEvent(ws, gin.H{"type": "error", "event_id": cmd.EventID, "error": gin.H{"code": code, "message": issue.Error(), "retryable": false}}) != nil {
			return
		}
	}
}
