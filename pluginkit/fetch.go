package pluginkit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moejs"
)

// Fetcher sends one utils.fetch request with the network deadline in ctx.
// It reads at most request.ResponseBodyLimit()+1 bytes and returns any
// bytes it read before an error so the engine can count them.
type Fetcher func(ctx context.Context, request FetchRequest) (FetchResponse, error)

type FetchRequest struct {
	Hook    string // the calling hook, filled by the engine for logs and errors
	URL     string
	Method  string
	Headers map[string]string
	// Body is the text a POST sends; only postFetchHooks may POST.
	Body string
	// BodyStream, when set, is what the POST sends instead of Body: Body
	// with the media refs it names replaced by their data URLs, BodySize
	// bytes long.
	BodyStream     io.Reader
	BodySize       int64
	Credentialless bool
	ResponseType   string
	// priorResponseBytes counts the bytes read by earlier fetches in this hook.
	priorResponseBytes int64
}

// ResponseBodyLimit is the number of response bytes this fetch can accept.
func (r FetchRequest) ResponseBodyLimit() int64 {
	if r.ResponseType == "audio_duration" {
		return MaxFetchAudioBodyBytes
	}
	return min(maxFetchResponseBytes, maxFetchResponseBytesPerCall-r.priorResponseBytes)
}

type FetchResponse struct {
	Status  int
	Headers map[string]string
	Body    []byte
}

// The utils.fetch limits are part of the published plugin contract
// (v1.md). MaxFetchBodyBytes applies to the POST body
// before the host expands media references.
const (
	maxFetchesPerCall            = 4
	fetchTimeout                 = 15 * time.Second
	maxFetchTimePerCall          = 30 * time.Second
	MaxFetchBodyBytes            = 1 << 20
	maxFetchResponseBytes        = 4 << 20
	maxFetchResponseBytesPerCall = 8 << 20
	maxFetchURLBytes             = 64 << 10
	MaxFetchAudioBodyBytes       = 15 << 20
)

var errFetchResponseBudget = fmt.Errorf("utils.fetch allows at most %d response bytes per hook call", maxFetchResponseBytesPerCall)

type fetcherContextKey struct{}

// postFetchHooks may POST through utils.fetch for credential exchanges,
// scheduled account maintenance and calls to request processing services.
var postFetchHooks = map[string]bool{"login": true, "refresh": true, "revoke": true, "exchangeKey": true, "scheduled": true, "ingress": true, "egress": true, ReplyHook: true, ReportHook: true}

// WithFetcher makes utils.fetch available to the hook called with ctx.
func WithFetcher(ctx context.Context, fetcher Fetcher) context.Context {
	return context.WithValue(ctx, fetcherContextKey{}, fetcher)
}

// runtimeCall is the hook call a runtime is running, as its host functions
// see it. The engine sets it for one call and clears it when the call ends,
// so an idle pooled runtime keeps no request data.
type runtimeCall struct {
	engine  *Engine
	runtime *moejs.Runtime
	ctx     context.Context
	hook    string
	fetcher Fetcher
	// transform is the context of a stage hook call, nil for other hooks.
	transform *TransformContext
	watchdog  *runtimeWatchdog
	// holdsSlot and parked are what the call holds of the engine's
	// semaphore and parked tokens; release returns exactly that.
	holdsSlot          bool
	parked             bool
	fetches            int
	fetchTime          time.Duration
	fetchResponseBytes int64
}

func (c *runtimeCall) release() {
	if c.holdsSlot {
		<-c.engine.semaphore
		c.holdsSlot = false
	}
	if c.parked {
		<-c.engine.parked
		c.parked = false
	}
}

// fetch is utils.fetch. While the fetcher waits on the network the call's
// JavaScript clock is stopped and its execution slot is lent to other calls.
// Errors name the host only: hook errors reach API callers, and paths and
// queries can carry credentials.
func (c *runtimeCall) fetch(r *moejs.Realm, argument moejs.Value) (moejs.Value, error) {
	if c.fetcher == nil {
		return moejs.Undefined(), fmt.Errorf("utils.fetch is not available in %s", c.hook)
	}
	request, host, wantBytes, err := fetchRequest(r, argument, postFetchHooks[c.hook])
	if err != nil {
		return moejs.Undefined(), err
	}
	request.Hook = c.hook
	if c.fetches >= maxFetchesPerCall {
		return moejs.Undefined(), fmt.Errorf("utils.fetch allows at most %d requests per hook call", maxFetchesPerCall)
	}
	remainingBytes := maxFetchResponseBytesPerCall - c.fetchResponseBytes
	if remainingBytes == 0 && request.ResponseType != "audio_duration" {
		return moejs.Undefined(), errFetchResponseBudget
	}
	request.priorResponseBytes = c.fetchResponseBytes
	remaining := maxFetchTimePerCall - c.fetchTime
	if remaining <= 0 {
		return moejs.Undefined(), fmt.Errorf("utils.fetch requests used up their %s per hook call", maxFetchTimePerCall)
	}
	c.fetches++
	timeout, timeoutCause := fetchTimeout, fmt.Errorf("utils.fetch to %s timed out after %s", host, fetchTimeout)
	if remaining < fetchTimeout {
		timeout, timeoutCause = remaining, fmt.Errorf("utils.fetch to %s ran past the %s of requests per hook call", host, maxFetchTimePerCall)
	}

	if source := c.mediaSource(); source != nil && request.Body != "" {
		// The media refs of the request go out as data URLs, streamed from
		// the request body.
		if request.BodyStream, request.BodySize, err = source.FetchBody(request.Body); err != nil {
			return moejs.Undefined(), r.TypeError("utils.fetch: %s", err)
		}
	}

	var response FetchResponse
	if interrupted := c.offSlot(r, "utils.fetch", func() {
		fetchContext, cancel := context.WithTimeoutCause(c.ctx, timeout, timeoutCause)
		started := time.Now()
		response, err = c.fetcher(fetchContext, request)
		c.fetchTime += time.Since(started)
		if err != nil && fetchContext.Err() != nil {
			err = context.Cause(fetchContext)
		}
		cancel()
	}); interrupted != nil {
		return moejs.Undefined(), interrupted
	}

	// Partial and oversized responses also consume the hook's byte budget.
	size := int64(len(response.Body))
	if request.ResponseType != "audio_duration" {
		c.fetchResponseBytes += min(size, remainingBytes)
	}
	if err != nil {
		var transportErr *url.Error
		if errors.As(err, &transportErr) {
			err = transportErr.Err
		}
		return moejs.Undefined(), fmt.Errorf("utils.fetch to %s failed: %v", host, err)
	}
	if request.ResponseType == "audio_duration" {
		if size > MaxFetchAudioBodyBytes {
			return moejs.Undefined(), fmt.Errorf("utils.fetch audio from %s exceeds %d bytes", host, MaxFetchAudioBodyBytes)
		}
	} else if size > maxFetchResponseBytes {
		return moejs.Undefined(), fmt.Errorf("utils.fetch response from %s exceeds %d bytes", host, maxFetchResponseBytes)
	} else if size > remainingBytes {
		return moejs.Undefined(), errFetchResponseBudget
	}
	// The result is built from JavaScript objects, not a host map: a hook may
	// return it, or part of it, as it is.
	headers := r.NewObject()
	for name, value := range response.Headers {
		if err = headers.CreateDataPropertyOrThrow(r, r.KeyFromGoString(name), moejs.String(value)); err != nil {
			return moejs.Undefined(), err
		}
	}
	headersValue, err := r.FromGo(headers)
	if err != nil {
		return moejs.Undefined(), err
	}
	body := moejs.String("")
	if request.ResponseType == "audio_duration" {
		// Partial responses cannot establish the duration of an entire MP3.
		// Non-200 statuses retain their status but expose no media bytes.
		body = moejs.Null()
		if response.Status == http.StatusOK {
			ext := ".mp3"
			if len(response.Body) >= 12 && string(response.Body[:4]) == "RIFF" && string(response.Body[8:12]) == "WAVE" {
				ext = ".wav"
			}
			probe := hostConfig().AudioDuration
			if probe == nil {
				return moejs.Undefined(), fmt.Errorf("audio_duration is not available on this host")
			}
			seconds, probeErr := probe(c.ctx, bytes.NewReader(response.Body), ext)
			if probeErr != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
				return moejs.Undefined(), fmt.Errorf("utils.fetch could not read MP3/WAV duration from %s", host)
			}
			if body, err = r.FromGo(map[string]any{"seconds": seconds}); err != nil {
				return moejs.Undefined(), err
			}
		}
	} else if wantBytes {
		// An ArrayBuffer over the response bytes, which belong to this call.
		if response.Body == nil {
			response.Body = []byte{}
		}
		if body, err = r.FromGo(response.Body); err != nil {
			return moejs.Undefined(), err
		}
	} else if request.Method != http.MethodHead {
		text := string(response.Body)
		if body, err = c.runtime.ParseJSONString(text); err != nil {
			body = moejs.String(text)
		}
	}
	result := r.NewObject()
	for _, member := range []struct {
		name  string
		value moejs.Value
	}{{"status", moejs.Int(int64(response.Status))}, {"headers", headersValue}, {"body", body}} {
		if err = result.CreateDataPropertyOrThrow(r, r.KeyFromGoString(member.name), member.value); err != nil {
			return moejs.Undefined(), err
		}
	}
	return r.FromGo(result)
}

// fetchRequest reads the utils.fetch argument: {url, method?, headers?,
// responseType?}, plus body when allowPost is set. wantBytes is a
// responseType of "bytes": the body is returned as an ArrayBuffer instead of
// parsed JSON or text.
func fetchRequest(r *moejs.Realm, argument moejs.Value, allowPost bool) (request FetchRequest, host string, wantBytes bool, err error) {
	if !argument.IsObject() {
		return FetchRequest{}, "", false, r.TypeError("utils.fetch request must be an object")
	}
	exported, err := r.ToGoStrict(argument)
	if err != nil {
		return FetchRequest{}, "", false, err
	}
	members, ok := exported.(map[string]any)
	if !ok {
		return FetchRequest{}, "", false, r.TypeError("utils.fetch request must be an object")
	}
	request = FetchRequest{Method: http.MethodGet}
	hasBody := false
	for name, value := range members {
		switch name {
		case "url":
			if request.URL, ok = value.(string); !ok {
				return FetchRequest{}, "", false, r.TypeError("utils.fetch url must be a string")
			}
		case "method":
			if value == nil {
				continue
			}
			method, isString := value.(string)
			if !isString {
				return FetchRequest{}, "", false, r.TypeError("utils.fetch method must be a string")
			}
			if method = strings.ToUpper(strings.TrimSpace(method)); method != "" {
				request.Method = method
			}
		case "headers":
			if value == nil {
				continue
			}
			headers, isObject := value.(map[string]any)
			if !isObject {
				return FetchRequest{}, "", false, r.TypeError("utils.fetch headers must be an object")
			}
			request.Headers = make(map[string]string, len(headers))
			for headerName, headerValue := range headers {
				text, isString := headerValue.(string)
				if !isString {
					return FetchRequest{}, "", false, r.TypeError("utils.fetch header %q must be a string", headerName)
				}
				request.Headers[strings.TrimSpace(headerName)] = text
			}
		case "responseType":
			if value == nil {
				continue
			}
			responseType, isString := value.(string)
			if !isString || (responseType != "json" && responseType != "bytes" && responseType != "audio_duration") {
				return FetchRequest{}, "", false, r.TypeError(`utils.fetch responseType must be "json", "bytes" or "audio_duration"`)
			}
			request.ResponseType = responseType
			wantBytes = responseType == "bytes"
		case "credentialless":
			if request.Credentialless, ok = value.(bool); !ok {
				return FetchRequest{}, "", false, r.TypeError("utils.fetch credentialless must be a boolean")
			}
		case "body":
			if !allowPost {
				return FetchRequest{}, "", false, r.TypeError("utils.fetch request has unsupported member %q", name)
			}
			if value == nil {
				continue
			}
			text, isString := value.(string)
			if !isString {
				return FetchRequest{}, "", false, r.TypeError("utils.fetch body must be a string")
			}
			request.Body, hasBody = text, true
		default:
			return FetchRequest{}, "", false, r.TypeError("utils.fetch request has unsupported member %q", name)
		}
	}
	switch {
	case request.Method == http.MethodGet || request.Method == http.MethodHead:
		if hasBody {
			return FetchRequest{}, "", false, r.TypeError("utils.fetch body requires method POST")
		}
	case request.Method == http.MethodPost && allowPost:
		if len(request.Body) > MaxFetchBodyBytes {
			return FetchRequest{}, "", false, r.TypeError("utils.fetch body exceeds %d bytes", MaxFetchBodyBytes)
		}
	case allowPost:
		return FetchRequest{}, "", false, r.TypeError("utils.fetch supports only GET, HEAD and POST")
	default:
		return FetchRequest{}, "", false, r.TypeError("utils.fetch supports only GET and HEAD")
	}
	if len(request.URL) > maxFetchURLBytes {
		return FetchRequest{}, "", false, r.TypeError("utils.fetch url exceeds %d bytes", maxFetchURLBytes)
	}
	parsed, err := url.Parse(request.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return FetchRequest{}, "", false, r.TypeError("utils.fetch url must be an absolute http(s) URL")
	}
	if err = ValidateRequestHeaders(request.Headers); err != nil {
		return FetchRequest{}, "", false, r.TypeError("utils.fetch: %s", err)
	}
	if request.Credentialless {
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			return FetchRequest{}, "", false, r.TypeError("credentialless fetch requires GET or HEAD")
		}
		if parsed.User != nil || parsed.Fragment != "" {
			return FetchRequest{}, "", false, r.TypeError("credentialless fetch URL must not contain credentials or a fragment")
		}
		for name := range request.Headers {
			if !strings.EqualFold(name, "Range") && !strings.EqualFold(name, "Accept") {
				return FetchRequest{}, "", false, r.TypeError("credentialless fetch permits only Range and Accept headers")
			}
		}
	}
	if request.ResponseType == "audio_duration" {
		if !request.Credentialless || request.Method != http.MethodGet {
			return FetchRequest{}, "", false, r.TypeError("audio_duration requires a credentialless GET")
		}
		for name := range request.Headers {
			if strings.EqualFold(name, "Range") {
				return FetchRequest{}, "", false, r.TypeError("audio_duration does not allow partial audio requests")
			}
		}
	}
	return request, parsed.Host, wantBytes, nil
}

// yieldSlot lends the call's execution slot to other calls while it waits on
// the network. Parked runtimes are bounded by the engine's parked tokens;
// without one the call keeps its slot and waits holding it.
func (c *runtimeCall) yieldSlot() {
	select {
	case c.engine.parked <- struct{}{}:
	default:
		return
	}
	c.parked = true
	<-c.engine.semaphore
	c.holdsSlot = false
}

// reclaimSlot takes an execution slot back for the call's JavaScript, waiting
// no longer than the caller and fetchTimeout allow.
func (c *runtimeCall) reclaimSlot() bool {
	if c.holdsSlot {
		return true
	}
	timer := time.NewTimer(fetchTimeout)
	defer timer.Stop()
	select {
	case c.engine.semaphore <- struct{}{}:
		c.holdsSlot = true
	case <-c.ctx.Done():
	case <-timer.C:
	}
	<-c.engine.parked
	c.parked = false
	return c.holdsSlot
}
