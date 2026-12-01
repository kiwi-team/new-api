package relay

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

// Normalize the client protocol after the channel has converted its response.
// Each channel attempt owns its writer, including when attempts race.
func normalizeModelReply(c *gin.Context, format relaycommon.ReplyIDFormat) func() {
	w := &modelReplyWriter{
		ResponseWriter: c.Writer,
		ctx:            c,
		format:         format,
		messages:       c.Request.URL.Path == "/v1/messages",
	}
	c.Writer = w
	return func() {
		if len(w.partialLine) != 0 {
			if err := w.writeLine(w.partialLine); err != nil {
				logger.LogError(c, common.LogText("failed to write final %s response line: %s", format, err))
			}
		}
		c.Writer = w.ResponseWriter
	}
}

type modelReplyWriter struct {
	gin.ResponseWriter
	ctx         *gin.Context
	format      relaycommon.ReplyIDFormat
	messages    bool
	id          string
	partialLine []byte
}

func (w *modelReplyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *modelReplyWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func (w *modelReplyWriter) Write(p []byte) (int, error) {
	if w.Status() >= http.StatusBadRequest {
		return w.ResponseWriter.Write(p)
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		// The chat and messages handlers write the serialized JSON body in one call.
		body, err := w.rewriteID(p, false)
		if err != nil {
			return 0, err
		}
		if len(body) != len(p) && w.Header().Get("Content-Length") != "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
		if err := w.writeBytes(body); err != nil {
			return 0, err
		}
		return len(p), nil
	}

	// The data prefix, payload and newline can arrive in separate writes.
	// Forward each complete line immediately, including heartbeat comments.
	size := len(p)
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			w.partialLine = append(w.partialLine, p...)
			break
		}
		line := p[:end+1]
		if len(w.partialLine) > 0 {
			line = append(w.partialLine, line...)
			w.partialLine = nil
		}
		if err := w.writeLine(line); err != nil {
			return 0, err
		}
		p = p[end+1:]
	}
	return size, nil
}

func (w *modelReplyWriter) writeLine(line []byte) error {
	payload, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return w.writeBytes(line)
	}
	data := bytes.TrimSpace(payload)
	if len(data) == 0 || data[0] != '{' {
		return w.writeBytes(line)
	}
	rewritten, err := w.rewriteID(data, true)
	if err != nil {
		return err
	}
	if bytes.Equal(data, rewritten) {
		return w.writeBytes(line)
	}
	return w.writeBytes(bytes.Replace(line, data, rewritten, 1))
}

func (w *modelReplyWriter) writeBytes(p []byte) error {
	n, err := w.ResponseWriter.Write(p)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}

func (w *modelReplyWriter) rewriteID(data []byte, stream bool) ([]byte, error) {
	path := "id"
	if w.messages {
		switch ojson.GetBytesNoCopy(data, "type").Str {
		case "message_start":
			if !stream || !ojson.GetBytesNoCopy(data, "message").IsObject() {
				return data, nil
			}
			path = "message.id"
		case "message":
			if stream {
				return data, nil
			}
		default:
			return data, nil
		}
	} else {
		object := ojson.GetBytesNoCopy(data, "object").Str
		if object != "chat.completion" && object != "chat.completion.chunk" && !ojson.GetBytesNoCopy(data, "choices").IsArray() {
			return data, nil
		}
	}
	if ojson.GetBytesNoCopy(data, "error").Type != ojson.Null || !ojson.ValidBytes(data) {
		return data, nil
	}
	original := ojson.GetBytesNoCopy(data, path).Str
	if w.id == "" {
		w.id = w.format.Normalize(original)
		if original != w.id {
			logger.LogInfo(w.ctx, common.LogText("normalized %s response ID from %.128q to %s", w.format, original, w.id))
		}
	}
	if original == w.id {
		return data, nil
	}
	return ojson.SetBytes(data, path, w.id)
}
