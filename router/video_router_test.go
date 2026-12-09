package router

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHeyGenAvatarVideoBilling(t *testing.T) {
	h := newRelayHarness(t)
	channel := h.pluginChannel("heygen", "heygen-test-key")
	channel.Models = "heygen-avatar-6,heygen-avatar-6-turbo"
	h.install(t, channel)

	// One second of 8-bit mono PCM at 8 kHz.
	header, err := hex.DecodeString("52494646641f000057415645666d74201000000001000100401f0000401f00000100080064617461401f0000")
	require.NoError(t, err)
	audio := append(header, make([]byte, 8000)...)
	media := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("X-Api-Key"))
		switch r.URL.Path {
		case "/speech.wav":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(audio)
		case "/avatar.mp4":
			assert.Equal(t, "fresh", r.URL.Query().Get("signature"))
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = io.WriteString(w, "video bytes")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(media.Close)
	mediaURL, err := url.Parse(media.URL)
	require.NoError(t, err)
	fetchSettings := system_setting.GetFetchSetting()
	originalSettings := *fetchSettings
	*fetchSettings = system_setting.FetchSetting{EnableSSRFProtection: true, AllowPrivateIp: true, AllowedPorts: []string{mediaURL.Port()}}
	mediaClient := service.GetSSRFProtectedHTTPClient()
	originalTransport := mediaClient.Transport
	mediaClient.Transport = media.Client().Transport
	t.Cleanup(func() { *fetchSettings, mediaClient.Transport = originalSettings, originalTransport })

	engine := gin.New()
	SetVideoRouter(engine)
	SetTaskPluginProtocolRouter(engine)
	previousFactory := service.GetTaskAdaptorFunc
	previousLimit := constant.TaskQueryLimit
	constant.TaskQueryLimit = 10
	service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(platform) }
	t.Cleanup(func() { service.GetTaskAdaptorFunc, constant.TaskQueryLimit = previousFactory, previousLimit })
	get := func(t *testing.T, path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+relayTestToken)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	for _, tc := range []struct {
		model, resolution, terminal string
		duration                    float64
		hold, charge                int
		delayedUsage                bool
	}{
		{"heygen-avatar-6", "", "completed", 12.6, 50000, 630000, false},
		{"heygen-avatar-6", "2k", "completed", 0.6, 72500, 43500, true},
		{"heygen-avatar-6-turbo", "1080p", "completed", 12.6, 25000, 315000, false},
		{"heygen-avatar-6-turbo", "2k", "completed", 12.6, 43750, 551250, false},
		{"heygen-avatar-6", "1080p", "cancelled", 0, 50000, 0, false},
		{"heygen-avatar-6-turbo", "2k", "failed", 0, 43750, 0, false},
	} {
		t.Run(tc.model+"/"+tc.resolution+"/"+tc.terminal, func(t *testing.T) {
			var polls atomic.Int32
			tier := tc.resolution
			if tier == "" {
				tier = "1080p"
			}
			audioInput := `{"type":"asset_id","asset_id":"voice"}`
			upstreamAudio := audioInput
			if tier == "1080p" {
				speechURL := media.URL + "/speech.wav"
				audioInput = fmt.Sprintf("%q", speechURL)
				upstreamAudio = fmt.Sprintf(`{"type":"url","url":%q}`, speechURL)
			}
			kind, referenceURL := "image", "https://cdn.example/face.jpg"
			if tc.model == "heygen-avatar-6-turbo" {
				kind, referenceURL = "video", "https://cdn.example/avatar.mp4"
			}
			h.upstream.respond = func(w http.ResponseWriter, _ int, request capturedRequest) {
				assert.Equal(t, "heygen-test-key", request.Header.Get("X-Api-Key"))
				w.Header().Set("Content-Type", "application/json")
				switch request.Method + " " + request.URL {
				case "GET /v3/assets/voice":
					fmt.Fprintf(w, `{"data":{"url":%q}}`, media.URL+"/speech.wav")
				case "POST /v3/models/avatars":
					assert.NotEmpty(t, request.Header.Get("Idempotency-Key"))
					assert.JSONEq(t, fmt.Sprintf(`{"model":%q,"reference_%ss":[{"type":"url","url":%q}],"audio":%s,"motion_prompt":"Smile","resolution":%q,"output_width":1280,"output_height":720}`, tc.model, kind, referenceURL, upstreamAudio, tier), request.Body)
					w.WriteHeader(http.StatusAccepted)
					_, _ = io.WriteString(w, `{"data":{"video_id":"vendor-avatar","status":"pending"}}`)
				case "GET /v3/models/videos/vendor-avatar":
					switch round := polls.Add(1); {
					case round == 1:
						_, _ = io.WriteString(w, `{"data":{"status":"processing"}}`)
					case tc.terminal != "completed":
						fmt.Fprintf(w, `{"data":{"status":%q,"failure_message":"Render cancelled"}}`, tc.terminal)
					case tc.delayedUsage && round == 2:
						fmt.Fprintf(w, `{"data":{"status":"completed","video_url":%q}}`, media.URL+"/avatar.mp4")
					default:
						signature := "initial"
						if round > 2 {
							signature = "fresh"
						}
						fmt.Fprintf(w, `{"data":{"status":"completed","duration":%g,"video_url":%q}}`, tc.duration, media.URL+"/avatar.mp4?signature="+signature)
					}
				default:
					t.Errorf("unexpected upstream request %s %s", request.Method, request.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			}
			var token model.Token
			require.NoError(t, model.DB.First(&token, h.tokenID).Error)
			before := token.RemainQuota
			var user model.User
			require.NoError(t, model.DB.First(&user, h.userID).Error)
			walletBefore := user.Quota
			resolutionField := ""
			if tc.resolution != "" {
				resolutionField = fmt.Sprintf(`,"resolution":%q`, tc.resolution)
			}
			created := h.post(t, "/v1/videos", fmt.Sprintf(`{"model":%q,"prompt":"Smile","size":"1280x720","references":[{"type":%q,"url":%q}],"metadata":{"audio":%s%s}}`, tc.model, kind, referenceURL, audioInput, resolutionField))
			require.Equal(t, http.StatusOK, created.status, created.body)
			assert.Equal(t, tc.hold, created.quota)
			var job struct {
				ID string `json:"id"`
			}
			require.NoError(t, common.UnmarshalJsonStr(created.body, &job))
			require.NotEmpty(t, job.ID)
			assert.NotEqual(t, "vendor-avatar", job.ID)
			path := "/v1/video/generations/" + job.ID
			var result dto.TaskResponse[dto.VideoTaskResponse]
			require.NoError(t, common.UnmarshalJsonStr(get(t, path), &result))
			assert.Equal(t, "processing", result.Data.Status)
			require.NoError(t, common.UnmarshalJsonStr(get(t, path), &result))
			assert.Equal(t, job.ID, result.Data.TaskId)
			if tc.terminal == "completed" {
				assert.Equal(t, "succeeded", result.Data.Status)
				contentURL, err := url.Parse(result.Data.Url)
				require.NoError(t, err)
				require.Equal(t, "/v1/videos/"+job.ID+"/content", contentURL.Path)
				assert.Equal(t, "video bytes", get(t, contentURL.Path))
				if tc.delayedUsage {
					require.NoError(t, model.DB.First(&token, h.tokenID).Error)
					assert.Equal(t, tc.hold, before-token.RemainQuota)
					service.RunTaskPollingOnce(t.Context(), nil)
				}
			} else {
				assert.Equal(t, "failed", result.Data.Status)
				require.NotNil(t, result.Data.Error)
				assert.Equal(t, "Render cancelled", result.Data.Error.Message)
			}
			get(t, path) // A repeat poll must not charge or refund again.
			require.NoError(t, model.DB.First(&token, h.tokenID).Error)
			assert.Equal(t, tc.charge, before-token.RemainQuota)
			require.NoError(t, model.DB.First(&user, h.userID).Error)
			assert.Equal(t, tc.charge, walletBefore-user.Quota)
		})
	}
	const refs = `"references":[{"type":"image","url":"https://cdn.example/face.jpg"}]`
	const audioField = `"audio":"https://cdn.example/voice.wav"`
	const meta = `"metadata":{` + audioField + `}`
	for _, fields := range []string{
		refs + "," + meta + `,"motion_expressiveness":"less"`,
		refs + "," + meta + `,"seconds":"1"`,
		refs + `,"metadata":{` + audioField + `,"resolution":"4k"}`,
		refs + "," + audioField,
		refs + "," + meta + "," + audioField,
		meta + `,"image":"https://cdn.example/face.jpg"`,
		meta + `,"input_reference":"https://cdn.example/face.jpg"`,
		refs + `,"metadata":{` + audioField + `,"reference_videos":[{"type":"asset_id","asset_id":"video"}]}`,
		meta + `,"references":[{"type":"audio","url":"https://cdn.example/speech.wav"}]`,
		meta + `,"references":[{"type":"image","asset_id":"one"},{"type":"image","asset_id":"two"}]`,
		meta + `,"references":[{"type":"video","asset_id":"one","url":"https://cdn.example/video.mp4"}]`,
	} {
		before := len(h.upstream.captured())
		rejected := h.post(t, "/v1/videos", `{"model":"heygen-avatar-6",`+fields+`}`)
		assert.Equal(t, http.StatusBadRequest, rejected.status, rejected.body)
		assert.Zero(t, rejected.quota)
		assert.Len(t, h.upstream.captured(), before)
	}
	t.Run("upstream submission errors are returned verbatim", func(t *testing.T) {
		previousOptions := common.OptionMap
		common.OptionMap = maps.Clone(previousOptions)
		if common.OptionMap == nil {
			common.OptionMap = map[string]string{}
		}
		common.OptionMap["RewriteMessage"] = `["realistic_human_reference_not_allowed"]`
		t.Cleanup(func() { common.OptionMap = previousOptions })
		for _, tc := range []struct {
			status      int
			contentType string
			body        string
		}{
			{http.StatusUnprocessableEntity, "application/json", `{"error": {"code": "realistic_human_reference_not_allowed", "message": "Identity verification required.", "param": "reference_videos", "doc_url": "https://developers.heygen.com/docs/error-codes", "request_id": "heygen-id"}}` + "\n"},
			{http.StatusTooManyRequests, "text/plain", "Rate limit reached.\n"},
		} {
			h.upstream.respond = func(w http.ResponseWriter, _ int, request capturedRequest) {
				assert.Equal(t, "/v3/models/avatars", request.URL)
				w.Header().Set("Content-Type", tc.contentType+"; vendor=private")
				w.Header().Set("Set-Cookie", "vendor=private")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}
			rejected := h.post(t, "/v1/videos", fmt.Sprintf(`{"model":"heygen-avatar-6","references":[{"type":"video","url":"https://cdn.example/avatar.mp4"}],"metadata":{"audio":%q}}`, media.URL+"/speech.wav"))
			require.Equal(t, tc.status, rejected.status, rejected.body)
			assert.Equal(t, tc.body, rejected.body)
			assert.Equal(t, tc.contentType, rejected.header.Get("Content-Type"))
			assert.Empty(t, rejected.header.Values("Set-Cookie"))
			assert.Zero(t, rejected.quota)
		}
	})
	t.Run("multipart image with reference video and inline speech", func(t *testing.T) {
		h.upstream.respond = func(w http.ResponseWriter, _ int, request capturedRequest) {
			assert.Equal(t, "/v3/models/avatars", request.URL)
			assert.JSONEq(t, `{"model":"heygen-avatar-6-turbo","resolution":"1080p","reference_images":[{"type":"base64","media_type":"image/png","data":"aW1hZ2U="}],"reference_videos":[{"type":"asset_id","asset_id":"video"}],"audio":{"type":"base64","media_type":"audio/wav","data":"c3BlZWNo"},"motion_expressiveness":"less","callback_id":"my-job","callback_url":"https://example.com/callback"}`, request.Body)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"data":{"video_id":"vendor-multipart","status":"pending"}}`)
		}
		contentType, body := multipartRequest(t, map[string]string{
			"model":      "heygen-avatar-6-turbo",
			"references": `[{"type":"video","asset_id":"video"}]`,
			"metadata":   `{"audio":{"type":"base64","media_type":"audio/wav","data":"c3BlZWNo"},"motion_expressiveness":"less","callback_url":"https://example.com/callback","callback_id":"my-job"}`,
		}, formFile{"references", "face.png", "image/png", []byte("image")})
		submitted := h.send(t, "/v1/videos", contentType, body)
		require.Equal(t, http.StatusOK, submitted.status, submitted.body)
		assert.Equal(t, 90_000_000, submitted.quota)
	})
}

// Both the video CDN and the AWS SDK use this TLS server. Individual cases
// enable uploads by setting the bucket after the fixture is installed.
func configureVideoStorageFixture(t *testing.T, upstream *httptest.Server) {
	t.Helper()
	// Route the AWS SDK's signed HTTP requests to the local S3 fixture as well.
	transport := upstream.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	transport.Proxy = nil
	client := service.GetHttpClient()
	prior := client.Transport
	client.Transport = transport
	t.Cleanup(func() { client.Transport = prior; transport.CloseIdleConnections() })
	settings := system_setting.GetFetchSetting()
	oldSettings := *settings
	*settings = system_setting.FetchSetting{EnableSSRFProtection: false}
	t.Cleanup(func() { *settings = oldSettings })
	oldOptions := common.OptionMap
	common.OptionMap = maps.Clone(oldOptions)
	if common.OptionMap == nil {
		common.OptionMap = map[string]string{}
	}
	t.Cleanup(func() { common.OptionMap = oldOptions })
	delete(common.OptionMap, "S3Bucket")
	maps.Copy(common.OptionMap, map[string]string{
		"S3Endpoint": "s3.us-east-1.amazonaws.com", "S3AK": "test-ak", "S3SK": "test-sk", "S3Region": "us-east-1",
	})
}

func TestHeyGenArchivesCompletedVideoWhenS3IsConfigured(t *testing.T) {
	h := newRelayHarness(t)
	const video = "\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp42"
	var polls, downloads, writes atomic.Int32
	var pendingDuration atomic.Bool
	var baseURL string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v3/models/avatars":
			assert.Equal(t, "heygen-key", r.Header.Get("X-Api-Key"))
			_, _ = io.WriteString(w, `{"data":{"video_id":"avatar-job","status":"pending"}}`)
		case r.URL.Path == "/v3/models/videos/avatar-job":
			assert.Equal(t, "heygen-key", r.Header.Get("X-Api-Key"))
			downloadURL := fmt.Sprintf("%s/source?signature=%d", baseURL, polls.Add(1))
			if pendingDuration.Swap(false) {
				fmt.Fprintf(w, `{"data":{"status":"completed","video_url":%q}}`, downloadURL)
				return
			}
			fmt.Fprintf(w, `{"data":{"status":"completed","video_url":%q,"width":720,"height":1280,"duration":1.5}}`, downloadURL)
		case r.URL.Path == "/source":
			assert.Empty(t, r.Header.Get("Authorization"))
			assert.Empty(t, r.Header.Get("X-Api-Key"))
			assert.NotEmpty(t, r.URL.Query().Get("signature"))
			downloads.Add(1)
			_, _ = io.WriteString(w, video)
		case strings.HasPrefix(r.URL.Path, "/videos/"):
			assert.Empty(t, r.Header.Get("X-Api-Key"))
			if r.Method == http.MethodGet {
				assert.Empty(t, r.Header.Get("Authorization"))
				_, _ = io.WriteString(w, video)
				return
			}
			assert.Equal(t, http.MethodPut, r.Method)
			assert.Contains(t, r.Header.Get("Authorization"), "Credential=test-ak/")
			data, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Contains(t, string(data), video)
			if writes.Add(1) == 1 {
				http.Error(w, "write denied", http.StatusForbidden)
				return
			}
			w.Header().Set("ETag", `"test"`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	baseURL = upstream.URL
	configureVideoStorageFixture(t, upstream)
	channel := h.pluginChannel("heygen", "heygen-key")
	channel.Models, channel.BaseURL = "heygen-avatar-6-turbo", &baseURL
	h.install(t, channel)
	engine := gin.New()
	SetVideoRouter(engine)
	SetTaskPluginProtocolRouter(engine)
	get := func(path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+relayTestToken)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec.Body.String()
	}

	var token model.Token
	require.NoError(t, model.DB.First(&token, h.tokenID).Error)
	before := token.RemainQuota
	const request = `{"model":"heygen-avatar-6-turbo","references":[{"type":"image","url":"https://cdn.example/face.jpg"}],"metadata":{"audio":{"type":"base64","media_type":"audio/wav","data":"c3BlZWNo"}}}`
	created := h.post(t, "/v1/videos", request)
	require.Equal(t, http.StatusOK, created.status, created.body)
	var job struct{ ID string }
	require.NoError(t, common.UnmarshalJsonStr(created.body, &job))
	require.NotEmpty(t, job.ID)
	path := "/v1/video/generations/" + job.ID
	content := "/v1/videos/" + job.ID + "/content"
	assert.Contains(t, get(path), content)
	assert.Zero(t, downloads.Load())

	// Enabling S3 also archives existing proxy-backed tasks. A failed PUT
	// keeps the video available, and the next status query retries.
	common.OptionMap["S3Bucket"] = "video-tests"
	assert.Contains(t, get(path), content)
	require.EqualValues(t, 1, writes.Load())
	var result dto.TaskResponse[dto.VideoTaskResponse]
	require.NoError(t, common.UnmarshalJsonStr(get(path), &result))
	require.Equal(t, "succeeded", result.Data.Status)
	require.True(t, strings.HasPrefix(result.Data.Url, "https://video-tests.s3.us-east-1.amazonaws.com/videos/"), result.Data.Url)
	require.True(t, strings.HasSuffix(result.Data.Url, ".mp4"))
	assert.Contains(t, get(path), result.Data.Url)
	openaiResult := get("/v1/videos/" + job.ID)
	assert.Contains(t, openaiResult, result.Data.Url)
	assert.Contains(t, openaiResult, `"seconds":"1.5"`)
	assert.NotContains(t, openaiResult, "signature")
	assert.Equal(t, video, get(content))
	assert.EqualValues(t, 3, polls.Load())
	assert.EqualValues(t, 2, downloads.Load())
	assert.EqualValues(t, 2, writes.Load())
	require.NoError(t, model.DB.First(&token, h.tokenID).Error)
	assert.Equal(t, 37_500, before-token.RemainQuota)

	// The background poller stores a new video as soon as it is ready and
	// later settles the reported duration without downloading the video again.
	previousFactory, previousLimit := service.GetTaskAdaptorFunc, constant.TaskQueryLimit
	service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(platform) }
	constant.TaskQueryLimit = 10
	t.Cleanup(func() { service.GetTaskAdaptorFunc, constant.TaskQueryLimit = previousFactory, previousLimit })
	pendingDuration.Store(true)
	created = h.post(t, "/v1/videos", request)
	require.Equal(t, http.StatusOK, created.status, created.body)
	require.NoError(t, common.UnmarshalJsonStr(created.body, &job))
	service.RunTaskPollingOnce(t.Context(), nil)
	require.NoError(t, common.UnmarshalJsonStr(get("/v1/video/generations/"+job.ID), &result))
	assert.Equal(t, "succeeded", result.Data.Status)
	assert.True(t, strings.HasPrefix(result.Data.Url, "https://video-tests.s3.us-east-1.amazonaws.com/videos/"), result.Data.Url)
	require.EqualValues(t, 3, writes.Load())
	service.RunTaskPollingOnce(t.Context(), nil)
	assert.EqualValues(t, 3, writes.Load())
	assert.EqualValues(t, 3, downloads.Load())
	require.NoError(t, model.DB.First(&token, h.tokenID).Error)
	assert.Equal(t, 2*37_500, before-token.RemainQuota)
}

func TestOpenAINextMagi2StoresVideoBeforeReturningURL(t *testing.T) {
	h := newRelayHarness(t)
	video := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp42")
	var creates, polls, writes atomic.Int32
	framePayloads := make(chan string, 1)
	var baseURL string
	var objectPath string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/videos/"):
			if r.Method == http.MethodGet {
				assert.Empty(t, r.Header.Get("Authorization"))
				assert.Equal(t, objectPath, r.URL.Path)
				w.Header().Set("Content-Type", "video/mp4")
				_, _ = w.Write(video)
				return
			}
			assert.Equal(t, http.MethodPut, r.Method)
			assert.Contains(t, r.Header.Get("Authorization"), "Credential=test-ak/")
			assert.Equal(t, "video/mp4", r.Header.Get("Content-Type"))
			data, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Contains(t, string(data), string(video))
			if writes.Add(1) == 1 {
				http.Error(w, "S3 write denied", http.StatusForbidden)
				return
			}
			objectPath = r.URL.Path
			w.Header().Set("ETag", `"test"`)
		case r.URL.Path == "/download":
			assert.Empty(t, r.Header.Get("Authorization"))
			assert.Empty(t, r.Header.Get("Cookie"))
			assert.Len(t, r.URL.Query(), 1)
			if r.URL.Query().Get("access") == "expired" {
				http.Error(w, "expired", http.StatusForbidden)
				return
			}
			assert.Equal(t, "fresh", r.URL.Query().Get("access"))
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(video)
		case r.URL.Path == "/miga/v2/generations":
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "Bearer provider-key", r.Header.Get("Authorization"))
			data, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			creates.Add(1)
			if strings.Contains(string(data), "ambiguous") {
				http.Error(w, "upstream timed out", http.StatusBadGateway)
				return
			}
			if strings.Contains(string(data), "https://media.example/start") {
				framePayloads <- string(data)
				fmt.Fprintf(w, `{"id":"frame-%d"}`, creates.Load())
				return
			}
			for _, state := range []string{"failed", "canceled"} {
				if strings.Contains(string(data), state) {
					assert.JSONEq(t, fmt.Sprintf(`{"model":"magi-2","parts":[{"type":"text","text":%q}],"duration":5,"aspectRatio":"16:9","resolution":"1080p","generateAudio":true}`, state), string(data))
					fmt.Fprintf(w, `{"id":%q}`, state)
					return
				}
			}
			assert.JSONEq(t, `{"model":"magi-2","parts":[{"type":"text","text":"Seaside"},{"type":"reference_video","video":{"url":"https://media.example/clip"}},{"type":"reference_image","image":{"url":"https://media.example/photo"}},{"type":"reference_audio","audio":{"url":"https://media.example/sound"}}],"duration":8,"aspectRatio":"9:16","resolution":"1080p","generateAudio":false,"seed":-1}`, string(data))
			_, _ = io.WriteString(w, `{"id":"vendor-1"}`)
		case r.URL.Path == "/miga/v2/generations/vendor-1":
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "Bearer provider-key", r.Header.Get("Authorization"))
			signature := "fresh"
			switch polls.Add(1) {
			case 1:
				_, _ = io.WriteString(w, `{"id":"vendor-1","status":"queued"}`)
				return
			case 2, 3:
				_, _ = io.WriteString(w, `{"id":"vendor-1","status":"processing"}`)
				return
			case 4:
				signature = "expired"
			}
			fmt.Fprintf(w, `{"id":"vendor-1","status":"succeeded","output":{"videoUrl":%q}}`, baseURL+"/download?access="+signature)
		case r.URL.Path == "/miga/v2/generations/failed", r.URL.Path == "/miga/v2/generations/canceled":
			state := strings.TrimPrefix(r.URL.Path, "/miga/v2/generations/")
			fmt.Fprintf(w, `{"id":%q,"status":%q,"error":{"message":"Render stopped"}}`, state, state)
		case strings.HasPrefix(r.URL.Path, "/miga/v2/generations/frame-"):
			id := strings.TrimPrefix(r.URL.Path, "/miga/v2/generations/")
			fmt.Fprintf(w, `{"id":%q,"status":"succeeded","output":{"videoUrl":%q}}`, id, baseURL+"/download?access=fresh")
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	baseURL = upstream.URL
	channel := h.pluginChannel("openai-next", "provider-key")
	channel.Models, channel.BaseURL = "magi-2", &baseURL
	h.install(t, channel)

	configureVideoStorageFixture(t, upstream)
	const textRequest = `{"model":"magi-2","prompt":"ambiguous"}`
	beforeStorage := h.post(t, "/v1/videos", textRequest)
	assert.Equal(t, http.StatusServiceUnavailable, beforeStorage.status, beforeStorage.body)
	assert.Zero(t, creates.Load())
	common.OptionMap["S3Bucket"] = "video-tests"
	oldRetries := common.RetryTimes
	common.RetryTimes = 2
	t.Cleanup(func() { common.RetryTimes = oldRetries })
	lost := h.post(t, "/v1/videos", textRequest)
	assert.Equal(t, http.StatusBadGateway, lost.status, lost.body)
	assert.EqualValues(t, 1, creates.Load())
	for _, invalid := range []string{
		`"references":[{"role":"last_frame","url":"https://media.example/end"}]`,
		`"image":"https://media.example/one","input_reference":"https://media.example/two"`,
		`"references":[{"role":"first_frame","url":"https://media.example/one"},{"role":"first_frame","url":"https://media.example/two"}]`,
		`"input_reference":"https://media.example/one","references":[{"type":"video","url":"https://media.example/clip"}]`,
		`"references":[{"type":"video","role":"first_frame","url":"https://media.example/clip"}]`,
	} {
		res := h.post(t, "/v1/videos", `{"model":"magi-2","prompt":"Animate",`+invalid+`}`)
		assert.Equal(t, http.StatusBadRequest, res.status, res.body)
		assert.Zero(t, res.quota)
	}
	assert.EqualValues(t, 1, creates.Load())
	created := h.post(t, "/v1/videos", `{"model":"magi-2","prompt":"Seaside","seconds":"8","size":"1080x1920","metadata":{"generate_audio":false,"seed":-1},"references":[{"type":"video","url":"https://media.example/clip"},{"role":"reference_image","url":"https://media.example/photo"},{"type":"audio","url":"https://media.example/sound"}]}`)
	require.Equal(t, http.StatusOK, created.status, created.body)
	assert.Equal(t, 320000, created.quota) // 8 seconds at the model's inherited $0.08/s.
	var submit struct {
		ID string `json:"id"`
	}
	require.NoError(t, common.UnmarshalJsonStr(created.body, &submit))
	require.NotEmpty(t, submit.ID)
	assert.NotEqual(t, "vendor-1", submit.ID)
	assert.EqualValues(t, 2, creates.Load())

	engine := gin.New()
	SetVideoRouter(engine)
	SetTaskPluginProtocolRouter(engine)
	get := func(path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+relayTestToken)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	path := "/v1/video/generations/" + submit.ID
	assert.JSONEq(t, fmt.Sprintf(`{"code":"success","message":"","data":{"task_id":%q,"status":"queued","progress":"0%%"}}`, submit.ID), get(path))
	oldFactory, oldLimit := service.GetTaskAdaptorFunc, constant.TaskQueryLimit
	service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(platform) }
	constant.TaskQueryLimit = 10
	t.Cleanup(func() { service.GetTaskAdaptorFunc, constant.TaskQueryLimit = oldFactory, oldLimit })
	service.RunTaskPollingOnce(t.Context(), nil)
	processing := fmt.Sprintf(`{"code":"success","message":"","data":{"task_id":%q,"status":"processing","progress":"30%%"}}`, submit.ID)
	assert.JSONEq(t, processing, get(path)) // Live status.
	assert.JSONEq(t, processing, get(path)) // Expired upstream download, use the stored status.
	assert.Zero(t, writes.Load())
	assert.JSONEq(t, processing, get(path)) // S3 write failed, still no public result URL.
	assert.EqualValues(t, 1, writes.Load())
	service.RunTaskPollingOnce(t.Context(), nil)
	require.EqualValues(t, 2, writes.Load())
	require.NotEmpty(t, objectPath)
	storedURL := "https://video-tests.s3.us-east-1.amazonaws.com" + objectPath
	assert.JSONEq(t, fmt.Sprintf(`{"code":"success","message":"","data":{"task_id":%q,"status":"succeeded","format":"mp4","url":%q}}`, submit.ID, storedURL), get(path))
	assert.Contains(t, get("/v1/videos/"+submit.ID), storedURL)
	assert.Equal(t, string(video), get("/v1/videos/"+submit.ID+"/content"))
	assert.EqualValues(t, 6, polls.Load())
	require.EqualValues(t, 2, writes.Load())
	task, ok, err := model.GetByTaskId(h.userID, submit.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.JSONEq(t, fmt.Sprintf(`{"url":%q}`, storedURL), string(task.Data))
	for _, state := range []string{"failed", "canceled"} {
		var token model.Token
		require.NoError(t, model.DB.First(&token, h.tokenID).Error)
		before := token.RemainQuota
		created := h.post(t, "/v1/videos", fmt.Sprintf(`{"model":"magi-2","prompt":%q}`, state))
		require.Equal(t, http.StatusOK, created.status, created.body)
		require.NoError(t, common.UnmarshalJsonStr(created.body, &submit))
		assert.JSONEq(t, fmt.Sprintf(`{"code":"success","message":"","data":{"task_id":%q,"status":"failed","error":{"message":"Render stopped"}}}`, submit.ID), get("/v1/video/generations/"+submit.ID))
		require.NoError(t, model.DB.First(&token, h.tokenID).Error)
		assert.Equal(t, before, token.RemainQuota)
	}
	const firstGuidance = "Use the first reference image as the first frame of the video."
	const bothGuidance = firstGuidance + " Use the second reference image as the last frame of the video."
	for _, tc := range []struct {
		name, fields, upstreamText string
		twoFrames                  bool
	}{
		{"first image", `"image":"https://media.example/start","prompt":"Pan slowly"`, firstGuidance + "\n\nPan slowly", false},
		{"first image alias without prompt", `"input_reference":"https://media.example/start"`, firstGuidance, false},
		{"last role listed first", `"references":[{"role":"last_frame","url":"https://media.example/end"},{"type":"image","role":"first_frame","url":"https://media.example/start"}],"prompt":"Flower opens"`, bothGuidance + "\n\nFlower opens", true},
		{"ordered images", `"images":["https://media.example/start","https://media.example/end"]`, bothGuidance, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := h.post(t, "/v1/videos", `{"model":"magi-2","seconds":"8","size":"1920x1080","metadata":{"generate_audio":false,"seed":0},`+tc.fields+`}`)
			require.Equal(t, http.StatusOK, res.status, res.body)
			assert.Equal(t, 320000, res.quota)
			expectedParts := fmt.Sprintf(`{"type":"text","text":%q},{"type":"reference_image","image":{"url":"https://media.example/start"}}`, tc.upstreamText)
			if tc.twoFrames {
				expectedParts += `,{"type":"reference_image","image":{"url":"https://media.example/end"}}`
			}
			select {
			case payload := <-framePayloads:
				assert.JSONEq(t, `{"model":"magi-2","parts":[`+expectedParts+`],"duration":8,"resolution":"1080p","aspectRatio":"16:9","generateAudio":false,"seed":0}`, payload)
			default:
				t.Fatal("frame request did not reach the upstream")
			}
			require.NoError(t, common.UnmarshalJsonStr(res.body, &submit))
			task, ok, err := model.GetByTaskId(h.userID, submit.ID)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, "image_to_video", task.Action)
			before := writes.Load()
			var result dto.TaskResponse[dto.VideoTaskResponse]
			require.NoError(t, common.UnmarshalJsonStr(get("/v1/video/generations/"+submit.ID), &result))
			assert.Equal(t, "succeeded", result.Data.Status)
			assert.Equal(t, before+1, writes.Load())
			assert.Equal(t, "https://video-tests.s3.us-east-1.amazonaws.com"+objectPath, result.Data.Url)
		})
	}
}

func TestMagi2VideoGenerationsReturnsResultURL(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Task{}))

	const videoURL = "https://cdn.example/video.mp4?expires=123&signature=test"
	var polls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/requests/vendor-magi-2/status", r.URL.Path)
		assert.Equal(t, "Key test-id:test-secret", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if polls.Add(1) == 1 {
			_, _ = io.WriteString(w, `{"status":"in_progress"}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"completed","video":{"url":"`+videoURL+`"}}`)
	}))
	t.Cleanup(upstream.Close)
	client, err := service.GetHttpClientWithProxy("")
	require.NoError(t, err)
	originalTransport := client.Transport
	t.Cleanup(func() { client.Transport = originalTransport })
	client.Transport = upstream.Client().Transport

	user := &model.User{Username: "magi-fetch-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(user).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: "magifetch", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)
	ch := &model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "Higgsfield", Key: "test-id:test-secret", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled}
	require.NoError(t, model.DB.Create(ch).Error)
	task := &model.Task{
		TaskID: "task_magi_public", ChannelId: ch.Id, Platform: "higgsfield", UserId: user.Id, Group: "default", Status: model.TaskStatusQueued,
		Properties:  model.Properties{OriginModelName: "magi-2", UpstreamModelName: "magi-2"},
		PrivateData: model.TaskPrivateData{UpstreamTaskID: "vendor-magi-2"},
	}
	require.NoError(t, task.Insert())

	engine := gin.New()
	SetVideoRouter(engine)
	for _, want := range []struct{ status, url string }{
		{"processing", ""}, {"succeeded", videoURL}, {"succeeded", videoURL},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/video/generations/"+task.TaskID, nil)
		req.Header.Set("Authorization", "Bearer sk-magifetch")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result dto.TaskResponse[dto.VideoTaskResponse]
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
		require.Equal(t, "success", result.Code)
		assert.Equal(t, task.TaskID, result.Data.TaskId)
		assert.Equal(t, want.status, result.Data.Status)
		assert.Equal(t, want.url, result.Data.Url)
	}
	assert.EqualValues(t, 2, polls.Load(), "the completed task keeps the signed video URL for later queries")
}

func TestGetOpenAIVideoRouteRendersJimengTask(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())

	previousDB := model.DB
	previousDatabaseType := common.MainDatabaseType()
	previousLogDatabaseType := common.LogDatabaseType()
	previousSQLitePath := common.SQLitePath
	previousMasterNode := common.IsMasterNode
	previousRedisEnabled := common.RedisEnabled
	common.SQLitePath = t.TempDir() + "/router-video.db"
	common.IsMasterNode = false
	common.RedisEnabled = false
	t.Setenv("SQL_DSN", "")
	require.NoError(t, model.InitDB())
	database := model.DB
	require.NoError(t, database.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Task{}, &model.ModelRouteConfig{}))
	t.Cleanup(func() {
		sqlDB, closeErr := database.DB()
		require.NoError(t, closeErr)
		require.NoError(t, sqlDB.Close())
		model.DB = previousDB
		common.SetDatabaseTypes(previousDatabaseType, previousLogDatabaseType)
		common.SQLitePath = previousSQLitePath
		common.IsMasterNode = previousMasterNode
		common.RedisEnabled = previousRedisEnabled
	})

	require.NoError(t, database.Create(&model.User{
		Id:          91,
		Username:    "jimeng-fetch-user",
		Role:        common.RoleCommonUser,
		Status:      common.UserStatusEnabled,
		Quota:       100,
		Group:       "default",
		AuthVersion: 1,
	}).Error)
	require.NoError(t, database.Create(&model.Token{
		Id:             1,
		UserId:         91,
		Key:            "jimengfetch",
		Status:         common.TokenStatusEnabled,
		Name:           "jimeng fetch",
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)
	require.NoError(t, database.Create(&model.Channel{
		Id:     17,
		Type:   constant.ChannelTypeJimeng,
		Key:    "unused",
		Status: common.ChannelStatusEnabled,
		Name:   "jimeng fetch",
		Models: "jimeng_vgfm_t2v_l20",
		Group:  "default",
	}).Error)

	task := &model.Task{
		CreatedAt: 1710000000,
		UpdatedAt: 1710000060,
		TaskID:    "task_jimeng_public",
		Platform:  constant.TaskPlatform("jimeng"),
		UserId:    91,
		Group:     "default",
		ChannelId: 17,
		Status:    model.TaskStatusSuccess,
		Progress:  "100%",
		PrivateData: model.TaskPrivateData{
			ResultURL: "data:video/mp4;base64,ZGF0YQ==",
		},
	}
	task.SetData(map[string]any{
		"code": 10000,
		"data": map[string]any{
			"status":    "done",
			"task_id":   "jimeng-private-1",
			"video_url": "https://cdn.example/video.mp4",
		},
		"message": "success",
	})
	require.NoError(t, database.Create(task).Error)

	engine := gin.New()
	SetVideoRouter(engine)
	SetTaskPluginProtocolRouter(engine)
	request := httptest.NewRequest(http.MethodGet, "/v1/videos/task_jimeng_public", nil)
	request.Header.Set("Authorization", "Bearer sk-jimengfetch")
	recorder := httptest.NewRecorder()

	engine.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var response struct {
		ID          string `json:"id"`
		Object      string `json:"object"`
		Status      string `json:"status"`
		Progress    int    `json:"progress"`
		CreatedAt   int64  `json:"created_at"`
		CompletedAt int64  `json:"completed_at"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "task_jimeng_public", response.ID)
	assert.Equal(t, "video", response.Object)
	assert.Equal(t, "completed", response.Status)
	assert.Equal(t, 100, response.Progress)
	assert.Equal(t, int64(1710000000), response.CreatedAt)
	assert.Equal(t, int64(1710000060), response.CompletedAt)
	assert.NotContains(t, recorder.Body.String(), "cdn.example")
	assert.NotContains(t, recorder.Body.String(), "jimeng-private-1")

	for _, testCase := range []struct {
		name          string
		authorization string
		query         string
		wantStatus    int
	}{
		{name: "missing credential rejected", wantStatus: http.StatusUnauthorized},
		{name: "access rejected", query: "?access=not-a-video-credential", wantStatus: http.StatusUnauthorized},
		{name: "bearer accepted", authorization: "Bearer sk-jimengfetch", wantStatus: http.StatusOK},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			request := httptest.NewRequest(
				http.MethodGet,
				"/v1/videos/task_jimeng_public/content"+testCase.query,
				nil,
			)
			if testCase.authorization != "" {
				request.Header.Set("Authorization", testCase.authorization)
			}
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			assert.Equal(t, testCase.wantStatus, recorder.Code, recorder.Body.String())
			if testCase.wantStatus == http.StatusOK {
				assert.Equal(t, "data", recorder.Body.String())
			}
		})
	}
}

func TestGetOpenAIVideoRouteHandsNativeXAITaskToPluginQuery(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Task{}))
	require.NoError(t, model.DB.Create(&model.User{Id: 92, Username: "xai-fetch-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: 92, Key: "xaifetch", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)
	for taskID, requestPath := range map[string]string{"task_xai_native": "/v1/videos/generations", "task_xai_pinned": "/xai/v1/videos/generations", "task_xai_openai": "/v1/videos"} {
		task := &model.Task{
			CreatedAt:  1710000000,
			UpdatedAt:  1710000060,
			TaskID:     taskID,
			Platform:   constant.TaskPlatform("xai"),
			UserId:     92,
			Group:      "default",
			Status:     model.TaskStatusSuccess,
			Progress:   "100%",
			Properties: model.Properties{OriginModelName: "grok-imagine-video"},
			PrivateData: model.TaskPrivateData{
				UpstreamTaskID: "xai-private-1",
				Execution: &model.TaskExecutionSnapshot{
					RequestPath: requestPath,
					TaskPlugin:  &model.TaskPluginSnapshot{Key: "xai"},
				},
			},
		}
		task.SetData(map[string]any{
			"request_id": "xai-private-1",
			"status":     "done",
			"model":      "grok-imagine-video",
			"video":      map[string]any{"url": "https://cdn.example/xai.mp4", "duration": 8},
		})
		require.NoError(t, model.DB.Create(task).Error)
	}

	engine := gin.New()
	SetVideoRouter(engine)
	SetTaskPluginProtocolRouter(engine)
	source, err := plugins.Source("xai")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	_, err = registry.RegisterFactory(source, jsplugin.Options{Key: "xai"})
	require.NoError(t, err)
	require.NoError(t, registry.SetGenerationPreparer(newPluginGenerationBuilder(engine.Routes(), nil, productionPluginRouteHandlers).prepare))
	require.Empty(t, registry.RoutingErrors())
	previousRegistry := defaultPluginDispatcher.registry
	defaultPluginDispatcher.registry = registry
	t.Cleanup(func() { defaultPluginDispatcher.registry = previousRegistry })

	for _, testCase := range []struct {
		taskID     string
		wantStatus string
		wantObject any
	}{
		// Submitted on the xAI route: xAI's own query response.
		{taskID: "task_xai_native", wantStatus: "done"},
		// The same under /xai.
		{taskID: "task_xai_pinned", wantStatus: "done"},
		// Submitted through POST /v1/videos: the OpenAI video object.
		{taskID: "task_xai_openai", wantStatus: "completed", wantObject: "video"},
	} {
		t.Run(testCase.taskID, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/v1/videos/"+testCase.taskID, nil)
			request.Header.Set("Authorization", "Bearer sk-xaifetch")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			var response map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, testCase.wantStatus, response["status"])
			assert.Equal(t, testCase.wantObject, response["object"])
			assert.NotContains(t, recorder.Body.String(), "xai-private-1")
		})
	}
}
