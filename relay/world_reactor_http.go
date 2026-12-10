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
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/pkg/reactorwire"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
)

// The channel key authorizes token issuance and reconciliation on the configured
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
		return 0, errors.New("Reactor request failed")
	}
	defer resp.Body.Close()
	if path == "/tokens" && resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, reactorTokenForbidden(resp)
	}
	if resp.StatusCode/100 != 2 {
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

// The second result is a client-visible diagnostic. Presigned URLs, transport errors
// and upstream response bodies can contain credentials and must never reach it.
func (r *reactorCoordinator) upload(ctx context.Context, img *dto.WorldImage) (*reactorwire.FileRef, string) {
	name := "reference.png"
	if img.MimeType == "image/jpeg" {
		name = "reference.jpg"
	}
	var upload struct {
		ID  string `json:"presigned_id"`
		URL string `json:"presigned_url"`
	}
	status, err := r.request(ctx, http.MethodPost, "/sessions/"+r.session+"/uploads", map[string]any{"name": name, "mime_type": img.MimeType, "size": len(img.Data)}, &upload, "")
	if err != nil {
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			return nil, "presign_timeout"
		case status == 0:
			return nil, "presign_request_failed"
		case status/100 != 2:
			return nil, fmt.Sprintf("presign_http_%d", status)
		default:
			return nil, "presign_invalid_response"
		}
	}
	to, err := url.Parse(upload.URL)
	if err != nil || to.User != nil || to.Host == "" || to.Fragment != "" || upload.ID == "" {
		return nil, "presign_invalid_response"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, upload.URL, bytes.NewReader(img.Data))
	if err != nil {
		return nil, "presign_invalid_response"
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
			return nil, "storage_https_required"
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
			logger.LogWarn(ctx, common.LogText("Reactor upload destination check failed for host %q", to.Hostname()))
			return nil, "storage_address_blocked"
		case errors.As(err, &invalidURL):
			logger.LogWarn(ctx, common.LogText("Reactor upload destination check failed for host %q", to.Hostname()))
			return nil, "storage_url_check_failed"
		case errors.Is(err, service.ErrReactorStorageClient):
			return nil, "storage_client_unavailable"
		case errors.As(err, &network) && network.Timeout():
			return nil, "storage_put_timeout"
		case errors.As(err, &dns):
			return nil, "storage_put_dns_failed"
		case errors.As(err, &cert):
			return nil, "storage_put_tls_failed"
		default:
			return nil, "storage_put_connection_failed"
		}
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Sprintf("storage_put_http_%d", resp.StatusCode)
	}
	return &reactorwire.FileRef{UploadId: upload.ID, Name: name, MimeType: img.MimeType, Size: int64(len(img.Data))}, ""
}
