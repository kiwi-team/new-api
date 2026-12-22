package helper

import (
	"bytes"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

// Observe the final wire representation, including model ID normalization
// and reply checks. A racing channel installs this on the winner's output.
type MessageIDWriter struct {
	gin.ResponseWriter
	Context  *gin.Context
	partial  []byte
	skipLine bool
	found    bool
}

func (w *MessageIDWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *MessageIDWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	if n > 0 && err == nil && !w.found {
		w.observe(data[:n])
	}
	return n, err
}

func (w *MessageIDWriter) WriteString(data string) (int, error) {
	n, err := w.ResponseWriter.WriteString(data)
	if n > 0 && err == nil && !w.found {
		w.observe(common.StringToByteSlice(data[:n]))
	}
	return n, err
}

func (w *MessageIDWriter) observe(data []byte) {
	// Non-streaming handlers write the serialized JSON in a single call.
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		w.found = common.CaptureClientMessageID(w.Context, data)
		return
	}
	// SSE prefixes, payloads and line endings can arrive in separate writes.
	// Keep only a bounded fragment, never a second copy of the whole stream.
	const maxFragment = 8192
	for len(data) != 0 {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		data = rest
		if w.skipLine {
			w.skipLine = !complete
			continue
		}
		if len(w.partial) > 0 {
			line = append(w.partial, line...)
			w.partial = nil
		}
		if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			payload = bytes.TrimSpace(payload)
			if len(payload) != 0 && payload[0] == '{' && (complete || payload[len(payload)-1] == '}') && common.CaptureClientMessageID(w.Context, payload) {
				w.found = true
				return
			}
		}
		if !complete {
			if len(line) > maxFragment {
				w.skipLine = true
			} else {
				w.partial = bytes.Clone(line)
			}
		}
	}
}
