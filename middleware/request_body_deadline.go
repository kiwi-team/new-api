package middleware

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-gonic/gin"
)

// Start the budget on the first raw read. Cached replays, inference and
// streaming the response do not use this reader.
func guardRequestBody(c *gin.Context) *guardedRequestBody {
	if c.Request.Body == http.NoBody || (common.RequestBodyIdleLimit <= 0 && common.RequestBodyTotalLimit <= 0 &&
		common.RequestUploadTotalLimit <= 0 && common.RequestBodySlowThreshold <= 0) {
		return nil
	}
	total := common.RequestBodyTotalLimit
	typ := strings.ToLower(c.ContentType())
	if strings.HasPrefix(typ, "multipart/") || strings.HasPrefix(typ, "audio/") || strings.HasPrefix(typ, "video/") ||
		strings.HasPrefix(typ, "image/") || typ == "application/octet-stream" {
		total = common.RequestUploadTotalLimit
	}
	if total <= 0 && common.RequestBodyIdleLimit <= 0 && common.RequestBodySlowThreshold <= 0 {
		return nil
	}
	body := &guardedRequestBody{
		ReadCloser: c.Request.Body, ctx: c.Request.Context(), controller: http.NewResponseController(c.Writer),
		length: c.Request.ContentLength, total: total, idle: common.RequestBodyIdleLimit, slow: common.RequestBodySlowThreshold,
	}
	c.Request.Body = body
	return body
}

type guardedRequestBody struct {
	io.ReadCloser
	ctx               context.Context
	controller        *http.ResponseController
	total, idle, slow time.Duration
	length            int64

	mu                              sync.Mutex
	started, lastProgress, deadline time.Time
	bytes                           int64
	warning                         *time.Timer
	inRead, done                    bool
}

func (b *guardedRequestBody) warn() {
	b.mu.Lock()
	if b.done {
		b.mu.Unlock()
		return
	}
	elapsed, idle, bytes, reading := time.Since(b.started), time.Since(b.lastProgress), b.bytes, b.inRead
	b.mu.Unlock()
	logger.LogWarn(b.ctx, common.LogText("slow request body: server_port=%d elapsed_ms=%d idle_ms=%d bytes=%d content_length=%d in_read=%t",
		common.RequestServerPort(b.ctx), elapsed.Milliseconds(), idle.Milliseconds(), bytes, b.length, reading))
}

func (b *guardedRequestBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.done {
		b.mu.Unlock()
		return b.ReadCloser.Read(p)
	}
	if b.started.IsZero() {
		b.started = time.Now()
		b.lastProgress = b.started
		if b.slow > 0 {
			b.warning = time.AfterFunc(b.slow, b.warn)
		}
	}
	var next time.Time
	if b.total > 0 {
		next = b.started.Add(b.total)
	}
	if b.idle > 0 && (next.IsZero() || b.lastProgress.Add(b.idle).Before(next)) {
		next = b.lastProgress.Add(b.idle)
	}
	if !next.Equal(b.deadline) {
		if err := b.controller.SetReadDeadline(next); err != nil {
			// A custom ResponseWriter can lack deadline support. Avoid retrying
			// a failed operation on every chunk.
			b.idle, b.total = 0, 0
			logger.LogWarn(b.ctx, common.LogText("cannot set request body read deadline: %s", err.Error()))
		} else {
			b.deadline = next
		}
	}
	b.inRead = true
	b.mu.Unlock()

	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	b.inRead = false
	if n > 0 {
		b.bytes += int64(n)
		b.lastProgress = time.Now()
	}
	complete := err == io.EOF || b.length > 0 && b.bytes >= b.length
	if complete || err != nil {
		// Leave an expired deadline in place until Close so net/http cannot
		// block again trying to drain a timed-out HTTP/1 request.
		b.finishLocked(complete)
	}
	b.mu.Unlock()
	return n, err
}

func (b *guardedRequestBody) finishLocked(clear bool) {
	b.done = true
	if b.warning != nil {
		b.warning.Stop()
		b.warning = nil
	}
	if clear && !b.deadline.IsZero() {
		_ = b.controller.SetReadDeadline(time.Time{})
		b.deadline = time.Time{}
	}
}

func (b *guardedRequestBody) finish() {
	b.mu.Lock()
	b.finishLocked(true)
	b.mu.Unlock()
}

func (b *guardedRequestBody) Close() error {
	err := b.ReadCloser.Close()
	b.finish()
	return err
}
