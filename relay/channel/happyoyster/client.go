package happyoyster

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	hostcommon "github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
)

const APIPath = "/api/v2/apps/happyoyster-1.0-adventure/openapi/v1"

func Do(ctx *http.Request, baseURL, key, proxy string, settings dto.ChannelSettings, method, path string, query url.Values, body []byte, models ...string) (int, []byte, error) {
	name := constant.HappyOysterAdventure
	if len(models) > 0 {
		name = constant.HappyOysterModel(models[0])
	}
	if name != constant.HappyOysterAdventure && name != constant.HappyOysterDirecting {
		return 0, nil, fmt.Errorf("unsupported HappyOyster model")
	}
	return do(ctx, baseURL, key, proxy, settings, method, constant.HappyOysterAPIPath(name)+path, query, body)
}

func GenerateTemporaryAPIKey(ctx *http.Request, baseURL, key, proxy string, settings dto.ChannelSettings, expireInSeconds int) (int, []byte, error) {
	query := url.Values{"expire_in_seconds": []string{fmt.Sprintf("%d", expireInSeconds)}}
	return do(ctx, baseURL, key, proxy, settings, http.MethodPost, "/api/v1/tokens", query, nil)
}

func do(ctx *http.Request, baseURL, key, proxy string, settings dto.ChannelSettings, method, path string, query url.Values, body []byte) (int, []byte, error) {
	endpoint := strings.TrimRight(baseURL, "/") + path
	if encoded := query.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx.Context(), method, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if agent := ctx.Header.Get("User-Agent"); agent != "" {
		req.Header.Set("User-Agent", agent)
	}
	client, err := service.GetHttpClientWithProxySettings(proxy, settings)
	if err != nil {
		return 0, nil, err
	}
	host := strings.TrimSuffix(strings.ToLower(req.URL.Hostname()), ".")
	if strings.HasSuffix(host, ".cn-beijing.maas.aliyuncs.com") {
		if req.URL.Scheme != "https" || hostcommon.TLSInsecureSkipVerify || settings.TLSInsecureSkipVerify {
			return 0, nil, fmt.Errorf("HappyOyster Beijing requires HTTPS with certificate verification")
		}
		// Keep credentials and billable requests on the selected workspace.
		workspaceClient := *client
		workspaceClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &workspaceClient
	}
	resp, err := hostcommon.DoTimedHTTP(hostcommon.OutboundTimingContext(ctx.Context(), "dependency_http"), client, req, "dependency", false)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	const maxResponse = 16 << 20
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if len(payload) > maxResponse {
		return resp.StatusCode, nil, fmt.Errorf("HappyOyster response exceeds %d bytes", maxResponse)
	}
	return resp.StatusCode, payload, nil
}
