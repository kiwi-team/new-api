package plugins_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	builtinplugins "github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/relay/channel/task/ali"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAlibabaHappyWan(t *testing.T) {
	plugin := newAlibabaPlugin(t)
	const base = "https://workspace.cn-beijing.maas.aliyuncs.com"
	for _, price := range []struct {
		model         string
		resolution    string
		input, output float64
	}{
		{"happywan", "480P", 0.3, 0.3},
		{"happywan", "720P", 0.6, 0.6},
		{"happywan", "1080P", 1.2, 1.2},
		{"happywan-prime", "480P", 0.27, 0.45},
		{"happywan-prime", "720P", 0.54, 0.9},
		{"happywan-prime", "1080P", 1.08, 1.8},
	} {
		t.Run(price.model+"/"+price.resolution, func(t *testing.T) {
			expression, ok := billing_setting.GetBuiltinBillingExpr(price.model)
			require.True(t, ok)
			require.NoError(t, billing_setting.SmokeTestModelExpr(price.model, expression))
			schema, _ := plugin.Meta.UsageForModel(price.model)
			assert.True(t, billing_setting.TaskExprCompatible(expression, schema))
			for _, input := range []float64{0, 7.5, 45} {
				facts := map[string]any{"resolution": price.resolution, "seconds": input + 5.0, "input_seconds": input, "output_seconds": 5.0}
				cost, trace, err := billingexpr.RunExprWithRequest(expression, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: facts})
				require.NoError(t, err)
				assert.InDelta(t, (input*price.input+5*price.output)/6.8, cost, 1e-12)
				assert.Equal(t, price.resolution, trace.MatchedTier)
			}
		})
	}
	for _, scene := range []struct {
		name    string
		refs    []map[string]any
		seconds float64
	}{
		{"text", nil, 5},
		{"first", []map[string]any{{"type": "image", "role": "first_frame", "url": "https://cdn.example/first.jpg"}}, 5},
		{"last", []map[string]any{{"type": "image", "role": "last_frame", "url": "https://cdn.example/last.jpg"}}, 5},
		{"first and last", []map[string]any{{"type": "image", "role": "first_frame", "url": "https://cdn.example/first.jpg"}, {"type": "image", "role": "last_frame", "url": "https://cdn.example/last.jpg"}}, 5},
		{"references", []map[string]any{{"type": "image", "role": "reference_image", "url": "https://cdn.example/image.jpg"}, {"type": "video", "role": "reference_video", "url": "https://cdn.example/video.mp4"}, {"type": "audio", "role": "reference_audio", "url": "https://cdn.example/audio.mp3"}}, 50},
		{"extend", []map[string]any{{"type": "video", "role": "reference_video", "url": "https://help-static-aliyun-doc.aliyuncs.com/file-manage-files/zh-CN/20260402/ldnfdf/wan2.7-videoedit-style-change.mp4"}}, 50},
	} {
		t.Run(scene.name, func(t *testing.T) {
			request := map[string]any{"model": "happywan", "prompt": "a cat", "seconds": "5", "resolution": "720P", "aspect_ratio": "16:9", "generate_audio": false, "metadata": map[string]any{"parameters": map[string]any{"return_last_frame": true}}}
			if len(scene.refs) > 0 {
				request["references"] = scene.refs
			}
			if scene.name == "extend" {
				request["prompt"] = "延续视频1的情节，面包师将面包送入烤炉，镜头跟随他的动作。"
				request["aspect_ratio"] = "adaptive"
				request["generate_audio"] = true
				request["metadata"] = map[string]any{"parameters": map[string]any{"reference_task_type": "extend"}}
			}
			encoded, err := common.Marshal(request)
			require.NoError(t, err)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", bytes.NewReader(encoded))
			c.Request.Header.Set("Content-Type", "application/json")
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAli, ChannelBaseUrl: base}, TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
			native := &ali.TaskAdaptor{}
			native.Init(info)
			require.Nil(t, native.ValidateRequestAndSetAction(c, info))
			reader, err := native.BuildRequestBody(c, info)
			require.NoError(t, err)
			nativeBody, err := io.ReadAll(reader)
			require.NoError(t, err)
			decoded, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{"model": "happywan", "body": map[string]any{"kind": "json", "value": request}})
			require.NoError(t, err)
			ctx := map[string]any{"model": "happywan", "baseUrl": base, "apiKey": "k", "requestBody": alibabaObject(t, decoded)["requestBody"], "usagePurpose": "facts"}
			value, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", ctx)
			require.NoError(t, err)
			pluginBody, err := common.Marshal(alibabaObject(t, value)["body"])
			require.NoError(t, err)
			assert.JSONEq(t, string(nativeBody), string(pluginBody))
			if scene.name == "extend" {
				want, err := common.Marshal(map[string]any{
					"model":      "happywan",
					"input":      map[string]any{"prompt": request["prompt"], "media": []map[string]any{{"type": "reference_video", "url": scene.refs[0]["url"]}}},
					"parameters": map[string]any{"reference_task_type": "extend", "resolution": "720P", "ratio": "adaptive", "duration": 5, "audio": true},
				})
				require.NoError(t, err)
				assert.JSONEq(t, string(want), string(nativeBody))
				url, err := native.BuildRequestURL(info)
				require.NoError(t, err)
				assert.Equal(t, base+"/api/v1/services/aigc/video-generation/video-synthesis", url)
				assert.Equal(t, url, alibabaObject(t, value)["url"])
				upstreamRequest := httptest.NewRequest(http.MethodPost, url, nil)
				require.NoError(t, native.BuildRequestHeader(c, upstreamRequest, info))
				assert.Equal(t, "enable", upstreamRequest.Header.Get("X-DashScope-Async"))
				assert.Equal(t, "enable", alibabaObject(t, value)["headers"].(map[string]any)["X-DashScope-Async"])
			}
			facts, err := native.ExtractUsageFactsValidated(c, info)
			require.NoError(t, err)
			value, err = plugin.Engine.Call(t.Context(), "extractUsage", ctx)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"seconds": scene.seconds, "input_seconds": scene.seconds - 5, "output_seconds": float64(5), "resolution": "720P"}, facts)
			assert.Equal(t, facts, alibabaObject(t, value))
			assert.Equal(t, scene.seconds, native.EstimateBilling(c, info)["seconds"])
		})
	}
	for _, model := range []string{"happywan", "happywan-prime", "happywan-prime-us"} {
		t.Run(model, func(t *testing.T) {
			request := map[string]any{"model": model, "prompt": "a cat", "resolution": "720P", "audio": false, "return_last_frame": true}
			decoded, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{"model": model, "body": map[string]any{"kind": "json", "value": request}})
			require.NoError(t, err)
			ctx := map[string]any{"model": model, "upstreamModel": model, "baseUrl": base, "apiKey": "k", "requestBody": alibabaObject(t, decoded)["requestBody"], "usagePurpose": "facts"}
			value, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", ctx)
			require.NoError(t, err)
			descriptor := alibabaObject(t, value)
			assert.Equal(t, base+"/api/v1/services/aigc/video-generation/video-synthesis", descriptor["url"])
			assert.Equal(t, map[string]any{"duration": float64(-1), "resolution": "720P", "ratio": "adaptive", "reference_task_type": "auto", "audio": false, "return_last_frame": true}, descriptor["body"].(map[string]any)["parameters"])
			value, err = plugin.Engine.Call(t.Context(), "extractUsage", ctx)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"seconds": float64(45), "input_seconds": float64(0), "output_seconds": float64(45), "resolution": "720P"}, alibabaObject(t, value))
			ctx["requestBody"] = map[string]any{"model": model, "seconds": 45, "media": []any{map[string]any{"type": "reference_video", "url": "https://cdn.example/input.mp4"}}}
			value, err = plugin.Engine.Call(t.Context(), "extractUsage", ctx)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"seconds": float64(90), "input_seconds": float64(45), "output_seconds": float64(45), "resolution": "1080P"}, alibabaObject(t, value))
			value, err = plugin.Engine.Call(t.Context(), "extractUsageOnComplete", ctx, map[string]any{}, map[string]any{"usage": map[string]any{"duration": 12.5, "input_video_duration": 7.5, "output_video_duration": 5, "SR": 720}})
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"seconds": 12.5, "input_seconds": 7.5, "output_seconds": float64(5), "resolution": "720P"}, alibabaObject(t, value))
			ctx["taskId"] = "task_upstream"
			value, err = plugin.Engine.Call(t.Context(), "buildQueryRequest", ctx)
			require.NoError(t, err)
			assert.Equal(t, base+"/api/v1/tasks/task_upstream", alibabaObject(t, value)["url"])
			ctx["baseUrl"] = "https://dashscope.aliyuncs.com"
			_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", ctx)
			require.ErrorContains(t, err, "Beijing workspace endpoint")
			ctx["requestBody"] = map[string]any{"model": model, "prompt": "a cat", "metadata": map[string]any{"parameters": map[string]any{"duration": 46}}}
			_, err = plugin.Engine.Call(t.Context(), "extractUsage", ctx)
			require.ErrorContains(t, err, "between 2 and 45")
		})
	}
	t.Run("native fractional completion usage", func(t *testing.T) {
		native := &ali.TaskAdaptor{}
		result, err := native.ParseTaskResult([]byte(`{"output":{"task_status":"SUCCEEDED","video_url":"https://cdn.example/out.mp4"},"usage":{"duration":12.5,"SR":720}}`))
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"seconds": 12.5, "resolution": "720P"}, result.UsageFacts)
		assert.Equal(t, 12.5, result.ActualSeconds)
		result, err = native.ParseTaskResult([]byte(`{"output":{"task_status":"SUCCEEDED"},"usage":{"duration":91,"SR":720}}`))
		require.NoError(t, err)
		assert.NotContains(t, result.UsageFacts, "seconds")
	})
	for _, tc := range []struct {
		name  string
		usage map[string]any
		want  map[string]any
	}{
		{"reference video", map[string]any{"duration": 12.5, "input_video_duration": 7.5, "output_video_duration": 5}, map[string]any{"seconds": 12.5, "input_seconds": 7.5, "output_seconds": float64(5)}},
		{"no input video", map[string]any{"duration": 5, "input_video_duration": 0, "output_video_duration": 5}, map[string]any{"seconds": float64(5), "input_seconds": float64(0), "output_seconds": float64(5)}},
		{"missing total", map[string]any{"input_video_duration": 2.5, "output_video_duration": 4.5}, map[string]any{"seconds": float64(7), "input_seconds": 2.5, "output_seconds": 4.5}},
		{"missing input", map[string]any{"duration": 5, "output_video_duration": 5}, map[string]any{"seconds": float64(5)}},
		{"null input", map[string]any{"duration": 5, "input_video_duration": nil, "output_video_duration": 5}, map[string]any{"seconds": float64(5)}},
		{"negative input", map[string]any{"duration": 5, "input_video_duration": -1, "output_video_duration": 6}, map[string]any{"seconds": float64(5)}},
		{"oversized input", map[string]any{"duration": 90, "input_video_duration": 46, "output_video_duration": 44}, map[string]any{"seconds": float64(90)}},
		{"invalid type", map[string]any{"duration": 5, "input_video_duration": "0", "output_video_duration": 5}, map[string]any{"seconds": float64(5)}},
		{"inconsistent total", map[string]any{"duration": 10, "input_video_duration": 0, "output_video_duration": 5}, map[string]any{"seconds": float64(10)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"output": map[string]any{"task_status": "SUCCEEDED"}, "usage": tc.usage}
			encoded, err := common.Marshal(body)
			require.NoError(t, err)
			result, err := (&ali.TaskAdaptor{}).ParseTaskResult(encoded)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.UsageFacts)
			value, err := plugin.Engine.Call(t.Context(), "extractUsageOnComplete", map[string]any{"model": "happywan-prime"}, map[string]any{}, body)
			require.NoError(t, err)
			assert.Equal(t, tc.want, alibabaObject(t, value))
			expression, ok := billing_setting.GetBuiltinBillingExpr("happywan-prime")
			require.True(t, ok)
			snapshot := &billingexpr.BillingSnapshot{
				ExprString: expression, ExprHash: billingexpr.ExprHashString(expression),
				TaskUsageBilling: true, GroupRatio: 1, QuotaPerUnit: 500000,
				UsageFacts: map[string]any{"input_seconds": float64(45), "output_seconds": float64(45), "seconds": float64(90), "resolution": "720P"},
			}
			settled, facts, err := service.EvaluateTaskCompletionUsage(snapshot, result.UsageFacts)
			require.NoError(t, err)
			input, inputMeasured := tc.want["input_seconds"].(float64)
			output, outputMeasured := tc.want["output_seconds"].(float64)
			if !inputMeasured || !outputMeasured {
				input, output = 45, 45
			}
			assert.Equal(t, input, facts["input_seconds"])
			assert.Equal(t, output, facts["output_seconds"])
			assert.Equal(t, common.QuotaRound((input*0.54+output*0.9)/6.8*500000), settled.ActualQuotaAfterGroup)
		})
	}
	for _, invalid := range []struct {
		name string
		base string
		body string
	}{
		{"region", "https://dashscope.aliyuncs.com", `{"model":"happywan","prompt":"cat","seconds":"5"}`},
		{"duration", base, `{"model":"happywan","prompt":"cat","metadata":{"parameters":{"duration":46}}}`},
		{"mixed scenes", base, `{"model":"happywan","prompt":"cat","references":[{"type":"image","role":"first_frame","url":"https://cdn.example/first.jpg"},{"type":"video","role":"reference_video","url":"https://cdn.example/video.mp4"}]}`},
		{"wrong media type", base, `{"model":"happywan","prompt":"cat","references":[{"type":"video","role":"first_frame","url":"https://cdn.example/first.jpg"}]}`},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", bytes.NewBufferString(invalid.body))
			c.Request.Header.Set("Content-Type", "application/json")
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAli, ChannelBaseUrl: invalid.base}, TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
			native := &ali.TaskAdaptor{}
			native.Init(info)
			taskErr := native.ValidateRequestAndSetAction(c, info)
			require.NotNil(t, taskErr)
			assert.Equal(t, http.StatusBadRequest, taskErr.StatusCode)
			var request map[string]any
			require.NoError(t, common.UnmarshalJsonStr(invalid.body, &request))
			_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{"model": "happywan", "baseUrl": invalid.base, "requestBody": request})
			require.Error(t, err)
		})
	}
}

func TestAlibabaWan3(t *testing.T) {
	source, err := builtinplugins.Source("alibaba")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	plugin, err := registry.RegisterFactory(source, jsplugin.Options{Key: "alibaba"})
	require.NoError(t, err)

	roundTrip := func(t *testing.T, value any) map[string]any {
		encoded, marshalErr := common.Marshal(value)
		require.NoError(t, marshalErr)
		var decoded map[string]any
		require.NoError(t, common.Unmarshal(encoded, &decoded))
		return decoded
	}
	submitCtx := func(model, upstream string, body map[string]any) map[string]any {
		return map[string]any{"model": model, "upstreamModel": upstream, "baseUrl": "https://dashscope.aliyuncs.com", "apiKey": "k", "requestBody": body}
	}
	usageCtx := func(purpose string, body map[string]any) map[string]any {
		return map[string]any{"model": "wan3.0-video", "upstreamModel": "wan3.0-video", "usagePurpose": purpose, "requestBody": body}
	}
	decodeResponses := func(model string, body map[string]any) (map[string]any, error) {
		value, callErr := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_responses", "decodeRequest"}, map[string]any{"model": model, "body": map[string]any{"kind": "json", "value": body}, "stream": false})
		if callErr != nil {
			return nil, callErr
		}
		return roundTrip(t, value), nil
	}

	t.Run("duration -1 becomes the auto_duration marker in every decoder", func(t *testing.T) {
		resolved, callErr := decodeResponses("wan3.0-video", map[string]any{"model": "wan3.0-video", "input": "a cat", "duration": -1})
		require.NoError(t, callErr)
		requestBody := resolved["requestBody"].(map[string]any)
		assert.Equal(t, true, requestBody["auto_duration"])
		assert.NotContains(t, requestBody, "duration")

		value, callErr := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{"model": "wan3.0-video", "body": map[string]any{"kind": "json", "value": map[string]any{"model": "wan3.0-video", "prompt": "a cat", "seconds": -1}}})
		require.NoError(t, callErr)
		requestBody = roundTrip(t, value)["requestBody"].(map[string]any)
		assert.Equal(t, true, requestBody["auto_duration"])
		assert.NotContains(t, requestBody, "seconds")
		assert.NotContains(t, requestBody, "duration")

		value, callErr = plugin.Engine.CallPath(t.Context(), "native", []string{"createVideoTask"}, map[string]any{"body": map[string]any{"kind": "json", "value": map[string]any{
			"model": "wan3.0-video", "input": map[string]any{"prompt": "a cat"}, "parameters": map[string]any{"duration": -1, "ratio": "16:9"},
		}}})
		require.NoError(t, callErr)
		requestBody = roundTrip(t, value)["requestBody"].(map[string]any)
		assert.Equal(t, true, requestBody["auto_duration"])
		assert.NotContains(t, requestBody, "duration")
		parameters := requestBody["metadata"].(map[string]any)["parameters"].(map[string]any)
		assert.Equal(t, "16:9", parameters["ratio"])
		assert.NotContains(t, parameters, "duration")
	})

	t.Run("auto_duration submits -1 upstream and bills 30 seconds up front", func(t *testing.T) {
		body := map[string]any{"model": "wan3.0-video", "prompt": "a cat", "auto_duration": true}
		value, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", body))
		require.NoError(t, callErr)
		parameters := roundTrip(t, value)["body"].(map[string]any)["parameters"].(map[string]any)
		assert.Equal(t, float64(-1), parameters["duration"])

		value, callErr = plugin.Engine.Call(t.Context(), "extractUsage", usageCtx("facts", body))
		require.NoError(t, callErr)
		assert.Equal(t, map[string]any{"seconds": float64(30), "resolution": "1080P"}, roundTrip(t, value))

		value, callErr = plugin.Engine.Call(t.Context(), "extractUsage", usageCtx("billing_ratios", body))
		require.NoError(t, callErr)
		assert.Equal(t, float64(30), roundTrip(t, value)["seconds"])

		_, callErr = plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan2.7-t2v", "wan2.7-t2v", map[string]any{"model": "wan2.7-t2v", "prompt": "a cat", "auto_duration": true}))
		require.ErrorContains(t, callErr, "only supported by wan3.0")
	})

	// /v1/video/generations has no plugin decoder, so -1 reaches the plugin as
	// a vendor parameter in metadata.
	t.Run("metadata parameters keep -1 on /v1/video/generations", func(t *testing.T) {
		body, facts, _ := submitAlibabaRequest(t, plugin, "wan3.0-video", map[string]any{
			"model": "wan3.0-video", "prompt": "a cat", "metadata": map[string]any{"parameters": map[string]any{"duration": -1}},
		})
		assert.Equal(t, float64(-1), body["parameters"].(map[string]any)["duration"])
		assert.Equal(t, float64(30), facts["seconds"])
	})

	t.Run("channel-mapped alias resolves defaults from the upstream model", func(t *testing.T) {
		direct, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", map[string]any{"model": "wan3.0-video", "prompt": "a cat"}))
		require.NoError(t, callErr)
		alias, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("my-wan3", "wan3.0-video", map[string]any{"model": "my-wan3", "prompt": "a cat"}))
		require.NoError(t, callErr)
		assert.Equal(t, roundTrip(t, direct)["body"], roundTrip(t, alias)["body"])
		assert.Equal(t, "1080P", roundTrip(t, alias)["body"].(map[string]any)["parameters"].(map[string]any)["resolution"])
	})

	t.Run("size maps to a resolution tier and unknown sizes are rejected", func(t *testing.T) {
		value, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", map[string]any{"model": "wan3.0-video", "prompt": "a cat", "size": "1280*720"}))
		require.NoError(t, callErr)
		parameters := roundTrip(t, value)["body"].(map[string]any)["parameters"].(map[string]any)
		assert.Equal(t, "720P", parameters["resolution"])
		assert.NotContains(t, parameters, "size")
		assert.Equal(t, "16:9", parameters["ratio"])

		_, callErr = plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", map[string]any{"model": "wan3.0-video", "prompt": "a cat", "size": "1000*1000"}))
		require.ErrorContains(t, callErr, "invalid size")
		_, callErr = plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", map[string]any{"model": "wan3.0-video", "prompt": "a cat", "duration": 31}))
		require.ErrorContains(t, callErr, "between 2 and 30")
	})

	t.Run("image-only input stays rejected for t2v models and accepted for wan3.0", func(t *testing.T) {
		imageOnly := []any{map[string]any{"type": "input_image", "image_url": "https://cdn.example/first.png"}}
		_, callErr := decodeResponses("wan2.7-t2v", map[string]any{"model": "wan2.7-t2v", "input": imageOnly})
		require.ErrorContains(t, callErr, "input is required")

		resolved, callErr := decodeResponses("wan3.0-video", map[string]any{"model": "wan3.0-video", "input": imageOnly})
		require.NoError(t, callErr)
		assert.Equal(t, "image_to_video", resolved["action"])

		value, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", map[string]any{"model": "wan3.0-video", "prompt": "", "images": []any{"https://cdn.example/first.png"}}))
		require.NoError(t, callErr)
		input := roundTrip(t, value)["body"].(map[string]any)["input"].(map[string]any)
		assert.Equal(t, []any{map[string]any{"type": "first_frame", "url": "https://cdn.example/first.png"}}, input["media"])
		assert.NotContains(t, input, "img_url")
	})

	t.Run("completion facts read the wan3.0 usage block", func(t *testing.T) {
		value, callErr := plugin.Engine.Call(t.Context(), "extractUsageOnComplete", map[string]any{}, map[string]any{}, map[string]any{
			"output": map[string]any{"task_status": "SUCCEEDED", "video_url": "https://upstream.example/v.mp4"},
			"usage":  map[string]any{"video_count": 1, "duration": 7.5, "output_video_duration": 7.5, "SR": 720, "ratio": "16:9"},
		})
		require.NoError(t, callErr)
		assert.Equal(t, map[string]any{"seconds": 7.5, "resolution": "720P"}, roundTrip(t, value))

		value, callErr = plugin.Engine.Call(t.Context(), "extractUsageOnComplete", map[string]any{}, map[string]any{}, map[string]any{
			"output": map[string]any{"task_status": "SUCCEEDED", "duration": 5, "resolution": "1080p"},
		})
		require.NoError(t, callErr)
		assert.Equal(t, map[string]any{"seconds": float64(5), "resolution": "1080P"}, roundTrip(t, value))
	})
}
