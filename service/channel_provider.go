package service

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
)

// Supplier-controlled endpoints never inherit the platform's private-network,
// proxy or TLS exceptions. Resolve and check every address again at dial time.
var supplierProtection = &common.SSRFProtection{
	AllowedPorts: []int{443}, ApplyIPFilterForDomain: true,
	IpList: []string{"100.64.0.0/10", "198.18.0.0/15", "224.0.0.0/4", "240.0.0.0/4", "64:ff9b::/96", "ff00::/8", "168.63.129.16/32"},
}

var supplierDialer = protectedFetchDialer{
	resolver:      net.DefaultResolver,
	dialContext:   (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	getProtection: func() (*common.SSRFProtection, bool, error) { return supplierProtection, true, nil },
}

func DialSupplier(ctx context.Context, network, address string) (net.Conn, error) {
	return supplierDialer.DialContext(ctx, network, address)
}

type supplierTransport struct{ http.RoundTripper }

func (t supplierTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.User != nil {
		return nil, common.NewMessage("Invalid channel settings")
	}
	return t.RoundTripper.RoundTrip(req)
}

var SupplierHTTPClient = sync.OnceValue(func() *http.Client {
	return &http.Client{
		Transport:     supplierTransport{&http.Transport{DialContext: DialSupplier, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second, MaxIdleConns: 100}},
		Timeout:       time.Duration(common.RelayTimeout) * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
})

// AttachChannelTaskScope also covers adaptors that query with a default
// HTTP client. The transport restriction is independent of timing collection.
func AttachChannelTaskScope(ctx context.Context, adaptor any, channel *model.Channel) {
	if channel.OwnerUserID > 0 {
		ctx = common.WithTaskQueryClient(ctx, SupplierHTTPClient())
	}
	common.AttachTimingScope(adaptor, ctx)
}

// ChannelManagementRequest applies the same destination policy to balance
// queries and model discovery, even when run by an administrator or a job.
func ChannelManagementRequest(channel *model.Channel, req *http.Request) (*http.Response, error) {
	if channel.OwnerUserID > 0 {
		if req.URL.Scheme != "https" || req.URL.User != nil {
			return nil, common.NewMessage("Invalid channel settings")
		}
		client := *SupplierHTTPClient()
		if client.Timeout <= 0 || client.Timeout > 30*time.Second {
			client.Timeout = 30 * time.Second
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		resp.Body = http.MaxBytesReader(nil, resp.Body, 8<<20)
		return resp, nil
	}
	setting := channel.GetSetting()
	client, err := GetHttpClientWithProxySettings(setting.Proxy, setting)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

// ValidateSupplierUpstream checks destinations only. Channel IDs, credentials
// and provider-specific defaults are handled by the shared channel flow.
func ValidateSupplierUpstream(ctx context.Context, channel *model.Channel) error {
	defaultURL := constant.GetChannelBaseURL(channel.Type)
	address := defaultURL
	if channel.BaseURL != nil {
		explicit := strings.TrimRight(strings.TrimSpace(*channel.BaseURL), "/")
		channel.BaseURL = &explicit
		if explicit != "" {
			address = explicit
		}
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// An empty address is valid for adaptors that resolve their own endpoints.
	// Built-in HTTPS defaults still go through the protected dialer.
	builtin := address == defaultURL && strings.HasPrefix(address, "https://")
	if address != "" && !builtin && !validSupplierURL(ctx, address) {
		return common.NewMessage("Invalid channel settings")
	}
	if config := channel.GetOtherSettings().AdvancedCustom; config != nil {
		for _, route := range config.Routes {
			path := strings.TrimSpace(route.UpstreamPath)
			if strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") && address != "" {
				continue
			}
			if !validSupplierURL(ctx, path) {
				return common.NewMessage("Invalid channel settings")
			}
		}
	}
	return nil
}

func validSupplierURL(ctx context.Context, address string) bool {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || strings.Contains(u.Host, "%") {
		return false
	}
	return supplierProtection.ValidateURLWithLookup(ctx, address, net.DefaultResolver.LookupIPAddr) == nil
}
