package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/reactorwire"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gen2brain/vpx/vp8"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestGenieWorldSocket(t *testing.T) {
	require.NoError(t, i18n.Init())
	user, token := setupResponsesWSRequestTest(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.SystemTaskLock{}, &model.ModelRouteConfig{}, &model.SettlementConfig{}, &model.QuotaDataEventRecord{}))
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
	var version string
	q := "SELECT version()"
	if model.DB.Dialector.Name() == "sqlite" {
		q = "SELECT sqlite_version()"
	}
	require.NoError(t, model.DB.Raw(q).Scan(&version).Error)
	t.Log(model.DB.Dialector.Name(), version)
	prevBatch, prevLogs, prevQ := common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit
	common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit = false, true, 500000
	t.Cleanup(func() {
		common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit = prevBatch, prevLogs, prevQ
	})
	require.NoError(t, model.DB.Model(user).Updates(map[string]any{"quota": 8000000, "setting": `{"billing_preference":"wallet_only"}`}).Error)
	require.NoError(t, model.DB.Model(token).Updates(map[string]any{"remain_quota": 8000000, "model_limits_enabled": true, "model_limits": "genie-4"}).Error)
	engine := gin.New()
	engine.GET("/v1/worlds/realtime", RedeemWorldTicket, middleware.TokenAuth(), WorldWebSocket)
	engine.POST("/v1/worlds/tickets", middleware.TokenAuth(), IssueWorldTicket)
	server := httptest.NewServer(engine)
	defer server.Close()
	journal := t.TempDir()
	t.Setenv("WORLD_JOURNAL_DIR", journal)
	t.Setenv("SAVE_REQUEST_RESPONSE", "true")
	for _, provider := range []string{"reactor", "google"} {
		t.Run(provider, func(t *testing.T) {
			const name = "genie-4"
			require.NoError(t, model.DB.First(user, user.Id).Error)
			require.NoError(t, model.DB.First(token, token.Id).Error)
			expectedSpend := 100000
			if provider == "reactor" {
				expectedSpend = 800195 + 306250 + 225000 + 4
			}
			startWallet, startToken := user.Quota, token.RemainQuota
			defer func() {
				require.NoError(t, model.DB.First(user, user.Id).Error)
				assert.Equal(t, startWallet-expectedSpend, user.Quota)
				require.NoError(t, model.DB.First(token, token.Id).Error)
				assert.Equal(t, startToken-expectedSpend, token.RemainQuota)
			}()
			reactor := provider == "reactor"
			accepted := make(chan *websocket.Conn, 1)
			var reject atomic.Bool
			up := websocket.Upgrader{}
			fake := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !reactor {
					assert.Equal(t, "test-world-key", r.Header.Get("x-goog-api-key"))
					if r.Method == http.MethodPost {
						assert.Equal(t, "/v1beta/interactions", r.URL.Path)
						if reject.Load() {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						_, _ = w.Write([]byte(`{"id":"interaction-test"}`))
						return
					}
					if r.URL.Path == "/v1beta/interactions/interaction-test" {
						_, _ = w.Write([]byte(`{"id":"interaction-test","status":"completed","usage":{"total_output_tokens":0}}`))
						return
					}
					assert.Equal(t, "/v1beta/interactions/live", r.URL.Path)
				}
				ws, e := up.Upgrade(w, r, nil)
				if assert.NoError(t, e) {
					accepted <- ws
				}
			}))
			rtc := newWorldRTCFixture(t)
			chType := constant.ChannelTypeGemini
			if reactor {
				fetch := system_setting.GetFetchSetting()
				previous := *fetch
				*fetch = system_setting.FetchSetting{EnableSSRFProtection: true, AllowedPorts: []string{"443"}}
				t.Cleanup(func() { *fetch = previous })
				fake.Config.Handler = rtc
				chType = constant.ChannelTypeReactor
			}
			fake.Start()
			defer fake.Close()
			ch := model.Channel{Name: "world-test", Type: chType, Status: common.ChannelStatusEnabled, Group: "default", Models: name, Key: "test-world-key", BaseURL: &fake.URL}
			require.NoError(t, model.DB.Create(&ch).Error)
			defer model.DB.Delete(&ch)
			ability := model.Ability{ChannelId: ch.Id, Model: name, Group: "default", Enabled: true}
			require.NoError(t, model.DB.Create(&ability).Error)
			defer model.DB.Where("channel_id = ?", ch.Id).Delete(&model.Ability{})
			r, _ := http.NewRequest("POST", server.URL+"/v1/worlds/tickets?model=genie-4", nil)
			r.Header.Set("Authorization", "Bearer sk-"+token.Key)
			resp, err := http.DefaultClient.Do(r)
			require.NoError(t, err)
			var ticket struct{ Ticket string }
			require.NoError(t, common.DecodeJson(resp.Body, &ticket))
			resp.Body.Close()
			require.NotEmpty(t, ticket.Ticket)
			d := websocket.Dialer{Subprotocols: []string{"world.v1", "ticket." + ticket.Ticket}}
			addr := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/worlds/realtime?model=" + name
			client, _, err := d.Dial(addr, nil)
			require.NoError(t, err)
			defer client.Close()
			_, denied, err := d.Dial(addr, nil)
			require.Error(t, err)
			require.Equal(t, 401, denied.StatusCode)
			denied.Body.Close()
			read := func(ws *websocket.Conn) map[string]any {
				t.Helper()
				require.NoError(t, ws.SetReadDeadline(time.Now().Add(6*time.Second)))
				return readResponsesWSTestEvent(t, ws)
			}
			require.Equal(t, "session.created", read(client)["type"])
			send := func(ws *websocket.Conn, msg string) {
				t.Helper()
				require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(msg)))
			}
			send(client, `{"type":"world.create","world":{"prompt":"hello","max_duration_seconds":-1}}`)
			require.Equal(t, "error", read(client)["type"])
			var ref bytes.Buffer
			require.NoError(t, png.Encode(&ref, image.NewRGBA(image.Rect(0, 0, 16, 9))))
			if reactor {
				require.NoError(t, relay.WriteWorldEvent(client, dto.WorldCommand{Type: "world.create", World: &dto.WorldCreate{Prompt: "hello", ReferenceImage: &dto.WorldImage{MimeType: "image/png", Data: ref.Bytes()}, MaxDurationSeconds: common.GetPointer(5)}}))
			} else {
				send(client, `{"type":"world.create","world":{"prompt":"hello","max_duration_seconds":5}}`)
			}
			e := read(client)
			require.Equal(t, "world.created", e["type"], "%v", e)
			id := e["world"].(map[string]any)["id"].(string)
			if reactor {
				assert.Equal(t, map[string]any{"rate_usd_per_second": "0.1", "session_limit_seconds": 35.0}, e["world"].(map[string]any)["billing"])
			}
			var peer *websocket.Conn
			if reactor {
				cmd := rtc.next(t)
				assert.Equal(t, "start_world", cmd.Type)
				assert.Equal(t, "hello", cmd.Data.AsMap()["prompt"])
				assert.Equal(t, "fixture-upload", cmd.Uploads["reference_image"].UploadId)
				assert.Equal(t, ref.Bytes(), <-rtc.uploads)
			} else {
				peer = <-accepted
				defer peer.Close()
				assert.Equal(t, "interaction.connect", read(peer)["event_type"])
				assert.Equal(t, "world_setup", read(peer)["event_type"])
				send(peer, `{"events":[{"event_type":"step.delta","delta":{"type":"video","data":"AQID"}}]}`)
			}
			e = read(client)
			require.Equal(t, "world.started", e["type"])
			assert.Equal(t, id, e["world_id"])
			kind, b, err := client.ReadMessage()
			require.NoError(t, err)
			assert.Equal(t, websocket.BinaryMessage, kind)
			require.Greater(t, len(b), 16)
			assert.Equal(t, []byte{1, 1, 1, 0}, b[:4])
			assert.Zero(t, binary.BigEndian.Uint32(b[4:8]))
			if reactor {
				frame, err := jpeg.Decode(bytes.NewReader(b[16:]))
				require.NoError(t, err)
				assert.Equal(t, image.Rect(0, 0, 1280, 720), frame.Bounds())
				close(rtc.haveVideo)
				// Wait for the mono Opus track in the same stream.
				for {
					kind, b, err = client.ReadMessage()
					require.NoError(t, err)
					require.Equal(t, websocket.BinaryMessage, kind)
					if len(b) > 16 && b[1] == 2 {
						assert.Equal(t, 1920, len(b)-16)
						break
					}
				}
			} else {
				assert.Equal(t, []byte{1, 2, 3}, b[16:])
			}
			send(client, `{"type":"world.control","world_id":"`+id+`","keys":["w"]}`)
			if reactor {
				cmd := rtc.next(t)
				assert.Equal(t, "set_keys", cmd.Type)
				assert.Equal(t, []any{"w"}, cmd.Data.AsMap()["keys"])
			} else {
				e = read(peer)
				assert.Equal(t, "key_down", e["events"].([]any)[0].(map[string]any)["action"])
			}
			send(client, `{"type":"world.control","world_id":"`+id+`","keys":[]}`)
			if reactor {
				cmd := rtc.next(t)
				assert.Equal(t, "set_keys", cmd.Type)
				assert.Empty(t, cmd.Data.AsMap()["keys"])
			} else {
				e = read(peer)
				assert.Equal(t, "key_up", e["events"].([]any)[0].(map[string]any)["action"])
			}
			send(client, `{"type":"world.instruct","world_id":"`+id+`","text":"snow"}`)
			if reactor {
				cmd := rtc.next(t)
				assert.Equal(t, "instruct", cmd.Type)
				assert.Equal(t, "snow", cmd.Data.AsMap()["text"])
			} else {
				e = read(peer)
				assert.Equal(t, "snow", e["content"].([]any)[0].(map[string]any)["text"])
			}
			cleanupClaim := func(worldID string) {
				t.Cleanup(func() {
					require.NoError(t, model.DB.Where("task_id = ? AND type LIKE ?", strings.TrimPrefix(worldID, "world_"), "reactor:bill:%").Delete(&model.SystemTaskLock{}).Error)
				})
			}
			recoverBill := func(worldID string) {
				t.Helper()
				path := filepath.Join(journal, worldID+".json")
				older := time.Now().Add(-6 * time.Minute)
				require.NoError(t, os.Chtimes(path, older, older))
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() { defer close(done); relay.RecoverWorldSessions(ctx) }()
				defer func() { cancel(); <-done }()
				require.Eventually(t, func() bool { _, err := os.Stat(path); return os.IsNotExist(err) }, 5*time.Second, 20*time.Millisecond)
			}
			if reactor {
				cleanupClaim(id)
				send(client, `{"type":"world.stop","world_id":"`+id+`"}`)
				assert.Equal(t, "end_world", rtc.next(t).Type)
				for {
					k, data, err := client.ReadMessage()
					require.NoError(t, err)
					if k == websocket.TextMessage {
						var terminal map[string]any
						require.NoError(t, common.Unmarshal(data, &terminal))
						assert.Equal(t, "world.completed", terminal["type"])
						assert.Equal(t, "settled", terminal["settlement"])
						assert.Equal(t, "1.6003907275", terminal["usage"].(map[string]any)["amount_usd"])
						require.Equal(t, 16.003907275, terminal["usage"].(map[string]any)["duration_seconds"])
						break
					}
				}

			} else {
				require.NoError(t, client.Close())
				assert.Equal(t, "interaction.complete", read(peer)["event_type"])
				send(peer, `{"event_type":"interaction.completed","usage":{"total_output_tokens":11520,"output_tokens_by_modality":[{"modality":"video","tokens":11520}]}}`)
			}
			var row model.Log
			require.Eventually(t, func() bool {
				return model.LOG_DB.Where("channel_id=? AND token_id=? AND model_name=? AND type=?", ch.Id, token.Id, name, model.LogTypeConsume).First(&row).Error == nil
			}, 5*time.Second, 30*time.Millisecond)
			if reactor {
				assert.Equal(t, 800195, row.Quota)
				assert.Contains(t, row.Other, "reactor_created_to_close")
				assert.Contains(t, row.Usage, `"created_at":"2026-12-09T16:32:17.407402905Z"`)
				assert.Contains(t, row.Usage, `"closed_at":"2026-12-09T16:32:33.41131018Z"`)
			} else {
				assert.Equal(t, 100000, row.Quota)
			}
			assert.Contains(t, row.Usage, "seconds")
			assert.Contains(t, row.Request, "max_duration_seconds")
			assert.Contains(t, row.Response, "video_frames")
			assert.NotContains(t, row.Request, "test-world-key")
			assert.NotContains(t, row.Request, "hello")
			require.NoError(t, model.LOG_DB.Delete(&row).Error)
			require.Eventually(t, func() bool { files, _ := filepath.Glob(filepath.Join(journal, "world_*.json")); return len(files) == 0 }, time.Second, 10*time.Millisecond)
			if reactor {
				send(client, `{"type":"world.stop","world_id":"`+id+`"}`)
				assert.Equal(t, "ended", read(client)["status"])
				var reference bytes.Buffer
				require.NoError(t, png.Encode(&reference, image.NewRGBA(image.Rect(0, 0, 16, 9))))
				err = relay.WriteWorldEvent(client, dto.WorldCommand{Type: "world.create", World: &dto.WorldCreate{
					ReferenceImage: &dto.WorldImage{MimeType: "image/png", Data: reference.Bytes()}, MaxDurationSeconds: common.GetPointer(1),
				}})
				require.NoError(t, err)
				require.Equal(t, "world.created", read(client)["type"])
				uploaded := <-rtc.uploads
				assert.Equal(t, reference.Bytes(), uploaded)
				failure := read(client)
				assert.Equal(t, "world.failed", failure["type"])
				assert.Equal(t, "start_failed", failure["reason"])
				assert.Equal(t, "image_upload_failed", failure["error_code"])
				assert.Equal(t, "storage_put_http_400", failure["error_detail"])
				require.Equal(t, "pending", failure["settlement"])
				require.NotContains(t, failure, "usage")
				failedID := failure["world_id"].(string)
				path := filepath.Join(journal, failedID+".json")
				before, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Contains(t, string(before), "ReadyObservedAt")
				assert.NotContains(t, string(before), "ClosedAt")
				var pendingCount int64
				require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id=? AND type=?", strings.TrimPrefix(failedID, "world_"), model.LogTypeConsume).Count(&pendingCount).Error)
				require.Zero(t, pendingCount)

				// A journal from the previous release already has a close time
				// but still needs Reactor's created_at before recovery can settle.
				var legacy map[string]any
				require.NoError(t, common.Unmarshal(before, &legacy))
				legacy["Reactor"].(map[string]any)["ClosedAt"] = "2026-12-09T16:32:23.532402905Z"
				before, err = common.Marshal(legacy)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, before, 0600))
				cleanupClaim(failedID)
				// The provider changes prices while the session awaits closure.
				// Recovery must charge the price locked at creation.
				rtc.priceChanged.Store(true)
				rtc.closeFailures.Store(true)
				recoverBill(failedID)
				rtc.priceChanged.Store(false)
				var failedRow model.Log
				require.NoError(t, model.LOG_DB.Where("request_id=? AND type=?", strings.TrimPrefix(failedID, "world_"), model.LogTypeConsume).First(&failedRow).Error)
				assert.Equal(t, 306250, failedRow.Quota)
				assert.Contains(t, failedRow.Usage, `"amount_usd":"0.6125"`)
				assert.Contains(t, failedRow.Response, `"video_frames":0`)
				// A replayed journal must not debit the same upstream session again.
				require.NoError(t, os.WriteFile(path, before, 0600))
				older := time.Now().Add(-6 * time.Minute)
				require.NoError(t, os.Chtimes(path, older, older))
				// Disconnect before the session delivers a frame. Reactor still has to
				// confirm closure, even if the client can no longer receive the result.
				detached, _, err := websocket.DefaultDialer.Dial(addr, http.Header{"Authorization": {"Bearer sk-" + token.Key}})
				require.NoError(t, err)
				defer detached.Close()
				read(detached)
				send(detached, `{"type":"world.create","world":{"prompt":"lost reply","max_duration_seconds":1}}`)
				created := read(detached)
				require.Equal(t, "world.created", created["type"])
				lostID := created["world"].(map[string]any)["id"].(string)
				require.Equal(t, "start_world", rtc.next(t).Type)
				require.NoError(t, detached.Close())
				assert.Equal(t, "end_world", rtc.next(t).Type)
				select {
				case <-rtc.closeChecked:
				case <-time.After(6 * time.Second):
					t.Fatal("Reactor closure was not checked after client disconnect")
				}
				cleanupClaim(lostID)
				rtc.closeDetached.Store(true)
				recoverBill(lostID)
				require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id=? AND type=?", strings.TrimPrefix(failedID, "world_"), model.LogTypeConsume).Count(&pendingCount).Error)
				assert.EqualValues(t, 1, pendingCount)
				require.NoError(t, os.Remove(path))
				rtc.mu.Lock()
				assert.Equal(t, 3, rtc.count)
				rtc.mu.Unlock()
				for index, detail := range []string{"presign_http_503", "storage_address_blocked"} {
					require.NoError(t, relay.WriteWorldEvent(client, dto.WorldCommand{Type: "world.create", World: &dto.WorldCreate{
						ReferenceImage: &dto.WorldImage{MimeType: "image/png", Data: reference.Bytes()}, MaxDurationSeconds: common.GetPointer(1),
					}}))
					require.Equal(t, "world.created", read(client)["type"])
					failure = read(client)
					require.Equal(t, "world.failed", failure["type"])
					assert.Equal(t, "image_upload_failed", failure["error_code"])
					assert.Equal(t, detail, failure["error_detail"])
					require.Equal(t, "settled", failure["settlement"])
					cleanupClaim(failure["world_id"].(string))
					assert.Equal(t, []string{"0", "0.000007"}[index], failure["usage"].(map[string]any)["amount_usd"])
				}
				for _, tc := range []struct{ body, want string }{
					{`{"error":"requested model is not available to this API key"}`, "model_unavailable_to_key"},
					{`{"error":"API key has no effective roles"}`, "key_has_no_effective_roles"},
					{`{"error":"unrecognized upstream text with a fixture secret"}`, "token_denial_unspecified"},
					{"<html>fixture access denied</html>", "token_denial_html"},
				} {
					rtc.mu.Lock()
					rtc.tokenDenial = tc.body
					rtc.mu.Unlock()
					send(client, `{"type":"world.create","world":{"prompt":"token denial","max_duration_seconds":1}}`)
					require.Equal(t, "world.created", read(client)["type"])
					failure := read(client)
					require.Equal(t, "world.failed", failure["type"])
					assert.Equal(t, "token_http_403", failure["error_code"])
					assert.Equal(t, tc.want, failure["error_detail"])
				}
				// The long-lived handshake does not grandfather a revoked model permission.
				require.NoError(t, model.DB.Model(token).Update("model_limits", "other-model").Error)
				deniedTicket, err := http.DefaultClient.Do(r.Clone(context.Background()))
				require.NoError(t, err)
				deniedTicket.Body.Close()
				assert.Equal(t, http.StatusForbidden, deniedTicket.StatusCode)
				send(client, `{"type":"world.create","world":{"prompt":"again","max_duration_seconds":1}}`)
				assert.Equal(t, "error", read(client)["type"])
				require.NoError(t, model.DB.Model(token).Update("model_limits", name).Error)
				return
			}
			// Google detached before reporting its meter. The reservation survives
			// the socket and is reconciled from the original interaction's REST record.
			reconnect, _, err := websocket.DefaultDialer.Dial(addr, http.Header{"Authorization": {"Bearer sk-" + token.Key}})
			require.NoError(t, err)
			defer reconnect.Close()
			read(reconnect)
			send(reconnect, `{"type":"session.configure","media":{"transport":"base64"}}`)
			require.Equal(t, "session.configured", read(reconnect)["type"])
			send(reconnect, `{"type":"world.create","world":{"prompt":"second","max_duration_seconds":5}}`)
			start := read(reconnect)
			require.Equal(t, "world.created", start["type"])
			worldID := start["world"].(map[string]any)["id"].(string)
			lost := <-accepted
			read(lost)
			read(lost)
			send(lost, `{"event_type":"step.delta","delta":{"type":"video","data":"AQID"}}`)
			require.Equal(t, "world.started", read(reconnect)["type"])
			frame := read(reconnect)
			assert.Equal(t, "world.video.delta", frame["type"])
			assert.Equal(t, "AQID", frame["data"])
			require.NoError(t, lost.Close())
			require.Equal(t, "world.failed", read(reconnect)["type"])
			require.Equal(t, "error", read(reconnect)["type"])
			path := filepath.Join(journal, worldID+".json")
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), token.Key)
			assert.NotContains(t, string(raw), "test-world-key")
			older := time.Now().Add(-6 * time.Minute)
			require.NoError(t, os.Chtimes(path, older, older))
			recovery, cancel := context.WithCancel(context.Background())
			finished := make(chan struct{})
			go func() { defer close(finished); relay.RecoverWorldSessions(recovery) }()
			defer func() { cancel(); <-finished }()
			require.Eventually(t, func() bool { _, err := os.Stat(path); return os.IsNotExist(err) }, 4*time.Second, 20*time.Millisecond)
			var refunded model.Log
			require.NoError(t, model.LOG_DB.Where("token_id=? AND channel_id=? AND type=?", token.Id, ch.Id, model.LogTypeConsume).First(&refunded).Error)
			assert.Zero(t, refunded.Quota)
			require.NoError(t, model.LOG_DB.Delete(&refunded).Error)
			reject.Store(true)
			send(reconnect, `{"type":"world.create","world":{"prompt":"refused","max_duration_seconds":5}}`)
			require.Equal(t, "error", read(reconnect)["type"])
			files, err := filepath.Glob(filepath.Join(journal, "world_*.json"))
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

func TestWorldReferenceImageValidation(t *testing.T) {
	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 16, 9))))
	seed := &dto.WorldCreate{ReferenceImage: &dto.WorldImage{MimeType: "image/png", Data: data.Bytes()}}
	require.NoError(t, relay.ValidateWorld(seed))
	seed.ReferenceImage.MimeType = "image/jpeg"
	require.Error(t, relay.ValidateWorld(seed))
	seed.ReferenceImage.MimeType = "image/png"
	seed.ReferenceImage.Data = data.Bytes()[:data.Len()/2]
	require.Error(t, relay.ValidateWorld(seed))
}

func TestWorldTicketExpiryAndOrigin(t *testing.T) {
	ticket := "expired"
	key := sha256.Sum256([]byte(ticket))
	worldTickets.Lock()
	worldTickets.m[key] = worldTicket{model: "genie-4", expires: time.Now().Add(-time.Second)}
	worldTickets.Unlock()
	r := httptest.NewRequestWithContext(context.Background(), "GET", "https://gateway.example/v1/worlds/realtime?model=genie-4", nil)
	r.Header.Set("Sec-WebSocket-Protocol", "world.v1, ticket."+ticket)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = r
	RedeemWorldTicket(c)
	assert.Equal(t, 401, rec.Code)
	r.Header.Set("Origin", "https://other.example")
	assert.False(t, worldOrigin(r))
	r.Header.Set("Origin", "https://gateway.example")
	assert.True(t, worldOrigin(r))
}

// The fixture speaks the coordinator's HTTP contract and the model's protobuf
// data channel over an actual DTLS/SRTP connection. No hosted GPU is involved.
type worldRTCFixture struct {
	t             *testing.T
	commands      chan *reactorwire.Command
	uploads       chan []byte
	haveVideo     chan struct{}
	closeChecked  chan struct{}
	closeReads    atomic.Int32
	closeFailures atomic.Bool
	closeDetached atomic.Bool
	priceChanged  atomic.Bool
	mu            sync.Mutex
	sessions      map[string]*webrtc.PeerConnection
	answers       map[string]string
	count         int
	tokenDenial   string
}

func newWorldRTCFixture(t *testing.T) *worldRTCFixture {
	f := &worldRTCFixture{t: t, commands: make(chan *reactorwire.Command, 16), uploads: make(chan []byte, 4), haveVideo: make(chan struct{}), closeChecked: make(chan struct{}), sessions: map[string]*webrtc.PeerConnection{}, answers: map[string]string{}}
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, pc := range f.sessions {
			pc.Close()
		}
	})
	return f
}
func (f *worldRTCFixture) next(t *testing.T) *reactorwire.Command {
	t.Helper()
	select {
	case cmd := <-f.commands:
		return cmd
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Reactor command")
		return nil
	}
}

func (f *worldRTCFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t := f.t
	path := r.URL.Path
	if path == "/pricing" {
		assert.Empty(t, r.Header.Get("Authorization"))
		rate := "0.1000"
		if f.priceChanged.Load() {
			rate = "0.9000"
		}
		fmt.Fprintf(w, `{"models":[{"name":"reactor/genie-4","rate":{"amount_per_sec_usd":%q,"currency_code":"USD","denomination":"second"}}]}`, rate)
		return
	}
	if r.Header.Get("Authorization") == "Bearer test-world-key" {
		if r.Method == http.MethodDelete {
			assert.Contains(t, []string{"/sessions/id2", "/sessions/id3"}, path)
			return
		}
		require.Equal(t, http.MethodGet, r.Method)
		id := strings.TrimPrefix(path, "/sessions/")
		if id == "id2" && !f.closeFailures.Load() {
			// The first closed response lacks created_at. It cannot be billed yet.
			fmt.Fprintf(w, `{"session_id":%q,"closed":true,"updated_at":"2026-12-09T16:32:23.532402905Z"}`, id)
			return
		}
		if id == "id3" && !f.closeDetached.Load() {
			fmt.Fprintf(w, `{"session_id":%q,"closed":false,"created_at":"2026-12-09T16:32:17.407402905Z","updated_at":"2026-12-09T16:32:20Z"}`, id)
			if f.closeReads.Add(1) == 2 {
				close(f.closeChecked)
			}
			return
		}
		endTimes := map[string]string{
			"id1": "2026-12-09T16:32:33.41131018Z",
			"id2": "2026-12-09T16:32:23.532402905Z",
			"id3": "2026-12-09T16:32:21.907402905Z",
			"id4": "2026-12-09T16:32:17.407402905Z",
			"id5": "2026-12-09T16:32:17.407472905Z",
		}
		end, ok := endTimes[id]
		require.True(t, ok)
		fmt.Fprintf(w, `{"session_id":%q,"closed":true,"created_at":"2026-12-09T16:32:17.407402905Z","updated_at":%q}`, id, end)
		return
	}
	if path == "/tokens" {
		assert.Equal(t, "test-world-key", r.Header.Get("Reactor-API-Key"))
		assert.Empty(t, r.Header.Get("Authorization"))
		f.mu.Lock()
		denial := f.tokenDenial
		f.mu.Unlock()
		if denial != "" {
			w.Header().Set("Content-Type", http.DetectContentType([]byte(denial)))
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, denial)
			return
		}
		var scope map[string]any
		require.NoError(t, common.DecodeJson(r.Body, &scope))
		details := scope["authorization_details"].([]any)[0].(map[string]any)
		resources := details["resources"].(map[string]any)
		if bound, ok := resources["sessions"]; ok {
			assert.Equal(t, []any{"id3"}, bound.(map[string]any)["bind"])
			assert.NotContains(t, details, "constraints")
		} else {
			assert.Equal(t, []any{"reactor/genie-4"}, resources["models"].(map[string]any)["match"])
			assert.Equal(t, float64(1), details["constraints"].(map[string]any)["max_sessions"])
		}
		fmt.Fprint(w, `{"jwt":"fixture-scoped-token"}`)
		return
	}
	if strings.HasPrefix(path, "/blob/") {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Reactor-API-Key"))
		assert.Equal(t, "image/png", r.Header.Get("Content-Type"))
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		f.uploads <- b
		if path == "/blob/id2" {
			w.WriteHeader(400)
		}
		return
	}
	assert.Equal(t, "Bearer fixture-scoped-token", r.Header.Get("Authorization"))
	assert.Empty(t, r.Header.Get("Reactor-API-Key"))
	assert.Equal(t, "1", r.Header.Get("Reactor-API-Version"))
	f.mu.Lock()
	defer f.mu.Unlock()
	if path == "/sessions" && r.Method == "POST" {
		var req struct{ Model struct{ Name string } }
		require.NoError(t, common.DecodeJson(r.Body, &req))
		assert.Equal(t, "reactor/genie-4", req.Model.Name)
		f.count++
		fmt.Fprintf(w, `{"session_id":"id%d"}`, f.count)
		return
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	require.GreaterOrEqual(t, len(parts), 2)
	id := parts[1]
	switch {
	case len(parts) == 2 && r.Method == "GET":
		fmt.Fprintf(w, `{"session_id":%q,"state":"ACTIVE","capabilities":{"tracks":[{"name":"main_video","kind":"video","direction":"recvonly"},{"name":"main_audio","kind":"audio","direction":"recvonly"}]},"selected_transport":{"protocol":"webrtc","version":"1.0"}}`, id)
	case len(parts) == 2 && r.Method == "DELETE":
		if pc := f.sessions[id]; pc != nil {
			pc.Close()
			delete(f.sessions, id)
		}
	case strings.HasSuffix(path, "/uploads"):
		if id == "id4" {
			http.Error(w, "fixture placement unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
		if id == "id5" {
			fmt.Fprint(w, `{"presigned_id":"fixture-upload","presigned_url":"https://198.18.0.1/blob?signature=fixture"}`)
			return
		}
		fmt.Fprintf(w, `{"presigned_id":"fixture-upload","presigned_url":"http://%s/blob/%s"}`, r.Host, id)
	case strings.HasSuffix(path, "/ice_servers"):
		fmt.Fprint(w, `{"ice_servers":[]}`)
	case strings.HasSuffix(path, "/connections"):
		fmt.Fprint(w, `{"connection_id":1001}`)
	case strings.HasSuffix(path, "/ice_candidates"):
		fmt.Fprint(w, `{}`)
	case strings.HasSuffix(path, "/sdp_params") && r.Method == "POST":
		var offer struct {
			SDP     string                       `json:"sdp_offer"`
			Mapping []struct{ Name, MID string } `json:"track_mapping"`
		}
		require.NoError(t, common.DecodeJson(r.Body, &offer))
		require.Len(t, offer.Mapping, 2)
		assert.NotEmpty(t, offer.Mapping[0].MID)
		assert.NotEmpty(t, offer.Mapping[1].MID)
		pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
		require.NoError(t, err)
		if old := f.sessions[id]; old != nil {
			old.Close()
		}
		f.sessions[id] = pc
		video, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}, "main_video", "world")
		require.NoError(t, err)
		audio, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "main_audio", "world")
		require.NoError(t, err)
		_, err = pc.AddTrack(video)
		require.NoError(t, err)
		_, err = pc.AddTrack(audio)
		require.NoError(t, err)
		var videoResumed, audioResumed atomic.Bool
		pc.OnDataChannel(func(dc *webrtc.DataChannel) {
			if dc.Label() == "control" {
				dc.OnMessage(func(msg webrtc.DataChannelMessage) {
					var control reactorwire.Control
					require.NoError(t, proto.Unmarshal(msg.Data, &control))
					if resume := control.GetResumeTrack(); resume != nil {
						require.Equal(t, reactorwire.Kind_NOTIFICATION, control.Kind)
						switch resume.Name {
						case "main_video":
							videoResumed.Store(true)
						case "main_audio":
							audioResumed.Store(true)
						}
					}
				})
				return
			}
			if dc.Label() != "data" {
				return
			}
			dc.OnMessage(func(msg webrtc.DataChannelMessage) {
				var req reactorwire.DataRequest
				require.NoError(t, proto.Unmarshal(msg.Data, &req))
				require.NotNil(t, req.Command)
				f.commands <- req.Command
				if id == "id3" && req.Command.Type == "start_world" {
					return
				}
				if id == "id3" && req.Command.Type == "end_world" {
					data, err := proto.Marshal(&reactorwire.DataResponse{RequestId: req.RequestId, Kind: reactorwire.Kind_RESPONSE, Error: &reactorwire.Error{Code: "unknown_completion"}})
					require.NoError(t, err)
					assert.NoError(t, dc.Send(data))
					return
				}
				phase := "live"
				seconds := 0
				if req.Command.Type == "get_state" {
					phase = "ended"
				}
				if req.Command.Type == "end_world" {
					phase = "ended"
					seconds = 2
				}
				snap, err := structpb.NewStruct(map[string]any{"phase": phase, "elapsed_seconds": seconds})
				require.NoError(t, err)
				reply, err := proto.Marshal(&reactorwire.DataResponse{RequestId: req.RequestId, Kind: reactorwire.Kind_RESPONSE, Message: &reactorwire.ModelMessage{Type: "session_state", Data: snap}})
				require.NoError(t, err)
				if !assert.NoError(t, dc.Send(reply)) {
					return
				}
				if req.Command.Type == "start_world" {
					go f.sendMedia(video, audio, &videoResumed, &audioResumed)
				}
			})
		})
		require.NoError(t, pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer.SDP}))
		answer, err := pc.CreateAnswer(nil)
		require.NoError(t, err)
		gather := webrtc.GatheringCompletePromise(pc)
		require.NoError(t, pc.SetLocalDescription(answer))
		<-gather
		f.answers[id] = pc.LocalDescription().SDP
	case strings.HasSuffix(path, "/sdp_params") && r.Method == "GET":
		b, err := common.Marshal(map[string]string{"sdp_answer": f.answers[id]})
		require.NoError(t, err)
		w.Write(b)
	default:
		t.Errorf("unexpected Reactor request %s %s", r.Method, path)
		w.WriteHeader(404)
	}
}

func (f *worldRTCFixture) sendMedia(video, audio *webrtc.TrackLocalStaticSample, videoResumed, audioResumed *atomic.Bool) {
	im := image.NewYCbCr(image.Rect(0, 0, 1280, 720), image.YCbCrSubsampleRatio420)
	pic := vp8.Picture{Width: 1280, Height: 720, YStride: im.YStride, UVStride: im.CStride, Y: im.Y, U: im.Cb, V: im.Cr}
	var enc vp8.Encoder
	data, err := enc.Encode(&pic, vp8.EncodeOptions{Quality: 40})
	if !assert.NoError(f.t, err) {
		return
	}
	ticker := time.NewTicker(time.Second / 24)
	defer ticker.Stop()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case <-timeout:
			return
		case <-ticker.C:
			select {
			case <-f.haveVideo:
				if !audioResumed.Load() {
					continue
				}
				for range 5 {
					_ = audio.WriteSample(media.Sample{Data: []byte{0xf8, 0xff, 0xfe}, Duration: 20 * time.Millisecond})
				}
				return
			default:
				if videoResumed.Load() && video.WriteSample(media.Sample{Data: data, Duration: time.Second / 24}) != nil {
					return
				}
			}
		}
	}
}
