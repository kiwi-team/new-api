package common

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

// ResponseIDs belongs to one channel attempt. Keep a value snapshot when a
// failed attempt will be logged after the next one has already started.
type ResponseIDs struct {
	UpstreamRequestID string
	UpstreamMessageID string
	MessageID         string
}

const (
	upstreamMessageIDKey = "upstream_message_id"
	clientMessageIDKey   = "client_message_id"
)

func ResetResponseIDs(c *gin.Context) {
	c.Set(UpstreamRequestIdKey, "")
	c.Set(upstreamMessageIDKey, "")
	c.Set(clientMessageIDKey, "")
}

func GetResponseIDs(c *gin.Context) ResponseIDs {
	return ResponseIDs{
		UpstreamRequestID: c.GetString(UpstreamRequestIdKey),
		UpstreamMessageID: c.GetString(upstreamMessageIDKey),
		MessageID:         c.GetString(clientMessageIDKey),
	}
}

// A Responses event identifies the response, not its output item. Likewise
// Claude's message_start carries the message ID separately from tool blocks.
func responseMessageID(data []byte) string {
	var id string
	switch typ := ojson.GetBytesNoCopy(data, "type").Str; {
	case typ == "message_start":
		id = ojson.GetBytesNoCopy(data, "message.id").Str
	case strings.HasPrefix(typ, "response."):
		id = ojson.GetBytesNoCopy(data, "response.id").Str
	case strings.HasPrefix(typ, "content_block_"), typ == "message_delta", typ == "message_stop", typ == "ping":
		return ""
	default:
		id = ojson.GetBytesNoCopy(data, "id").Str
		if id == "" {
			id = ojson.GetBytesNoCopy(data, "responseId").Str
		}
	}
	return id
}

// Reject malformed IDs instead of truncating two distinct IDs to the
// same value or losing the entire log row on insert.
func validMessageID(id string) bool {
	return id != "" && len(id) <= 191 && utf8.ValidString(id) && strings.IndexFunc(id, unicode.IsControl) < 0 && strings.TrimSpace(id) != ""
}

func CaptureUpstreamMessageID(c *gin.Context, data []byte) {
	if c.GetString(upstreamMessageIDKey) != "" {
		return
	}
	RecordUpstreamMessageID(c, responseMessageID(data))
}

// RecordUpstreamMessageID also accepts IDs decoded by provider-specific DTOs.
func RecordUpstreamMessageID(c *gin.Context, id string) {
	if validMessageID(id) && c.GetString(upstreamMessageIDKey) == "" {
		c.Set(upstreamMessageIDKey, strings.Clone(id))
	}
}

func CaptureClientMessageID(c *gin.Context, data []byte) bool {
	if c.GetString(clientMessageIDKey) != "" {
		return true
	}
	if id := responseMessageID(data); validMessageID(id) {
		c.Set(clientMessageIDKey, strings.Clone(id))
		return true
	}
	return false
}
