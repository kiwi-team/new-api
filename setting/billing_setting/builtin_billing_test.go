package billing_setting_test

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGPT6AstraBuiltinBilling(t *testing.T) {
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	saved := *settings
	savedRatios, savedPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	savedOptions := common.OptionMap
	t.Cleanup(func() {
		*settings, common.OptionMap = saved, savedOptions
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
	})
	common.OptionMap = map[string]string{"billing_setting.billing_mode": `{}`, "billing_setting.billing_expr": `{}`}
	require.NoError(t, config.GlobalConfig.LoadFromDB(common.OptionMap))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))
	assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("gpt-6-astra"))
	expression, ok := billing_setting.GetBillingExpr("gpt-6-astra")
	require.True(t, ok)

	for _, tc := range []struct {
		name                                       string
		input, output, cached, written, written12h int
		request                                    string
		quota                                      int
	}{
		{"standard", 1000, 100, 0, 0, 0, `{}`, 7500},
		{"client flex cannot discount standard pricing", 1000, 100, 0, 0, 0, `{"service_tier":"flex"}`, 7500},
		{"cache at context boundary", 272000, 1000, 200000, 20000, 0, `{}`, 510000},
		{"whole request above boundary", 272001, 1000, 200000, 20000, 0, `{}`, 1007510},
		// The prompt caching guide example: 4000 of the 7000 writes are 12h.
		{"12h cache writes", 12000, 0, 4000, 7000, 4000, `{}`, 75750},
		{"12h cache writes above boundary", 300000, 0, 200000, 20000, 10000, `{}`, 1375000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := &dto.Usage{
				PromptTokens: tc.input, CompletionTokens: tc.output,
				PromptTokensDetails: dto.InputTokenDetails{CachedTokens: tc.cached, CacheWriteTokens: tc.written,
					CacheWriteTokensDetails: &dto.CacheWriteTokenDetails{TTL30mTokens: tc.written - tc.written12h, TTL12hTokens: tc.written12h}},
			}
			params := service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars(expression))
			result, err := billingexpr.ComputeTieredQuotaWithRequest(&billingexpr.BillingSnapshot{
				ExprString: expression, GroupRatio: 1, QuotaPerUnit: 500000,
			}, params, billingexpr.RequestInput{Body: []byte(tc.request)})
			require.NoError(t, err)
			assert.Equal(t, tc.quota, result.ActualQuotaAfterGroup)
		})
	}

	t.Run("admin options expose defaults without persisting them", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		controller.GetOptions(ctx)
		var response struct {
			Success bool
			Data    []model.Option
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
		require.True(t, response.Success)
		found := map[string]string{}
		for _, option := range response.Data {
			if _, ok := common.OptionMap[option.Key]; ok {
				assert.NotContains(t, found, option.Key)
				var values map[string]string
				require.NoError(t, common.UnmarshalJsonStr(option.Value, &values))
				found[option.Key] = values["gpt-6-astra"]
				assert.Equal(t, `{}`, common.OptionMap[option.Key])
			}
		}
		assert.Equal(t, map[string]string{"billing_setting.billing_mode": "tiered_expr", "billing_setting.billing_expr": expression}, found)
	})

	for _, tc := range []struct {
		name, mode, expr, ratios, prices, wantMode string
	}{
		{"custom expression overrides legacy price", "tiered_expr", "p * 7", `{"gpt-6-astra":8}`, `{}`, "tiered_expr"},
		{"explicit ratio mode", "ratio", "", `{}`, `{}`, "ratio"},
		{"existing free token price", "", "", `{"gpt-6-astra":0}`, `{}`, "ratio"},
		{"existing per-call price", "", "", `{}`, `{"gpt-6-astra":0.1}`, "ratio"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*settings = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}}
			if tc.mode != "" {
				settings.BillingMode["gpt-6-astra"] = tc.mode
			}
			if tc.expr != "" {
				settings.BillingExpr["gpt-6-astra"] = tc.expr
			}
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(tc.ratios))
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(tc.prices))
			assert.Equal(t, tc.wantMode, billing_setting.GetBillingMode("gpt-6-astra"))
			actual, ok := billing_setting.GetBillingExpr("gpt-6-astra")
			assert.Equal(t, tc.expr, actual)
			assert.Equal(t, tc.expr != "", ok)
		})
	}
}

func TestSeeduplexBuiltinBillingAndAdministratorOverride(t *testing.T) {
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	saved := *settings
	savedRatios, savedPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		*settings = saved
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
	})
	*settings = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}}
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))
	expression, ok := billing_setting.GetBillingExpr("seeduplex-1.2.6.1")
	require.True(t, ok)
	assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("seeduplex-1.2.6.1"))
	result, err := billingexpr.ComputeTieredQuota(&billingexpr.BillingSnapshot{
		ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 500000,
	}, billingexpr.TokenParams{P: 100, AI: 200, CR: 700, C: 50, AO: 60, Len: 1000})
	require.NoError(t, err)
	assert.Equal(t, 3125, result.ActualQuotaAfterGroup, "CNY 0.0425 / 6.8 USD * 500000")

	settings.BillingMode["seeduplex-1.2.6.1"] = billing_setting.BillingModeTieredExpr
	settings.BillingExpr["seeduplex-1.2.6.1"] = `tier("custom", p * 1)`
	actual, ok := billing_setting.GetBillingExpr("seeduplex-1.2.6.1")
	require.True(t, ok)
	assert.Equal(t, settings.BillingExpr["seeduplex-1.2.6.1"], actual)
	*settings = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}}
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"seeduplex-1.2.6.1":0}`))
	assert.Equal(t, billing_setting.BillingModeRatio, billing_setting.GetBillingMode("seeduplex-1.2.6.1"), "preserve explicit free legacy prices")
}

func TestJevBuiltinBillingUsesInputTokensOnly(t *testing.T) {
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	saved := *settings
	savedRatios, savedPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		*settings = saved
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
	})
	*settings = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}}
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))

	expression, ok := billing_setting.GetBillingExpr("jev-1.13.0")
	require.True(t, ok)
	assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("jev-1.13.0"))
	openRouterExpression, ok := billing_setting.GetBillingExpr("~typesafe/jev-latest")
	require.True(t, ok)
	assert.Equal(t, expression, openRouterExpression)
	assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("~typesafe/jev-latest"))
	openRouterCanonicalExpression, ok := billing_setting.GetBillingExpr("typesafe/jev-1.13")
	require.True(t, ok)
	assert.Equal(t, expression, openRouterCanonicalExpression)
	assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("typesafe/jev-1.13"))
	usage := &dto.Usage{PromptTokens: 1_000_000, CompletionTokens: 500_000, TotalTokens: 1_500_000}
	result, err := billingexpr.ComputeTieredQuota(
		&billingexpr.BillingSnapshot{ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 500_000},
		service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars(expression)),
	)
	require.NoError(t, err)
	assert.Equal(t, 21_000, result.ActualQuotaAfterGroup)

	settings.BillingMode["jev-1.13.0"] = billing_setting.BillingModeTieredExpr
	settings.BillingExpr["jev-1.13.0"] = `tier("custom", p * 1)`
	actual, ok := billing_setting.GetBillingExpr("jev-1.13.0")
	require.True(t, ok)
	assert.Equal(t, settings.BillingExpr["jev-1.13.0"], actual)
}

func TestHyASRBuiltinBillingUsesReportedInputTokens(t *testing.T) {
	expression, ok := billing_setting.GetBuiltinBillingExpr("hy-asr-3.0-preview")
	require.True(t, ok)
	assert.Equal(t, `tier("standard", p * 1.481766859)`, expression)
	usage := &dto.Usage{
		PromptTokens: 1_000_000,
		TotalTokens:  1_000_000,
		PromptTokensDetails: dto.InputTokenDetails{
			AudioTokens: 1_000_000,
		},
	}
	result, err := billingexpr.ComputeTieredQuota(
		&billingexpr.BillingSnapshot{ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 500_000},
		service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars(expression)),
	)
	require.NoError(t, err)
	assert.Equal(t, 740_883, result.ActualQuotaAfterGroup)
}

func TestHyImageV35BuiltinBillingUsesReportedTokens(t *testing.T) {
	expression, ok := billing_setting.GetBuiltinBillingExpr("hy-image-v3.5-preview")
	require.True(t, ok)
	assert.Equal(t, `tier("standard", p * 1.481766859)`, expression)
	usage := &dto.Usage{PromptTokens: 20_000, TotalTokens: 20_000}
	result, err := billingexpr.ComputeTieredQuota(
		&billingexpr.BillingSnapshot{ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 500_000},
		service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars(expression)),
	)
	require.NoError(t, err)
	assert.Equal(t, 14_818, result.ActualQuotaAfterGroup)
}

func TestHappyOysterBuiltinBillingUsesProtocolUsage(t *testing.T) {
	expression, ok := billing_setting.GetBuiltinBillingExpr("happyoyster-1.0-adventure")
	require.True(t, ok)
	require.NoError(t, billing_setting.SmokeTestModelExpr("happyoyster-1.0-adventure", expression))

	for _, tc := range []struct {
		name  string
		usage map[string]any
		quota int
		tier  string
	}{
		{"international world", map[string]any{"price_scope": "international", "world_creations": 1, "experience_seconds": 0}, 3850, "international"},
		{"international travel", map[string]any{"price_scope": "international", "world_creations": 0, "experience_seconds": 60}, 924000, "international"},
		{"global world and travel", map[string]any{"price_scope": "global", "world_creations": 1, "experience_seconds": 60}, 851544, "global"},
		{"Beijing world", map[string]any{"price_scope": "global", "region": "cn-beijing", "world_creations": 1, "experience_seconds": 0}, 3534, "cn-beijing"},
		{"Beijing default travel", map[string]any{"price_scope": "global", "region": "cn-beijing", "world_creations": 0, "experience_seconds": 60}, 848010, "cn-beijing"},
		{"Beijing maximum travel", map[string]any{"price_scope": "global", "region": "cn-beijing", "world_creations": 0, "experience_seconds": 120}, 1696020, "cn-beijing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cost, trace, err := billingexpr.RunExprWithRequest(expression, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: tc.usage})
			require.NoError(t, err)
			quota, clamp := common.QuotaRoundChecked(cost * 500_000)
			assert.Nil(t, clamp)
			assert.Equal(t, tc.quota, quota)
			assert.Equal(t, tc.tier, trace.MatchedTier)
		})
	}
}

func TestHappyOysterAdventure15BuiltinBilling(t *testing.T) {
	const name = "happyoyster-1.5-adventure"
	expression, ok := billing_setting.GetBuiltinBillingExpr(name)
	require.True(t, ok)
	require.NoError(t, billing_setting.SmokeTestModelExpr(name, expression))
	for _, tc := range []struct {
		scope, region, resolution string
		worlds, seconds           int
		usd                       float64
	}{
		{"global", "cn-beijing", "720p", 1, 0, 0.007067},
		{"global", "cn-beijing", "480p", 0, 60, 1.69602},
		{"global", "cn-beijing", "720p", 0, 125, 5.3},
		{"global", "us-east-1", "720p", 0, 600, 25.44},
		{"international", "ap-southeast-1", "480p", 1, 0, 0.0077},
		{"international", "ap-southeast-1", "480p", 0, 60, 1.848},
		{"international", "ap-southeast-1", "720p", 0, 600, 27.72},
	} {
		cost, _, err := billingexpr.RunExprWithRequest(expression, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: map[string]any{
			"price_scope": tc.scope, "region": tc.region, "resolution": tc.resolution, "world_creations": tc.worlds, "experience_seconds": tc.seconds,
		}})
		require.NoError(t, err)
		assert.InDelta(t, tc.usd, cost, 1e-10, "%+v", tc)
	}
}

func TestHappyOysterDirectingBuiltinBilling(t *testing.T) {
	expression, ok := billing_setting.GetBuiltinBillingExpr("happyoyster-1.0-directing")
	require.True(t, ok)
	require.NoError(t, billing_setting.SmokeTestModelExpr("happyoyster-1.0-directing", expression))
	for _, tc := range []struct {
		scope, dimension string
		quantity         int
		usd              float64
	}{
		{"international", "world_creations_without_reference", 1, .3113},
		{"international", "world_creations_with_reference", 1, .0077},
		{"international", "instruction_injections", 1, .0154},
		{"international", "experience_480p_seconds", 180, 9.702},
		{"international", "experience_720p_seconds", 180, 15.444},
		{"global", "world_creations_without_reference", 1, .3113},
		{"global", "world_creations_with_reference", 1, .0077},
		{"global", "instruction_injections", 1, .0154},
		{"global", "experience_480p_seconds", 100, 5.39},
		{"global", "experience_720p_seconds", 100, 8.58},
	} {
		t.Run(tc.scope+tc.dimension, func(t *testing.T) {
			usage := map[string]any{"price_scope": tc.scope, "world_creations_without_reference": 0, "world_creations_with_reference": 0, "instruction_injections": 0, "experience_480p_seconds": 0, "experience_720p_seconds": 0}
			usage[tc.dimension] = tc.quantity
			cost, trace, err := billingexpr.RunExprWithRequest(expression, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: usage})
			require.NoError(t, err)
			assert.InDelta(t, tc.usd, cost, 1e-9)
			assert.Equal(t, "international", trace.MatchedTier)
			result, _, err := service.EvaluateTaskCompletionUsage(&billingexpr.BillingSnapshot{
				ExprString: expression, ExprHash: billingexpr.ExprHashString(expression),
				GroupRatio: 1, QuotaPerUnit: 500_000, TaskUsageBilling: true, UsageFacts: usage,
			}, map[string]any{tc.dimension: tc.quantity})
			require.NoError(t, err)
			assert.Nil(t, result.Clamp)
			assert.Equal(t, common.QuotaRound(tc.usd*500_000), result.ActualQuotaAfterGroup)
		})
	}
}

func TestImageModelBuiltinPricesAndOverrides(t *testing.T) {
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	saved := *settings
	savedRatios, savedPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		*settings = saved
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
	})
	for name, want := range map[string]int{
		"gpt-image-2": 4113, "gpt-image-2.5-sunburst": 4113, "gpt-image-2.5-flare": 4113,
		"MiniMax-H3-Image": 1066, "MiniMax-H3-Image-Highspeed": 1691,
	} {
		t.Run(name, func(t *testing.T) {
			*settings = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}}
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))
			expression, ok := billing_setting.GetBillingExpr(name)
			require.True(t, ok)
			usage := &dto.Usage{PromptTokens: 1000, CompletionTokens: 100, PromptTokensDetails: dto.InputTokenDetails{
				CachedTokens: 300, ImageTokens: 600, CachedTokensDetails: &dto.CachedTokenDetails{ImageTokens: common.GetPointer(200)},
			}}
			result, err := billingexpr.ComputeTieredQuota(&billingexpr.BillingSnapshot{ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 500000},
				service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars(expression)))
			require.NoError(t, err)
			assert.Equal(t, want, result.ActualQuotaAfterGroup)
			encoded, err := common.Marshal(map[string]float64{name: 0})
			require.NoError(t, err)
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(string(encoded)))
			assert.Equal(t, "ratio", billing_setting.GetBillingMode(name))
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encoded)))
			assert.Equal(t, "ratio", billing_setting.GetBillingMode(name))
			settings.BillingMode[name] = "tiered_expr"
			settings.BillingExpr[name] = `tier("custom", p * 7)`
			actual, ok := billing_setting.GetBillingExpr(name)
			require.True(t, ok)
			assert.Equal(t, settings.BillingExpr[name], actual)
		})
	}
}

// DeepSeek prices are peak/off-peak expressions in USD per 1M tokens; peak is
// twice off-peak. The same usage settles to the same quota from a Chat,
// Responses or Anthropic response, and the Search/Fetch routing names cost
// $0.75 per 1,000 requests with no token price. Which tier runs depends on the clock; both are pinned here.
func TestDeepSeekBuiltinBilling(t *testing.T) {
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	saved := *settings
	savedRatios, savedPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		*settings = saved
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
	})
	*settings = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}}
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))

	// 1000 cache-miss + 2000 cache-hit input tokens and 500 output tokens.
	chat := &dto.Usage{PromptTokens: 3000, CompletionTokens: 500, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 2000}}
	responses := &dto.Usage{}
	service.ApplyResponsesUsage(responses, &dto.Usage{InputTokens: 3000, OutputTokens: 500, InputTokensDetails: &dto.InputTokenDetails{CachedTokens: 2000}})
	anthropic := &dto.Usage{PromptTokens: 1000, CompletionTokens: 500, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 2000}, UsageSemantic: "anthropic"}
	quota := func(expression string, usage *dto.Usage) billingexpr.TieredResult {
		params := service.BuildTieredTokenParams(usage, usage.UsageSemantic == "anthropic", billingexpr.UsedVars(expression))
		result, err := billingexpr.ComputeTieredQuota(&billingexpr.BillingSnapshot{
			ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 500000,
		}, params)
		require.NoError(t, err)
		return result
	}
	for model, want := range map[string]map[string]int{
		// flash: 1000*0.15 + 2000*0.003 + 500*0.6 = $0.000456 off-peak.
		"deepseek-flash":               {"off_peak": 228, "peak": 456},
		"deepseek-v4-flash":            {"off_peak": 228, "peak": 456},
		"deepseek-v4-flash-vision-exp": {"off_peak": 228, "peak": 456},
		// pro: 1000*0.66 + 2000*0.022 + 500*1.98 = $0.001694 off-peak.
		"deepseek-v4-pro": {"off_peak": 847, "peak": 1694},
	} {
		t.Run(model, func(t *testing.T) {
			assert.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode(model))
			expression, ok := billing_setting.GetBillingExpr(model)
			require.True(t, ok)
			for name, usage := range map[string]*dto.Usage{"chat": chat, "responses": responses, "anthropic": anthropic} {
				result := quota(expression, usage)
				require.Contains(t, want, result.MatchedTier, name)
				assert.Equal(t, want[result.MatchedTier], result.ActualQuotaAfterGroup, name)
			}
		})
	}
	for _, model := range []string{"deepseek-search", "deepseek-fetch"} {
		expression, ok := billing_setting.GetBillingExpr(model)
		require.True(t, ok, model)
		result := quota(expression, &dto.Usage{})
		assert.Equal(t, billingexpr.BillingUnitRequest, result.BillingUnit, model)
		assert.Equal(t, 375, result.ActualQuotaAfterGroup, model)
	}
}
