package common

import (
	"context"
	"errors"
	"io"
	"net"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
)

const (
	RequestBodyTimeout     = "request_body_timeout"
	RequestBodyTooLarge    = "request_body_too_large"
	RequestJSONInvalid     = "request_json_invalid"
	RequestSchemaInvalid   = "request_schema_invalid"
	KeyRequestFailureClass = "request_failure_class"
)

// RequestBodyReadError only reports a failed capture. Optional decodes (such as
// auth tag extraction) must never turn a readable body into a failed upload.
func RequestBodyReadError(c *gin.Context) error {
	value, _ := c.Get(keyBodyReadError)
	err, _ := value.(error)
	return err
}

func RequestBodyErrorClass(err error) string {
	var timeout net.Error
	switch {
	case err == nil:
		return ""
	case IsRequestBodyTooLargeError(err):
		return RequestBodyTooLarge
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return RequestBodyTimeout
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "request_body_unexpected_eof"
	case errors.Is(err, context.Canceled):
		return "request_body_canceled"
	default:
		return "request_body_read_failed"
	}
}

// Classify only a rejected payload. An EOF from the JSON decoder on an already
// captured body is a syntax failure, not a transport interruption.
func RequestPayloadErrorClass(c *gin.Context, err error) string {
	if readErr := RequestBodyReadError(c); readErr != nil {
		return RequestBodyErrorClass(readErr)
	}
	if IsRequestBodyTooLargeError(err) {
		return RequestBodyTooLarge
	}
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return RequestJSONInvalid
	}
	return RequestSchemaInvalid
}

// MarkRequestFailure is called only when rejecting a request. Provider-facing
// error types remain independent of the diagnostic code stored in error_logs.
func MarkRequestFailure(c *gin.Context, class string) {
	c.Set(KeyRequestFailureClass, class)
	if t := TimingFromContext(RequestContext(c)); t != nil {
		t.mu.Lock()
		t.ingress.failure = class
		t.mu.Unlock()
	}
}
