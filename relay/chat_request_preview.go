package relay

import (
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// ChatRequestPreview contains the final body before transport. The path retains
// protocol options such as Gemini's SSE action, without exposing credentials.
type ChatRequestPreview struct {
	Path  string
	Model string
	Body  []byte
}

// SupportsChatRequestPreview is limited to channels whose HTTP adaptor sends
// the prepared JSON unchanged. An SDK or plugin may rebuild it in DoRequest.
func SupportsChatRequestPreview(channelType int) bool {
	switch channelType {
	case constant.ChannelTypeOpenAI, constant.ChannelTypeAzure, constant.ChannelTypeCustom,
		constant.ChannelTypeOpenAIMax, constant.ChannelTypeAnthropic, constant.ChannelTypeGemini,
		constant.ChannelTypeOpenRouter, constant.ChannelTypeXinference, constant.ChannelTypeMistral,
		constant.ChannelTypeDeepSeek, constant.ChannelTypeMoonshot, constant.ChannelTypeXai, constant.ChannelTypeNewAPI:
		return true
	}
	return false
}

func PreviewChatRequest(c *gin.Context, info *relaycommon.RelayInfo) (*ChatRequestPreview, *types.NewAPIError) {
	if !SupportsChatRequestPreview(common.GetContextKeyInt(c, constant.ContextKeyChannelType)) {
		return nil, types.NewErrorWithStatusCode(errors.New("This channel does not support request preview"), types.ErrorCodeInvalidRequest, http.StatusBadRequest)
	}
	preview := &ChatRequestPreview{}
	if err := textHelper(c, info, preview); err != nil {
		return nil, err
	}
	return preview, nil
}

func (p *ChatRequestPreview) capture(adaptor channel.Adaptor, info *relaycommon.RelayInfo, reader io.Reader) *types.NewAPIError {
	target, err := adaptor.GetRequestURL(info)
	if err != nil {
		return types.NewError(err, types.ErrorCodeConvertRequestFailed)
	}
	u, err := url.Parse(target)
	if err != nil {
		return types.NewError(errors.New("Invalid upstream URL"), types.ErrorCodeConvertRequestFailed)
	}
	query := url.Values{}
	for _, key := range []string{"alt", "beta", "api-version"} {
		if value := u.Query().Get(key); value != "" {
			query.Set(key, value)
		}
	}
	u.RawQuery = query.Encode()
	p.Path = u.RequestURI()
	p.Body, err = io.ReadAll(reader)
	if err != nil {
		return types.NewError(err, types.ErrorCodeReadRequestBodyFailed)
	}
	p.Model = info.UpstreamModelName
	if info.GetFinalRequestRelayFormat() != types.RelayFormatGemini {
		if model := gjson.GetBytes(p.Body, "model"); model.Type == gjson.String {
			p.Model = model.String()
		}
	}
	return nil
}
