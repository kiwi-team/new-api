package plugins_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel"
	taskplugin "github.com/QuantumNous/new-api/relay/channel/task/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMagi2VideoRequests(t *testing.T) {
	generation := jsplugin.DefaultRegistry.Generation()
	binding, found := generation.LookupEndpoint("POST", "/v1/videos", "magi-2")
	require.True(t, found)
	plugin := binding.Plugin
	require.Equal(t, "higgsfield", plugin.Meta.Key)
	expr, _, ok := billing_setting.ResolveTaskBillingExpr("higgsfield", "video-alias", "magi-2")
	require.True(t, ok)
	for _, tc := range []struct {
		name, input, path, upstream string
		wantQuota                   int
		legacy                      bool
	}{
		{"text", `{"prompt":"海面日出"}`, "text-to-video",
			`{"prompt":"海面日出","duration":5,"resolution":"1080p","aspect_ratio":"16:9","generate_audio":true}`, 200000, false},
		{"first frame", `{"input_reference":"https://cdn.example/start","seconds":"4","size":"1080x1920","metadata":{"seed":0},"generate_audio":false}`, "image-to-video",
			`{"image_url":"https://cdn.example/start","duration":4,"resolution":"1080p","aspect_ratio":"9:16","seed":0,"generate_audio":false}`, 160000, false},
		{"first frame via image", `{"prompt":"涂鸦少年唱英文 rap","image":"https://cdn.example/rap.png","seconds":"8","size":"1920x1080"}`, "image-to-video",
			`{"prompt":"涂鸦少年唱英文 rap","image_url":"https://cdn.example/rap.png","duration":8,"resolution":"1080p","aspect_ratio":"16:9","generate_audio":true}`, 320000, false},
		{"explicit frame roles", `{"prompt":"Flower opens","seconds":"5","size":"1920x1080","references":[{"type":"image","role":"first_frame","url":"https://cdn.example/start"},{"type":"image","role":"last_frame","url":"https://cdn.example/end"}],"metadata":{"seed":42}}`, "image-to-video",
			`{"image_url":"https://cdn.example/start","end_image_url":"https://cdn.example/end","prompt":"Flower opens","duration":5,"resolution":"1080p","aspect_ratio":"16:9","generate_audio":true,"seed":42}`, 200000, false},
		{"first and last", `{"images":["https://cdn.example/start","https://cdn.example/end"],"metadata":{"duration":30}}`, "image-to-video",
			`{"image_url":"https://cdn.example/start","end_image_url":"https://cdn.example/end","duration":30,"resolution":"1080p","aspect_ratio":"16:9","generate_audio":true}`, 1200000, false},
		{"single reference", `{"references":[{"role":"reference_image","url":"https://cdn.example/ref"}]}`, "reference-to-video",
			`{"image_urls":["https://cdn.example/ref"],"duration":5,"resolution":"1080p","aspect_ratio":"16:9","generate_audio":true}`, 200000, false},
		{"mixed references", `{"seconds":"10","references":[{"type":"image","url":"https://cdn.example/a"},{"type":"video","url":"https://cdn.example/v"},{"type":"image","url":"https://cdn.example/b"},{"role":"reference_audio","url":"https://cdn.example/music"}]}`, "reference-to-video",
			`{"image_urls":["https://cdn.example/a","https://cdn.example/b"],"video_urls":["https://cdn.example/v"],"audio_urls":["https://cdn.example/music"],"duration":10,"resolution":"1080p","aspect_ratio":"16:9","generate_audio":true}`, 400000, false},
		{"legacy video generations", `{"model":"video-alias","prompt":"Pan left","duration":12,"references":[{"type":"image","role":"reference_image","url":"https://cdn.example/a"}],"metadata":{"seed":0}}`, "reference-to-video",
			`{"prompt":"Pan left","image_urls":["https://cdn.example/a"],"duration":12,"resolution":"1080p","aspect_ratio":"16:9","generate_audio":true,"seed":0}`, 480000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input map[string]any
			require.NoError(t, common.UnmarshalJsonStr(tc.input, &input))
			input["model"] = "video-alias"
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			if tc.legacy {
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/video/generations", strings.NewReader(tc.input))
				c.Request.Header.Set("Content-Type", "application/json")
			} else {
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
				c.Set(jsplugin.ContextKeyPinnedEndpoint, jsplugin.PinnedEndpoint{Plugin: plugin, Model: "video-alias", Protocol: binding.Protocol})
				c.Set(jsplugin.ContextKeyProtocolRequest, jsplugin.ProtocolRequestContext{
					Model: "video-alias", UpstreamModel: "magi-2", Protocol: binding.Protocol,
					RouteRequestContext: jsplugin.RouteRequestContext{Body: map[string]any{"kind": "json", "value": input}},
				})
			}
			info := &relaycommon.RelayInfo{OriginModelName: "video-alias", TaskRelayInfo: &relaycommon.TaskRelayInfo{PublicTaskID: "task_public"},
				ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeTaskPlugin, UpstreamModelName: "magi-2", ChannelBaseUrl: plugin.Meta.BaseURL, ApiKey: "id:secret"}}
			adaptor := taskplugin.New(plugin)
			adaptor.Init(info)
			require.Nil(t, adaptor.ValidateRequestAndSetAction(c, info))
			url, err := adaptor.BuildRequestURL(info)
			require.NoError(t, err)
			assert.Equal(t, "https://api.higgsfield.ai/sand/magi-2/"+tc.path, url)
			req := httptest.NewRequest(http.MethodPost, url, nil)
			require.NoError(t, adaptor.BuildRequestHeader(c, req, info))
			assert.Equal(t, "Key id:secret", req.Header.Get("Authorization"))
			assert.Equal(t, "task_public", req.Header.Get("Idempotency-Key"))
			reader, err := adaptor.BuildRequestBody(c, info)
			require.NoError(t, err)
			body, err := io.ReadAll(reader)
			require.NoError(t, err)
			assert.JSONEq(t, tc.upstream, string(body))
			facts, err := adaptor.ExtractUsageFactsValidated(c, info)
			require.NoError(t, err)
			quota, err := billingexpr.ComputeTieredQuotaWithRequest(&billingexpr.BillingSnapshot{
				ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), ExprVersion: 1,
				TaskUsageBilling: true, QuotaPerUnit: 500000, GroupRatio: 1,
			}, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: facts})
			require.NoError(t, err)
			assert.Equal(t, tc.wantQuota, quota.ActualQuotaAfterGroup)
		})
	}
}

func TestMagi2VideoValidation(t *testing.T) {
	plugin, ok := jsplugin.DefaultRegistry.Generation().Get("higgsfield")
	require.True(t, ok)
	decode := func(body any) (any, error) {
		return plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{"model": "magi-2", "body": body})
	}
	for _, tc := range []struct{ input, message string }{
		{`{}`, "prompt is required"},
		{`{"prompt":"p","seconds":0}`, "seconds"},
		{`{"prompt":"p","metadata":{"duration":31}}`, "duration"},
		{`{"prompt":"p","seconds":"4","duration":30}`, "must match"},
		{`{"prompt":"p","duration":4.5}`, "duration"},
		{`{"prompt":"p","size":"1280x720"}`, "1080p"},
		{`{"prompt":"p","aspect_ratio":"2:3"}`, "aspect_ratio"},
		{`{"prompt":"p","resolution":"720p"}`, "1080p"},
		{`{"prompt":"p","metadata":{"seed":4294967296}}`, "integer between"},
		{`{"input_reference":"https://cdn.example/start","seed":0}`, "metadata.seed"},
		{`{"input_reference":"https://cdn.example/start","end_image_url":"https://cdn.example/end"}`, "metadata.end_image_url"},
		{`{"image":"data:image/png;base64,AA=="}`, "HTTPS"},
		{`{"references":[{"role":"last_frame","url":"https://cdn.example/end"}]}`, "first frame"},
		{`{"input_reference":"https://cdn.example/frame","references":[{"type":"image","url":"https://cdn.example/ref"}]}`, "cannot be combined"},
		{`{"references":[{"type":"video","role":"first_frame","url":"https://cdn.example/v"}]}`, "reference type"},
	} {
		var input map[string]any
		require.NoError(t, common.UnmarshalJsonStr(tc.input, &input))
		_, err := decode(map[string]any{"kind": "json", "value": input})
		require.ErrorContains(t, err, tc.message, tc.input)
	}
	for _, tc := range []struct {
		kind string
		max  int
	}{{"image", 10}, {"video", 5}, {"audio", 5}} {
		refs := make([]any, tc.max+1)
		for i := range refs {
			refs[i] = map[string]any{"type": tc.kind, "url": "https://cdn.example/ref"}
		}
		_, err := decode(map[string]any{"kind": "json", "value": map[string]any{"references": refs[:tc.max]}})
		require.NoError(t, err)
		_, err = decode(map[string]any{"kind": "json", "value": map[string]any{"references": refs}})
		require.ErrorContains(t, err, "Too many reference_"+tc.kind)
	}
	value, err := decode(map[string]any{"kind": "multipart", "fields": map[string][]string{
		"seconds": {"8"}, "generate_audio": {"false"}, "metadata": {`{"seed":0}`},
		"references": {`[{"role":"first_frame","url":"https://cdn.example/a"},{"role":"last_frame","url":"https://cdn.example/b"}]`},
	}})
	require.NoError(t, err)
	body := decodePluginValue(t, value)["requestBody"].(map[string]any)
	assert.Equal(t, map[string]any{"image_url": "https://cdn.example/a", "end_image_url": "https://cdn.example/b", "duration": 8.0,
		"generate_audio": false, "seed": 0.0, "resolution": "1080p", "aspect_ratio": "16:9"}, body)
	_, err = decode(map[string]any{"kind": "multipart", "files": []any{map[string]any{"field": "input_reference"}}})
	require.ErrorContains(t, err, "HTTPS")
}

func TestMagi2TaskLifecycle(t *testing.T) {
	plugin, ok := jsplugin.DefaultRegistry.Generation().Get("higgsfield")
	require.True(t, ok)
	adaptor := taskplugin.New(plugin)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: plugin.Meta.BaseURL, ApiKey: "id:secret"}, TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
	adaptor.Init(info)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	submitted, taskErr := adaptor.ParseResponse(c, &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(`{"request_id":"req-1","status":"queued","status_url":"https://other.example/status"}`))}, info)
	require.Nil(t, taskErr)
	query, err := plugin.Engine.Call(t.Context(), "buildQueryRequest", map[string]any{
		"baseUrl": plugin.Meta.BaseURL, "apiKey": "id:secret", "taskId": submitted.UpstreamTaskID,
	})
	require.NoError(t, err)
	q := decodePluginValue(t, query)
	assert.Equal(t, "GET", q["method"])
	assert.Equal(t, "https://api.higgsfield.ai/requests/req-1/status", q["url"])
	assert.Equal(t, "Key id:secret", q["headers"].(map[string]any)["Authorization"])

	task := &model.Task{TaskID: "task_public", Properties: model.Properties{OriginModelName: "magi-2"}}
	task.PrivateData.UpstreamTaskID = submitted.UpstreamTaskID
	response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
	for _, tc := range []struct{ input, status, reason string }{
		{`{"status":"queued"}`, "QUEUED", ""},
		{`{"status":"in_progress"}`, "IN_PROGRESS", ""},
		{`{"status":"failed","error":"render failed"}`, "FAILURE", "render failed"},
		{`{"status":"canceled"}`, "FAILURE", "canceled"},
		{`{"status":"nsfw"}`, "FAILURE", "nsfw"},
		{`{"status":"future"}`, "UNKNOWN", ""},
		{`{"status":"completed"}`, "UNKNOWN", "no video URL"},
	} {
		result, err := adaptor.ParseTaskResult(task, response, []byte(tc.input))
		require.NoError(t, err)
		assert.Equal(t, tc.status, result.Status)
		assert.Contains(t, result.Reason, tc.reason)
	}
	task.Data = []byte(`{"request_id":"req-1","status":"completed","video":{"url":"https://cdn.example/output.mp4"},"duration":1}`)
	result, err := adaptor.ParseTaskResult(task, response, task.Data)
	require.NoError(t, err)
	require.Equal(t, "SUCCESS", result.Status)
	assert.Equal(t, "https://cdn.example/output.mp4", result.Url)
	assert.Empty(t, result.UsageFacts, "the requested duration determines the charge")
	task.Status = model.TaskStatusSuccess
	rendered, err := adaptor.ConvertToOpenAIVideo(task)
	require.NoError(t, err)
	var video map[string]any
	require.NoError(t, common.Unmarshal(rendered, &video))
	assert.Equal(t, "completed", video["status"])
	assert.Equal(t, task.TaskID, video["id"])
	assert.Equal(t, result.Url, video["url"])
	artifacts, err := adaptor.ListArtifacts(task)
	require.NoError(t, err)
	require.Len(t, artifacts, 1)
	for _, method := range []string{"GET", "HEAD"} {
		request, err := adaptor.BuildContentRequest(t.Context(), task, artifacts[0].Key, channel.TaskArtifactClientRequest{Method: method})
		require.NoError(t, err)
		assert.Equal(t, result.Url, request.URL)
		assert.Equal(t, method, request.Method)
		assert.True(t, request.Credentialless)
		assert.Empty(t, request.Headers)
	}
}

func TestMagi2Responses(t *testing.T) {
	testVideoResponsesProtocol(t, videoResponsesTestCase{
		pluginKey: "higgsfield", model: "magi-2", wantAction: "image_to_video", wantVendorName: "higgsfield",
		requestBody: map[string]any{"input": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "Pan left"}, map[string]any{"type": "input_image", "image_url": "https://cdn.example/first"},
		}}}},
		wantRequest: map[string]any{"prompt": "Pan left", "image_url": "https://cdn.example/first"}, wantUsageKeys: []string{"seconds"},
	})
}
