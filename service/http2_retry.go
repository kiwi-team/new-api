package service

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

var (
	errH2Capacity = errors.New("upstream connection pool unavailable")
	errH2Stalled  = errors.New("upstream HTTP/2 request send stalled")
)

type h2AttemptKey struct{}
type h2Attempt struct {
	allowed bool
	calls   atomic.Int32
}

type h2Failure struct {
	kind    error
	send    *h2Send
	attempt *h2Attempt
}

func (f *h2Failure) Error() string { return f.kind.Error() }
func (f *h2Failure) Unwrap() error { return f.kind }

const (
	h2AttemptState = "http2_isolation_attempt"
	h2RiskUsed     = "http2_isolation_replay_used"
	h2Pending      = "http2_isolation_pending"
)

// Only the sequential inference controller grants permission to cancel an
// upload. Other callers (notably async submissions and opaque SDK retries)
// benefit from shard replacement without gaining any replay permissions.
func BeginHTTP2Attempt(c *gin.Context, inference bool) {
	c.Set(h2AttemptState, &h2Attempt{allowed: inference && !c.GetBool(common.KeyChannelRaceAttempt) && !relayResponseBlocksRetry(c)})
}

func BindHTTP2Attempt(c *gin.Context, req *http.Request) *http.Request {
	value, _ := c.Get(h2AttemptState)
	a, _ := value.(*h2Attempt)
	if a == nil || req.Method != http.MethodPost {
		return req
	}
	a.calls.Add(1)
	return req.WithContext(context.WithValue(req.Context(), h2AttemptKey{}, a))
}

// Strip url.Error (which can contain credentials), preserving only the local
// typed cause across the provider adapter's normal error conversions.
func HTTP2RelayError(err error) *types.NewAPIError {
	var failure *h2Failure
	if err == nil || !errors.As(err, &failure) {
		return nil
	}
	apiErr := types.NewErrorWithStatusCode(failure, "http2_shards_unavailable", http.StatusServiceUnavailable)
	if failure.kind == errH2Stalled {
		apiErr = types.NewErrorWithStatusCode(failure, "http2_send_stalled", http.StatusBadGateway)
	}
	apiErr.LocalError = true
	return apiErr
}

func (f *h2Failure) retryBlock() string {
	if f.attempt == nil || !f.attempt.allowed || f.attempt.calls.Load() != 1 {
		return "isolation_submission_unknown"
	}
	if f.kind == errH2Stalled {
		if f.send == nil || f.send.written.Load() || f.send.response.Load() {
			return "isolation_send_completed"
		}
	}
	return ""
}

func isolationDecision(c *gin.Context, err *types.NewAPIError, f *h2Failure, remaining int) PolicyDecision {
	stop := PolicyDecision{Action: "stop", Source: "local"}
	block := f.retryBlock()
	switch {
	case c == nil || c.Request == nil || types.IsSkipRetryError(err):
		stop.Reason = "non_retryable_error"
	case remaining <= 0:
		stop.Reason = "attempt_budget_exhausted"
	case block != "":
		stop.Reason = block
	case f.kind == errH2Stalled && c.GetBool(h2RiskUsed):
		stop.Reason = "isolation_replay_exhausted"
	default:
		if _, pinned, _ := GetChannelConstraints(c).ResolvedPin(); pinned {
			stop.Reason = "pinned_channel"
			return stop
		}
		storage, _ := c.Get(common.KeyBodyStorage)
		if _, ok := storage.(common.BodyStorage); !ok {
			stop.Reason = "request_not_replayable"
			return stop
		}
		return PolicyDecision{Action: "retry", Source: "local", Reason: string(err.GetErrorCode())}
	}
	return stop
}

func PrepareHTTP2Retry(c *gin.Context, id int, err *types.NewAPIError) {
	var failure *h2Failure
	if !errors.As(err, &failure) {
		return
	}
	GetChannelConstraints(c).AddFilter(dto.ChannelFilter{Kind: dto.FilterExcludeChannel, ChannelIDs: []int{id}})
	c.Set(h2Pending, failure)
}

// Commit only after selection of a different eligible channel and successful
// body reconstruction. A late successful upload before handoff vetoes replay.
func CommitHTTP2Retry(c *gin.Context, id int) *types.NewAPIError {
	value, _ := c.Get(h2Pending)
	f, _ := value.(*h2Failure)
	if f == nil {
		return nil
	}
	if cause := c.Request.Context().Err(); cause != nil {
		return DownstreamCanceledError(cause)
	}
	for _, filter := range GetChannelConstraints(c).Filters {
		if filter.Kind == dto.FilterExcludeChannel && slices.Contains(filter.ChannelIDs, id) {
			return HTTP2RelayError(f)
		}
	}
	if f.retryBlock() != "" || relayResponseBlocksRetry(c) {
		return HTTP2RelayError(f)
	}
	if f.kind == errH2Stalled {
		if c.GetBool(h2RiskUsed) {
			return HTTP2RelayError(f)
		}
		c.Set(h2RiskUsed, true)
		common.RecordShardTiming(f.send.parent, map[string]any{"isolation_next_channel": id, "isolation_risk": "possible_duplicate"})
	}
	c.Set(h2Pending, nil)
	return nil
}
