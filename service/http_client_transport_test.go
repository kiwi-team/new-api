package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func withRelayHTTPTransportSettings(t *testing.T) {
	t.Helper()
	prevMaxIdle := common.RelayMaxIdleConns
	prevPerHost := common.RelayMaxIdleConnsPerHost
	prevTimeout := common.RelayIdleConnTimeout
	prevPingIdle, prevPingTimeout := common.RelayHTTP2PingIdleTimeout, common.RelayHTTP2PingTimeout
	common.RelayMaxIdleConns = 500
	common.RelayMaxIdleConnsPerHost = 100
	common.RelayIdleConnTimeout = 90
	common.RelayHTTP2PingIdleTimeout, common.RelayHTTP2PingTimeout = 1, 1
	t.Cleanup(func() {
		common.RelayMaxIdleConns = prevMaxIdle
		common.RelayMaxIdleConnsPerHost = prevPerHost
		common.RelayIdleConnTimeout = prevTimeout
		common.RelayHTTP2PingIdleTimeout, common.RelayHTTP2PingTimeout = prevPingIdle, prevPingTimeout
	})
}

func initDefaultHTTPClientFixture(t *testing.T) *http.Client {
	t.Helper()
	withRelayHTTPTransportSettings(t)
	if httpClient == nil {
		InitHttpClient()
	} else {
		ResetProxyClientCache()
	}
	require.NotNil(t, httpClient)
	t.Cleanup(ResetProxyClientCache)
	return httpClient
}

func TestShardedRoundTripperPerOriginRotation(t *testing.T) {
	s := &shardedRoundTripper{n: 4}
	originA := "https://a.example:443"
	originB := "https://b.example:443"

	gotA := make([]uint32, 0, 8)
	for range 8 {
		gotA = append(gotA, s.pickShard(originA))
	}
	assert.Equal(t, []uint32{0, 1, 2, 3, 0, 1, 2, 3}, gotA)

	gotB := make([]uint32, 0, 4)
	for range 4 {
		gotB = append(gotB, s.pickShard(originB))
	}
	assert.Equal(t, []uint32{0, 1, 2, 3}, gotB, "independent origins must have independent counters")

	var wg sync.WaitGroup
	const workers = 32
	const perWorker = 50
	var badShardCount atomic.Uint32
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for range perWorker {
				idx := s.pickShard(originA)
				if idx >= 4 {
					badShardCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, uint32(0), badShardCount.Load())
}

func TestOriginKeyUsesSchemeAndHost(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "HTTPS://Example.COM:8443/path", nil)
	assert.Equal(t, "https://Example.COM:8443", originKey(req))
}

func testTLSClientConfig(t *testing.T, server *httptest.Server) *tls.Config {
	t.Helper()
	pool := x509.NewCertPool()
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	require.True(t, pool.AppendCertsFromPEM(certPEM))
	return &tls.Config{RootCAs: pool}
}

func startHTTP2TLSServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func drainClose(t *testing.T, resp *http.Response) {
	t.Helper()
	require.NotNil(t, resp)
	_, err := io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
}

func TestAutoOneShardNegotiatesHTTP2SingleConnection(t *testing.T) {
	withRelayHTTPTransportSettings(t)

	var mu sync.Mutex
	addrs := make(map[string]struct{})
	var sawHTTP2 atomic.Bool

	server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		addrs[r.RemoteAddr] = struct{}{}
		mu.Unlock()
		if r.ProtoMajor == 2 {
			sawHTTP2.Store(true)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	client := newHTTPClientWithPolicyAndTLS(defaultHTTPTransportPolicy(), testTLSClientConfig(t, server))
	for range 4 {
		resp, err := client.Get(server.URL)
		require.NoError(t, err)
		assert.Equal(t, 2, resp.ProtoMajor)
		drainClose(t, resp)
	}

	mu.Lock()
	defer mu.Unlock()
	assert.True(t, sawHTTP2.Load())
	assert.Len(t, addrs, 1, "auto+1 must reuse a single HTTP/2 connection")
}

// Hold the first HEADERS write below TLS while another stream uses the
// connection. The gate opens on a trace event, without estimating latency.
type gatedHeaderConn struct {
	net.Conn
	armed           *atomic.Bool
	writing, resume chan struct{}
}

func (c *gatedHeaderConn) Write(p []byte) (int, error) {
	if c.armed.CompareAndSwap(true, false) {
		close(c.writing)
		<-c.resume
	}
	return c.Conn.Write(p)
}

func TestRequestTimingHTTP2SharedWrite(t *testing.T) {
	previous := common.RequestTimingEnabled
	common.RequestTimingEnabled = true
	t.Cleanup(func() { common.RequestTimingEnabled = previous })
	server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	factory, err := newTransportFactory(nil, testTLSClientConfig(t, server))
	require.NoError(t, err)
	var armed atomic.Bool
	writing, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	client := newHTTPClientFromTransportFactory(defaultHTTPTransportPolicy(), func() *http.Transport {
		tr := factory()
		dial := tr.DialContext
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &gatedHeaderConn{conn, &armed, writing, resume}, nil
		}
		return tr
	})
	defer client.CloseIdleConnections()
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	send := func(trace *httptrace.ClientTrace) (*common.RequestTiming, <-chan error) {
		source, timing := common.NewRequestTiming(ctx, "http2", "", nil)
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(source, trace), http.MethodGet, server.URL, nil)
		require.NoError(t, err)
		req.Header.Set("X-Private-Header", "private-value")
		done := make(chan error, 1)
		go func() {
			resp, err := common.DoTimedHTTP(source, client, req, "inference", true)
			if err == nil {
				err = resp.Body.Close()
			}
			done <- err
		}()
		return timing, done
	}
	first, firstDone := send(&httptrace.ClientTrace{
		WroteHeaderField: func(string, []string) { armed.Store(true) },
	})
	select {
	case <-writing:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	gotConn := make(chan struct{})
	var writeDone <-chan struct{}
	second, secondDone := send(&httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if conn := common.HTTP2Connection(info.Conn); conn != nil {
				writeDone = conn.PendingWrite()
			}
			close(gotConn)
		},
	})
	select {
	case <-gotConn:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	snapshot := func(timing *common.RequestTiming) map[string]any {
		return timing.Snapshot("consume_log")["outbound_calls"].([]map[string]any)[0]
	}
	a, b := snapshot(first), snapshot(second)
	require.NotEmpty(t, a["connection_id"])
	assert.Equal(t, a["connection_id"], b["connection_id"])
	assert.Equal(t, "HTTP/2.0", b["upstream_http_protocol"])
	assert.Equal(t, true, b["connection_reused"])
	assert.Equal(t, false, b["connection_was_idle"])
	assert.EqualValues(t, 2, b["connection_active_requests"])
	assert.NotNil(t, a["first_header_field_at_ms"])
	assert.Nil(t, a["upstream_header_write_ms"])
	assert.Nil(t, b["first_header_field_at_ms"])
	assert.Nil(t, b["upstream_before_header_field_ms"])

	require.NotNil(t, writeDone)
	select {
	case <-writeDone:
		t.Fatal("blocked write reported idle")
	default:
	}
	release()
	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)
	select {
	case <-writeDone:
	default:
		t.Fatal("completed write still counted against draining budget")
	}
	sent, queued := snapshot(first), snapshot(second)
	assert.Nil(t, b["first_header_field_at_ms"], "pending snapshot remains immutable")
	assert.Positive(t, sent["connection_write_during_header_ms"])
	assert.Positive(t, queued["connection_write_before_header_ms"])
	assert.Equal(t, queued["request_headers_written_at_ms"].(int64)-queued["got_conn_at_ms"].(int64),
		queued["upstream_before_header_field_ms"].(int64)+queued["upstream_header_write_ms"].(int64))
	data, err := common.Marshal(sent)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "private-value")
	assert.NotContains(t, string(data), "X-Private-Header")
	assert.NotContains(t, string(data), server.Listener.Addr().String())
	third, done := send(&httptrace.ClientTrace{})
	require.NoError(t, <-done)
	idle := snapshot(third)
	assert.Equal(t, a["connection_id"], idle["connection_id"])
	assert.EqualValues(t, 1, idle["connection_active_requests"])
	assert.Equal(t, true, idle["connection_was_idle"])
	assert.NotNil(t, idle["connection_idle_ms"])
}

func TestRequestTimingHTTP2EightShards(t *testing.T) {
	previous := common.RequestTimingEnabled
	common.RequestTimingEnabled = true
	t.Cleanup(func() { common.RequestTimingEnabled = previous })
	server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	policy := HTTPTransportPolicy{Protocol: dto.HTTPProtocolAuto, Shards: 8}
	client := newHTTPClientWithPolicyAndTLS(policy, testTLSClientConfig(t, server))
	defer client.CloseIdleConnections()
	var ids []string
	for i := range 9 {
		ctx, timing := common.NewRequestTiming(t.Context(), "shards", "", nil)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		require.NoError(t, err)
		resp, err := common.DoTimedHTTP(ctx, client, req, "inference", true)
		require.NoError(t, err)
		drainClose(t, resp)
		call := timing.Snapshot("request_end")["outbound_calls"].([]map[string]any)[0]
		require.Equal(t, "HTTP/2.0", call["upstream_http_protocol"])
		assert.EqualValues(t, i%8+1, call["connection_shard"])
		assert.EqualValues(t, 8, call["connection_shard_count"])
		assert.EqualValues(t, 1, call["connection_active_requests"])
		require.NotEmpty(t, call["connection_id"])
		if i == 8 {
			assert.Equal(t, ids[0], call["connection_id"])
			assert.Equal(t, true, call["connection_reused"])
		} else {
			assert.NotContains(t, ids, call["connection_id"])
			ids = append(ids, call["connection_id"].(string))
		}
	}
}

func TestFourShardHTTP2ReusesExactlyFourConnections(t *testing.T) {
	withRelayHTTPTransportSettings(t)

	var mu sync.Mutex
	addrs := make(map[string]struct{})
	var nonHTTP2Count atomic.Uint32

	server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		addrs[r.RemoteAddr] = struct{}{}
		mu.Unlock()
		if r.ProtoMajor != 2 {
			nonHTTP2Count.Add(1)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	policy := HTTPTransportPolicy{Protocol: dto.HTTPProtocolAuto, Shards: 4}
	client := newHTTPClientWithPolicyAndTLS(policy, testTLSClientConfig(t, server))
	for range 8 {
		resp, err := client.Get(server.URL)
		require.NoError(t, err)
		assert.Equal(t, 2, resp.ProtoMajor)
		drainClose(t, resp)
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, uint32(0), nonHTTP2Count.Load())
	assert.Len(t, addrs, 4, "four shards must establish and reuse exactly four connections")
}

func TestForcedHTTP1AgainstHTTP2Server(t *testing.T) {
	withRelayHTTPTransportSettings(t)

	var nonHTTP1Count atomic.Uint32
	server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			nonHTTP1Count.Add(1)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	policy := HTTPTransportPolicy{Protocol: dto.HTTPProtocolHTTP1, Shards: 1}
	client := newHTTPClientWithPolicyAndTLS(policy, testTLSClientConfig(t, server))
	resp, err := client.Get(server.URL)
	require.NoError(t, err)
	assert.Equal(t, 1, resp.ProtoMajor)
	drainClose(t, resp)
	assert.Equal(t, uint32(0), nonHTTP1Count.Load())

	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.False(t, transport.DisableKeepAlives)
	assert.False(t, transport.ForceAttemptHTTP2)
	assert.NotNil(t, transport.TLSNextProto)
	assert.Len(t, transport.TLSNextProto, 0)
}

func TestForcedHTTP1ConcurrentDistinctConnections(t *testing.T) {
	withRelayHTTPTransportSettings(t)

	const k = 8
	var mu sync.Mutex
	addrs := make(map[string]struct{})
	arrived := make(chan struct{}, k)
	release := make(chan struct{})
	var nonHTTP1Count atomic.Uint32

	server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		addrs[r.RemoteAddr] = struct{}{}
		mu.Unlock()
		if r.ProtoMajor != 1 {
			nonHTTP1Count.Add(1)
		}
		arrived <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	policy := HTTPTransportPolicy{Protocol: dto.HTTPProtocolHTTP1, Shards: 1}
	client := newHTTPClientWithPolicyAndTLS(policy, testTLSClientConfig(t, server))

	errCh := make(chan error, k)
	for range k {
		go func() {
			resp, err := client.Get(server.URL)
			if err != nil {
				errCh <- err
				return
			}
			if resp.ProtoMajor != 1 {
				errCh <- fmt.Errorf("expected HTTP/1.x, got %s", resp.Proto)
				_ = resp.Body.Close()
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			errCh <- nil
		}()
	}

	for range k {
		<-arrived
	}
	mu.Lock()
	activeAddrs := len(addrs)
	mu.Unlock()
	close(release)

	for range k {
		require.NoError(t, <-errCh)
	}
	assert.Equal(t, uint32(0), nonHTTP1Count.Load())
	assert.Equal(t, k, activeAddrs, "all HTTP/1.1 handlers active together must use K distinct connections")
}

func TestHTTPClientCachePolicyAndCompatibility(t *testing.T) {
	defaultClient := initDefaultHTTPClientFixture(t)

	compat, err := GetHttpClientWithProxy("")
	require.NoError(t, err)
	aware, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{})
	require.NoError(t, err)
	assert.Same(t, defaultClient, compat)
	assert.Same(t, compat, aware)
	assert.Same(t, GetHttpClient(), aware)

	http1, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1})
	require.NoError(t, err)
	assert.NotSame(t, aware, http1)

	sharded, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{HTTP2ConnectionShards: 4})
	require.NoError(t, err)
	assert.NotSame(t, aware, sharded)
	assert.NotSame(t, http1, sharded)

	proxyA := "http://proxy.example:8080"
	proxyAlias := "http://proxy.example:8080/"
	clientA, err := GetHttpClientWithProxy(proxyA)
	require.NoError(t, err)
	clientAlias, err := GetHttpClientWithProxy(proxyAlias)
	require.NoError(t, err)
	assert.Same(t, clientA, clientAlias, "canonical proxy aliases must share the default policy client")

	proxyHTTP1, err := GetHttpClientWithProxySettings(proxyA, dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1})
	require.NoError(t, err)
	assert.NotSame(t, clientA, proxyHTTP1)

	insecure, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{TLSInsecureSkipVerify: true})
	require.NoError(t, err)
	assert.NotSame(t, aware, insecure, "skip-verify channels must not share the verifying client")
	insecureHTTP1, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1, TLSInsecureSkipVerify: true})
	require.NoError(t, err)
	assert.NotSame(t, http1, insecureHTTP1)
	proxyInsecure, err := GetHttpClientWithProxySettings(proxyA, dto.ChannelSettings{TLSInsecureSkipVerify: true})
	require.NoError(t, err)
	assert.NotSame(t, clientA, proxyInsecure)
}

func TestChannelTLSInsecureSkipVerifyAcceptsUntrustedUpstream(t *testing.T) {
	initDefaultHTTPClientFixture(t)
	upstream := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	connectProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		target, err := net.Dial("tcp", r.Host)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer target.Close()
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() { _, _ = io.Copy(target, conn) }()
		_, _ = io.Copy(conn, target)
	}))
	t.Cleanup(connectProxy.Close)

	skip := dto.ChannelSettings{TLSInsecureSkipVerify: true}
	testCases := []struct {
		name      string
		proxy     string
		settings  dto.ChannelSettings
		wantProto int // zero means certificate verification must fail
	}{
		{name: "default direct verifies", settings: dto.ChannelSettings{}},
		{name: "default proxy verifies", proxy: connectProxy.URL, settings: dto.ChannelSettings{}},
		{name: "http1 verifies", settings: dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1}},
		{name: "skip direct", settings: skip, wantProto: 2},
		{name: "skip proxy", proxy: connectProxy.URL, settings: skip, wantProto: 2},
		{name: "skip http1", settings: dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1, TLSInsecureSkipVerify: true}, wantProto: 1},
		{name: "skip sharded", settings: dto.ChannelSettings{HTTP2ConnectionShards: 3, TLSInsecureSkipVerify: true}, wantProto: 2},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client, err := GetHttpClientWithProxySettings(tc.proxy, tc.settings)
			require.NoError(t, err)
			resp, err := client.Get(upstream.URL)
			if tc.wantProto == 0 {
				var verifyErr *tls.CertificateVerificationError
				require.ErrorAs(t, err, &verifyErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantProto, resp.ProtoMajor)
			drainClose(t, resp)
		})
	}
}

func TestHTTPClientCacheConcurrentGetOrCreate(t *testing.T) {
	initDefaultHTTPClientFixture(t)

	proxyURL := "http://concurrent-proxy.example:9090"
	const workers = 32
	results := make([]*http.Client, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		i := i
		go func() {
			defer wg.Done()
			client, err := GetHttpClientWithProxySettings(proxyURL, dto.ChannelSettings{HTTP2ConnectionShards: 3})
			errs[i] = err
			results[i] = client
		}()
	}
	wg.Wait()
	for i := range workers {
		require.NoError(t, errs[i])
	}
	for i := 1; i < workers; i++ {
		assert.Same(t, results[0], results[i])
	}
}

type closeCountingRoundTripper struct {
	closes atomic.Int32
}

func (c *closeCountingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       http.NoBody,
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func (c *closeCountingRoundTripper) CloseIdleConnections() {
	c.closes.Add(1)
}

func TestShardedRoundTripperCloseIdleConnectionsFansOut(t *testing.T) {
	trackers := []*closeCountingRoundTripper{{}, {}, {}}
	shards := make([]http.RoundTripper, len(trackers))
	for i, tracker := range trackers {
		shards[i] = tracker
	}
	s := &shardedRoundTripper{shards: shards, n: uint32(len(shards))}
	s.CloseIdleConnections()
	for _, tracker := range trackers {
		assert.Equal(t, int32(1), tracker.closes.Load())
	}
}

func TestInvalidateProxyClientClosesAllPolicyVariants(t *testing.T) {
	initDefaultHTTPClientFixture(t)

	proxyURL := "http://invalidate-proxy.example:8080"
	defaultClient, err := GetHttpClientWithProxy(proxyURL)
	require.NoError(t, err)
	http1Client, err := GetHttpClientWithProxySettings(proxyURL, dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1})
	require.NoError(t, err)
	shardedClient, err := GetHttpClientWithProxySettings(proxyURL, dto.ChannelSettings{HTTP2ConnectionShards: 2})
	require.NoError(t, err)
	insecureClient, err := GetHttpClientWithProxySettings(proxyURL, dto.ChannelSettings{TLSInsecureSkipVerify: true})
	require.NoError(t, err)

	InvalidateProxyClient(proxyURL)

	afterDefault, err := GetHttpClientWithProxy(proxyURL)
	require.NoError(t, err)
	afterHTTP1, err := GetHttpClientWithProxySettings(proxyURL, dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1})
	require.NoError(t, err)
	afterSharded, err := GetHttpClientWithProxySettings(proxyURL, dto.ChannelSettings{HTTP2ConnectionShards: 2})
	require.NoError(t, err)
	afterInsecure, err := GetHttpClientWithProxySettings(proxyURL, dto.ChannelSettings{TLSInsecureSkipVerify: true})
	require.NoError(t, err)

	assert.NotSame(t, defaultClient, afterDefault)
	assert.NotSame(t, http1Client, afterHTTP1)
	assert.NotSame(t, shardedClient, afterSharded)
	assert.NotSame(t, insecureClient, afterInsecure)
}

func TestResetProxyClientCacheKeepsDefaultPointerAndRecreatesVariants(t *testing.T) {
	defaultClient := initDefaultHTTPClientFixture(t)

	http1Client, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1})
	require.NoError(t, err)
	shardedClient, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{HTTP2ConnectionShards: 3})
	require.NoError(t, err)
	proxyClient, err := GetHttpClientWithProxy("http://reset-proxy.example:8080")
	require.NoError(t, err)
	insecureClient, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{TLSInsecureSkipVerify: true})
	require.NoError(t, err)

	ResetProxyClientCache()

	assert.Same(t, defaultClient, GetHttpClient(), "default httpClient pointer must stay stable across reset")
	aware, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{})
	require.NoError(t, err)
	assert.Same(t, defaultClient, aware)

	afterHTTP1, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1})
	require.NoError(t, err)
	afterSharded, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{HTTP2ConnectionShards: 3})
	require.NoError(t, err)
	afterProxy, err := GetHttpClientWithProxy("http://reset-proxy.example:8080")
	require.NoError(t, err)
	afterInsecure, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{TLSInsecureSkipVerify: true})
	require.NoError(t, err)
	assert.NotSame(t, http1Client, afterHTTP1)
	assert.NotSame(t, shardedClient, afterSharded)
	assert.NotSame(t, proxyClient, afterProxy)
	assert.NotSame(t, insecureClient, afterInsecure)
}

func TestResetProxyClientCacheClosesDefaultIdlePool(t *testing.T) {
	defaultClient := initDefaultHTTPClientFixture(t)
	tracker := &closeCountingRoundTripper{}
	previousTransport := defaultClient.Transport
	defaultClient.Transport = tracker
	t.Cleanup(func() {
		defaultClient.Transport = previousTransport
	})

	ResetProxyClientCache()

	assert.Same(t, defaultClient, GetHttpClient())
	assert.GreaterOrEqual(t, tracker.closes.Load(), int32(1), "reset must close idle connections on the stable default client")
	aware, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{})
	require.NoError(t, err)
	assert.Same(t, defaultClient, aware)
}

func TestResetProxyClientCacheConcurrentWithGetHttpClient(t *testing.T) {
	initDefaultHTTPClientFixture(t)

	const workers = 64
	var wg sync.WaitGroup
	wg.Add(workers * 2)
	for range workers {
		go func() {
			defer wg.Done()
			_ = GetHttpClient()
		}()
		go func() {
			defer wg.Done()
			ResetProxyClientCache()
		}()
	}
	wg.Wait()
	assert.NotNil(t, GetHttpClient())
	aware, err := GetHttpClientWithProxySettings("", dto.ChannelSettings{})
	require.NoError(t, err)
	assert.Same(t, GetHttpClient(), aware)
}

func TestCloseIdleConnectionsRedialsHTTP2(t *testing.T) {
	withRelayHTTPTransportSettings(t)

	var mu sync.Mutex
	addrs := make([]string, 0, 2)

	server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		addrs = append(addrs, r.RemoteAddr)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	client := newHTTPClientWithPolicyAndTLS(defaultHTTPTransportPolicy(), testTLSClientConfig(t, server))
	resp, err := client.Get(server.URL)
	require.NoError(t, err)
	drainClose(t, resp)

	client.CloseIdleConnections()

	resp, err = client.Get(server.URL)
	require.NoError(t, err)
	drainClose(t, resp)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, addrs, 2)
	assert.NotEqual(t, addrs[0], addrs[1], "after CloseIdleConnections the next request must redial")
}

func TestNormalizeHTTPTransportPolicyClampsWithoutPanic(t *testing.T) {
	assert.Equal(t, defaultHTTPTransportPolicy(), NormalizeHTTPTransportPolicy(dto.ChannelSettings{}))
	assert.Equal(t, HTTPTransportPolicy{Protocol: dto.HTTPProtocolAuto, Shards: 1}, NormalizeHTTPTransportPolicy(dto.ChannelSettings{HTTPProtocol: "AUTO"}))
	assert.Equal(t, HTTPTransportPolicy{Protocol: dto.HTTPProtocolHTTP1, Shards: 1}, NormalizeHTTPTransportPolicy(dto.ChannelSettings{HTTPProtocol: "HTTP1", HTTP2ConnectionShards: 8}))
	assert.Equal(t, HTTPTransportPolicy{Protocol: dto.HTTPProtocolAuto, Shards: 1}, NormalizeHTTPTransportPolicy(dto.ChannelSettings{HTTPProtocol: "http3"}))
	assert.Equal(t, HTTPTransportPolicy{Protocol: dto.HTTPProtocolAuto, Shards: 1}, NormalizeHTTPTransportPolicy(dto.ChannelSettings{HTTP2ConnectionShards: -3}))
	assert.Equal(t, HTTPTransportPolicy{Protocol: dto.HTTPProtocolAuto, Shards: 8}, NormalizeHTTPTransportPolicy(dto.ChannelSettings{HTTP2ConnectionShards: 99}))
}

// serveHTTP2ProbePeer can withhold PING acknowledgements without sending FIN or
// RST, reproducing an upstream connection silently lost by an intermediary.
func serveHTTP2ProbePeer(conn net.Conn, acknowledge bool, pings *atomic.Int32) error {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(conn, preface); err != nil {
		return err
	}
	if string(preface) != http2.ClientPreface {
		return fmt.Errorf("unexpected HTTP/2 preface: %q", preface)
	}
	framer := http2.NewFramer(conn, conn)
	framer.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	if err := framer.WriteSettings(); err != nil {
		return err
	}
	var streamID uint32
	for {
		frame, err := framer.ReadFrame()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		switch frame := frame.(type) {
		case *http2.SettingsFrame:
			if !frame.IsAck() {
				if err := framer.WriteSettingsAck(); err != nil {
					return err
				}
			}
		case *http2.MetaHeadersFrame:
			streamID = frame.StreamID
			var block bytes.Buffer
			if err := hpack.NewEncoder(&block).WriteField(hpack.HeaderField{Name: ":status", Value: "200"}); err != nil {
				return err
			}
			if err := framer.WriteHeaders(http2.HeadersFrameParam{StreamID: streamID, BlockFragment: block.Bytes(), EndHeaders: true}); err != nil {
				return err
			}
			if err := framer.WriteData(streamID, false, []byte("start")); err != nil {
				return err
			}
		case *http2.PingFrame:
			if frame.IsAck() {
				continue
			}
			count := pings.Add(1)
			if acknowledge {
				if err := framer.WritePing(true, frame.Data); err != nil {
					return err
				}
				if count >= 2 && streamID != 0 {
					if err := framer.WriteData(streamID, true, []byte("end")); err != nil {
						return err
					}
					streamID = 0
				}
			}
		}
	}
}

func TestRelayHTTP2HealthCheck(t *testing.T) {
	for _, tc := range []struct {
		name        string
		idleTimeout int
		acknowledge bool
	}{
		{name: "disabled", idleTimeout: 0},
		{name: "healthy slow response", idleTimeout: 1, acknowledge: true},
		{name: "unresponsive connection", idleTimeout: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withRelayHTTPTransportSettings(t)
			common.RelayHTTP2PingIdleTimeout = tc.idleTimeout

			var connections, pings atomic.Int32
			peerErrors := make(chan error, 4)
			server := httptest.NewUnstartedServer(nil)
			server.EnableHTTP2 = true
			server.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){
				"h2": func(_ *http.Server, conn *tls.Conn, _ http.Handler) {
					connection := connections.Add(1)
					acknowledge := tc.acknowledge || connection > 1
					peerErrors <- serveHTTP2ProbePeer(conn, acknowledge, &pings)
				},
			}
			server.StartTLS()
			t.Cleanup(server.Close)
			client := newHTTPClientWithPolicyAndTLS(defaultHTTPTransportPolicy(), testTLSClientConfig(t, server))
			client.Timeout = 7 * time.Second
			if tc.idleTimeout == 0 {
				client.Timeout = 3 * time.Second
			}
			t.Cleanup(client.CloseIdleConnections)

			resp, err := client.Get(server.URL)
			require.NoError(t, err)
			require.Equal(t, 2, resp.ProtoMajor)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, resp.Body.Close())
			if tc.idleTimeout == 0 {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Zero(t, pings.Load(), "disabled probes must preserve the existing transport behavior")
			} else if tc.acknowledge {
				require.NoError(t, err, "a slow response must survive acknowledged health checks")
				assert.Equal(t, "startend", string(body))
				assert.GreaterOrEqual(t, pings.Load(), int32(2))
				assert.Equal(t, int32(1), connections.Load())
			} else {
				require.ErrorContains(t, err, "http2: client connection lost")
				assert.Equal(t, "start", string(body), "already delivered content must not be replayed")
				assert.Equal(t, int32(1), connections.Load())
				require.NoError(t, <-peerErrors, "the peer must observe the failed connection close")

				resp, err = client.Get(server.URL)
				require.NoError(t, err)
				body, err = io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				assert.Equal(t, "startend", string(body))
				assert.Equal(t, int32(2), connections.Load(), "the next request must establish a fresh connection")
			}
		})
	}
}

func TestHTTP2IsolationEvidence(t *testing.T) {
	start := time.Now()
	for _, tc := range []struct {
		name               string
		sent, retrans, ack uint64
		busy               bool
		want               string
	}{
		{"retransmission", 16384, 1024, 2048, true, "retransmit"},
		{"stalled write", 0, 0, 0, true, "no_ack_progress"},
		{"flow control only", 0, 0, 0, false, ""},
		{"fast acknowledgements", 131072, 16384, 98304, true, ""},
		{"no retransmission", 65536, 0, 32768, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w h2Window
			for i := range 11 {
				elapsed := time.Duration(i) * time.Second
				v := common.HTTP2WriteSample{At: start.Add(elapsed), Sent: tc.sent * uint64(i), Retrans: tc.retrans * uint64(i), Acked: tc.ack * uint64(i), Cwnd: 3, NotSent: 2048}
				if tc.busy {
					v.Busy = elapsed
					v.WritingSince = start
				}
				reason := w.add(v, true, start)
				if i == 5 || i == 10 {
					assert.Equal(t, tc.want, reason)
				}
				assert.Equal(t, i == 10 && tc.want != "", w.severe >= 2)
			}
			w.add(common.HTTP2WriteSample{}, false, start)
			assert.Zero(t, w.severe, "missing evidence breaks continuity")
		})
	}
}

func TestHTTP2IsolationRoutingAndConfiguration(t *testing.T) {
	previous, ids := common.RelayHTTP2IsolationMode, common.RelayHTTP2IsolationChannels
	t.Cleanup(func() { common.RelayHTTP2IsolationMode, common.RelayHTTP2IsolationChannels = previous, ids })
	common.RelayHTTP2IsolationMode, common.RelayHTTP2IsolationChannels = common.ParseHTTP2Isolation("enforce", "1609, 1625")
	base := initDefaultHTTPClientFixture(t)
	a, err := GetChannelHTTPClient(1609, dto.ChannelSettings{})
	require.NoError(t, err)
	b, err := GetChannelHTTPClient(1625, dto.ChannelSettings{})
	require.NoError(t, err)
	assert.NotSame(t, a, b)
	outside, err := GetChannelHTTPClient(1626, dto.ChannelSettings{})
	require.NoError(t, err)
	assert.Same(t, base, outside)
	disabled, err := GetChannelHTTPClient(1609, dto.ChannelSettings{DisableHTTP2Isolation: true})
	require.NoError(t, err)
	assert.Same(t, base, disabled)
	http1, err := GetChannelHTTPClient(1609, dto.ChannelSettings{HTTPProtocol: "http1"})
	require.NoError(t, err)
	assert.IsType(t, &http.Transport{}, http1.Transport)
	for _, v := range []string{"1609,", "0", "-1", "a"} {
		mode, _ := common.ParseHTTP2Isolation("enforce", v)
		assert.Equal(t, "off", mode)
	}
	common.RelayHTTP2IsolationMode, common.RelayHTTP2IsolationChannels = common.ParseHTTP2Isolation("observe", "")
	observer, err := GetChannelHTTPClient(1609, dto.ChannelSettings{})
	require.NoError(t, err)
	assert.Same(t, base, observer.Transport.(*h2Pool).key.base)
	server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Peer", r.RemoteAddr)
		w.WriteHeader(http.StatusOK)
	}))
	settings := dto.ChannelSettings{TLSInsecureSkipVerify: true}
	legacy, err := GetHttpClientWithProxySettings("", settings)
	require.NoError(t, err)
	observed, err := GetChannelHTTPClient(1625, settings)
	require.NoError(t, err)
	prior, err := legacy.Get(server.URL)
	require.NoError(t, err)
	drainClose(t, prior)
	later, err := observed.Get(server.URL)
	require.NoError(t, err)
	drainClose(t, later)
	assert.Equal(t, prior.Header.Get("Peer"), later.Header.Get("Peer"))
	assert.Empty(t, observed.Transport.(*h2Pool).groups)
	common.RelayHTTP2IsolationMode = "off"
	off, err := GetChannelHTTPClient(1609, dto.ChannelSettings{})
	require.NoError(t, err)
	assert.Same(t, base, off)
}

func TestHTTP2IsolationKeepsHealthyShardsAndDrains(t *testing.T) {
	initDefaultHTTPClientFixture(t)
	client, err := GetChannelHTTPClient(1609, dto.ChannelSettings{HTTP2ConnectionShards: 8})
	require.NoError(t, err)
	p := client.Transport.(*h2Pool)
	var held []*h2Send
	admit := func(origin string) *h2Send {
		s, err := p.acquire(t.Context(), origin)
		require.NoError(t, err)
		s.parent = t.Context()
		_, s.cancel = context.WithCancelCause(t.Context())
		held = append(held, s)
		return s
	}
	defer func() {
		for _, s := range held {
			s.finish(nil)
		}
	}()
	for i := range 8 {
		require.Equal(t, i, admit("a:443").gen.slot)
	}
	g := held[0].group
	for _, i := range []int{1, 5} {
		g.mu.Lock()
		g.retireLocked(held[i].gen, time.Now(), "no_ack_progress")
		g.mu.Unlock()
	}
	for i := range 8 {
		s := admit("a:443")
		require.Equal(t, i, s.gen.slot)
		if i == 1 || i == 5 {
			assert.NotSame(t, held[i].gen.transport, s.gen.transport)
			assert.True(t, s.trial)
		}
	}
	for range 2 {
		for _, slot := range []int{0, 2, 3, 4, 6, 7} {
			assert.Equal(t, slot, admit("a:443").gen.slot)
		}
	}
	other := admit("b:443")
	assert.NotSame(t, held[0].gen.transport, other.gen.transport)
	held[1].progress(false)
	assert.True(t, held[9].gen.trial, "late completion must not release replacement")
	held[9].progress(false)
	assert.False(t, held[9].gen.trial)
	held[1].finish(nil)
	assert.NotContains(t, g.live, held[1].gen)
	writeDone := make(chan struct{})
	held[5].gen.pendingWrite = func() <-chan struct{} { return writeDone }
	held[5].finish(context.Canceled)
	g.mu.Lock()
	retained := g.live[held[5].gen]
	released := make(chan struct{})
	g.changed = released
	g.mu.Unlock()
	close(writeDone)
	require.True(t, retained, "cancellation alone cannot free the write budget")
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("retired transport never released")
	}
	g.mu.Lock()
	retained = g.live[held[5].gen]
	g.mu.Unlock()
	assert.False(t, retained)
	InvalidateChannelHTTPClient(1609)
	_, err = p.acquire(t.Context(), "a:443")
	assert.ErrorIs(t, err, errH2Capacity)
}

func TestHTTP2IsolationAdmissionDeadline(t *testing.T) {
	for _, delay := range []time.Duration{2900 * time.Millisecond, 3 * time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pool := &h2Pool{n: 1, groups: make(map[string]*h2Group), factory: func(int) http.RoundTripper { return &closeCountingRoundTripper{} }}
				g := &h2Group{pool: pool, slots: []h2Slot{{retryAt: time.Now().Add(delay)}}, live: map[*h2Generation]bool{}}
				pool.groups["a"] = g
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				_, err := pool.acquire(ctx, "a")
				require.ErrorIs(t, err, context.Canceled)
				s, err := pool.acquire(t.Context(), "a")
				if delay == 3*time.Second {
					require.ErrorIs(t, err, errH2Capacity)
					assert.Empty(t, g.live)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, s)
				assert.Equal(t, 1, g.refs)
			})
		})
	}
}

// Drive just the watch for this upload. Substitute the clock source while
// preserving the real stream, socket, trace callbacks and response lifetime.
func driveStalledUpload(t *testing.T, client *http.Client, req *http.Request) (*h2Watch, func(int)) {
	t.Helper()
	p := client.Transport.(*h2Pool)
	p.mu.Lock()
	g := p.groups[req.URL.Host]
	p.mu.Unlock()
	require.NotNil(t, g)
	g.mu.Lock()
	gen := g.slots[0].current
	var w *h2Watch
	for _, watch := range gen.conns {
		w = watch
	}
	g.mu.Unlock()
	require.NotNil(t, w)
	g.mu.Lock()
	w.timer.Stop()
	w = &h2Watch{id: w.id, channel: w.channel, shard: w.shard, sends: w.sends, sample: w.sample, pendingWrite: w.pendingWrite}
	gen.conns[w.id] = w
	for send := range w.sends {
		send.watch = w
	}
	g.mu.Unlock()
	start := time.Now()
	next := 0
	inject := func(second int) {
		for ; next <= second; next++ {
			elapsed := time.Duration(next) * time.Second
			g.mu.Lock()
			g.applySampleLocked(gen, w, common.HTTP2WriteSample{
				At: start.Add(elapsed), Busy: elapsed, WritingSince: start, NotSent: 2048,
			}, true)
		}
	}
	return w, inject
}

// Keep a real upload unfinished and an unrelated stream alive on the same
// TLS connection. Advance only the evidence clock, never production time.
func TestHTTP2IsolationPartialUpload(t *testing.T) {
	initDefaultHTTPClientFixture(t)
	releaseStream := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseStream) })
	received := make(chan struct{})
	var oldCalls, newCalls atomic.Int32
	server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Connection", r.RemoteAddr)
		switch r.URL.Path {
		case "/stream":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-releaseStream
			_, _ = io.WriteString(w, "intact")
		case "/stuck":
			oldCalls.Add(1)
			buf := make([]byte, 3)
			_, err := io.ReadFull(r.Body, buf)
			if err == nil {
				close(received)
			}
			_, _ = io.Copy(io.Discard, r.Body)
		case "/retry":
			newCalls.Add(1)
			_, _ = io.Copy(w, r.Body)
		}
	}))
	defer unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	settings := dto.ChannelSettings{TLSInsecureSkipVerify: true}
	client, err := GetChannelHTTPClient(1609, settings)
	require.NoError(t, err)
	stream, err := client.Get(server.URL + "/stream")
	require.NoError(t, err)
	defer stream.Body.Close()
	require.Equal(t, 2, stream.ProtoMajor)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", bytes.NewBufferString("abcdef"))
	storage, err := common.GetBodyStorage(c)
	require.NoError(t, err)
	defer common.CleanupBodyStorage(c)
	BeginHTTP2Attempt(c, true)
	reader, writer := io.Pipe()
	defer writer.Close()
	source, timing := common.NewRequestTiming(ctx, "partial", "", nil)
	req, err := http.NewRequestWithContext(source, http.MethodPost, server.URL+"/stuck", reader)
	require.NoError(t, err)
	req = BindHTTP2Attempt(c, req)
	done := make(chan error, 1)
	go func() {
		resp, err := common.DoTimedHTTP(source, client, req, "inference", true)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	_, err = writer.Write([]byte("abc"))
	require.NoError(t, err)
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	w, inject := driveStalledUpload(t, client, req)
	if runtime.GOOS == "linux" {
		sample, ok := w.sample()
		require.True(t, ok, "TCP_INFO must be available on the Linux test host")
		assert.Positive(t, sample.Cwnd)
		assert.Positive(t, sample.Acked)
	}
	inject(10)
	fresh, err := client.Get(server.URL + "/new")
	require.NoError(t, err)
	assert.NotEqual(t, stream.Header.Get("X-Connection"), fresh.Header.Get("X-Connection"))
	drainClose(t, fresh)
	inject(129)
	select {
	case err := <-done:
		t.Fatalf("canceled before grace expired: %v", err)
	default:
	}
	inject(130)
	select {
	case err = <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.ErrorIs(t, err, errH2Stalled)
	require.NoError(t, ctx.Err())
	apiErr := HTTP2RelayError(err)
	require.NotNil(t, apiErr)
	assert.True(t, apiErr.LocalError)
	require.Equal(t, "retry", DecideRelayRetry(c, apiErr, 1).Action)
	PrepareHTTP2Retry(c, 1609, apiErr)
	require.Nil(t, CheckHTTP2Retry(c, 1625))
	assert.False(t, c.GetBool(h2RiskUsed), "selecting the backup must not commit a replay")
	BeginHTTP2Attempt(c, true)
	nextClient, err := GetChannelHTTPClient(1625, settings)
	require.NoError(t, err)
	body := common.NewReplayableBodyReader(storage)
	nextReq, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/retry", body)
	require.NoError(t, err)
	reply, err := HTTP2RetryClient(c, 1625, nextClient).Do(BindHTTP2Attempt(c, nextReq))
	require.NoError(t, err)
	data, err := io.ReadAll(reply.Body)
	require.NoError(t, err)
	require.NoError(t, reply.Body.Close())
	calls := timing.Snapshot("consume_log")["outbound_calls"].([]map[string]any)
	require.Len(t, calls, 1)
	assert.EqualValues(t, 1, calls[0]["transport_exchange_count"])
	assert.Equal(t, "uploading_body", calls[0]["isolation_send_stage"])
	assert.Equal(t, "possible_duplicate", calls[0]["isolation_risk"])
	assert.EqualValues(t, 1625, calls[0]["isolation_next_channel"])
	assert.EqualValues(t, 120000, calls[0]["isolation_grace_ms"])
	assert.True(t, c.GetBool(h2RiskUsed))
	assert.Equal(t, "abcdef", string(data))
	assert.EqualValues(t, 1, oldCalls.Load())
	assert.EqualValues(t, 1, newCalls.Load())
	unblock()
	data, err = io.ReadAll(stream.Body)
	require.NoError(t, err)
	assert.Equal(t, "intact", string(data))
}

func TestHTTP2IsolationRetryBoundaries(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString("{}"))
	_, err := common.GetBodyStorage(c)
	require.NoError(t, err)
	defer common.CleanupBodyStorage(c)
	BeginHTTP2Attempt(c, true)
	req := BindHTTP2Attempt(c, c.Request)
	attempt := req.Context().Value(h2AttemptKey{}).(*h2Attempt)
	send := &h2Send{attempt: attempt}
	send.state.Store(h2Canceled)
	err1 := HTTP2RelayError(&h2Failure{kind: errH2Stalled, send: send, attempt: attempt})
	err2 := HTTP2RelayError(&h2Failure{kind: errH2Capacity, attempt: attempt})
	require.Equal(t, 503, err2.StatusCode)
	assert.Nil(t, HTTP2RelayError(context.Canceled))
	unknown := HTTP2RelayError(&h2Failure{kind: errH2Stalled})
	assert.Equal(t, "stop", DecideRelayRetry(c, unknown, 2).Action)
	attempt.calls.Add(1)
	assert.Equal(t, "stop", DecideRelayRetry(c, err2, 2).Action)
	attempt.calls.Add(-1)
	c.Set("token_channel_ids", []int{1609, 1625, 1700})
	prefix := new(atomic.Int64)
	common.SetContextKey(c, constant.ContextKeySSEPingBytes, prefix)
	n, err := c.Writer.WriteString(": PING\n\n")
	require.NoError(t, err)
	prefix.Store(int64(n))
	assert.Equal(t, "attempt_budget_exhausted", DecideRelayRetry(c, err1, 0).Reason)
	assert.Equal(t, "retry", DecideRelayRetry(c, err1, 2).Action)
	PrepareHTTP2Retry(c, 1609, err1)
	require.NotNil(t, CheckHTTP2Retry(c, 1609))
	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		received.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	require.Nil(t, CheckHTTP2Retry(c, 1625))
	backup := HTTP2RetryClient(c, 1625, server.Client())
	// Even an unmanaged HTTP/1.1 backup must observe a response that
	// arrived after channel selection and before the actual send.
	send.state.Or(h2ResponseSeen)
	_, err = backup.Post(server.URL, "application/json", bytes.NewReader([]byte("{}")))
	require.ErrorIs(t, err, errH2Stalled)
	assert.Zero(t, received.Load())
	assert.False(t, c.GetBool(h2RiskUsed))
	assert.Equal(t, "stop", DecideRelayRetry(c, err1, 2).Action)
	send.state.Store(h2Canceled | h2Written)
	require.NotNil(t, CheckHTTP2Retry(c, 1625))
	send.state.Store(h2Canceled)
	require.Nil(t, CheckHTTP2Retry(c, 1625))
	reply, err := backup.Post(server.URL, "application/json", bytes.NewReader([]byte("{}")))
	require.NoError(t, err)
	drainClose(t, reply)
	assert.EqualValues(t, 1, received.Load())
	assert.Equal(t, "isolation_replay_exhausted", DecideRelayRetry(c, err1, 1).Reason)
	assert.Equal(t, "retry", DecideRelayRetry(c, err2, 1).Action)
	providerErr := types.NewOpenAIError(fmt.Errorf("overloaded"), types.ErrorCodeBadResponseStatusCode, 503)
	assert.Equal(t, "retry", DecideRelayRetry(c, providerErr, 1).Action)
	_, err = c.Writer.WriteString("event: message_start\n\n")
	require.NoError(t, err)
	assert.Equal(t, "stop", DecideRelayRetry(c, err2, 1).Action)
}

func TestHTTP2IsolationSlowRetransmission(t *testing.T) {
	start := time.Now()
	for _, tc := range []struct {
		name         string
		retrans, ack uint64
		queued       uint32
		cwnd         uint32
		gap          bool
		isolate      bool
	}{
		{"persistent congestion", 1280, 3840, 112065, 2, false, true},
		{"low throughput alone", 0, 5120, 112065, 2, false, false},
		{"no backlog", 1280, 3840, 0, 2, false, false},
		{"healthy congestion window", 1280, 3840, 112065, 12, false, false},
		{"incomplete evidence", 1280, 3840, 112065, 2, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w h2Window
			for i := range 31 {
				d := time.Duration(i) * time.Second
				reason := w.add(common.HTTP2WriteSample{
					At: start.Add(d), Busy: d, WritingSince: start.Add(d - time.Second),
					Sent: uint64(i) * 5120, Acked: uint64(i) * tc.ack, Retrans: uint64(i) * tc.retrans,
					Cwnd: tc.cwnd, NotSent: tc.queued,
				}, !tc.gap || i != 17, start)
				if i == 30 && tc.isolate {
					require.Equal(t, "slow_retransmit", reason)
				} else {
					require.Empty(t, reason, "at second %d", i)
				}
			}
		})
	}
}

func TestHTTP2IsolationInterimResponse(t *testing.T) {
	initDefaultHTTPClientFixture(t)
	for _, code := range []int{http.StatusContinue, http.StatusEarlyHints} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				_, _ = io.Copy(w, r.Body)
			}))
			cli, err := GetChannelHTTPClient(1609, dto.ChannelSettings{TLSInsecureSkipVerify: true})
			require.NoError(t, err)
			r, w := io.Pipe()
			defer w.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			interim := make(chan int, 2)
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got1xxResponse: func(status int, _ textproto.MIMEHeader) error {
				interim <- status
				return nil
			}})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, r)
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() {
				resp, err := cli.Do(req)
				if err == nil {
					defer resp.Body.Close()
					var b []byte
					b, err = io.ReadAll(resp.Body)
					if err == nil && (string(b) != "payload" || resp.ProtoMajor != 2) {
						err = fmt.Errorf("unexpected %s response %q", resp.Proto, b)
					}
				}
				done <- err
			}()
			select {
			case got := <-interim:
				require.Equal(t, code, got)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			p := cli.Transport.(*h2Pool)
			p.mu.Lock()
			g := p.groups[req.URL.Host]
			p.mu.Unlock()
			require.NotNil(t, g)
			g.mu.Lock()
			observed := len(g.slots[0].current.conns)
			g.mu.Unlock()
			assert.Equal(t, 1, observed, "an informational response must not end upload sampling")
			_, err = io.WriteString(w, "payload")
			require.NoError(t, err)
			require.NoError(t, w.Close())
			require.NoError(t, <-done)
			g.mu.Lock()
			observed = len(g.slots[0].current.conns)
			g.mu.Unlock()
			assert.Zero(t, observed)
		})
	}
}

func TestHTTP2IsolationLazyBudget(t *testing.T) {
	initDefaultHTTPClientFixture(t)
	client, err := GetChannelHTTPClient(1609, dto.ChannelSettings{HTTP2ConnectionShards: 8})
	require.NoError(t, err)
	p := client.Transport.(*h2Pool)
	previous := common.RelayHTTP2MaxTransports
	common.RelayHTTP2MaxTransports = 16
	t.Cleanup(func() { common.RelayHTTP2MaxTransports = previous })
	require.Zero(t, h2TransportCount.Load())
	var held []*h2Send
	defer func() {
		InvalidateChannelHTTPClient(1609)
		for _, s := range held {
			s.finish(nil)
		}
		assert.Zero(t, h2TransportCount.Load(), "all generations must release capacity")
	}()
	admit := func(origin string) *h2Send {
		s, err := p.acquire(t.Context(), origin)
		require.NoError(t, err)
		s.parent = t.Context()
		_, s.cancel = context.WithCancelCause(s.parent)
		held = append(held, s)
		return s
	}
	first := admit("one:443")
	require.EqualValues(t, 1, h2TransportCount.Load(), "unused shards must not consume other origins' capacity")
	for i := range 14 {
		admit(fmt.Sprintf("other-%d:443", i))
	}
	// Under normal capacity pressure, reuse an already healthy shard.
	reused := admit("one:443")
	require.Same(t, first.gen, reused.gen)
	g := first.group
	g.mu.Lock()
	g.retireLocked(first.gen, time.Now(), "no_ack_progress")
	g.mu.Unlock()
	fresh := admit("one:443")
	assert.NotSame(t, first.gen.transport, fresh.gen.transport)
	assert.EqualValues(t, 16, h2TransportCount.Load())
	// No second replacement can exceed the hard cap, even while draining.
	other := held[1]
	other.group.mu.Lock()
	other.group.retireLocked(other.gen, time.Now(), "no_ack_progress")
	denied := other.group.pickLocked(time.Now())
	other.group.mu.Unlock()
	assert.Nil(t, denied)
	first.finish(nil)
	reused.finish(nil)
	recovered := admit("other-0:443")
	assert.NotSame(t, other.gen.transport, recovered.gen.transport)
}

// Stop the final DATA write below TLS. A trace callback may arrive either
// before cancellation or after the canceled RoundTrip has already returned.
func TestHTTP2IsolationLateWrite(t *testing.T) {
	initDefaultHTTPClientFixture(t)
	common.RelayHTTP2PingIdleTimeout = 0
	for _, cancelFirst := range []bool{false, true} {
		name := "upload wins before cancellation"
		if cancelFirst {
			name = "late write vetoes replay during backup admission"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var backup atomic.Int32
			server := startHTTP2TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/retry" {
					backup.Add(1)
				}
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusNoContent)
			}))
			settings := dto.ChannelSettings{TLSInsecureSkipVerify: true}
			client, err := GetChannelHTTPClient(1609, settings)
			require.NoError(t, err)
			defer InvalidateChannelHTTPClient(1609)
			var armed atomic.Bool
			writing, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			p := client.Transport.(*h2Pool)
			p.factory = func(int) http.RoundTripper {
				tr := newRelayHTTPTransport()
				tr.TLSClientConfig = testTLSClientConfig(t, server)
				dial := tr.DialContext
				tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					conn, err := dial(ctx, network, addr)
					if err != nil {
						return nil, err
					}
					return &gatedHeaderConn{conn, &armed, writing, resume}, nil
				}
				common.TrackHTTPConnections(tr, 1, 1)
				return tr
			}
			warm, err := client.Get(server.URL + "/warm")
			require.NoError(t, err)
			require.Equal(t, 2, warm.ProtoMajor)
			drainClose(t, warm)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", bytes.NewReader([]byte("abcdef")))
			_, err = common.GetBodyStorage(c)
			require.NoError(t, err)
			defer common.CleanupBodyStorage(c)
			BeginHTTP2Attempt(c, true)
			wrote := make(chan error, 1)
			traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
				WroteHeaders: func() { armed.Store(true) },
				WroteRequest: func(i httptrace.WroteRequestInfo) { wrote <- i.Err },
			})
			req, err := http.NewRequestWithContext(traced, http.MethodPost, server.URL+"/old", bytes.NewReader([]byte("abcdef")))
			require.NoError(t, err)
			req = BindHTTP2Attempt(c, req)
			done := make(chan error, 1)
			go func() {
				resp, err := client.Do(req)
				if resp != nil {
					resp.Body.Close()
				}
				done <- err
			}()
			select {
			case <-writing:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			w, inject := driveStalledUpload(t, client, req)
			var send *h2Send
			for s := range w.sends {
				send = s
			}
			require.NotNil(t, send)
			inject(129)
			resumeUpload := func() {
				release()
				select {
				case err := <-wrote:
					require.NoError(t, err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if !cancelFirst {
				resumeUpload()
				// A sampler may have already selected this request.
				assert.False(t, send.cancelStalled(w, send.gen.retiredAt.Add(h2DrainGrace), "no_ack_progress"))
				require.NoError(t, <-done)
				return
			}
			inject(130)
			err = <-done
			require.ErrorIs(t, err, errH2Stalled)
			apiErr := HTTP2RelayError(err)
			require.Equal(t, "retry", DecideRelayRetry(c, apiErr, 2).Action)
			PrepareHTTP2Retry(c, 1609, apiErr)
			require.Nil(t, CheckHTTP2Retry(c, 1625))
			// Channel 2 has no capacity. Its rejection must not replace
			// the pending veto or consume the risky replay.
			BeginHTTP2Attempt(c, true)
			req2, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/retry", bytes.NewReader([]byte("abcdef")))
			require.NoError(t, err)
			closed := &http.Client{Transport: &h2Pool{retired: true, key: h2PoolKey{mode: "enforce"}}}
			_, err = HTTP2RetryClient(c, 1625, closed).Do(BindHTTP2Attempt(c, req2))
			require.ErrorIs(t, err, errH2Capacity)
			PrepareHTTP2Retry(c, 1625, HTTP2RelayError(err))
			require.False(t, c.GetBool(h2RiskUsed))
			require.Nil(t, CheckHTTP2Retry(c, 1700))
			BeginHTTP2Attempt(c, true)
			next, err := GetChannelHTTPClient(1700, settings)
			require.NoError(t, err)
			pool := next.Transport.(*h2Pool)
			build := pool.factory
			pool.factory = func(i int) http.RoundTripper {
				resumeUpload()
				return build(i)
			}
			req3, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/retry", bytes.NewReader([]byte("abcdef")))
			require.NoError(t, err)
			res, err := HTTP2RetryClient(c, 1700, next).Do(BindHTTP2Attempt(c, req3))
			if res != nil {
				res.Body.Close()
			}
			require.ErrorIs(t, err, errH2Stalled)
			assert.Equal(t, "stop", DecideRelayRetry(c, HTTP2RelayError(err), 1).Action)
			assert.False(t, c.GetBool(h2RiskUsed))
			assert.Zero(t, backup.Load())
			// The rejected attempt must have released its reservation.
			InvalidateChannelHTTPClient(1700)
			assert.NoError(t, ctx.Err())
		})
	}
}
