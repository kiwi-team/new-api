package helper

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

// ScanTextStream holds only the upstream protocol's setup events. Detect a
// rejection before conversion can emit a synthetic message or bill the stream.
// A successful start, an unknown event or the buffer limit commits the attempt.
func ScanTextStream(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, upstream types.RelayFormat, handle func(string, *StreamResult), opts ...StreamScannerOption) *types.NewAPIError {
	if !info.RetryBeforeOutput {
		StreamScannerHandler(c, resp, info, handle, opts...)
		return nil
	}

	var pending []string
	var rejection *types.NewAPIError
	pendingBytes := 0
	committed := false
	flush := func(sr *StreamResult) {
		for _, data := range pending {
			handle(data, sr)
			if sr.IsStopped() {
				break
			}
		}
		pending = nil
	}
	scanStream(c, resp, info, func(frame sseFrame, sr *StreamResult) {
		data := frame.data
		if !committed {
			setup, err := frame.textStreamStart(upstream)
			if err != nil {
				rejection = err
				sr.Stop(err)
				return
			}
			if setup && len(pending) < 8 && pendingBytes+len(data) <= 256<<10 {
				pending = append(pending, data)
				pendingBytes += len(data)
				return
			}
			committed = true
			flush(sr)
			if sr.IsStopped() {
				return
			}
		}
		handle(data, sr)
	}, opts...)
	// An EOF without an explicit error retains the protocol's original
	// delivery and settlement behavior. All scanner writers have joined.
	if rejection == nil && len(pending) > 0 {
		flush(newStreamResult(info.StreamStatus))
	}
	return rejection
}

func (frame sseFrame) textStreamStart(format types.RelayFormat) (bool, *types.NewAPIError) {
	data := frame.data
	var setup bool
	var upstream *types.OpenAIError
	switch format {
	case types.RelayFormatOpenAI:
		setup, upstream = frame.chatStreamStart()
	case types.RelayFormatOpenAIResponses:
		setup, upstream = frame.responsesStreamStart()
	case types.RelayFormatClaude:
		setup, upstream = frame.claudeStreamStart()
	case types.RelayFormatGemini:
		// Only an explicit error before any candidate can be replayed.
		if !ojson.Get(data, "candidates.0").Exists() && !ojson.Get(data, "usageMetadata").Exists() {
			upstream = frame.streamEventError()
		}
	}
	if upstream == nil {
		return setup, nil
	}
	status := streamErrorStatus(data, upstream)
	if upstream.Message == "" {
		upstream.Message = http.StatusText(status)
	}
	var rejection *types.NewAPIError
	if format == types.RelayFormatClaude {
		rejection = types.WithClaudeError(types.ClaudeError{Type: upstream.Type, Message: upstream.Message}, status)
	} else {
		rejection = types.WithOpenAIError(*upstream, status)
	}
	rejection.UpstreamStatusCode = http.StatusOK
	return false, rejection
}

func (frame sseFrame) chatStreamStart() (bool, *types.OpenAIError) {
	var chunk struct {
		Choices []struct {
			Delta        map[string]any `json:"delta"`
			Text         string         `json:"text"`
			Message      any            `json:"message"`
			FinishReason string         `json:"finish_reason"`
			Error        any            `json:"error"`
		} `json:"choices"`
		Usage *dto.Usage `json:"usage"`
	}
	if common.UnmarshalJsonStr(frame.data, &chunk) != nil {
		return false, frame.streamEventError()
	}
	if dto.HasOpenAIUsageTokens(chunk.Usage) {
		return false, nil
	}
	// Any choice with output commits the whole stream. Treat unknown nonempty
	// delta fields conservatively, including signatures, refusal and media.
	var failure *types.OpenAIError
	for _, choice := range chunk.Choices {
		if choice.Text != "" || choice.Message != nil {
			return false, nil
		}
		for key, value := range choice.Delta {
			if key == "role" || value == nil || value == "" {
				continue
			}
			if list, ok := value.([]any); ok && len(list) == 0 {
				continue
			}
			return false, nil
		}
		switch choice.FinishReason {
		case "":
		case "error":
			failure = &types.OpenAIError{Code: "error"}
		default:
			return false, nil
		}
		if choice.Error != nil {
			failure = dto.GetOpenAIError(choice.Error)
		}
	}
	if err := frame.streamEventError(); err != nil {
		return false, err
	}
	return chunk.Choices != nil, failure
}

func (frame sseFrame) claudeStreamStart() (bool, *types.OpenAIError) {
	data := frame.data
	switch ojson.Get(data, "type").Str {
	case "ping":
		return true, nil
	case "message_start":
		// Claude reports prompt counts and an initial output token on
		// message_start before emitting any content blocks.
		message := ojson.Get(data, "message")
		content := message.Get("content")
		empty := !content.Exists() || content.IsArray() && len(content.Array()) == 0
		return message.IsObject() && empty && message.Get("stop_reason").Str == "" &&
			message.Get("usage.output_tokens").Int() <= 1, nil
	case "content_block_start", "content_block_delta":
		block := ojson.Get(data, "content_block")
		if !block.Exists() {
			block = ojson.Get(data, "delta")
		}
		switch block.Get("type").Str {
		case "text", "text_delta", "thinking", "thinking_delta":
			return block.Get("text").Str == "" && block.Get("thinking").Str == "" && block.Get("signature").Str == "", nil
		default:
			return false, nil
		}
	}
	return false, frame.streamEventError()
}

func (frame sseFrame) responsesStreamStart() (bool, *types.OpenAIError) {
	var event struct {
		dto.ResponsesStreamResponse
		Code dto.StringValue `json:"code"`
	}
	if common.UnmarshalJsonStr(frame.data, &event) != nil {
		return false, frame.streamEventError()
	}
	if event.Delta != "" || event.Text != nil && *event.Text != "" || event.Arguments != nil || event.Input != nil {
		return false, nil
	}
	if event.Item != nil && (event.Item.Type != "message" || len(event.Item.Content) != 0) {
		return false, nil
	}
	if event.Part != nil && (event.Part.Type != "output_text" || event.Part.Text != "") {
		return false, nil
	}
	if response := event.Response; response != nil {
		if len(response.Output) != 0 || dto.HasOpenAIUsageTokens(response.Usage) {
			return false, nil
		}
		if err := response.GetOpenAIError(); err != nil {
			return false, err
		}
	}
	if err := frame.streamEventError(); err != nil {
		return false, err
	}
	switch event.Type {
	case "response.created", "response.queued", "response.in_progress", "response.output_text.delta":
		return true, nil
	case "response.output_item.added":
		return event.Item != nil, nil
	case "response.content_part.added":
		return event.Part != nil, nil
	default:
		return false, nil
	}
}

func (frame sseFrame) streamEventError() *types.OpenAIError {
	data := frame.data
	if frame.namedError && !kitutil.Valid(common.StringToByteSlice(data)) {
		return &types.OpenAIError{Message: data}
	}
	if err := dto.GetOpenAIError(ojson.Get(data, "error").Value()); err != nil {
		return err
	}
	kind := ojson.Get(data, "type").Str
	code, message := ojson.Get(data, "code").String(), ojson.Get(data, "message").Str
	switch kind {
	case "error", "response.error", "response.failed":
	case "rate_limit_error", "overloaded_error":
		return &types.OpenAIError{Type: kind, Code: code, Message: message}
	default:
		if !frame.namedError && ojson.Get(data, "response.status").Str != "failed" && !(kind == "" && code != "" && message != "") {
			return nil
		}
	}
	return &types.OpenAIError{Code: code, Message: message, Param: ojson.Get(data, "param").Str}
}

// Prefer an explicit provider status for the existing relay retry policy.
// The HTTP response carrying these error events was itself successful.
func streamErrorStatus(data string, upstream *types.OpenAIError) int {
	for _, path := range []string{
		"status_code", "status", "error.status_code", "error.status",
		"response.error.status_code", "response.error.status", "response.error.code", "error.code", "code",
	} {
		if code := ojson.Get(data, path).Int(); code >= 400 && code <= 599 {
			return int(code)
		}
	}
	for _, value := range []string{fmt.Sprint(upstream.Code), upstream.Type} {
		switch strings.ToLower(value) {
		case "rate_limit_exceeded", "rate_limit_error", "rate_limit", "ratelimitreached", "ratelimitexceeded", "too_many_requests", "resource_exhausted":
			return http.StatusTooManyRequests
		}
	}
	// Azure can report token throttling with just the message.
	if strings.Contains(strings.ToLower(upstream.Message), "exceeded token rate limit") {
		return http.StatusTooManyRequests
	}
	return http.StatusBadGateway
}
