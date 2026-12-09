package service

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"

	"github.com/gin-gonic/gin"
)

const maxUpstreamRequestIdLength = 128

// CaptureUpstreamRequestId records the first recognized upstream request ID
// using a stable, channel-aware priority. The logs column is varchar(128), so
// oversized values are ignored instead of making the whole log insert fail.
func CaptureUpstreamRequestId(c *gin.Context, header http.Header, channelType int) string {
	headerNames := []string{common.RequestIdKey}
	switch channelType {
	case constant.ChannelTypeAzure:
		headerNames = append(headerNames, "Apim-Request-Id", "X-Ms-Request-Id")
	case constant.ChannelTypeAnthropic:
		headerNames = append(headerNames, "Request-Id")
	case constant.ChannelTypeAws:
		headerNames = append(headerNames, "X-Amzn-RequestId", "X-Amz-Request-Id", "Request-Id")
	case constant.ChannelTypeVolcEngine:
		headerNames = append(headerNames, "X-Tt-Logid")
	}
	headerNames = append(headerNames,
		"X-Shellapi-Request-Id",
		"X-Request-Id",
		"Request-Id",
		"Apim-Request-Id",
		"X-Ms-Request-Id",
		"X-Amzn-RequestId",
		"X-Amz-Request-Id",
		"X-Tt-Logid",
	)

	upstreamRequestId := ""
	for _, headerName := range headerNames {
		value := strings.TrimSpace(header.Get(headerName))
		if value == "" {
			continue
		}
		if len(value) > maxUpstreamRequestIdLength {
			logger.LogWarn(c, "ignored oversized upstream request id from header %s: length=%d", headerName, len(value))
			continue
		}
		upstreamRequestId = value
		break
	}
	if c != nil {
		c.Set(common.UpstreamRequestIdKey, upstreamRequestId)
	}
	return upstreamRequestId
}

func CloseResponseBodyGracefully(httpResponse *http.Response) {
	if httpResponse == nil || httpResponse.Body == nil {
		return
	}
	err := httpResponse.Body.Close()
	if err != nil {
		common.SysError(common.LogText("failed to close response body: %s", err.Error()))
	}
}

// JSONOrTextContentType labels a raw API body using only the bytes the client receives.
func JSONOrTextContentType(body []byte) string {
	if ojson.ValidBytes(body) {
		return "application/json"
	}
	return "text/plain"
}

func IOCopyBytesGracefully(c *gin.Context, src *http.Response, data []byte) {
	if c.Writer == nil {
		return
	}

	body := io.NopCloser(bytes.NewBuffer(data))

	// Upstream headers are for internal diagnostics only. The response format
	// defaults to JSON unless the gateway handler selected another format.
	if src != nil {
		CaptureUpstreamRequestId(c, src.Header, common.GetContextKeyInt(c, constant.ContextKeyChannelType))
	}
	if c.Writer.Header().Get("Content-Type") == "" {
		c.Header("Content-Type", "application/json")
	}

	// set Content-Length header manually BEFORE calling WriteHeader
	c.Writer.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))

	// 上游数据已就绪、即将开始向客户端发送（写出 body 之前），单位：秒
	c.Writer.Header().Set("X-Finished-At", fmt.Sprintf("%d", common.GetTimestamp()))

	// Write header with status code (this sends the headers)
	if src != nil {
		c.Writer.WriteHeader(src.StatusCode)
	} else {
		c.Writer.WriteHeader(http.StatusOK)
	}

	_, err := io.Copy(c.Writer, body)
	if err != nil {
		logger.LogError(c, common.LogText("failed to copy response body: %s", err.Error()))
	}
	c.Writer.Flush()
}
