package relay

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenAIRealtimeConsumeLogBodies(t *testing.T) {
	requests := []string{
		`{"type":"session.update","session":{"type":"realtime"}}`,
		`{"type":"input_audio_buffer.append","audio":"AAECAw=="}`,
	}
	responses := []string{
		`{"type":"session.updated","session":{"type":"realtime"}}`,
		`{"type":"response.output_audio.delta","delta":"` + strings.Repeat("AAEC", 17<<10) + `"}`,
		`{"type":"response.done","response":{"status":"completed","usage":{"total_tokens":5,"input_tokens":2,"output_tokens":3}}}`,
	}

	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			mainDB, logDB := setupRelayLogDatabases(t, dialect, "upgrade previous")
			user := model.User{Username: "realtime-listener", AffCode: "rtlog", Group: "default"}
			require.NoError(t, mainDB.Create(&user).Error)
			channel := model.Channel{Name: "voice", Type: constant.ChannelTypeAdvancedCustom}
			require.NoError(t, mainDB.Create(&channel).Error)
			for _, save := range []string{"true", "false"} {
				t.Run("save="+save, func(t *testing.T) {
					t.Setenv("SAVE_REQUEST_RESPONSE", save)
					runRealtimeLogSession(t, user.Id, channel.Id, requests, responses)

					var entry model.Log
					require.NoError(t, logDB.Where("request_id = ?", t.Name()).Take(&entry).Error)
					assert.Equal(t, 2, entry.PromptTokens)
					assert.Equal(t, 3, entry.CompletionTokens)
					if save == "true" {
						assert.Equal(t, "[client→upstream] "+strings.Join(requests, "\n[client→upstream] "), entry.Request)
						assert.Equal(t, "[upstream→client] "+strings.Join(responses, "\n[upstream→client] "), entry.Response)
					} else {
						assert.Empty(t, entry.Request)
						assert.Empty(t, entry.Response)
					}
				})
			}
		})
	}
}

func runRealtimeLogSession(t *testing.T, userID, channelID int, requests, responses []string) {
	t.Helper()
	const modelName = "gpt-realtime-2.1"
	const path = "/v1/realtime"
	client, gateway, cleanup := newTestWebSocketPair(t)
	t.Cleanup(cleanup)
	accepted := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if assert.NoError(t, err) {
			accepted <- conn
		}
	}))
	t.Cleanup(upstream.Close)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, path+"?model="+modelName, nil)
	c.Set(common.RequestIdKey, t.Name())
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeAdvancedCustom)
	common.SetContextKey(c, constant.ContextKeyChannelId, channelID)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, modelName)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
	common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{
		Routes: []dto.AdvancedCustomRoute{{IncomingPath: path, UpstreamPath: "/openai/v1/realtime?model=" + modelName}},
	}})
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeRealtime, RelayFormat: types.RelayFormatOpenAIRealtime,
		ClientWs: gateway, RequestURLPath: path, OriginModelName: modelName, InputAudioFormat: "pcm16",
		UserId: userID, IsPlayground: true, UsePrice: true, StartTime: time.Now(),
	}
	done := make(chan *types.NewAPIError, 1)
	go func() { done <- WssHelper(c, info) }()
	var peer *websocket.Conn
	select {
	case peer = <-accepted:
	case err := <-done:
		t.Fatalf("relay ended before WebSocket handshake: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream handshake")
	}
	t.Cleanup(func() { _ = peer.Close() })
	deadline := time.Now().Add(5 * time.Second)
	require.NoError(t, peer.SetReadDeadline(deadline))
	require.NoError(t, client.SetReadDeadline(deadline))
	for _, message := range requests {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(message)))
		_, got, err := peer.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, message, string(got))
	}
	for _, message := range responses {
		require.NoError(t, peer.WriteMessage(websocket.TextMessage, []byte(message)))
		_, got, err := client.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, message, string(got))
	}
	require.NoError(t, client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), deadline))
	select {
	case err := <-done:
		require.Nil(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the consume log")
	}
}

func TestReactorPendingWorldMeterUpgrade(t *testing.T) {
	const created = "2026-12-09T16:32:17.407402905Z"
	const closed = "2026-12-09T16:32:33.41131018Z"
	for _, tc := range []struct {
		name, start, end string
		valid            bool
	}{
		{"both recorded", created, closed, true},
		{"legacy ready and close without creation", "", closed, false},
		{"missing close", created, "", false},
		{"close before creation", closed, created, false},
		{"impossible duration", created, "2026-12-10T14:43:49Z", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meter := map[string]any{"RateUSD": "0.1", "ReadyObservedAt": "2026-12-09T16:32:25.737975Z", "ObservedSeconds": 1, "Bill": map[string]string{"amount_usd": "0.10"}}
			if tc.start != "" {
				meter["CreatedAt"] = tc.start
			}
			if tc.end != "" {
				meter["ClosedAt"] = tc.end
			}
			raw, err := common.Marshal(map[string]any{"Reactor": meter, "Seconds": 1, "MaxSeconds": 1, "ProviderID": "original", "Status": "pending"})
			require.NoError(t, err)
			var journal worldJournal
			require.NoError(t, common.Unmarshal(raw, &journal))
			seconds, amount, ok := journal.billableUsage()
			require.Equal(t, tc.valid, ok)
			if tc.valid {
				assert.Equal(t, 16.003907275, seconds)
				require.NotNil(t, amount)
				assert.Equal(t, "1.6003907275", amount.String())
			} else {
				assert.Nil(t, amount)
			}
		})
	}
}
