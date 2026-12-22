package relay

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gorilla/websocket"
)

// worldUpstream owns one Google interaction or Reactor WebRTC session.
type worldUpstream struct {
	conn    *websocket.Conn
	reactor *reactorWorld
	google  bool
	id      string
	keys    []string
	pending []worldProviderEvent
}
type worldProviderEvent struct {
	mediaSequence uint32
	mediaTimeUS   uint64

	Chunk       map[string]any
	EventID     string
	ReadyAt     time.Time `json:"-"`
	Type        string    `json:"type"`
	ID          string    `json:"id,omitempty"`
	Data        []byte    `json:"data,omitempty"`
	Seconds     *float64  `json:"seconds,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	ErrorCode   string    `json:"error_code,omitempty"`
	ErrorDetail string    `json:"error_detail,omitempty"`
	Failed      bool      `json:"failed,omitempty"`
	Usage       any       `json:"-"`
}

func WriteWorldEvent(ws *websocket.Conn, v any) error {
	data, err := common.Marshal(v)
	if err != nil {
		return err
	}
	return writeWorldFrame(ws, websocket.TextMessage, data)
}
func writeWorldFrame(ws *websocket.Conn, kind int, data []byte) error {
	if err := ws.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	return ws.WriteMessage(kind, data)
}

// World providers allow cleartext only for loopback emulators. Never follow a redirect
// carrying the channel key or the id of a pinned interaction.
func worldBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid world provider base URL")
	}
	local := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(local && u.Scheme == "http") {
		return nil, errors.New("world provider requires HTTPS")
	}
	return u, nil
}

func googleWorldHTTP(ctx context.Context, info *relaycommon.RelayInfo, method, path string, body []byte) (*http.Response, error) {
	base, err := worldBaseURL(info.ChannelBaseUrl)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base.String(), "/")+"/v1beta/interactions"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-goog-api-key", info.ApiKey)
	req.Header.Set("api-revision", "2026-05-20")
	req.Header.Set("Content-Type", "application/json")
	client, err := service.GetChannelHTTPClient(info.GetChannelID(), info.ChannelSetting)
	if err != nil {
		return nil, err
	}
	oneOrigin := *client
	oneOrigin.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return oneOrigin.Do(req)
}

func openWorldTransport(ctx context.Context, info *relaycommon.RelayInfo) (*worldUpstream, error) {
	d := websocket.Dialer{HandshakeTimeout: 8 * time.Second}
	if info.ChannelType == constant.ChannelTypeReactor {
		r, err := newReactorWorld(ctx, info)
		if err != nil {
			return nil, err
		}
		return &worldUpstream{reactor: r}, nil
	}
	u, err := worldBaseURL(info.ChannelBaseUrl)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "http" {
		u.Scheme = "ws"
	} else {
		u.Scheme = "wss"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1beta/interactions/live"
	addr := u.String()
	if info.ChannelSetting.PublicHTTPSOnly {
		if u.Scheme != "wss" {
			return nil, errors.New("supplier request requires TLS")
		}
		d.NetDialContext = service.DialSupplier
	} else if proxy := info.ChannelSetting.Proxy; proxy != "" {
		p, err := url.Parse(proxy)
		if err != nil {
			return nil, err
		}
		d.Proxy = http.ProxyURL(p)
	}
	h := http.Header{}
	h.Set("x-goog-api-key", info.ApiKey)
	h.Set("api-revision", "2026-05-20")
	ws, resp, err := d.DialContext(ctx, addr, h)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(8 << 20)
	return &worldUpstream{conn: ws, google: true}, nil
}

func (s *worldUpstream) close() {
	if s.reactor != nil {
		s.reactor.cancel()
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
}

func (s *worldUpstream) start(ctx context.Context, info *relaycommon.RelayInfo, world *dto.WorldCreate, checkpoint func(string) error) (rejected bool, err error) {
	if !s.google {
		go s.reactor.run(info.ApiKey, "", world)
		return false, nil
	}
	// A DNS, TCP or TLS failure before a connection is acquired cannot have
	// created an interaction. After that point a lost response is ambiguous.
	var gotConn atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
	})
	resp, err := googleWorldHTTP(ctx, info, http.MethodPost, "", []byte(`{"model":"genie-4"}`))
	if err != nil {
		var dialErr *net.OpError
		var certErr *tls.CertificateVerificationError
		preconnect := (errors.As(err, &dialErr) && dialErr.Op == "dial") || errors.As(err, &certErr)
		return !gotConn.Load() && preconnect, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout, errors.New("Google rejected interaction creation")
	}
	var interaction struct {
		ID string `json:"id"`
	}
	if common.DecodeJson(io.LimitReader(resp.Body, 64<<10), &interaction) != nil || interaction.ID == "" {
		return false, errors.New("missing Google interaction id")
	}
	s.id = interaction.ID
	if err = checkpoint(s.id); err != nil {
		return false, err
	}
	connected, err := openWorldTransport(ctx, info)
	if err != nil {
		return false, err
	}
	s.conn = connected.conn
	if err = WriteWorldEvent(s.conn, map[string]any{"event_type": "interaction.connect", "id": s.id}); err != nil {
		return false, err
	}
	setup := map[string]any{"event_type": "world_setup"}
	if world.Prompt != nil && *world.Prompt != "" {
		setup["world_prompt"] = map[string]string{"text": *world.Prompt}
	}
	if world.ReferenceImage != nil {
		setup["reference_image"] = world.ReferenceImage
	}
	return false, WriteWorldEvent(s.conn, setup)
}
func (s *worldUpstream) control(cmd dto.WorldCommand) error {
	if !s.google {
		return s.reactor.sendControl(cmd)
	}
	switch cmd.Type {
	case "world.stop":
		return WriteWorldEvent(s.conn, map[string]string{"event_type": "interaction.complete"})
	case "world.instruct":
		return WriteWorldEvent(s.conn, map[string]any{"event_type": "input", "content": []map[string]string{{"type": "text", "text": *cmd.Text}}})
	default:
		var events []map[string]string
		appendKey := func(key, action string) {
			input := "key_" + key
			if tail, ok := strings.CutPrefix(key, "arrow"); ok {
				input = "arrow_" + tail
			}
			events = append(events, map[string]string{"event_type": "user_action", "action": action, "input": input})
		}
		for _, k := range s.keys {
			if !slices.Contains(cmd.Keys, k) {
				appendKey(k, "key_up")
			}
		}
		for _, k := range cmd.Keys {
			if !slices.Contains(s.keys, k) {
				appendKey(k, "key_down")
			}
		}
		if len(events) > 0 {
			if err := WriteWorldEvent(s.conn, map[string]any{"events": events}); err != nil {
				return err
			}
		}
		s.keys = slices.Clone(cmd.Keys)
		return nil
	}
}

type googleWorldEvent struct {
	Type  string `json:"event_type"`
	Delta struct {
		Type string `json:"type"`
		Data []byte `json:"data"`
	} `json:"delta"`
	Usage  *googleWorldUsage `json:"usage"`
	Status *struct {
		Code int `json:"code"`
	} `json:"status"`
}

type googleWorldUsage struct {
	TotalOutput *int64 `json:"total_output_tokens,omitempty"`
	Modalities  []struct {
		Modality string `json:"modality"`
		Tokens   *int64 `json:"tokens"`
	} `json:"output_tokens_by_modality,omitempty"`
}

// A total containing other modalities isn't a video duration. Retain a missing
// meter for reconciliation and preserve the provider's explicit zero.
func (u *googleWorldUsage) seconds() *float64 {
	if u == nil || (u.TotalOutput != nil && *u.TotalOutput < 0) {
		return nil
	}
	var seconds *float64
	for _, m := range u.Modalities {
		if m.Modality != "video" {
			continue
		}
		if seconds != nil || m.Tokens == nil || *m.Tokens < 0 || u.TotalOutput != nil && *m.Tokens > *u.TotalOutput {
			return nil
		}
		v := float64(*m.Tokens) / 5760
		seconds = &v
	}
	if seconds == nil && u.TotalOutput != nil && *u.TotalOutput == 0 {
		return common.GetPointer(0.)
	}
	return seconds
}

func (s *worldUpstream) receive() (worldProviderEvent, error) {
	if s.reactor != nil {
		return s.reactor.receive()
	}
	for len(s.pending) == 0 {
		k, b, err := s.conn.ReadMessage()
		if err != nil {
			return worldProviderEvent{}, err
		}
		if k != websocket.TextMessage {
			return worldProviderEvent{}, errors.New("invalid Google frame")
		}

		var frame struct {
			googleWorldEvent
			Events []googleWorldEvent `json:"events"`
		}
		if common.Unmarshal(b, &frame) != nil {
			return worldProviderEvent{}, errors.New("invalid Google event")
		}
		if frame.Events == nil {
			frame.Events = []googleWorldEvent{frame.googleWorldEvent}
		}
		for _, e := range frame.Events {
			switch e.Type {
			case "step.delta":
				if (e.Delta.Type == "video" || e.Delta.Type == "audio") && len(e.Delta.Data) > 0 {
					s.pending = append(s.pending, worldProviderEvent{Type: e.Delta.Type, Data: e.Delta.Data})
				}
			case "interaction.completed":
				ev := worldProviderEvent{Type: "ended", Usage: e.Usage}
				if e.Status != nil && e.Status.Code != 0 {
					ev.Failed = true
					ev.Reason = "upstream_failed"
				}
				ev.Seconds = e.Usage.seconds()
				s.pending = append(s.pending, ev)
			case "error", "interaction.failed", "interaction.cancelled":
				return worldProviderEvent{}, errors.New("Google world interrupted")
			}
		}
	}
	e := s.pending[0]
	s.pending[0] = worldProviderEvent{}
	s.pending = s.pending[1:]
	return e, nil
}
