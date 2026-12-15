package middleware

import (
	"errors"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func abortWithOpenAiMessage(c *gin.Context, statusCode int, message string, code ...types.ErrorCode) {
	codeStr := ""
	if len(code) > 0 {
		codeStr = string(code[0])
	}
	userId := c.GetInt("id")
	service.RecordRequestError(c, types.NewOpenAIError(errors.New(message), types.ErrorCode(codeStr), statusCode))
	_, preparedPluginRoute := c.Get(pluginruntime.ContextKeyRouteRequest)
	if !preparedPluginRoute || !RespondTaskPluginError(c, &dto.TaskError{
		Code:       codeStr,
		Message:    message,
		StatusCode: statusCode,
	}) {
		c.JSON(statusCode, gin.H{
			"error": gin.H{
				"message": service.ClientErrorMessage(c, message),
				"type":    "new_api_error",
				"code":    codeStr,
			},
		})
	}
	c.Abort()
	logger.LogError(c.Request.Context(), common.LogText("user %d | %s", userId, message))
}

func invalidRequestStatus(err error) int {
	switch common.RequestBodyErrorClass(err) {
	case common.RequestBodyTooLarge:
		return http.StatusRequestEntityTooLarge
	case common.RequestBodyTimeout:
		return http.StatusRequestTimeout
	}
	return http.StatusBadRequest
}

// RejectFailedRequestBody runs after token checks and before routing. The
// optional tag probe can discover a transport error before the main parser.
func RejectFailedRequestBody(c *gin.Context) {
	if err := common.RequestBodyReadError(c); err != nil {
		abortRequestBody(c, err)
		return
	}
	c.Next()
}

func abortRequestBody(c *gin.Context, err error) {
	class := common.RequestBodyErrorClass(err)
	common.MarkRequestFailure(c, class)
	status := invalidRequestStatus(err)
	key := i18n.MsgRelayBodyInterrupted
	if status == http.StatusRequestTimeout {
		key = i18n.MsgRelayBodyTimeout
	}
	if c.Request.URL.Path == "/v1/messages" {
		message := i18n.Translate(i18n.LangZhCN, key) + " / " + i18n.Translate(i18n.LangEn, key)
		if status == http.StatusRequestEntityTooLarge {
			message = i18n.Translate(i18n.LangZhCN, i18n.MsgRelayInvalidRequestFormat) + " / " +
				i18n.Translate(i18n.LangEn, i18n.MsgRelayInvalidRequestFormat) + ": " + err.Error()
		}
		abortClaudeInvalidRequest(c, status, message)
		return
	}
	message := i18n.T(c, key)
	if status == http.StatusRequestEntityTooLarge {
		message = i18n.T(c, i18n.MsgDistributorInvalidRequest, map[string]any{"Error": err.Error()})
	}
	abortWithOpenAiMessage(c, status, message, types.ErrorCode(class))
}

func abortWithMidjourneyMessage(c *gin.Context, statusCode int, code int, description string) {
	service.RecordRequestError(c, types.NewOpenAIError(errors.New(description), types.ErrorCodeBadResponseStatusCode, statusCode))
	c.JSON(statusCode, gin.H{
		"description": service.ClientErrorMessage(c, description),
		"type":        "toio_api_error",
		"code":        code,
	})
	c.Abort()
	logger.LogError(c.Request.Context(), description)
}
