package relay

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/pkg/reactorwire"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"golang.org/x/sync/errgroup"
)

// The channel key authorizes file creation, token issuance and reconciliation on the configured
// Reactor origin. Signaling uses a scoped JWT. Presigned uploads carry neither credential.
type reactorCoordinator struct {
	model   string
	base    string
	http    *http.Client
	jwt     string
	session string
}

type reactorTokenDenial string

func (e reactorTokenDenial) Error() string { return string(e) }

// Only the documented reasons may reach the WebSocket or log. An intermediary
// can return HTML, and an unfamiliar response can include credentials.
func reactorTokenForbidden(resp *http.Response) reactorTokenDenial {
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if contentType == "text/html" {
		return "token_denial_html"
	}
	var body struct {
		Error string `json:"error"`
	}
	if common.DecodeJson(io.LimitReader(resp.Body, 8<<10), &body) == nil {
		switch strings.ToLower(strings.TrimSuffix(strings.TrimSpace(body.Error), ".")) {
		case "requested model is not available to this api key":
			return "model_unavailable_to_key"
		case "api key has no effective roles":
			return "key_has_no_effective_roles"
		case "requested session is not available to this api key":
			return "session_unavailable_to_key"
		case "requested session runs a model outside the requested model scope":
			return "session_model_out_of_scope"
		}
	}
	return "token_denial_unspecified"
}

func (r *reactorCoordinator) request(ctx context.Context, method, path string, body, out any, key string) (int, error) {
	var reader io.Reader
	if body != nil {
		data, err := common.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, reader)
	if err != nil {
		return 0, errors.New("invalid Reactor request")
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Reactor-API-Key", key)
	} else if r.jwt != "" {
		req.Header.Set("Authorization", "Bearer "+r.jwt)
		req.Header.Set("Reactor-API-Version", "1")
		req.Header.Set("Reactor-API-Accept-Version", "1")
		if strings.Contains(path, "/transport/webrtc/") {
			req.Header.Set("Reactor-WebRTC-Version", "1.0")
		}
	}
	resp, err := r.http.Do(req)
	if err != nil {
		if path == "/files" {
			if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
				return 0, errors.New("Reactor certificate verification failed")
			}
			if dns, ok := errors.AsType[*net.DNSError](err); ok && dns.IsNotFound {
				return 0, errors.New("Reactor endpoint not found")
			}
			return 0, reactorFileError{}
		}
		return 0, errors.New("Reactor request failed")
	}
	defer resp.Body.Close()
	if path == "/tokens" && resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, reactorTokenForbidden(resp)
	}
	if resp.StatusCode/100 != 2 {
		if path == "/files" {
			return resp.StatusCode, reactorFileError{status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After")}
		}
		return resp.StatusCode, fmt.Errorf("Reactor returned HTTP %d", resp.StatusCode)
	}
	if out != nil && resp.StatusCode != http.StatusAccepted {
		if err := common.DecodeJson(io.LimitReader(resp.Body, 1<<20), out); err != nil {
			return resp.StatusCode, errors.New("invalid Reactor response")
		}
	}
	return resp.StatusCode, nil
}

func (r *reactorCoordinator) authorize(ctx context.Context, key, existing string, seconds int) (int, error) {
	resources := map[string]any{"models": map[string]any{"match": []string{r.model}}}
	scope := map[string]any{"type": "session", "resources": resources}
	if existing == "" {
		scope["constraints"] = map[string]int{"max_sessions": 1, "max_session_duration_seconds": seconds + relaycommon.ReactorSessionGraceSeconds}
	} else {
		resources["models"] = map[string]bool{"all": true}
		resources["sessions"] = map[string]any{"bind": []string{existing}}
	}
	var response struct {
		JWT string `json:"jwt"`
	}
	status, err := r.request(ctx, http.MethodPost, "/tokens", map[string]any{"authorization_details": []any{scope}, "expires_after": seconds + 120}, &response, key)
	if err == nil && response.JWT == "" {
		err = errors.New("empty Reactor token")
	}
	r.jwt = response.JWT
	return status, err
}

func validReactorID(id string) bool {
	if id == "" || len(id) > 256 || id == "." || id == ".." {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_.", c)) {
			return false
		}
	}
	return true
}

type reactorFileError struct {
	status     int
	retryAfter string
}

func (e reactorFileError) Error() string { return reactorHTTPCode("presign", e.status) }

// Zero means a permanent failure. Never shorten a server's Retry-After.
// The shared upload context bounds both requests and backoff.
func reactorRetryDelay(status int, after string) time.Duration {
	switch status {
	case 0, 408, 429, 500, 502, 503, 504:
	default:
		return 0
	}
	const base = 250 * time.Millisecond
	if n, err := strconv.ParseUint(after, 10, 32); err == nil {
		return max(base, time.Duration(n)*time.Second)
	}
	if t, err := http.ParseTime(after); err == nil {
		return max(base, time.Until(t))
	}
	return base
}

func waitReactorUpload(ctx context.Context, delay time.Duration) bool {
	if deadline, ok := ctx.Deadline(); delay <= 0 || ok && time.Until(deadline) <= delay {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}

// A file belongs to this request only. Do not cache it across users or send
// account credentials, signed URLs or upstream response bodies to the client.
func (r *reactorCoordinator) preupload(ctx context.Context, key string, world *dto.WorldCreate) ([]*reactorwire.FileRef, string) {
	batch, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	images := append([]dto.WorldImage{*world.ReferenceImage}, world.CharacterImages...)
	refs := make([]*reactorwire.FileRef, len(images))
	logs := make([][]string, len(images))
	group, work := errgroup.WithContext(batch)
	group.SetLimit(2)
	for i := range images {
		group.Go(func() error {
			if work.Err() != nil {
				return work.Err()
			}
			ref, detail := r.upload(work, key, i, &images[i], &logs[i])
			if detail != "" {
				return errors.New(detail)
			}
			refs[i] = ref
			return nil
		})
	}
	err := group.Wait()
	for _, attempts := range logs {
		for _, msg := range attempts {
			logger.LogInfo(ctx, msg)
		}
	}
	if err != nil {
		if batch.Err() == context.DeadlineExceeded {
			return nil, "upload_timeout"
		}
		if batch.Err() != nil {
			return nil, "upload_cancelled"
		}
		return nil, err.Error()
	}
	return refs, ""
}

func (r *reactorCoordinator) upload(ctx context.Context, key string, index int, img *dto.WorldImage, logs *[]string) (*reactorwire.FileRef, string) {
	ext := ".png"
	if img.MimeType == "image/jpeg" {
		ext = ".jpg"
	}
	name := fmt.Sprintf("reference-%d%s", index, ext)
	var upload struct {
		ID  string `json:"file_id"`
		URL string `json:"presigned_url"`
	}
	for attempt := 1; ; attempt++ {
		at := time.Now()
		req, cancel := context.WithTimeout(ctx, 5*time.Second)
		status, err := r.request(req, http.MethodPost, "/files", map[string]any{"name": name, "mime_type": img.MimeType, "size": len(img.Data)}, &upload, key)
		timedOut := req.Err() == context.DeadlineExceeded
		cancel()
		*logs = append(*logs, common.LogText("Reactor file %d presign attempt=%d bytes=%d status=%d elapsed_ms=%d", index, attempt, len(img.Data), status, time.Since(at).Milliseconds()))
		if err == nil {
			if !validReactorID(upload.ID) || strings.ToLower(upload.ID) != upload.ID || upload.URL == "" {
				return nil, "presign_invalid_response"
			}
			break
		}
		failure, retry := errors.AsType[reactorFileError](err)
		if retry && attempt < 2 && waitReactorUpload(ctx, reactorRetryDelay(status, failure.retryAfter)) {
			continue
		}
		if timedOut {
			return nil, "presign_timeout"
		}
		if status == 0 {
			return nil, "presign_request_failed"
		}
		if status/100 == 2 {
			return nil, "presign_invalid_response"
		}
		return nil, reactorHTTPCode("presign", status)
	}
	// Retry identical bytes at the same signed destination, never the session.
	for attempt := 1; ; attempt++ {
		at := time.Now()
		req, cancel := context.WithTimeout(ctx, 15*time.Second)
		delay, detail := r.putFile(req, upload.URL, img)
		cancel()
		*logs = append(*logs, common.LogText("Reactor file %d PUT attempt=%d bytes=%d elapsed_ms=%d error=%q", index, attempt, len(img.Data), time.Since(at).Milliseconds(), detail))
		if detail == "storage_url_check_failed" || detail == "storage_address_blocked" {
			if destination, err := url.Parse(upload.URL); err == nil {
				*logs = append(*logs, common.LogText("Reactor upload destination check failed for host %q", destination.Hostname()))
			}
		}
		if detail == "" {
			break
		}
		if attempt >= 3 || delay == 0 || !waitReactorUpload(ctx, max(delay, time.Duration(attempt)*250*time.Millisecond)) {
			return nil, detail
		}
	}
	return &reactorwire.FileRef{UploadId: upload.ID, Name: name, MimeType: img.MimeType, Size: int64(len(img.Data))}, ""
}

func (r *reactorCoordinator) putFile(ctx context.Context, address string, img *dto.WorldImage) (time.Duration, string) {
	to, err := url.Parse(address)
	if err != nil || to.User != nil || to.Host == "" || to.Fragment != "" {
		return 0, "presign_invalid_response"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, address, bytes.NewReader(img.Data))
	if err != nil {
		return 0, "presign_invalid_response"
	}
	req.Header.Set("Content-Type", img.MimeType)
	base, _ := url.Parse(r.base)
	var resp *http.Response
	if base.Scheme == to.Scheme && base.Host == to.Host {
		put := *r.http
		put.Jar = nil
		put.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err = put.Do(req)
	} else {
		if to.Scheme != "https" {
			return 0, "storage_https_required"
		}
		resp, err = service.PutReactorStorage(req)
	}
	if err != nil {
		var dns *net.DNSError
		var cert *tls.CertificateVerificationError
		var invalidURL *service.FetchURLValidationError
		var network net.Error
		switch {
		case errors.Is(err, common.ErrPrivateIPNotAllowed):
			return 0, "storage_address_blocked"
		case errors.As(err, &invalidURL):
			return 0, "storage_url_check_failed"
		case errors.Is(err, service.ErrReactorStorageClient):
			return 0, "storage_client_unavailable"
		case errors.As(err, &network) && network.Timeout():
			return 250 * time.Millisecond, "storage_put_timeout"
		case errors.As(err, &dns):
			return 0, "storage_put_dns_failed"
		case errors.As(err, &cert):
			return 0, "storage_put_tls_failed"
		default:
			return 250 * time.Millisecond, "storage_put_connection_failed"
		}
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return reactorRetryDelay(resp.StatusCode, resp.Header.Get("Retry-After")), fmt.Sprintf("storage_put_http_%d", resp.StatusCode)
	}
	return 0, ""
}
