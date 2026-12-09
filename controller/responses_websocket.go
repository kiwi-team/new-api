package controller

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

type responsesWSRequestContextKey struct{}

type responsesWSRequestState struct {
	requestID string
	handle    func(*gin.Context) *types.NewAPIError
	apiError  *types.NewAPIError
}

// Each response.create runs the ordinary request middleware to completion,
// without routing another HTTP request or retaining a pooled Gin context.
var responsesWSRequestEngine = sync.OnceValue(func() *gin.Engine {
	engine := gin.New()
	distribute := middleware.Distribute()
	engine.ForwardedByClientIP = false
	_ = engine.SetTrustedProxies(nil)
	handlers := []gin.HandlerFunc{func(c *gin.Context) {
		state := c.Request.Context().Value(responsesWSRequestContextKey{}).(*responsesWSRequestState)
		c.Set(common.RequestIdKey, state.requestID)
		common.SetContextKey(c, constant.ContextKeyRequestStartTime, time.Now())
		c.Next()
	}, middleware.RequestErrorLog(), middleware.BodyStorageCleanup(), middleware.TokenAuth(), middleware.ModelRequestRateLimit(), func(c *gin.Context) {
		if _, ok := relay.ResponsesWSRouteBody(c.Request); !ok && c.Request.URL.Path != "/v1/live/sessions" && c.Request.URL.Path != "/v1/worlds/realtime" {
			c.Next()
			return
		}
		distribute(c)
	}, func(c *gin.Context) {
		state := c.Request.Context().Value(responsesWSRequestContextKey{}).(*responsesWSRequestState)
		state.apiError = state.handle(c)
		if state.apiError != nil {
			service.RecordRequestError(c, state.apiError)
			if common.RewriteErrorMessage(state.apiError.Error()) != state.apiError.Error() {
				state.apiError = service.ClientError(c, state.apiError)
			}
			status := state.apiError.StatusCode
			if status < http.StatusBadRequest {
				status = http.StatusInternalServerError
			}
			c.Status(status)
		}
	}}
	engine.POST("/v1/responses", handlers...)
	engine.GET("/v1/live/sessions", handlers...)
	engine.GET("/v1/worlds/realtime", handlers...)
	return engine
})

type responsesWSResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *responsesWSResponseWriter) Header() http.Header {
	return w.header
}

func (w *responsesWSResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *responsesWSResponseWriter) Write(data []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(data)
}

func newResponsesWSRequestRunner(c *gin.Context) relay.ResponsesWSRequestRunner {
	// Capture credentials before channel selection or header overrides. Resolve
	// the peer once with the public router's trusted-proxy configuration.
	path := c.Request.URL.Path
	headers := c.Request.Header.Clone()
	for _, name := range []string{"Connection", "Upgrade", "Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Extensions", "Sec-WebSocket-Protocol", "Content-Length", "Content-Encoding"} {
		headers.Del(name)
	}
	remoteAddr := net.JoinHostPort(c.ClientIP(), "0")
	return func(request *http.Request, requestID string, handle func(*gin.Context) *types.NewAPIError) *types.NewAPIError {
		state := &responsesWSRequestState{requestID: requestID, handle: handle}
		ctx := context.WithValue(request.Context(), responsesWSRequestContextKey{}, state)
		ctx = context.WithValue(ctx, common.RequestIdKey, requestID)
		request = request.Clone(ctx)
		if routeBody, ok := relay.ResponsesWSRouteBody(request); ok {
			request.Body = io.NopCloser(bytes.NewReader(routeBody))
			request.ContentLength = int64(len(routeBody))
		}
		if path == "/v1/live/sessions" || path == "/v1/worlds/realtime" {
			request.Method = http.MethodGet
			request.URL.Path = path
		} else {
			request.Method = http.MethodPost
			request.URL.Path = "/v1/responses"
		}
		request.URL.RawPath = ""
		request.Header = headers.Clone()
		request.Header.Set("Content-Type", "application/json")
		request.RemoteAddr = remoteAddr
		response := &responsesWSResponseWriter{header: make(http.Header)}
		responsesWSRequestEngine().ServeHTTP(response, request)
		if state.apiError != nil {
			return state.apiError
		}
		if response.status < http.StatusBadRequest {
			return nil
		}
		var body struct {
			Error *types.OpenAIError `json:"error"`
		}
		if common.Unmarshal(response.body.Bytes(), &body) == nil && body.Error != nil {
			return types.WithOpenAIError(*body.Error, response.status, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		// A rejection without an OpenAI error body keeps its HTTP status text.
		return types.NewErrorWithStatusCode(errors.New(http.StatusText(response.status)), types.ErrorCodeInvalidRequest, response.status, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	}
}

func ResponsesWebSocket(c *gin.Context) {
	runner := newResponsesWSRequestRunner(c)
	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer ws.Close()

	if apiError := relay.ResponsesWebSocketHelper(c, ws, runner); apiError != nil {
		logger.LogError(c, common.LogText("responses websocket relay error: %s", common.LocalLogPreview(apiError.Error())))
		apiError = service.ClientError(c, apiError)
		helper.WssError(c, ws, apiError.ToOpenAIError(common.UpstreamAddresses(c)...))
	}
}

// LiveWebSocket authenticates at the handshake, then admits the model from
// session.start through the same distributor, rate limiter and relay retry loop.
func LiveWebSocket(c *gin.Context) {
	wsUpgrader := websocket.Upgrader{}
	ws, err := wsUpgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	limit := constant.MaxRequestBodyMB
	if limit <= 0 {
		limit = 128
	}
	ws.SetReadLimit(int64(limit) << 20)
	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	kind, message, err := ws.ReadMessage()
	if err != nil {
		return
	}
	_ = ws.SetReadDeadline(time.Time{})
	start, err := relay.ParseLiveSessionStart(kind, message)
	if err != nil {
		apiErr := types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest)
		helper.WssError(c, ws, service.ClientError(c, apiErr).ToOpenAIError())
		return
	}
	session, err := common.Marshal(start.Session)
	if err != nil {
		helper.WssError(c, ws, types.OpenAIError{Type: "invalid_request_error", Message: err.Error()})
		return
	}
	req := c.Request.Clone(c.Request.Context())
	req.URL.RawQuery = ""
	req.URL.ForceQuery = false
	req.RequestURI = req.URL.RequestURI()
	req.Body = io.NopCloser(bytes.NewReader(session))
	req.ContentLength = int64(len(session))
	runner := newResponsesWSRequestRunner(c)
	apiErr := runner(req, c.GetString(common.RequestIdKey), func(inner *gin.Context) *types.NewAPIError {
		common.SetContextKey(inner, constant.ContextKeyLiveSocket, ws)
		common.SetContextKey(inner, constant.ContextKeyLiveSessionStart, start)
		Relay(inner, types.RelayFormatOpenAILive)
		return nil
	})
	if apiErr != nil {
		helper.WssError(c, ws, apiErr.ToOpenAIError(common.UpstreamAddresses(c)...))
	}
}
