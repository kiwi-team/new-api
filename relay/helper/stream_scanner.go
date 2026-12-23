package helper

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"

	"github.com/gin-gonic/gin"
)

const (
	InitialScannerBufferSize    = 64 << 10 // 64KB (64*1024)
	DefaultMaxScannerBufferSize = 64 << 20 // 64MB (64*1024*1024) default SSE buffer size
	DefaultPingInterval         = 10 * time.Second
	// streamWriteTimeout bounds a write blocked on a client that stopped
	// reading so the unconditional wg.Wait() in cleanup can always finish.
	// Without it, a connected client with a full TCP buffer (no server
	// WriteTimeout) could hang the handler forever. StreamWriteBudget adds the
	// time a client reading at streamMinClientRate needs for the data.
	streamWriteTimeout  = 30 * time.Second
	streamMinClientRate = 8 << 10 // bytes per second
)

func getScannerBufferSize(maxBytes ...int) int {
	limit := DefaultMaxScannerBufferSize
	if constant.StreamScannerMaxBufferMB > 0 {
		limit = constant.StreamScannerMaxBufferMB << 20
	}
	if len(maxBytes) > 0 && maxBytes[0] > 0 {
		limit = min(limit, maxBytes[0])
	}
	return limit
}

// NewStreamScanner shares relay scanner configuration. Callers buffering bounded
// task state may additionally cap a line without increasing the configured limit.
func NewStreamScanner(reader io.Reader, maxBytes ...int) *bufio.Scanner {
	limit := getScannerBufferSize(maxBytes...)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, min(InitialScannerBufferSize, limit)), limit)
	return scanner
}

// StreamWriteBudget gives the writes of one stream a deadline of
// streamWriteTimeout past the time a client reading at streamMinClientRate
// needs for everything written so far. A fixed deadline per write cut slow
// clients off in the middle of a multi-megabyte image event, and the timeout
// looked like a client disconnect. The budget carries over between writes
// because the kernel can still hold megabytes of earlier writes and wakes a
// blocked writer only after a large part of them drains. A client that stops
// reading is still cut off once the budget runs out. Callers serialize writes.
type StreamWriteBudget struct {
	drainBy time.Time
}

// Deadline returns the write deadline for n more bytes written at now.
func (b *StreamWriteBudget) Deadline(now time.Time, n int) time.Time {
	if b.drainBy.Before(now) {
		b.drainBy = now
	}
	b.drainBy = b.drainBy.Add(time.Duration(n) * time.Second / streamMinClientRate)
	return b.drainBy.Add(streamWriteTimeout)
}

// streamResponseWriter sets the connection write deadline from its budget
// before every write. Writers that don't support deadlines (e.g. httptest
// recorders) are silently ignored.
type streamResponseWriter struct {
	gin.ResponseWriter
	budget StreamWriteBudget
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(w.budget.Deadline(time.Now(), len(p)))
	return w.ResponseWriter.Write(p)
}

func (w *streamResponseWriter) WriteString(s string) (int, error) {
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(w.budget.Deadline(time.Now(), len(s)))
	return w.ResponseWriter.WriteString(s)
}

// Unwrap lets http.ResponseController reach the connection.
func (w *streamResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// ExtendWriteDeadline bounds each individual write in the binary speech stream.
func ExtendWriteDeadline(c *gin.Context) {
	if c != nil && c.Writer != nil {
		_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(streamWriteTimeout))
	}
}

// StreamScannerOption customizes StreamScannerHandler behavior.
type StreamScannerOption func(*streamScannerConfig)

type streamScannerConfig struct {
	isFirstResponse func(data string) bool
	strictSSE       bool
}

// WithSSEFraming requires a blank line to dispatch an event, even if the
// provider omits the text/event-stream content type.
func WithSSEFraming() StreamScannerOption {
	return func(cfg *streamScannerConfig) { cfg.strictSSE = true }
}

// SSEScanner assembles data fields into events, bounding both lines and
// assembled payloads by the configured scanner limit.
type SSEScanner struct {
	// AllowJSONLines accepts standalone JSON objects from providers that
	// omit the blank separator between consecutive data fields.
	AllowJSONLines bool

	lines           *bufio.Scanner
	limit           int
	legacyTextLines bool
	firstLine       bool
	skipLF          bool
	hasData         bool
	namedError      bool
	data            strings.Builder
}

type sseFrame struct {
	data       string
	namedError bool
}

func NewSSEScanner(reader io.Reader, maxBytes ...int) *SSEScanner {
	r := &SSEScanner{
		lines:     NewStreamScanner(reader, maxBytes...),
		limit:     getScannerBufferSize(maxBytes...),
		firstLine: true,
	}
	r.lines.Split(r.splitLine)
	return r
}

// SSE accepts CR, LF and CRLF. Consume CR immediately so a CR-only event
// boundary never waits for the next upstream write.
func (r *SSEScanner) splitLine(data []byte, atEOF bool) (int, []byte, error) {
	start := 0
	if r.skipLF && len(data) > 0 {
		r.skipLF = false
		if data[0] == '\n' {
			start++
		}
	}
	if i := bytes.IndexAny(data[start:], "\r\n"); i >= 0 {
		end := start + i
		r.skipLF = data[end] == '\r'
		return end + 1, data[start:end], nil
	}
	if atEOF && len(data) > start {
		// Unlike bufio.ScanLines, never deliver an unterminated line to
		// the decoder, including in the one-object-per-line mode. Scanner
		// preserves a more specific transport error if the reader gave one.
		return 0, nil, io.ErrUnexpectedEOF
	}
	return start, nil, nil
}

// ReadLine consumes one line so callers can reset their idle timeout on
// comments and partial events. It returns empty data until an event is ready.
// A read failure or EOF never flushes pending data.
func (r *SSEScanner) ReadLine() (string, error) {
	if !r.lines.Scan() {
		if err := r.lines.Err(); err != nil {
			return "", err
		}
		if r.hasData {
			return "", io.ErrUnexpectedEOF
		}
		return "", io.EOF
	}
	line := r.lines.Bytes()
	if r.firstLine {
		line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
		r.firstLine = false
	}
	if len(line) == 0 {
		data := r.data.String()
		r.data.Reset()
		r.hasData = false
		if data == "" {
			r.namedError = false
		}
		return data, nil
	}
	field, value, _ := bytes.Cut(line, []byte(":"))
	if bytes.Equal(field, []byte("event")) {
		switch string(bytes.TrimSpace(value)) {
		case "error", "response.error", "response.failed":
			r.namedError = true
		default:
			r.namedError = false
		}
		return "", nil
	}
	if !bytes.Equal(field, []byte("data")) {
		if !r.hasData && bytes.Equal(bytes.TrimSpace(line), []byte("[DONE]")) {
			return "[DONE]", nil
		}
		return "", nil
	}
	value = bytes.TrimPrefix(value, []byte(" "))
	if r.AllowJSONLines && !r.hasData {
		v := bytes.TrimSpace(value)
		if bytes.Equal(v, []byte("[DONE]")) {
			return "[DONE]", nil
		}
		if len(v) > 0 && v[0] == '{' && v[len(v)-1] == '}' && kitutil.Valid(v) {
			return string(v), nil
		}
		if r.legacyTextLines && len(v) > 0 && v[0] != '{' {
			return string(v), nil
		}
	}
	if r.hasData {
		if r.data.Len() >= r.limit {
			return "", bufio.ErrTooLong
		}
		r.data.WriteByte('\n')
	}
	if len(value) > r.limit-r.data.Len() {
		return "", bufio.ErrTooLong
	}
	r.data.Write(value)
	r.hasData = true
	return "", nil
}

// WithFirstResponsePredicate delays info.SetFirstResponseTime until a
// non-[DONE] SSE data frame satisfies pred. A nil predicate preserves the
// default behavior of recording the first non-[DONE] data frame.
func WithFirstResponsePredicate(pred func(data string) bool) StreamScannerOption {
	return func(cfg *streamScannerConfig) {
		cfg.isFirstResponse = pred
	}
}

func StreamScannerHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, dataHandler func(data string, sr *StreamResult), opts ...StreamScannerOption) {
	if dataHandler == nil {
		return
	}
	scanStream(c, resp, info, func(frame sseFrame, sr *StreamResult) {
		dataHandler(frame.data, sr)
	}, opts...)
}

func scanStream(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, dataHandler func(sseFrame, *StreamResult), opts ...StreamScannerOption) {
	if resp == nil {
		return
	}

	var cfg streamScannerConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	// Finish the request keepalive before changing headers. The scanner owns
	// subsequent ping and data writes through its shared write mutex.
	if writer := keepAliveWriter(c); writer != nil {
		writer.stop()
	}

	// 无条件新建 StreamStatus
	info.StreamStatus = relaycommon.NewStreamStatus()

	ctx, cancel := context.WithCancel(context.Background())

	streamingTimeout := time.Duration(constant.StreamingTimeout) * time.Second

	var (
		stopChan    = make(chan bool, 3) // 增加缓冲区避免阻塞
		scanner     = NewSSEScanner(resp.Body)
		ticker      = time.NewTicker(streamingTimeout)
		pingTicker  *time.Ticker
		writeMutex  sync.Mutex     // Mutex to protect concurrent writes
		wg          sync.WaitGroup // 用于等待所有 goroutine 退出
		cleanupOnce sync.Once
		stopOnce    sync.Once
	)

	stop := func() {
		stopOnce.Do(func() {
			close(stopChan)
		})
	}

	generalSettings := operation_setting.GetGeneralSetting()
	pingEnabled := generalSettings.PingIntervalEnabled && !info.DisablePing && !info.BufferStreamResponse
	pingInterval := time.Duration(generalSettings.PingIntervalSeconds) * time.Second
	if pingInterval <= 0 {
		pingInterval = DefaultPingInterval
	}

	if pingEnabled {
		pingTicker = time.NewTicker(pingInterval)
	}

	logger.LogDebug(c, "relay timeout seconds: %d", common.RelayTimeout)
	logger.LogDebug(c, "relay max idle conns: %d", common.RelayMaxIdleConns)
	logger.LogDebug(c, "relay max idle conns per host: %d", common.RelayMaxIdleConnsPerHost)
	logger.LogDebug(c, "streaming timeout seconds: %d", int64(streamingTimeout.Seconds()))
	logger.LogDebug(c, "ping interval seconds: %d", int64(pingInterval.Seconds()))

	cleanup := func() {
		cleanupOnce.Do(func() {
			cancel()
			stop()
			if resp.Body != nil {
				_ = resp.Body.Close()
			}

			ticker.Stop()
			if pingTicker != nil {
				pingTicker.Stop()
			}

			wg.Wait()
		})
	}
	// Ensure gin.Context is not returned to Gin's pool while any stream goroutine can still use it.
	defer cleanup()

	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	scanner.AllowJSONLines = !cfg.strictSSE
	scanner.legacyTextLines = !strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
	SetEventStreamHeaders(c)

	ctx = context.WithValue(ctx, "stop_chan", stopChan)

	// Handle ping data sending with improved error handling
	if pingEnabled && pingTicker != nil {
		wg.Add(1)
		gopool.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					logger.LogError(c, common.LogText("ping goroutine panic: %v", r))
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("ping panic: %v", r))
					stop()
				}
				logger.LogDebug(c, "ping goroutine exited")
				wg.Done()
			}()

			// 添加超时保护，防止 goroutine 无限运行
			maxPingDuration := 30 * time.Minute // 最大 ping 持续时间
			pingTimeout := time.NewTimer(maxPingDuration)
			defer pingTimeout.Stop()

			for {
				select {
				case <-pingTicker.C:
					var err error
					func() {
						writeMutex.Lock()
						defer writeMutex.Unlock()
						err = PingData(c)
					}()
					if err != nil {
						logger.LogError(c, common.LogText("ping data error: %s", err.Error()))
						info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPingFail, err)
						stop()
						return
					}
					logger.LogDebug(c, "ping data sent")
				case <-ctx.Done():
					return
				case <-stopChan:
					return
				case <-c.Request.Context().Done():
					// 监听客户端断开连接
					return
				case <-pingTimeout.C:
					logger.LogError(c, common.LogText("ping goroutine max duration reached"))
					return
				}
			}
		})
	}

	dataChan := make(chan sseFrame, 10)
	sr := newStreamResult(info.StreamStatus)

	wg.Add(1)
	gopool.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogError(c, common.LogText("data handler goroutine panic: %v", r))
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("handler panic: %v", r))
			}
			stop()
			wg.Done()
		}()
		for frame := range dataChan {
			sr.reset()
			func() {
				writeMutex.Lock()
				defer writeMutex.Unlock()
				common.CaptureUpstreamMessageID(c, common.StringToByteSlice(frame.data))
				dataHandler(frame, sr)
			}()
			if sr.IsStopped() {
				return
			}
		}
	})

	// Scanner goroutine with improved error handling
	wg.Add(1)
	common.RelayCtxGo(ctx, func() {
		defer func() {
			close(dataChan)
			if r := recover(); r != nil {
				logger.LogError(c, common.LogText("scanner goroutine panic: %v", r))
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("scanner panic: %v", r))
			}
			stop()
			logger.LogDebug(c, "scanner goroutine exited")
			wg.Done()
		}()

		var scanErr error
		for {
			var data string
			data, scanErr = scanner.ReadLine()
			if scanErr != nil {
				break
			}
			// 检查是否需要停止
			select {
			case <-stopChan:
				return
			case <-ctx.Done():
				return
			default:
			}

			ticker.Reset(streamingTimeout)
			frame := sseFrame{data: data, namedError: scanner.namedError}
			if data != "" {
				scanner.namedError = false
			}
			trimmed := strings.TrimSpace(data)
			if trimmed == "" {
				continue
			}
			logger.LogDebug(c, "stream scanner data: %s", data)
			if trimmed != "[DONE]" {
				common.ObserveTimingProtocol(c.Request.Context(), "first_sse_data_at_ms", false, false)
				if info.IsFirstResponsePending() && (cfg.isFirstResponse == nil || cfg.isFirstResponse(data)) {
					info.SetFirstResponseTime()
				}
				info.ReceivedResponseCount++

				select {
				case dataChan <- frame:
				case <-ctx.Done():
					return
				case <-stopChan:
					return
				}
			} else {
				common.ObserveTimingProtocol(c.Request.Context(), "", false, true, "done")
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
				logger.LogDebug(c, "received [DONE], stopping scanner")
				return
			}
		}

		// Closing the upstream body is part of stopping the scanner. Its EOF or
		// read error must not replace the actual stop reason or add a false error.
		if ctx.Err() != nil {
			return
		}
		// The upstream request inherits downstream cancellation. Its read loop
		// may wake before the main select observes the same cancellation.
		if err := c.Request.Context().Err(); err != nil {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
			return
		}
		if scanErr != io.EOF {
			logger.LogError(c, common.LogText("scanner error: %s", scanErr.Error()))
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, scanErr)
			return
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	})

	// 主循环等待完成或超时
	select {
	case <-ticker.C:
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonTimeout, nil)
	case <-stopChan:
		// EndReason already set by the goroutine that triggered stopChan
	case <-c.Request.Context().Done():
		// 客户端断开：立即 cleanup 关闭上游 resp.Body，解除 scanner 阻塞并让上游停止生成，
		// 避免为已放弃的请求继续消费上游 token。
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, c.Request.Context().Err())
	}

	cleanup()
	// All stream goroutines have joined. Done from a successfully delivered
	// protocol completion can now correct a cancellation that won while its
	// callback was still running. Bare EOF and failed writes never qualify.
	if sr.done && info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) &&
		info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone &&
		errors.Is(info.StreamStatus.EndError, context.Canceled) && !info.StreamStatus.HasErrors() {
		info.StreamStatus.EndReason = relaycommon.StreamEndReasonDone
		info.StreamStatus.EndError = nil
	}
	if info.StreamStatus.IsNormalEnd() && !info.StreamStatus.HasErrors() {
		logger.LogInfo(c, common.LogText("stream ended: %s", info.StreamStatus.Summary()))
	} else {
		logger.LogError(c, common.LogText("stream ended: %s, received=%d", info.StreamStatus.Summary(), info.ReceivedResponseCount))
	}
}
