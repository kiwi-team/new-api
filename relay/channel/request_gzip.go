package channel

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
)

const minRequestGzipBytes = 256 << 10

type gzipEndpoint struct {
	channel int
	host    string
	path    string
}

// A rejection is specific to the upstream route. Bound the cache and let
// upgraded providers qualify again without requiring a gateway restart.
var gzipRejected = hot.NewHotCache[gzipEndpoint, bool](hot.LRU, 4096).WithTTL(30 * time.Minute).Build()

// Reset changes the destination but keeps the writer's compression level.
var requestGzipWriters [gzip.BestCompression + 1]sync.Pool

func canGzipRequest(a Adaptor, req *http.Request, info *relaycommon.RelayInfo) bool {
	if req.Method != http.MethodPost ||
		req.Body == nil || req.GetBody == nil || req.ContentLength < minRequestGzipBytes ||
		req.Header.Get("Content-Encoding") != "" {
		return false
	}
	// Media uploads may carry the file inside a JSON envelope.
	switch info.RelayMode {
	case relayconstant.RelayModeImagesGenerations, relayconstant.RelayModeImagesEdits,
		relayconstant.RelayModeAudioSpeech, relayconstant.RelayModeAudioTranscription,
		relayconstant.RelayModeAudioTranslation, relayconstant.RelayModeVideoSubmit:
		return false
	}
	// These chat endpoints parse gzip bytes as JSON or return a bare 400.
	// Check the outbound path since adaptors can convert other client formats
	// to chat, and the same channels also serve Messages and Responses.
	if strings.HasSuffix(strings.TrimRight(req.URL.Path, "/"), "/chat/completions") {
		switch info.GetChannelType() {
		case constant.ChannelTypeAli, constant.ChannelTypeZhipu_v4, constant.ChannelTypeVolcEngine, constant.ChannelTypeDeepSeek:
			return false
		}
	}
	// These adaptors can sign a digest of the original bytes before the
	// request reaches this layer. SDK requests own their encoding policy.
	if _, signed := a.(RequestSigner); signed || info.ChannelType == constant.ChannelTypeTencent ||
		info.ChannelType == constant.ChannelTypeAws || info.ChannelType == constant.ChannelTypeAwsV2 {
		return false
	}
	for _, name := range []string{"Content-MD5", "Digest", "Content-Digest", "X-Amz-Content-Sha256", "Signature"} {
		if req.Header.Get(name) != "" {
			return false
		}
	}
	mediaType, _, _ := strings.Cut(req.Header.Get("Content-Type"), ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

// Read an independent cursor so the original body remains available on
// failure. Stream into the existing disk/memory cache with a hard size cap.
func gzipRequestBody(ctx context.Context, req *http.Request, level int) (common.BodyStorage, error) {
	src, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	defer src.Close()
	reader, writer := io.Pipe()
	pool := &requestGzipWriters[level]
	var wg sync.WaitGroup
	wg.Go(func() {
		z, _ := pool.Get().(*gzip.Writer)
		if z == nil {
			z, _ = gzip.NewWriterLevel(writer, level)
		} else {
			z.Reset(writer)
		}
		n, copyErr := io.Copy(z, io.LimitReader(src, req.ContentLength+1))
		if copyErr == nil && n != req.ContentLength {
			copyErr = io.ErrUnexpectedEOF
		}
		if copyErr == nil {
			copyErr = z.Close()
		}
		z.Reset(io.Discard)
		pool.Put(z)
		_ = writer.CloseWithError(copyErr)
	})
	stop := context.AfterFunc(ctx, func() { _ = reader.CloseWithError(ctx.Err()) })
	storage, err := common.CreateBodyStorageFromReader(reader, req.ContentLength, req.ContentLength-1)
	stop()
	_ = reader.Close()
	wg.Wait()
	return storage, err
}

func sendInferenceRequest(c *gin.Context, a Adaptor, req *http.Request, info *relaycommon.RelayInfo) (*http.Response, error) {
	level := common.RelayRequestGzipLevel(info.GetChannelID())
	if level == 0 || !canGzipRequest(a, req, info) {
		return doRequest(c, req, info)
	}
	key := gzipEndpoint{channel: info.GetChannelID(), host: req.URL.Host, path: req.URL.Path}
	if _, rejected, _ := gzipRejected.Get(key); rejected {
		return doRequest(c, req, info)
	}
	ctx := c.Request.Context()
	start := time.Now()
	storage, err := gzipRequestBody(ctx, req, level)
	if err != nil {
		if !errors.Is(err, common.ErrRequestBodyTooLarge) && ctx.Err() == nil {
			logger.LogWarn(c, common.LogText("upstream request gzip failed channel=%d, sending uncompressed", key.channel))
		}
		return doRequest(c, req, info)
	}
	defer storage.Close()
	compressed := req.Clone(req.Context())
	compressed.GetBody = nil
	ApplyUpstreamBodyMetadata(compressed, storage)
	compressed.Header.Del("Content-Length")
	compressed.Header.Set("Content-Encoding", "gzip")
	reduction := float64(req.ContentLength-storage.Size()) * 100 / float64(req.ContentLength)
	logger.LogInfo(c, common.LogText("upstream request gzip channel=%d %.2f KB ---> %.2f KB reduction=%.2f%% level=%d elapsed=%.2f ms",
		key.channel, float64(req.ContentLength)/1024, float64(storage.Size())/1024, reduction, level, float64(time.Since(start))/float64(time.Millisecond)))

	resp, err := doRequest(c, compressed, info)
	if err != nil || ctx.Err() != nil || !rejectedRequestGzip(resp) {
		_ = req.Body.Close()
		return resp, err
	}
	// Only an explicit HTTP rejection permits a single plain retry. Transport
	// errors, stream errors and generic invalid requests must never replay here.
	_ = resp.Body.Close()
	gzipRejected.Set(key, true)
	logger.LogWarn(c, common.LogText("upstream rejected gzip channel=%d status=%d, retrying uncompressed", key.channel, resp.StatusCode))
	return doRequest(c, req, info)
}

func rejectedRequestGzip(resp *http.Response) bool {
	if resp.StatusCode == http.StatusUnsupportedMediaType {
		return true
	}
	const limit = 8 << 10
	if resp.StatusCode != http.StatusBadRequest || resp.ContentLength > limit {
		return false
	}
	// Preserve unrelated 400 responses, including read errors, for the normal
	// upstream error handler. Only inspect bounded structured errors.
	reader := bufio.NewReaderSize(resp.Body, limit)
	resp.Body = struct {
		io.Reader
		io.Closer
	}{reader, resp.Body}
	data, err := reader.Peek(limit)
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	var result struct {
		Error struct {
			Code    any    `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if common.Unmarshal(data, &result) != nil {
		return false
	}
	if result.Error.Code == "request_body_encoding_unsupported" || result.Error.Type == "request_body_encoding_unsupported" {
		return true
	}
	// Some JSON decoders report gzip's first byte (0x1f) instead of an
	// encoding error. Never match arbitrary JSON failures or nested field errors.
	msg := strings.TrimSpace(result.Error.Message)
	return msg == `JSON decode error: invalid character '\x1f' looking for beginning of value` ||
		strings.HasPrefix(msg, "JSON parse error: Illegal character ((CTRL-CHAR, code 31)):")
}
