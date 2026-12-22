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
	"github.com/QuantumNous/new-api/internal/testutil"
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
	// Keep asynchronous balance reminders from outliving this test's database
	// and racing the restoration of batch-update settings.
	prevReminders := common.QuotaRemindEnabled
	common.QuotaRemindEnabled = false
	prevBatch, prevLogs, prevQ := common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit
	common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaPerUnit = false, true, 500000
	t.Cleanup(func() {
		common.QuotaRemindEnabled = prevReminders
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
	t.Setenv("REACTOR_WORLD_MAX_SECONDS", "")
	testutil.SetLogOption(t, common.SaveRequestResponse, true)
	for _, provider := range []string{"reactor", "google", "halo"} {
		t.Run(provider, func(t *testing.T) {
			name := "genie-4"
			if provider == "halo" {
				name = "halo-test-alias"
				require.NoError(t, model.DB.Model(token).Update("model_limits", name).Error)
			}
			require.NoError(t, model.DB.First(user, user.Id).Error)
			require.NoError(t, model.DB.First(token, token.Id).Error)
			expectedSpend := 100000
			if provider == "reactor" {
				expectedSpend = 800195 + 306250 + 225000 + 4
			} else if provider == "halo" {
				expectedSpend = 40010 + 15313 + 11250 + 5000
			}
			startWallet, startToken := user.Quota, token.RemainQuota
			defer func() {
				require.NoError(t, model.DB.First(user, user.Id).Error)
				assert.Equal(t, startWallet-expectedSpend, user.Quota)
				require.NoError(t, model.DB.First(token, token.Id).Error)
				assert.Equal(t, startToken-expectedSpend, token.RemainQuota)
			}()
			reactor := provider != "google"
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
			if provider == "halo" {
				rtc.model = constant.ReactorHaloModel
			}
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
			if provider == "halo" {
				ch.ModelMapping = common.GetPointer(`{"halo-test-alias":"reactor/abot-world-halo"}`)
			}
			require.NoError(t, model.DB.Create(&ch).Error)
			defer model.DB.Delete(&ch)
			ability := model.Ability{ChannelId: ch.Id, Model: name, Group: "default", Enabled: true}
			require.NoError(t, model.DB.Create(&ability).Error)
			defer model.DB.Where("channel_id = ?", ch.Id).Delete(&model.Ability{})
			r, _ := http.NewRequest("POST", server.URL+"/v1/worlds/tickets?model="+name, nil)
			var allocation model.ProjectAllocation
			const haloProject = "halo-world-test-project"
			if provider == "halo" {
				require.NoError(t, model.DB.AutoMigrate(&model.Project{}, &model.ProjectAllocationPlan{}, &model.ProjectAllocation{}))
				project := model.Project{ProjectName: haloProject}
				require.NoError(t, model.DB.Create(&project).Error)
				defer model.DB.Delete(&project)
				plan := model.ProjectAllocationPlan{ProjectId: project.Id, PlanName: "Halo test", StartDate: "20260101", EndDate: "20991231"}
				require.NoError(t, model.DB.Create(&plan).Error)
				defer model.DB.Delete(&plan)
				require.NoError(t, model.SetActivePlanId(project.Id, plan.Id))
				allocation = model.ProjectAllocation{ProjectId: project.Id, PlanId: plan.Id, ClientUserId: "halo-world-test-uid", AllocatedQuota: 100}
				require.NoError(t, model.DB.Create(&allocation).Error)
				defer model.DB.Delete(&allocation)
				r.Header.Set("Uid", allocation.ClientUserId)
				r.Header.Set("Scenario", "halo-test")
				r.Header.Set("X-Project", haloProject)
			}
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
				// The Responses test helper installs its own three-second
				// deadline, which overwrites the world client's deadline.
				_, data, err := ws.ReadMessage()
				require.NoError(t, err)
				var event map[string]any
				require.NoError(t, common.Unmarshal(data, &event))
				return event
			}
			require.Equal(t, "session.created", read(client)["type"])
			send := func(ws *websocket.Conn, msg string) {
				t.Helper()
				require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(msg)))
			}
			if provider == "halo" {
				defer model.LOG_DB.Where("channel_id=? AND token_id=? AND model_name=?", ch.Id, token.Id, name).Delete(&model.Log{})
				testHaloWorldSocket(t, rtc, client, name, journal)
				var logs []model.Log
				require.NoError(t, model.LOG_DB.Where("channel_id=? AND model_name=? AND type=?", ch.Id, name, model.LogTypeConsume).Find(&logs).Error)
				require.Len(t, logs, 4)
				for _, row := range logs {
					assert.Equal(t, allocation.ClientUserId, row.ClientUserId)
					assert.Equal(t, "halo-test", row.ClientScenairo)
					assert.Equal(t, haloProject, row.ProjectName)
					assert.Equal(t, allocation.PlanId, row.PlanId)
					assert.Equal(t, token.Id, row.TokenId)
				}
				return
			}
			send(client, `{"type":"world.create","world":{"prompt":"hello","max_duration_seconds":-1}}`)
			require.Equal(t, "error", read(client)["type"])
			var ref bytes.Buffer
			require.NoError(t, png.Encode(&ref, image.NewRGBA(image.Rect(0, 0, 16, 9))))
			if reactor {
				t.Setenv("REACTOR_WORLD_MAX_SECONDS", "60")
				send(client, `{"type":"world.create","world":{"prompt":"hello","max_duration_seconds":120}}`)
				require.Equal(t, "error", read(client)["type"])
				t.Setenv("REACTOR_WORLD_MAX_SECONDS", "")
				require.NoError(t, relay.WriteWorldEvent(client, dto.WorldCommand{Type: "world.create", World: &dto.WorldCreate{Prompt: common.GetPointer("hello"), ReferenceImage: &dto.WorldImage{MimeType: "image/png", Data: ref.Bytes()}, MaxDurationSeconds: common.GetPointer(120)}}))
			} else {
				send(client, `{"type":"world.create","world":{"prompt":"hello","max_duration_seconds":5}}`)
			}
			e := read(client)
			require.Equal(t, "world.created", e["type"], "%v", e)
			id := e["world"].(map[string]any)["id"].(string)
			if reactor {
				assert.Equal(t, map[string]any{"rate_usd_per_second": "0.1", "session_limit_seconds": 150.0}, e["world"].(map[string]any)["billing"])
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
				rtc.checkMediaTiming(t, client, b)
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

			if reactor {
				cleanupClaim(id)
				send(client, `{"type":"world.stop","world_id":"`+id+`"}`)
				assert.Equal(t, "end_world", rtc.next(t).Type)
				// The stop response is a new read phase, independent of how
				// long media delivery and the three preceding controls took.
				require.NoError(t, client.SetReadDeadline(time.Now().Add(6*time.Second)))
				for {
					k, data, err := client.ReadMessage()
					require.NoError(t, err)
					if k == websocket.TextMessage {
						var terminal map[string]any
						require.NoError(t, common.Unmarshal(data, &terminal))
						if terminal["type"] == "world.status" {
							continue
						}
						require.Equal(t, "world.completed", terminal["type"])
						stats := terminal["media"].(map[string]any)
						assert.GreaterOrEqual(t, stats["video_frames"], 3.)
						assert.GreaterOrEqual(t, stats["audio_chunks"], 3.)
						assert.Equal(t, 0., stats["gateway_dropped_video"])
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
				var fields map[string]any
				require.NoError(t, common.UnmarshalJsonStr(row.Response, &fields))
				assert.GreaterOrEqual(t, fields["video_frames"], 3.0)
				assert.GreaterOrEqual(t, fields["audio_chunks"], 3.0)
				for _, key := range []string{"gateway_dropped_video", "gateway_dropped_audio", "video_rtp_dropped_packets", "video_decode_errors"} {
					assert.Equal(t, 0.0, fields[key], key)
				}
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
				assert.Equal(t, "invalid_image", failure["error_code"])
				require.Equal(t, "start_world", rtc.next(t).Type)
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
				recoverWorldBill(t, journal, failedID)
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
				recoverWorldBill(t, journal, lostID)
				require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id=? AND type=?", strings.TrimPrefix(failedID, "world_"), model.LogTypeConsume).Count(&pendingCount).Error)
				assert.EqualValues(t, 1, pendingCount)
				require.NoError(t, os.Remove(path))
				rtc.mu.Lock()
				assert.Equal(t, 3, rtc.count)
				rtc.mu.Unlock()
				// Failures before session creation release the entire reservation.
				for _, tc := range []struct {
					status         int32
					detail         string
					presigns, puts int32
				}{
					{503, "presign_http_503", 2, 0}, {403, "presign_http_403", 1, 0},
					{400, "storage_put_http_400", 1, 1}, {502, "storage_put_http_502", 1, 3},
					{451, "storage_address_blocked", 1, 0},
				} {
					rtc.fileFailure.Store(tc.status)
					rtc.presigns.Store(0)
					rtc.puts.Store(0)
					require.NoError(t, relay.WriteWorldEvent(client, dto.WorldCommand{Type: "world.create", World: &dto.WorldCreate{
						ReferenceImage: &dto.WorldImage{MimeType: "image/png", Data: reference.Bytes()}, MaxDurationSeconds: common.GetPointer(1),
					}}))
					require.Equal(t, "world.created", read(client)["type"])
					failure = read(client)
					require.Equal(t, "world.failed", failure["type"])
					assert.Equal(t, "image_upload_failed", failure["error_code"])
					assert.Equal(t, tc.detail, failure["error_detail"])
					require.Equal(t, "settled", failure["settlement"])
					assert.Equal(t, 0., failure["usage"].(map[string]any)["duration_seconds"])
					assert.Equal(t, tc.presigns, rtc.presigns.Load())
					assert.Equal(t, tc.puts, rtc.puts.Load())
					rtc.mu.Lock()
					assert.Equal(t, 3, rtc.count)
					rtc.mu.Unlock()
				}
				rtc.fileFailure.Store(0)
				// Even a rejected model command after successful upload must
				// settle the actual GPU lifetime, including sub-millisecond usage.
				for _, amount := range []string{"0", "0.000007"} {
					send(client, `{"type":"world.create","world":{"prompt":"reject start","max_duration_seconds":1}}`)
					require.Equal(t, "world.created", read(client)["type"])
					require.Equal(t, "start_world", rtc.next(t).Type)
					failure = read(client)
					require.Equal(t, "world.failed", failure["type"])
					assert.Equal(t, "invalid_image", failure["error_code"])
					require.Equal(t, "settled", failure["settlement"])
					cleanupClaim(failure["world_id"].(string))
					assert.Equal(t, amount, failure["usage"].(map[string]any)["amount_usd"])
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
	model         string
	fileFailure   atomic.Int32
	presigns      atomic.Int32
	puts          atomic.Int32
	uploaded      map[string]bool
	t             *testing.T
	commands      chan *reactorwire.Command
	uploads       chan []byte
	haveVideo     chan struct{}
	timedVideo    chan struct{}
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
	f := &worldRTCFixture{model: constant.ReactorGenieModel, t: t, commands: make(chan *reactorwire.Command, 16), uploads: make(chan []byte, 8), haveVideo: make(chan struct{}), timedVideo: make(chan struct{}), closeChecked: make(chan struct{}), sessions: map[string]*webrtc.PeerConnection{}, answers: map[string]string{}}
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
		rate, haloRate := "0.1000", "0.0050"
		if f.priceChanged.Load() {
			rate, haloRate = "0.9000", "0.0200"
		}
		fmt.Fprintf(w, `{"models":[{"name":"reactor/abot-world-halo","rate":{"amount_per_sec_usd":%q,"currency_code":"USD","denomination":"second"}},{"name":"reactor/genie-4","rate":{"amount_per_sec_usd":%q,"currency_code":"USD","denomination":"second"}}]}`, haloRate, rate)
		return
	}
	if r.Header.Get("Authorization") == "Bearer test-world-key" {
		if r.Method == http.MethodDelete {
			assert.Contains(t, []string{"/sessions/id2", "/sessions/id3"}, path)
			return
		}
		require.Equal(t, http.MethodGet, r.Method)
		id := strings.TrimPrefix(path, "/sessions/")
		if f.model != constant.ReactorHaloModel && id == "id2" && !f.closeFailures.Load() {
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
		if f.model == constant.ReactorHaloModel {
			endTimes["id4"] = "2026-12-09T16:32:19.407402905Z"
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
			assert.Equal(t, []any{f.model}, resources["models"].(map[string]any)["match"])
			assert.Equal(t, float64(1), details["constraints"].(map[string]any)["max_sessions"])
		}
		fmt.Fprint(w, `{"jwt":"fixture-scoped-token"}`)
		return
	}
	if path == "/files" {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "test-world-key", r.Header.Get("Reactor-API-Key"))
		assert.Empty(t, r.Header.Get("Authorization"))
		f.presigns.Add(1)
		status := f.fileFailure.Load()
		if status == 503 || status == 403 {
			w.WriteHeader(int(status))
			return
		}
		var img struct {
			Name string
			Size int
		}
		require.NoError(t, common.DecodeJson(r.Body, &img))
		assert.Positive(t, img.Size)
		var index int
		_, err := fmt.Sscanf(img.Name, "reference-%d.png", &index)
		require.NoError(t, err)
		upload := "fixture-upload"
		if f.model == constant.ReactorHaloModel {
			upload = fmt.Sprintf("image-%d", index+1)
		}
		w.WriteHeader(http.StatusCreated)
		if status == 451 {
			fmt.Fprint(w, `{"file_id":"fixture-upload","presigned_url":"https://198.18.0.1/blob?signature=fixture"}`)
			return
		}
		fmt.Fprintf(w, `{"file_id":%q,"presigned_url":"http://%s/blob/%s"}`, upload, r.Host, upload)
		return
	}
	if strings.HasPrefix(path, "/blob/") {
		assert.Equal(t, "PUT", r.Method)
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Reactor-API-Key"))
		assert.Equal(t, "image/png", r.Header.Get("Content-Type"))
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		attempt := f.puts.Add(1)
		if status := f.fileFailure.Load(); status != 0 {
			w.WriteHeader(int(status))
			return
		}
		if f.model == constant.ReactorGenieModel && attempt == 1 {
			w.WriteHeader(503)
			return
		}
		f.mu.Lock()
		if f.uploaded == nil {
			f.uploaded = map[string]bool{}
		}
		f.uploaded[strings.TrimPrefix(path, "/blob/")] = true
		f.mu.Unlock()
		f.uploads <- b
		return
	}
	assert.Equal(t, "Bearer fixture-scoped-token", r.Header.Get("Authorization"))
	assert.Empty(t, r.Header.Get("Reactor-API-Key"))
	assert.Equal(t, "1", r.Header.Get("Reactor-API-Version"))
	f.mu.Lock()
	defer f.mu.Unlock()
	if path == "/sessions" && r.Method == "POST" {
		var req struct {
			Model struct{ Name string }
			Extra map[string]string `json:"extra_configs"`
		}
		require.NoError(t, common.DecodeJson(r.Body, &req))
		assert.Equal(t, f.model, req.Model.Name)
		var ids []string
		if len(f.uploaded) > 0 {
			require.NoError(t, common.UnmarshalJsonStr(req.Extra["file_ids"], &ids))
			require.Len(t, ids, len(f.uploaded))
			for i, file := range ids {
				assert.True(t, f.uploaded[file])
				if f.model == constant.ReactorHaloModel {
					assert.Equal(t, fmt.Sprintf("image-%d", i+1), file)
				}
			}
			f.uploaded = nil
		} else {
			assert.Empty(t, req.Extra)
		}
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
				if f.model == constant.ReactorHaloModel {
					reply := &reactorwire.DataResponse{RequestId: req.RequestId, Kind: reactorwire.Kind_RESPONSE}
					if req.Command.Type == "set_prompt" && req.Command.Data.AsMap()["prompt"] == "rejected scene" {
						reply.Error = &reactorwire.Error{Code: "prompt_too_long"}
					}
					raw, err := proto.Marshal(reply)
					require.NoError(t, err)
					require.NoError(t, dc.Send(raw))
					var state map[string]any
					switch req.Command.Type {
					case "start":
						state = map[string]any{"state": "running"}
						if id == "id2" {
							state = map[string]any{"state": "idle", "error": map[string]any{"code": "start_failed"}}
						}
					case "set_paused":
						phase := "running"
						if req.Command.Data.AsMap()["paused"] == true {
							phase = "paused"
						}
						state = map[string]any{"state": phase}
					}
					if state != nil {
						snap, err := structpb.NewStruct(state)
						require.NoError(t, err)
						raw, err := proto.Marshal(&reactorwire.DataResponse{Kind: reactorwire.Kind_NOTIFICATION, Message: &reactorwire.ModelMessage{Type: "state_update", Data: snap}})
						require.NoError(t, err)
						require.NoError(t, dc.Send(raw))
					}
					if req.Command.Type == "set_action" && req.Command.Data.AsMap()["name"] == "jump" {
						chunk, err := structpb.NewStruct(map[string]any{"index": 2, "action": "jump", "scene_live": true, "scene": "snow", "internal": "private"})
						require.NoError(t, err)
						raw, err := proto.Marshal(&reactorwire.DataResponse{Kind: reactorwire.Kind_NOTIFICATION, Message: &reactorwire.ModelMessage{Type: "chunk_complete", Data: chunk}})
						require.NoError(t, err)
						require.NoError(t, dc.Send(raw))
					}
					if req.Command.Type == "start" {
						switch id {
						case "id1":
							go f.sendMedia(video, audio, &videoResumed, &audioResumed, f.haveVideo)
						case "id3":
							go f.sendMedia(video, audio, &videoResumed, &audioResumed, f.timedVideo)
						}
					}
					return
				}
				if req.Command.Type == "start_world" && (id == "id2" || id == "id4" || id == "id5") {
					raw, err := proto.Marshal(&reactorwire.DataResponse{RequestId: req.RequestId, Kind: reactorwire.Kind_RESPONSE, Error: &reactorwire.Error{Code: "invalid_image"}})
					require.NoError(t, err)
					assert.NoError(t, dc.Send(raw))
					return
				}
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
					go f.sendMedia(video, audio, &videoResumed, &audioResumed, f.haveVideo)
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

func readWorldMediaFrame(t *testing.T, client *websocket.Conn) []byte {
	t.Helper()
	for {
		kind, frame, err := client.ReadMessage()
		require.NoError(t, err)
		if kind == websocket.BinaryMessage {
			require.Greater(t, len(frame), 16)
			return frame
		}
		// Periodic status events can arrive between any two media packets.
		var event map[string]any
		require.NoError(t, common.Unmarshal(frame, &event))
		require.Equal(t, "world.status", event["type"], "%v", event)
	}
}

func (f *worldRTCFixture) checkMediaTiming(t *testing.T, client *websocket.Conn, first []byte) {
	t.Helper()
	assert.Zero(t, binary.BigEndian.Uint32(first[4:8]))
	assert.Zero(t, binary.BigEndian.Uint64(first[8:16]))
	for i, want := range []uint64{41_666, 83_333} {
		frame := readWorldMediaFrame(t, client)
		require.Equal(t, byte(1), frame[1])
		assert.Equal(t, uint32(i+1), binary.BigEndian.Uint32(frame[4:8]))
		assert.Equal(t, want, binary.BigEndian.Uint64(frame[8:16]))
	}
	close(f.haveVideo)
	var firstAudio uint64
	for i := uint32(0); i < 3; {
		frame := readWorldMediaFrame(t, client)
		if frame[1] == 1 {
			continue
		}
		require.Equal(t, byte(2), frame[1])
		assert.Len(t, frame[16:], 1920)
		assert.Equal(t, i, binary.BigEndian.Uint32(frame[4:8]))
		ts := binary.BigEndian.Uint64(frame[8:16])
		if i == 0 {
			firstAudio = ts
		}
		assert.Equal(t, firstAudio+uint64(i)*20_000, ts)
		i++
	}
}

func (f *worldRTCFixture) sendMedia(video, audio *webrtc.TrackLocalStaticSample, videoResumed, audioResumed *atomic.Bool, delivered <-chan struct{}) {
	w, h := 1280, 720
	if f.model == constant.ReactorHaloModel {
		w, h = 832, 480
	}
	im := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	pic := vp8.Picture{Width: w, Height: h, YStride: im.YStride, UVStride: im.CStride, Y: im.Y, U: im.Cb, V: im.Cr}
	var enc vp8.Encoder
	data, err := enc.Encode(&pic, vp8.EncodeOptions{Quality: 40})
	if !assert.NoError(f.t, err) {
		return
	}
	const burst = 4
	ticker := time.NewTicker(burst * time.Second / 24)
	defer ticker.Stop()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case <-timeout:
			return
		case <-ticker.C:
			select {
			case <-delivered:
				if !audioResumed.Load() {
					continue
				}
				for range 5 {
					_ = audio.WriteSample(media.Sample{Data: []byte{0xf8, 0xff, 0xfe}, Duration: 20 * time.Millisecond})
				}
				return
			default:
				if videoResumed.Load() {
					// Burst delivery with exactly 3750 ticks per picture on the
					// 90 kHz track, independent of the WebSocket write cadence.
					for range burst {
						if video.WriteSample(media.Sample{Data: data, Duration: 41_666_667 * time.Nanosecond}) != nil {
							return
						}
					}
				}
			}
		}
	}
}

func testHaloWorldSocket(t *testing.T, rtc *worldRTCFixture, client *websocket.Conn, modelAlias, journal string) {
	t.Helper()
	readEvent := func(kind string) map[string]any {
		t.Helper()
		require.NoError(t, client.SetReadDeadline(time.Now().Add(6*time.Second)))
		for {
			frame, data, err := client.ReadMessage()
			require.NoError(t, err)
			if frame != websocket.TextMessage {
				continue
			}
			var event map[string]any
			require.NoError(t, common.Unmarshal(data, &event))
			if event["type"] != kind && (event["type"] == "world.status" || event["type"] == "world.audio.delta" || event["type"] == "world.video.delta") {
				continue
			}
			require.Equal(t, kind, event["type"], "%v", event)
			return event
		}
	}
	var frame bytes.Buffer
	require.NoError(t, png.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 832, 480))))
	img := dto.WorldImage{MimeType: "image/png", Data: frame.Bytes()}
	world := dto.WorldCreate{ReferenceImage: &img, MaxDurationSeconds: common.GetPointer(10)}
	create := dto.WorldCommand{Type: "world.create", World: &world}
	// A mapped Halo accepts an explicitly empty scene and rejects omitted inputs
	// and invalid character pictures before issuing an upstream session.
	require.NoError(t, relay.WriteWorldEvent(client, create))
	readEvent("error")
	world.Prompt = common.GetPointer("")
	world.ReferenceImage = nil
	require.NoError(t, relay.WriteWorldEvent(client, create))
	readEvent("error")
	world.ReferenceImage = &img
	world.CharacterImages = make([]dto.WorldImage, 6)
	require.NoError(t, relay.WriteWorldEvent(client, create))
	readEvent("error")
	world.CharacterImages = []dto.WorldImage{{MimeType: "image/png", Data: frame.Bytes()[:30]}}
	require.NoError(t, relay.WriteWorldEvent(client, create))
	readEvent("error")
	var elongated bytes.Buffer
	require.NoError(t, png.Encode(&elongated, image.NewRGBA(image.Rect(0, 0, 3, 1))))
	world.CharacterImages = []dto.WorldImage{{MimeType: "image/png", Data: elongated.Bytes()}}
	require.NoError(t, relay.WriteWorldEvent(client, create))
	readEvent("error")
	world.CharacterImages = []dto.WorldImage{{MimeType: "image/png", Data: make([]byte, 2<<20)}}
	require.NoError(t, relay.WriteWorldEvent(client, create))
	readEvent("error")

	world.CharacterImages = []dto.WorldImage{img, img, img, img, img}
	world.Seed = common.GetPointer(-2)
	require.NoError(t, relay.WriteWorldEvent(client, create))
	readEvent("error")
	world.Seed = common.GetPointer(0)
	require.NoError(t, relay.WriteWorldEvent(client, create))
	created := readEvent("world.created")["world"].(map[string]any)
	id := created["id"].(string)
	assert.Equal(t, "0.005", created["billing"].(map[string]any)["rate_usd_per_second"])
	cmd := rtc.next(t)
	require.Equal(t, "set_first_frame", cmd.Type)
	require.Equal(t, "image-1", cmd.Uploads["image"].GetUploadId())
	refs := rtc.next(t)
	require.Equal(t, "set_references", refs.Type)
	items := refs.Data.AsMap()["items"].([]any)
	require.Len(t, items, 5)
	for i, item := range items {
		assert.Equal(t, fmt.Sprintf("image-%d", i+2), item.(map[string]any)["upload_id"])
	}
	for range 6 {
		assert.Equal(t, frame.Bytes(), <-rtc.uploads)
	}
	cmd = rtc.next(t)
	require.Equal(t, "set_prompt", cmd.Type)
	assert.Equal(t, "", cmd.Data.AsMap()["prompt"])
	cmd = rtc.next(t)
	require.Equal(t, "set_seed", cmd.Type)
	assert.Equal(t, 0., cmd.Data.AsMap()["seed"])
	require.Equal(t, "start", rtc.next(t).Type)
	started := readEvent("world.started")
	assert.Equal(t, map[string]any{"codec": "jpeg", "width": 832., "height": 480., "fps": 24.}, started["video"])
	assert.Equal(t, map[string]any{"codec": "pcm_s16le", "sample_rate": 48000., "channels": 1.}, started["audio"])
	kind, data, err := client.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.BinaryMessage, kind)
	require.Greater(t, len(data), 16)
	pic, err := jpeg.Decode(bytes.NewReader(data[16:]))
	require.NoError(t, err)
	assert.Equal(t, image.Rect(0, 0, 832, 480), pic.Bounds())
	rtc.checkMediaTiming(t, client, data)
	send := func(event map[string]any) {
		t.Helper()
		event["world_id"] = id
		require.NoError(t, relay.WriteWorldEvent(client, event))
	}
	send(map[string]any{"type": "world.control", "keys": []string{"w", "a", "arrowright"}})
	assert.Equal(t, map[string]any{"forward": 1., "right": -1.}, rtc.next(t).Data.AsMap())
	assert.Equal(t, map[string]any{"yaw": 1., "pitch": 0.}, rtc.next(t).Data.AsMap())
	send(map[string]any{"type": "world.control", "keys": []string{"w", "s", "arrowright"}})
	assert.Equal(t, map[string]any{"forward": 0., "right": 0.}, rtc.next(t).Data.AsMap())
	require.NoError(t, relay.WriteWorldEvent(client, dto.WorldCommand{Type: "world.control", WorldID: id, Keys: []string{}}))
	assert.Equal(t, map[string]any{"yaw": 0., "pitch": 0.}, rtc.next(t).Data.AsMap())
	for _, action := range []string{"jump", "none"} {
		send(map[string]any{"type": "world.action", "name": action})
		assert.Equal(t, action, rtc.next(t).Data.AsMap()["name"])
		if action == "jump" {
			chunk := readEvent("world.chunk_complete")
			assert.Equal(t, id, chunk["world_id"])
			assert.Equal(t, map[string]any{"index": 2., "action": "jump", "scene_live": true, "scene": "snow"}, chunk["chunk"])
		}
	}
	send(map[string]any{"type": "world.instruct", "event_id": "scene-request", "text": "rejected scene"})
	require.Equal(t, "set_prompt", rtc.next(t).Type)
	refusal := readEvent("error")
	assert.Equal(t, "scene-request", refusal["event_id"])
	assert.Equal(t, "prompt_too_long", refusal["error"].(map[string]any)["code"])
	for _, paused := range []bool{true, false, true} {
		send(map[string]any{"type": "world.pause", "paused": paused})
		assert.Equal(t, paused, rtc.next(t).Data.AsMap()["paused"])
		want := "live"
		if paused {
			want = "paused"
		}
		for readEvent("world.status")["status"] != want {
		}
	}
	send(map[string]any{"type": "world.stop"})
	assert.Equal(t, "reset", rtc.next(t).Type)
	end := readEvent("world.completed")
	assert.Equal(t, "settled", end["settlement"])
	assert.Equal(t, "0.080019536375", end["usage"].(map[string]any)["amount_usd"])
	// Reuse the client connection for another independent session. Even a
	// generation that fails asynchronously must close and settle its GPU.
	world.CharacterImages = nil
	require.NoError(t, relay.WriteWorldEvent(client, create))
	readEvent("world.created")
	failed := readEvent("world.failed")
	assert.Equal(t, "start_failed", failed["error_code"])
	assert.Equal(t, "settled", failed["settlement"])
	assert.Equal(t, "0.030625", failed["usage"].(map[string]any)["amount_usd"])
	for _, name := range []string{"set_first_frame", "set_prompt", "set_seed", "start"} {
		require.Equal(t, name, rtc.next(t).Type)
	}
	world.MaxDurationSeconds = common.GetPointer(1)
	require.NoError(t, relay.WriteWorldEvent(client, map[string]any{"type": "session.configure", "media": map[string]string{"transport": "base64"}}))
	readEvent("session.configured")
	require.NoError(t, relay.WriteWorldEvent(client, create))
	id = readEvent("world.created")["world"].(map[string]any)["id"].(string)
	for _, name := range []string{"set_first_frame", "set_prompt", "set_seed", "start"} {
		require.Equal(t, name, rtc.next(t).Type)
	}
	readEvent("world.started")
	for i, want := range []float64{0, 41_666, 83_333} {
		delta := readEvent("world.video.delta")
		assert.Equal(t, float64(i), delta["sequence"])
		assert.Equal(t, want, delta["timestamp_us"])
	}
	close(rtc.timedVideo)
	send(map[string]any{"type": "world.pause", "paused": true})
	require.Equal(t, "set_paused", rtc.next(t).Type)
	for readEvent("world.status")["status"] != "paused" {
	}
	expired := readEvent("world.completed")
	require.Equal(t, "max_duration", expired["reason"])
	assert.GreaterOrEqual(t, expired["media"].(map[string]any)["video_frames"], 3.)
	require.Equal(t, "pending", expired["settlement"])
	require.Equal(t, "reset", rtc.next(t).Type)
	// Keep the original published rate and model alias during recovery.
	rtc.priceChanged.Store(true)
	rtc.closeDetached.Store(true)
	recoverWorldBill(t, journal, id)
	req := strings.TrimPrefix(id, "world_")
	var recovered model.Log
	require.NoError(t, model.LOG_DB.Where("request_id=? AND type=?", req, model.LogTypeConsume).First(&recovered).Error)
	assert.Equal(t, 11250, recovered.Quota)
	assert.Equal(t, modelAlias, recovered.ModelName)
	require.NoError(t, model.DB.Where("task_id=? AND type LIKE ?", req, "reactor:bill:%").Delete(&model.SystemTaskLock{}).Error)
	rtc.priceChanged.Store(false)

	require.NoError(t, relay.WriteWorldEvent(client, create))
	detached := readEvent("world.created")["world"].(map[string]any)["id"].(string)
	for _, name := range []string{"set_first_frame", "set_prompt", "set_seed", "start"} {
		require.Equal(t, name, rtc.next(t).Type)
	}
	require.NoError(t, relay.WriteWorldEvent(client, dto.WorldCommand{Type: "world.instruct", WorldID: detached, EventID: "early", Text: common.GetPointer("new scene")}))
	early := readEvent("error")
	assert.Equal(t, "early", early["event_id"])
	assert.Equal(t, "not_ready", early["error"].(map[string]any)["code"])
	require.NoError(t, client.Close())
	require.Equal(t, "reset", rtc.next(t).Type)
	req = strings.TrimPrefix(detached, "world_")
	var detachedRow model.Log
	require.Eventually(t, func() bool {
		return model.LOG_DB.Where("request_id=? AND type=?", req, model.LogTypeConsume).First(&detachedRow).Error == nil
	}, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, 5000, detachedRow.Quota)
	require.NoError(t, model.DB.Where("task_id=? AND type LIKE ?", req, "reactor:bill:%").Delete(&model.SystemTaskLock{}).Error)
	for _, result := range []map[string]any{end, failed} {
		req := strings.TrimPrefix(result["world_id"].(string), "world_")
		var row model.Log
		require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", req, model.LogTypeConsume).First(&row).Error)
		assert.Equal(t, modelAlias, row.ModelName)
		assert.Contains(t, row.Usage, "0.005")
		require.NoError(t, model.DB.Where("task_id = ? AND type LIKE ?", req, "reactor:bill:%").Delete(&model.SystemTaskLock{}).Error)
	}
}

func recoverWorldBill(t *testing.T, journal, worldID string) {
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
