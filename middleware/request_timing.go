package middleware

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-gonic/gin"
)

var albTimingRootPattern = regexp.MustCompile(`^1-[0-9a-fA-F]{8}-[0-9a-fA-F]{24}$`)

// RequestTiming must be installed before recovery and before any routes.
func RequestTiming() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !common.RequestTimingEnabled || common.TimingFromContext(c.Request.Context()) != nil {
			c.Next()
			return
		}
		traceRoot := ""
		for item := range strings.SplitSeq(c.GetHeader("X-Amzn-Trace-Id"), ";") {
			if value, ok := strings.CutPrefix(strings.TrimSpace(item), "Root="); ok && albTimingRootPattern.MatchString(value) {
				traceRoot = value
			}
		}
		emitTiming := common.RequestTimingLogEmitter(func(data string) {
			logger.LogInfo(context.Background(), data)
		})
		ctx, timing := common.NewRequestTiming(c.Request.Context(), c.GetString(common.RequestIdKey), traceRoot, emitTiming)
		c.Request = c.Request.WithContext(ctx)
		timing.TrackRequestBody(c.Request)
		stop := context.AfterFunc(ctx, func() { common.ObserveTimingCancellation(ctx) })
		writer := &timingResponseWriter{ResponseWriter: c.Writer, timing: timing, stop: stop}
		c.Writer = writer
		defer func() {
			stop()
			if ctx.Err() != nil {
				common.ObserveTimingCancellation(ctx)
			}
			c.Writer = writer.ResponseWriter
			if writer.hijacked {
				return
			}
			timing.Finish()
			if emitTiming == nil {
				return
			}
			snapshot := timing.Snapshot("request_end", c.Request.Context())
			snapshot["http_method"], snapshot["http_status_code"] = c.Request.Method, writer.Status()
			snapshot["route_pattern"], snapshot["request_path"] = c.FullPath(), c.FullPath()
			snapshot["request_kind"] = c.GetString(RouteTagKey)
			emitTiming(snapshot)
		}()
		c.Next()
	}
}

type timingResponseWriter struct {
	gin.ResponseWriter
	timing   *common.RequestTiming
	stop     func() bool
	hijacked bool
}

func (w *timingResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *timingResponseWriter) Write(data []byte) (int, error) {
	started := time.Now()
	n, err := w.ResponseWriter.Write(data)
	w.timing.ObserveDownstream("write", time.Since(started), n, err == nil, true)
	return n, err
}
func (w *timingResponseWriter) WriteString(data string) (int, error) {
	started := time.Now()
	n, err := w.ResponseWriter.WriteString(data)
	w.timing.ObserveDownstream("write", time.Since(started), n, err == nil, true)
	return n, err
}
func (w *timingResponseWriter) Flush() { _ = w.FlushError() }
func (w *timingResponseWriter) FlushError() error {
	started := time.Now()
	var err error
	observable := false
	if flusher, ok := w.ResponseWriter.(interface{ FlushError() error }); ok {
		observable = true
		err = flusher.FlushError()
	} else if ginWriter, ok := w.ResponseWriter.(interface{ Unwrap() http.ResponseWriter }); ok {
		// Gin's Flush commits the status but discards the socket flush error.
		// This middleware is installed directly on Gin's response writer.
		if flusher, ok := ginWriter.Unwrap().(interface{ FlushError() error }); ok {
			w.ResponseWriter.WriteHeaderNow()
			observable = true
			err = flusher.FlushError()
		}
	}
	if !observable {
		w.ResponseWriter.Flush()
	}
	w.timing.ObserveDownstream("flush", time.Since(started), 0, err == nil, observable)
	return err
}
func (w *timingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := w.ResponseWriter.Hijack()
	if err == nil {
		w.hijacked = true
		w.stop()
	}
	return conn, rw, err
}
func (w *timingResponseWriter) ReadFrom(reader io.Reader) (int64, error) {
	// Keep writes observable without counting ReaderFrom and Write twice.
	return io.Copy(struct{ io.Writer }{w}, reader)
}
