package service

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service/alerting"

	"github.com/gin-gonic/gin"
)

// BeginAlertTaskAttempt is called after resolving an original task's channel,
// immediately before a new submission. Polling and downloads do not call it.
func BeginAlertTaskAttempt(c *gin.Context, channelID int, routingModel string) (*common.AlertSpan, error) {
	if err := model.CheckChannelModelAvailability(c.Request.Context(), channelID, routingModel); err != nil {
		return nil, err
	}
	if !common.AlertCollectionEnabled() {
		return nil, nil
	}
	key, version := alerting.ChannelIdentity(channelID, routingModel)
	_, span := common.BeginAlertSpan(c.Request.Context(), common.AlertHealthEvent{Layer: "channel_attempt", UserID: c.GetInt("id"), TokenID: c.GetInt("token_id"), ChannelID: channelID, Model: key, ConfigVersion: version, RequestID: c.GetString(common.RequestIdKey), Protocol: "midjourney", SampleClass: "production", AttributionCovered: true})
	return span, nil
}

func alertFailureOutcome(status int, err error) string {
	if status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout {
		return "timeout"
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return "timeout"
	}
	return "failure"
}

func AlertTaskOutcome(info *relaycommon.RelayInfo, taskErr *dto.TaskError) string {
	if info.AlertUpstreamErrorStatus != 0 {
		return alertFailureOutcome(info.AlertUpstreamErrorStatus, nil)
	}
	if taskErr == nil {
		return "success"
	}
	if taskErr.LocalError || errors.Is(taskErr.Error, context.Canceled) {
		return "ignored"
	}
	switch types.ErrorCode(taskErr.Code) {
	case types.ErrorCodeInsufficientUserQuota, types.ErrorCodePreConsumeTokenQuotaFailed:
		// Pre-consumption can reject a task before it reaches the provider.
		return "ignored"
	}
	return alertFailureOutcome(taskErr.StatusCode, taskErr.Error)
}

// FinishMidjourneyAttempt uses the provider's submission decision for both
// channel and request metrics, including business errors returned with HTTP 200.
func FinishMidjourneyAttempt(c *gin.Context, span *common.AlertSpan, response *dto.MidjourneyResponseWithStatusCode, err error) bool {
	accepted := RecordMidjourneyPolicyResponse(c, response, err)
	outcome := "failure"
	switch {
	case accepted:
		outcome = "success"
	case errors.Is(err, context.Canceled):
		outcome = "ignored"
	case response != nil:
		outcome = alertFailureOutcome(response.StatusCode, err)
	}
	span.End(c.Request.Context(), outcome)
	c.Set("alert_outcome", outcome)
	return accepted
}

// AlertRelayOutcome counts a provider rejection even when a client disconnects
// after the reply. Performance reporting has a different sampling policy.
func AlertRelayOutcome(ctx context.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) string {
	if info != nil {
		if info.AlertUpstreamErrorStatus != 0 {
			return alertFailureOutcome(info.AlertUpstreamErrorStatus, nil)
		}
		stream := info.StreamStatus.OutcomeSnapshot()
		if stream.Response == relaycommon.ResponseOutcomeFailed {
			return alertFailureOutcome(stream.ErrorStatus, nil)
		}
		if info.PerformanceBusinessRejection || stream.Response == relaycommon.ResponseOutcomeIncomplete &&
			(stream.IncompleteReason == "content_filter" || stream.IncompleteReason == "safety" || stream.IncompleteReason == "content_policy_violation") {
			return "failure"
		}
	}
	for providerErr := apiErr; providerErr != nil; {
		if providerErr.UpstreamStatusCode != 0 {
			return alertFailureOutcome(providerErr.UpstreamStatusCode, nil)
		}
		if providerErr.LocalError {
			return "ignored"
		}
		var inner *types.NewAPIError
		if errors.As(providerErr.Unwrap(), &inner) && inner != providerErr {
			providerErr = inner
			continue
		}
		if !errors.Is(providerErr, context.Canceled) && RelayErrorSource(providerErr) == "upstream" {
			return alertFailureOutcome(providerErr.StatusCode, providerErr.Err)
		}
		break
	}
	outcome := perfmetrics.ClassifyRelayOutcome(ctx, info, apiErr)
	if outcome != perfmetrics.OutcomeFailure {
		return string(outcome)
	}
	if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	if info != nil && info.StreamStatus.OutcomeSnapshot().EndReason == relaycommon.StreamEndReasonTimeout {
		return "timeout"
	}
	if apiErr != nil {
		return alertFailureOutcome(apiErr.StatusCode, apiErr.Err)
	}
	return "failure"
}
