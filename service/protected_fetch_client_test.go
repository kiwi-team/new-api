package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/stretchr/testify/require"
)

func TestDownloadWithContextCancelsBeforeFetchingAudio(t *testing.T) {
	configureSSRFTestFetchSetting(t)
	system_setting.GetFetchSetting().EnableSSRFProtection = false
	previousClient := httpClient
	httpClient = http.DefaultClient
	t.Cleanup(func() { httpClient = previousClient })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resp, err := DoDownloadRequestWithContext(ctx, server.URL, "speech output")
	if resp != nil {
		require.NoError(t, resp.Body.Close())
	}
	require.ErrorIs(t, err, context.Canceled)
}

type staticSSRFResolver map[string][]net.IPAddr

func (r staticSSRFResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	if ips, ok := r[host]; ok {
		return ips, nil
	}
	return nil, fmt.Errorf("unexpected lookup for %s", host)
}

func staticProtection(protection *common.SSRFProtection) func() (*common.SSRFProtection, bool, error) {
	return func() (*common.SSRFProtection, bool, error) {
		return protection, true, nil
	}
}

func testConn(t *testing.T) net.Conn {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		clientConn.Close()
		serverConn.Close()
	})
	return clientConn
}

func configureSSRFTestFetchSetting(t *testing.T) {
	t.Helper()
	fetchSetting := system_setting.GetFetchSetting()
	original := *fetchSetting
	t.Cleanup(func() {
		*fetchSetting = original
	})

	fetchSetting.EnableSSRFProtection = true
	fetchSetting.AllowPrivateIp = false
	fetchSetting.DomainFilterMode = false
	fetchSetting.IpFilterMode = false
	fetchSetting.DomainList = nil
	fetchSetting.IpList = nil
	fetchSetting.AllowedPorts = []string{"80", "443"}
	fetchSetting.ApplyIPFilterForDomain = true
}

func mustParseURL(t *testing.T, rawURL string) *url.URL {
	t.Helper()
	parsedURL, err := url.Parse(rawURL)
	require.NoError(t, err)
	return parsedURL
}

func TestProtectedFetchDialerRejectsPrivateReboundAddress(t *testing.T) {
	dialer := &protectedFetchDialer{
		resolver: staticSSRFResolver{
			"safe.example": {{IP: net.ParseIP("127.0.0.1")}},
		},
		dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			t.Fatalf("dialContext should not be called for blocked address %s", address)
			return nil, nil
		},
		getProtection: staticProtection(&common.SSRFProtection{
			AllowPrivateIp:         false,
			DomainFilterMode:       false,
			IpFilterMode:           false,
			ApplyIPFilterForDomain: true,
		}),
	}

	conn, err := dialer.DialContext(context.Background(), "tcp", "safe.example:80")

	require.Error(t, err)
	require.Nil(t, conn)
	require.Contains(t, err.Error(), "private IP address not allowed")
}

func TestProtectedFetchDialerRejectsMixedResolvedIPs(t *testing.T) {
	var dialed []string
	dialer := &protectedFetchDialer{
		resolver: staticSSRFResolver{
			"safe.example": {
				{IP: net.ParseIP("10.0.0.1")},
				{IP: net.ParseIP("8.8.8.8")},
			},
		},
		dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return testConn(t), nil
		},
		getProtection: staticProtection(&common.SSRFProtection{
			AllowPrivateIp:         false,
			DomainFilterMode:       false,
			IpFilterMode:           false,
			ApplyIPFilterForDomain: true,
		}),
	}

	conn, err := dialer.DialContext(context.Background(), "tcp", "safe.example:443")
	require.Error(t, err)
	require.Nil(t, conn)

	require.Empty(t, dialed)
	require.Contains(t, err.Error(), "private IP address not allowed")
}

func TestProtectedFetchDialerDialsWhenAllResolvedIPsAllowed(t *testing.T) {
	var dialed []string
	dialer := &protectedFetchDialer{
		resolver: staticSSRFResolver{
			"safe.example": {
				{IP: net.ParseIP("8.8.8.8")},
				{IP: net.ParseIP("1.1.1.1")},
			},
		},
		dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return testConn(t), nil
		},
		getProtection: staticProtection(&common.SSRFProtection{
			AllowPrivateIp:         false,
			DomainFilterMode:       false,
			IpFilterMode:           false,
			ApplyIPFilterForDomain: true,
		}),
	}

	conn, err := dialer.DialContext(context.Background(), "tcp", "safe.example:443")
	require.NoError(t, err)
	require.NotNil(t, conn)

	require.Equal(t, []string{"8.8.8.8:443"}, dialed)
}

func TestProtectedFetchDialerAllowsPrivateIPWhenWhitelisted(t *testing.T) {
	var dialed []string
	dialer := &protectedFetchDialer{
		resolver: staticSSRFResolver{
			"internal.example": {{IP: net.ParseIP("10.1.2.3")}},
		},
		dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return testConn(t), nil
		},
		getProtection: staticProtection(&common.SSRFProtection{
			AllowPrivateIp:         true,
			DomainFilterMode:       false,
			IpFilterMode:           true,
			IpList:                 []string{"10.0.0.0/8"},
			ApplyIPFilterForDomain: true,
		}),
	}

	conn, err := dialer.DialContext(context.Background(), "tcp", "internal.example:80")
	require.NoError(t, err)
	require.NotNil(t, conn)

	require.Equal(t, []string{"10.1.2.3:80"}, dialed)
}

func TestProtectedFetchDialerSkipsResolvedIPCheckWhenDisabled(t *testing.T) {
	var dialed []string
	dialer := &protectedFetchDialer{
		resolver: staticSSRFResolver{},
		dialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return testConn(t), nil
		},
		getProtection: staticProtection(&common.SSRFProtection{
			AllowPrivateIp:         false,
			DomainFilterMode:       false,
			IpFilterMode:           false,
			ApplyIPFilterForDomain: false,
		}),
	}

	conn, err := dialer.DialContext(context.Background(), "tcp", "safe.example:80")
	require.NoError(t, err)
	require.NotNil(t, conn)

	require.Equal(t, []string{"safe.example:80"}, dialed)
}

func TestGetSSRFProtectedHTTPClientFallsBackToDefaultClientWhenProtectionDisabled(t *testing.T) {
	fetchSetting := system_setting.GetFetchSetting()
	originalFetchSetting := *fetchSetting
	originalHTTPClient := httpClient
	originalProtectedClient := ssrfProtectedHTTPClient
	t.Cleanup(func() {
		*fetchSetting = originalFetchSetting
		httpClient = originalHTTPClient
		ssrfProtectedHTTPClient = originalProtectedClient
	})

	fetchSetting.EnableSSRFProtection = false
	expected := &http.Client{}
	httpClient = expected
	ssrfProtectedHTTPClient = &http.Client{}

	require.Same(t, expected, GetSSRFProtectedHTTPClient())
}

func TestProtectedFetchRoundTripperUsesConfiguredProxy(t *testing.T) {
	configureSSRFTestFetchSetting(t)
	proxyURL := mustParseURL(t, "http://127.0.0.1:3128")
	var dialed []string
	client := newProtectedFetchHTTPClientWithProxy(
		staticSSRFResolver{},
		func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return nil, errors.New("stop after proxy dial")
		},
		staticProtection(&common.SSRFProtection{
			AllowPrivateIp:         false,
			DomainFilterMode:       false,
			IpFilterMode:           false,
			ApplyIPFilterForDomain: true,
		}),
		func(req *http.Request) (*url.URL, error) {
			return proxyURL, nil
		},
	)
	req, err := http.NewRequest(http.MethodGet, "http://93.184.216.34/resource", nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.Error(t, err)
	require.Nil(t, resp)
	require.Equal(t, []string{"127.0.0.1:3128"}, dialed)
}

func TestProtectedFetchRoundTripperRejectsPrivateTargetBeforeProxy(t *testing.T) {
	configureSSRFTestFetchSetting(t)
	proxyURL := mustParseURL(t, "http://127.0.0.1:3128")
	var dialed []string
	client := newProtectedFetchHTTPClientWithProxy(
		staticSSRFResolver{"localhost": {{IP: net.ParseIP("127.0.0.1")}}},
		func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return nil, errors.New("proxy should not be dialed")
		},
		staticProtection(&common.SSRFProtection{
			AllowPrivateIp:         false,
			DomainFilterMode:       false,
			IpFilterMode:           false,
			ApplyIPFilterForDomain: true,
		}),
		func(req *http.Request) (*url.URL, error) {
			return proxyURL, nil
		},
	)
	req, err := http.NewRequest(http.MethodGet, "http://localhost/resource", nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.Error(t, err)
	require.Nil(t, resp)
	require.Contains(t, err.Error(), "private IP address not allowed")
	require.Empty(t, dialed)
}

func TestProtectedFetchRoundTripperNoProxyUsesProtectedDialer(t *testing.T) {
	configureSSRFTestFetchSetting(t)
	var dialed []string
	client := newProtectedFetchHTTPClientWithProxy(
		staticSSRFResolver{},
		func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return nil, errors.New("unexpected direct dial")
		},
		staticProtection(&common.SSRFProtection{
			AllowPrivateIp:         false,
			DomainFilterMode:       false,
			IpFilterMode:           false,
			ApplyIPFilterForDomain: true,
		}),
		func(req *http.Request) (*url.URL, error) {
			return nil, nil
		},
	)
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1/resource", nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.Error(t, err)
	require.Nil(t, resp)
	require.Contains(t, err.Error(), "private IP address not allowed")
	require.Empty(t, dialed)
}

func TestProtectedFetchRoundTripperReusesTransportPerProxy(t *testing.T) {
	client := newProtectedFetchHTTPClientWithDialer(nil, nil, nil)
	roundTripper, ok := client.Transport.(*ssrfProtectedRoundTripper)
	require.True(t, ok)

	direct := roundTripper.transportFor(nil)
	directAgain := roundTripper.transportFor(nil)
	proxied := roundTripper.transportFor(mustParseURL(t, "http://127.0.0.1:3128"))

	require.Same(t, direct, directAgain)
	require.NotSame(t, direct, proxied)
	require.True(t, direct.ForceAttemptHTTP2)
	require.False(t, direct.DisableKeepAlives)
}

func TestReactorUploadFakeDNS(t *testing.T) {
	const bucket = "reactor-uploads-qdph.s3.us-west-2.amazonaws.com"
	const files = "reactor-files-uswe2-prod.s3-accelerate.amazonaws.com"
	fake4, fake6 := "198.18.0.46", "2001:2::2e"
	for _, tc := range []struct {
		name, env, host, port     string
		answers, denyIPs          []string
		generalFetch, insecureTLS bool
		wantDial                  []string
	}{
		{name: "local preupload", env: "dev", host: files, answers: []string{fake4, fake6}, wantDial: []string{fake4, fake6}},
		{name: "production preupload", env: "production", host: files, answers: []string{fake4}},
		{name: "local preupload lookalike", env: "dev", host: files + ".example.com", answers: []string{fake4}},
		{name: "local S3 dual stack", env: "dev", host: bucket, answers: []string{fake4, fake6}, wantDial: []string{fake4, fake6}},
		{name: "local Halo S3 us-east-2", env: "dev", host: "reactor-uploads-fpcx.s3.us-east-2.amazonaws.com", answers: []string{fake4, fake6}, wantDial: []string{fake4, fake6}},
		{name: "local GCS IPv6", env: "dev", host: "storage.googleapis.com", answers: []string{fake6}, wantDial: []string{fake6}},
		{name: "local S3 path style", env: "dev", host: "s3.amazonaws.com", answers: []string{"198.19.255.254"}, wantDial: []string{"198.19.255.254"}},
		{name: "production", env: "production", host: bucket, answers: []string{fake4}},
		{name: "unset environment", host: bucket, answers: []string{fake6}},
		{name: "ordinary fetch in dev", env: "dev", host: bucket, answers: []string{fake4}, generalFetch: true},
		{name: "other HTTPS port", env: "dev", host: bucket, port: "8443", answers: []string{fake4}},
		{name: "TLS verification disabled", env: "dev", host: bucket, answers: []string{fake4}, insecureTLS: true},
		{name: "lookalike host", env: "dev", host: bucket + ".example.com", answers: []string{fake4}},
		{name: "literal URL", env: "dev", host: fake4},
		{name: "mixed metadata and fake IPs", env: "dev", host: bucket, answers: []string{fake4, "169.254.169.254"}},
		{name: "private IPv6", env: "dev", host: bucket, answers: []string{"fd00::1"}},
		{name: "explicitly denied fake IP", env: "dev", host: bucket, answers: []string{fake4}, denyIPs: []string{"198.18.0.0/15"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ENV", tc.env)
			configureSSRFTestFetchSetting(t)
			system_setting.GetFetchSetting().IpList = tc.denyIPs
			system_setting.GetFetchSetting().AllowedPorts = []string{"443", "8443"}
			oldTLS := common.TLSInsecureSkipVerify
			common.TLSInsecureSkipVerify = tc.insecureTLS
			t.Cleanup(func() { common.TLSInsecureSkipVerify = oldTLS })
			answers := make([]net.IPAddr, 0, len(tc.answers))
			for _, raw := range tc.answers {
				answers = append(answers, net.IPAddr{IP: net.ParseIP(raw)})
			}
			var dialed []string
			endOfDial := errors.New("reached test dialer")
			resolver := staticSSRFResolver{tc.host: answers}
			dial := func(_ context.Context, _, address string) (net.Conn, error) {
				dialed = append(dialed, address)
				return nil, endOfDial
			}
			direct := func(*http.Request) (*url.URL, error) { return nil, nil }
			originalFetch, originalDev := ssrfProtectedHTTPClient, reactorDevUploadClient
			t.Cleanup(func() { ssrfProtectedHTTPClient, reactorDevUploadClient = originalFetch, originalDev })
			ssrfProtectedHTTPClient = newProtectedFetchHTTPClientWithProxy(resolver, dial, currentFetchProtection, direct)
			reactorDevUploadClient = func() *http.Client {
				return newProtectedFetchHTTPClientWithProxy(resolver, dial, reactorDevUploadProtection, direct)
			}
			host := tc.host
			if tc.port != "" {
				host = net.JoinHostPort(host, tc.port)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "https://"+host+"/reference.png", nil)
			require.NoError(t, err)
			if tc.generalFetch {
				_, err = GetSSRFProtectedHTTPClient().Do(req)
			} else {
				_, err = PutReactorStorage(req)
			}
			if len(tc.wantDial) > 0 {
				require.ErrorIs(t, err, endOfDial)
				var want []string
				for _, ip := range tc.wantDial {
					want = append(want, net.JoinHostPort(ip, "443"))
				}
				require.Equal(t, want, dialed)
				return
			}
			require.Empty(t, dialed)
			if len(tc.denyIPs) > 0 {
				require.ErrorContains(t, err, "ip in blacklist")
			} else {
				require.ErrorIs(t, err, common.ErrPrivateIPNotAllowed)
			}
		})
	}
}
