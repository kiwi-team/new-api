package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

type TaskSubmitResult struct {
	UpstreamTaskID string
	TaskData       []byte
	ClientResponse any
	Platform       constant.TaskPlatform
	Quota          int
	Immediate      *relaycommon.TaskInfo
	PluginState    []byte
	//PerCallPrice   types.PriceData
}

// ResolveOriginTask 处理基于已有任务的提交（remix / continuation）：
// 查找原始任务、从中提取模型名称、将渠道锁定到原始任务的渠道
// （通过 info.LockedChannel，重试时复用同一渠道并轮换 key），
// 以及提取 OtherRatios（时长、分辨率）。
// 该函数在控制器的重试循环之前调用一次，其结果通过 info 字段和上下文持久化。
func ResolveOriginTask(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	if info.TaskRelayInfo == nil {
		info.TaskRelayInfo = &relaycommon.TaskRelayInfo{}
	}

	// 检测 remix action
	path := c.Request.URL.Path
	if strings.Contains(path, "/v1/videos/") && strings.HasSuffix(path, "/remix") {
		info.Action = constant.TaskActionRemix
	}

	// 提取 remix 任务的 video_id
	if info.Action == constant.TaskActionRemix {
		videoID := c.Param("video_id")
		if strings.TrimSpace(videoID) == "" {
			return service.TaskErrorWrapperLocal(fmt.Errorf("video_id is required"), "invalid_request", http.StatusBadRequest)
		}
		info.OriginTaskID = videoID
	}

	if info.OriginTaskID == "" {
		return nil
	}

	// 查找原始任务
	originTask, exist, err := model.GetByTaskId(info.UserId, info.OriginTaskID)
	if err != nil {
		return service.TaskErrorWrapper(err, "get_origin_task_failed", http.StatusInternalServerError, common.UpstreamAddresses(c)...)
	}
	if !exist {
		return service.TaskErrorWrapperLocal(errors.New("task_origin_not_exist"), "task_not_exist", http.StatusBadRequest)
	}

	// 从原始任务推导模型名称
	if info.OriginModelName == "" {
		if originTask.Properties.OriginModelName != "" {
			info.OriginModelName = originTask.Properties.OriginModelName
		} else if originTask.Properties.UpstreamModelName != "" {
			info.OriginModelName = originTask.Properties.UpstreamModelName
		} else {
			var taskData map[string]any
			_ = common.Unmarshal(originTask.Data, &taskData)
			if m, ok := taskData["model"].(string); ok && m != "" {
				info.OriginModelName = m
			}
		}
	}

	// 复用原始任务的平台：聚合上游（云雾 / PPInfra 等）无法只靠渠道类型判定，
	// 原始任务里已经存了判定结果。
	if originTask.Platform != "" {
		c.Set("platform", string(originTask.Platform))
	}

	// 锁定到原始任务的渠道（重试时复用同一渠道，轮换 key）
	ch, err := model.GetChannelById(originTask.ChannelId, true)
	if err != nil {
		return service.TaskErrorWrapperLocal(err, "channel_not_found", http.StatusBadRequest)
	}
	if ch.Status != common.ChannelStatusEnabled {
		return service.TaskErrorWrapperLocal(errors.New("the channel of the origin task is disabled"), "task_channel_disable", http.StatusBadRequest)
	}
	info.LockedChannel = ch

	if originTask.ChannelId != info.ChannelId {
		key, _, newAPIError := ch.GetNextEnabledKey()
		if newAPIError != nil {
			return service.TaskErrorWrapper(newAPIError, "channel_no_available_key", newAPIError.StatusCode, common.UpstreamAddresses(c)...)
		}
		common.SetContextKey(c, constant.ContextKeyChannelKey, key)
		common.SetContextKey(c, constant.ContextKeyChannelType, ch.Type)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, ch.GetBaseURL())
		common.SetContextKey(c, constant.ContextKeyChannelId, originTask.ChannelId)

		info.ChannelBaseUrl = ch.GetBaseURL()
		info.ChannelId = originTask.ChannelId
		info.ChannelType = ch.Type
		info.ApiKey = key
	}

	// 提取 remix 参数（时长、分辨率 → OtherRatios）
	if info.Action == constant.TaskActionRemix {
		if originTask.PrivateData.BillingContext != nil {
			// 新的 remix 逻辑：直接从原始任务的 BillingContext 中提取 OtherRatios（如果存在）
			for s, f := range originTask.PrivateData.BillingContext.OtherRatios {
				info.PriceData.AddOtherRatio(s, f)
			}
		} else {
			// 旧的 remix 逻辑：直接从 task data 解析 seconds 和 size（如果存在）
			var taskData map[string]any
			_ = common.Unmarshal(originTask.Data, &taskData)
			secondsStr, _ := taskData["seconds"].(string)
			seconds, _ := strconv.Atoi(secondsStr)
			if seconds <= 0 {
				seconds = 4
			}
			// 历史任务数据可能包含未经校验的时长，作为计费乘数前必须钳制
			if seconds > relaycommon.MaxTaskDurationSeconds {
				seconds = relaycommon.MaxTaskDurationSeconds
			}
			sizeStr, _ := taskData["size"].(string)
			info.PriceData.AddOtherRatio("seconds", float64(seconds))
			info.PriceData.AddOtherRatio("size", 1)
			if sizeStr == "1792x1024" || sizeStr == "1024x1792" {
				info.PriceData.AddOtherRatio("size", 1.666667)
			}
		}
	}

	return nil
}

// ApplyChannelPin copies plugin-declared origin-task facts from the prepare
// context onto RelayInfo and, when the resolved pin retries on the same
// channel, writes LockedChannel. ResolveOriginTask is unchanged.
func ApplyChannelPin(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	if info == nil {
		return nil
	}
	if info.TaskRelayInfo == nil {
		info.TaskRelayInfo = &relaycommon.TaskRelayInfo{}
	}
	if tasks, ok := common.GetContextKeyType[[]*model.Task](c, constant.ContextKeyOriginTasks); ok {
		refs := make([]relaycommon.OriginTaskRef, 0, len(tasks))
		for _, task := range tasks {
			if task == nil {
				continue
			}
			refs = append(refs, relaycommon.OriginTaskRef{
				TaskID:         task.TaskID,
				UpstreamTaskID: task.GetUpstreamTaskID(),
				Action:         task.Action,
				Status:         string(task.Status),
				Data:           append([]byte(nil), task.Data...),
			})
		}
		info.OriginTasks = refs
	}
	pin, found, _ := service.GetChannelConstraints(c).ResolvedPin()
	if !found || pin.RetryMode != dto.PinRetrySameChannel {
		return nil
	}
	ch, err := model.CacheGetChannel(pin.ChannelId)
	if err != nil {
		return service.TaskErrorWrapperLocal(err, "origin_task_channel_disabled", http.StatusBadRequest)
	}
	if ch.Status != common.ChannelStatusEnabled {
		return service.TaskErrorWrapperLocal(errors.New("the channel of the origin task is disabled"), "origin_task_channel_disabled", http.StatusBadRequest)
	}
	info.LockedChannel = ch
	return nil
}

// ApplyOriginTaskAffinity is the compatibility name for ApplyChannelPin.
func ApplyOriginTaskAffinity(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	return ApplyChannelPin(c, info)
}

// RelayTaskSubmit 完成 task 提交的全部流程（每次尝试调用一次）：
// 刷新渠道元数据 → 确定 platform/adaptor → 验证请求 →
// 估算计费(EstimateBilling) → 计算价格 → 预扣费（重试时补足差额）→
// 构建/发送/解析上游请求 → 提交后计费调整(AdjustBillingOnSubmit)。
// 共享控制器编排负责未落库退款、最终额度预留、落库和结算。
func RelayTaskSubmit(c *gin.Context, info *relaycommon.RelayInfo) (_ *TaskSubmitResult, submitErr *dto.TaskError) {
	info.InitChannelMeta(c)
	if info.TaskRelayInfo == nil {
		info.TaskRelayInfo = &relaycommon.TaskRelayInfo{}
	}

	// Resolve mapping before selecting the protocol: an alias mapped to Omni
	// needs the Interactions adaptor even while the Veo plugin is enabled.
	mappedBeforeValidate := info.OriginModelName != ""
	if mappedBeforeValidate {
		info.UpstreamModelName = info.OriginModelName
		if err := helper.ModelMappedHelper(c, info, nil); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "model_mapping_failed", http.StatusBadRequest)
		}
	}

	// The attempt's late request plugins see the client body before it is
	// validated and priced; a changed body is decoded again.
	if changed, apiErr := requestplugin.TaskAttempt(c, info); apiErr != nil {
		return nil, requestplugin.TaskError(apiErr)
	} else if changed {
		if taskErr := middleware.RefreshTaskPluginRequest(c); taskErr != nil {
			return nil, taskErr
		}
	}

	// 1. 确定 platform → 创建适配器 → 验证请求
	platform := constant.TaskPlatform(c.GetString("platform"))
	if platform == "" {
		platform = GetTaskPlatform(c)
	}
	platform, adaptor := getTaskAdaptorForRequest(c, platform, info.UpstreamModelName)
	if adaptor == nil {
		code, message := TaskPlatformUnavailableError(platform)
		return nil, service.TaskErrorWrapperLocal(errors.New(message), code, http.StatusBadRequest)
	}
	// buildSubmitRequest runs during validation and the unreleased plugin
	// contract exposes this host-generated id to that hook.
	if info.PublicTaskID == "" {
		info.PublicTaskID = model.GenerateTaskID()
	}
	common.AttachTimingScope(adaptor, common.RequestContext(c))
	adaptor.Init(info)
	parseTiming := common.StartTimingPhase(common.RequestContext(c), "request_parse")
	taskValidationErr := adaptor.ValidateRequestAndSetAction(c, info)
	parseTiming.End()
	if taskErr := taskValidationErr; taskErr != nil {
		return nil, taskErr
	}

	// 2. 确定模型名称
	modelName := info.OriginModelName
	if modelName == "" {
		modelName = service.CoverTaskActionToModelName(platform, info.Action)
	}

	if !mappedBeforeValidate {
		info.OriginModelName = modelName
		info.UpstreamModelName = modelName
		if err := helper.ModelMappedHelper(c, info, nil); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "model_mapping_failed", http.StatusBadRequest)
		}
	}

	// 4. 价格计算：基础模型价格。适配器动态价格已经是完整的每秒/每次单价，
	// 不依赖全局模型价格配置，必须直接建立 PriceData；否则新模型会在动态价格
	// 应用前被 ModelPriceHelperPerCall 以“价格未配置”拒绝。
	// 4. 价格计算：基础模型价格。重试可能换了插件或渠道，每次尝试都重新定价，
	//    不沿用上一次尝试的表达式快照。
	info.OriginModelName = modelName
	info.TieredBillingSnapshot = nil
	var priceData types.PriceData
	var err error
	pluginKey := c.GetString("task_plugin_key")
	pinnedValue, _ := c.Get(jsplugin.ContextKeyPinnedPlugin)
	pinnedPlugin, _ := pinnedValue.(jsplugin.PinnedPlugin)
	if pinnedPlugin.Plugin != nil {
		pluginKey = pinnedPlugin.Plugin.Meta.Key
	}
	exprStr, overridden, exists := billing_setting.ResolveTaskBillingExpr(pluginKey, modelName, info.UpstreamModelName)
	if platform == constant.TaskPlatformSeedWorld && (!exists || !billing_setting.TaskExprCompatible(exprStr, billing_setting.GetBuiltinTaskUsageSchema(constant.SeedWorldModel))) {
		return nil, service.TaskErrorWrapperLocal(errors.New("configure Seed World usage pricing for world_creations and total_tokens"), "model_price_error", http.StatusBadRequest)
	}
	useTiered := exists || billing_setting.GetBillingMode(modelName) == billing_setting.BillingModeTieredExpr
	// A plugin that also relays the model charges its chat requests with the
	// model-level price. Its tasks share only a per-call price or a usage
	// expression; any other price would charge them a chat price.
	relaysModel := pinnedPlugin.Plugin != nil && pinnedPlugin.Plugin.Meta.RelaysModel(modelName)
	if exists && !billing_setting.TaskPriceExpr(exprStr, overridden, relaysModel) {
		err = errors.New(i18n.T(c, i18n.MsgRelayTaskPriceNotConfigured, map[string]any{"Model": modelName, "Plugin": pluginKey}))
		return nil, service.TaskErrorWrapper(err, "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
	}
	if useTiered {
		provider, supported := adaptor.(channel.TaskUsageFactsProvider)
		if billingexpr.UsesFixedPricing(exprStr) {
			return nil, service.TaskErrorWrapper(fmt.Errorf("fixed pricing is not supported for task usage expressions"), "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
		}
		if !exists || !supported {
			return nil, service.TaskErrorWrapper(fmt.Errorf("task model %s has no usage expression or meter", modelName), "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
		}
		sharedModel := pinnedPlugin.Generation.SharedModel(modelName) || pinnedPlugin.Generation.SharedModel(info.UpstreamModelName)
		if sharedModel && pinnedPlugin.Plugin != nil {
			schema, _ := pinnedPlugin.Plugin.Meta.UsageForModels(info.UpstreamModelName, modelName)
			if !billing_setting.TaskExprCompatible(exprStr, schema) {
				return nil, service.TaskErrorWrapper(fmt.Errorf("task model %s pricing is not configured for plugin %s", modelName, pluginKey), "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
			}
		}
		var facts map[string]any
		if validatedProvider, ok := adaptor.(channel.TaskValidatedUsageFactsProvider); ok {
			facts, err = validatedProvider.ExtractUsageFactsValidated(c, info)
			if err != nil {
				return nil, service.TaskErrorWrapperLocal(err, "plugin_usage_invalid", http.StatusBadRequest)
			}
		} else {
			facts = provider.ExtractUsageFacts(c, info)
		}
		cost, trace, runErr := billingexpr.RunExprWithRequest(exprStr, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: facts})
		if runErr != nil || cost < 0 {
			if runErr == nil {
				runErr = fmt.Errorf("negative task expression result")
			}
			return nil, service.TaskErrorWrapper(runErr, "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
		}
		groupRatioInfo := helper.HandleGroupRatio(c, info)
		quota, clamp := common.QuotaRoundChecked(cost * common.QuotaPerUnit * groupRatioInfo.GroupRatio)
		noteTaskQuotaClamp(info, clamp)
		priceData = types.PriceData{Quota: quota, QuotaToPreConsume: quota, GroupRatioInfo: groupRatioInfo}
		info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{BillingMode: billing_setting.BillingModeTieredExpr, ModelName: modelName, ExprString: exprStr, ExprHash: billingexpr.ExprHashString(exprStr), GroupRatio: groupRatioInfo.GroupRatio, EstimatedQuotaBeforeGroup: cost * common.QuotaPerUnit, EstimatedQuotaAfterGroup: quota, EstimatedTier: trace.MatchedTier, QuotaPerUnit: common.QuotaPerUnit, ExprVersion: billingexpr.ExprVersion(exprStr), TaskUsageBilling: true, UsageFacts: facts}
	} else {
		priceData, err = helper.ModelPriceHelperPerCall(c, info)
		if err == nil && relaysModel && !priceData.UsePrice {
			err = errors.New(i18n.T(c, i18n.MsgRelayTaskPriceNotConfigured, map[string]any{"Model": modelName, "Plugin": pluginKey}))
		}
		if err != nil {
			return nil, service.TaskErrorWrapper(err, "model_price_error", http.StatusBadRequest, common.UpstreamAddresses(c)...)
		}
	}
	// ModelPriceHelperPerCall 重建了 PriceData，remix 在 ResolveOriginTask 里
	// 预设的 OtherRatios 要接回来。
	inheritedRatios := info.PriceData.OtherRatios()
	info.PriceData = priceData
	for k, v := range inheritedRatios {
		info.PriceData.AddOtherRatio(k, v)
	}

	// 5. 计费估算：让适配器根据用户请求提供 OtherRatios（时长、分辨率等）
	//    必须在 ModelPriceHelperPerCall 之后调用（它会重建 PriceData）。
	//    ResolveOriginTask 可能已在 remix 路径中预设了 OtherRatios，此处合并。
	if info.TieredBillingSnapshot == nil {
		var estimatedRatios map[string]float64
		if validatedProvider, ok := adaptor.(channel.TaskValidatedBillingProvider); ok {
			estimatedRatios, err = validatedProvider.EstimateBillingValidated(c, info)
			if err != nil {
				return nil, service.TaskErrorWrapperLocal(err, "plugin_usage_invalid", http.StatusBadRequest)
			}
		} else {
			estimatedRatios = adaptor.EstimateBilling(c, info)
		}
		if len(estimatedRatios) > 0 {
			for k, v := range estimatedRatios {
				info.PriceData.AddOtherRatio(k, v)
			}
		}
	}

	// 6. 将 OtherRatios 应用到基础额度（饱和转换，防止溢出成负数）
	if info.TieredBillingSnapshot == nil && !common.StringsContains(constant.TaskPricePatches, modelName) {
		quotaWithRatios := info.PriceData.ApplyOtherRatiosToFloat(float64(info.PriceData.Quota))
		quota, clamp := common.QuotaFromFloatChecked(quotaWithRatios)
		info.PriceData.Quota = quota
		noteTaskQuotaClamp(info, clamp)
	}

	// 7. 预扣费：首次尝试创建计费会话；重试时会话已存在，换到更贵的渠道要在
	//    发起上游请求前补足预扣，余额不足就不发请求。
	if info.Billing != nil || !info.PriceData.FreeModel {
		info.ForcePreConsume = true
		if apiErr := service.PreConsumeBilling(c, info.PriceData.Quota, info); apiErr != nil {
			return nil, service.TaskErrorFromAPIError(apiErr)
		}
	}

	// 8. 构建请求体
	requestBody, err := adaptor.BuildRequestBody(c, info)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "build_request_failed", http.StatusInternalServerError, common.UpstreamAddresses(c)...)
	}
	// The egress request plugins check the body the attempt sends; the
	// reservation of a stopped attempt is refunded.
	requestBody, apiErr := requestplugin.TaskEgress(c, info, requestBody)
	if apiErr != nil {
		return nil, requestplugin.TaskError(apiErr)
	}

	// 9. 发送请求
	resp, err := adaptor.DoRequest(c, info, requestBody)
	if policy, ok := adaptor.(interface{ NonIdempotentSubmit() bool }); ok && policy.NonIdempotentSubmit() {
		defer func() {
			if submitErr != nil && (resp == nil || resp.StatusCode/100 == 2 || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500) {
				submitErr.NoRetry = true
			}
		}()
	}
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "do_request_failed", http.StatusInternalServerError, common.UpstreamAddresses(c)...)
	}
	if resp == nil {
		return nil, service.TaskErrorWrapperLocal(errors.New("upstream returned an empty response"), "fail_to_fetch_task", http.StatusBadGateway)
	}
	defer resp.Body.Close()
	// Any 2xx is a successful submission: task APIs commonly answer 201 Created
	// or 202 Accepted, and parseSubmitResponse receives the exact status code.
	if resp.StatusCode/100 != 2 {
		info.AlertUpstreamErrorStatus = resp.StatusCode
		responseBody, readErr := io.ReadAll(resp.Body)
		taskErr := service.TaskErrorWrapper(errors.New(string(responseBody)), "fail_to_fetch_task", resp.StatusCode, common.UpstreamAddresses(c)...)
		if policy, ok := adaptor.(interface{ PassthroughSubmitErrors() bool }); ok && policy.PassthroughSubmitErrors() && readErr == nil {
			taskErr.UpstreamBody = responseBody
		}
		return nil, taskErr
	}

	// 10. Parse only. The controller presents the response after the durable
	// task barrier and billing settlement.
	parsed, taskErr := adaptor.ParseResponse(c, resp, info)
	if taskErr != nil {
		if !taskErr.LocalError && !errors.Is(taskErr.Error, context.Canceled) {
			info.AlertUpstreamErrorStatus = resp.StatusCode
		}
		return nil, taskErr
	}
	if parsed == nil {
		return nil, service.TaskErrorWrapperLocal(errors.New("task adaptor returned an empty response"), "plugin_submit_response_invalid", http.StatusBadGateway)
	}

	// 12. 提交后计费调整：让适配器根据上游实际返回调整 OtherRatios
	finalQuota := info.PriceData.Quota
	if parsed.Immediate != nil && parsed.Immediate.Status == model.TaskStatusFailure {
		info.AlertUpstreamErrorStatus = resp.StatusCode
		finalQuota = 0
	} else if snap := info.TieredBillingSnapshot; snap != nil {
		if parsed.Immediate != nil && parsed.Immediate.Status == model.TaskStatusSuccess && len(parsed.Immediate.UsageFacts) > 0 {
			settlement, facts, err := service.EvaluateTaskCompletionUsage(snap, parsed.Immediate.UsageFacts)
			if err != nil {
				logger.LogWarn(c, common.LogText("task immediate usage settlement failed; retaining reserved quota: %v", err))
			} else {
				finalQuota = settlement.ActualQuotaAfterGroup
				snap.UsageFacts = facts
				snap.EstimatedTier = settlement.MatchedTier
				noteTaskQuotaClamp(info, settlement.Clamp)
			}
		}
	} else {
		if adjustedRatios := adaptor.AdjustBillingOnSubmit(info, parsed.TaskData); len(adjustedRatios) > 0 {
			if adjustedQuota, ok := recalcQuotaFromRatios(info, adjustedRatios); ok {
				// 基于调整后的 ratios 重新计算 quota
				finalQuota = adjustedQuota
				info.PriceData.ReplaceOtherRatios(adjustedRatios)
				info.PriceData.Quota = finalQuota
			}
		}
	}

	info.PriceData.Quota = finalQuota

	return &TaskSubmitResult{
		UpstreamTaskID: parsed.UpstreamTaskID,
		TaskData:       parsed.TaskData,
		ClientResponse: parsed.ClientResponse,
		Platform:       platform,
		Quota:          finalQuota,
		Immediate:      parsed.Immediate,
		PluginState:    parsed.PluginState,
	}, nil
}

func isSuccessfulTaskSubmitStatus(statusCode int) bool {
	return statusCode == http.StatusOK || statusCode == http.StatusAccepted
}

func resolveTaskBasePrice(c *gin.Context, info *relaycommon.RelayInfo) (types.PriceData, error) {
	if info.DynamicModelPrice <= 0 {
		return helper.ModelPriceHelperPerCall(c, info)
	}

	groupRatioInfo := helper.HandleGroupRatio(c, info)
	baseQuota, clamp := common.QuotaFromFloatChecked(
		info.DynamicModelPrice * common.QuotaPerUnit * groupRatioInfo.GroupRatio)
	noteTaskQuotaClamp(info, clamp)
	priceData := types.PriceData{
		ModelPrice:     info.DynamicModelPrice,
		UsePrice:       true,
		Quota:          baseQuota,
		GroupRatioInfo: groupRatioInfo,
	}
	if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume && groupRatioInfo.GroupRatio == 0 {
		priceData.FreeModel = true
	}
	return priceData, nil
}

// recalcQuotaFromRatios 根据 adjustedRatios 重新计算 quota。
// 公式: baseQuota × ∏(ratio) — 其中 baseQuota 是不含 OtherRatios 的基础额度。
func recalcQuotaFromRatios(info *relaycommon.RelayInfo, ratios map[string]float64) (int, bool) {
	// 从 PriceData 获取不含 OtherRatios 的基础价格
	baseQuota := info.PriceData.RemoveOtherRatiosFromFloat(float64(info.PriceData.Quota))
	priceData := info.PriceData
	if !priceData.ReplaceOtherRatios(ratios) {
		return 0, false
	}
	// 应用新的 ratios
	result := priceData.ApplyOtherRatiosToFloat(baseQuota)
	quota, clamp := common.QuotaFromFloatChecked(result)
	noteTaskQuotaClamp(info, clamp)
	return quota, true
}

// noteTaskQuotaClamp records the first quota saturation event onto the task's
// RelayInfo so LogTaskConsumption can surface it on the submit log's
// admin_info. First non-nil clamp wins.
func noteTaskQuotaClamp(info *relaycommon.RelayInfo, clamp *common.QuotaClamp) {
	if clamp == nil || info == nil {
		return
	}
	if info.QuotaClamp == nil {
		info.QuotaClamp = clamp
	}
}

var fetchRespBuilders = map[int]func(c *gin.Context) (respBody []byte, taskResp *dto.TaskError){
	relayconstant.RelayModeVideoFetchByID: videoFetchByIDRespBodyBuilder,
}

func RelayTaskFetch(c *gin.Context, relayMode int) (taskResp *dto.TaskError) {
	respBuilder, ok := fetchRespBuilders[relayMode]
	if !ok {
		// 不 return 会让下面直接调用 nil 函数并 panic。
		return service.TaskErrorWrapperLocal(errors.New("invalid_relay_mode"), "invalid_relay_mode", http.StatusBadRequest)
	}

	respBody, taskErr := respBuilder(c)
	if taskErr != nil {
		return taskErr
	}
	if len(respBody) == 0 {
		respBody = []byte("{\"code\":\"success\",\"data\":null}")
	}

	c.Writer.Header().Set("Content-Type", "application/json")
	_, err := io.Copy(c.Writer, bytes.NewBuffer(respBody))
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "copy_response_body_failed", http.StatusInternalServerError)
		return
	}
	return
}

func videoFetchByIDRespBodyBuilder(c *gin.Context) (respBody []byte, taskResp *dto.TaskError) {
	taskId := c.Param("task_id")
	if taskId == "" {
		taskId = c.GetString("task_id")
	}
	userId := c.GetInt("id")

	originTask, exist, err := model.GetByTaskId(userId, taskId)
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "get_task_failed", http.StatusInternalServerError)
		return
	}
	if !exist || originTask.Platform == constant.TaskPlatformSeedWorld || !originTask.ResultRetrievable() {
		taskResp = service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
		return
	}

	isOpenAIVideoAPI := strings.HasPrefix(c.Request.RequestURI, "/v1/videos/")
	isOpenAINext := originTask.Platform == "openai-next"

	// 已有直链（如 S3）时复用，避免 Omni 重复拉取完整视频并转存。
	// 本机 /content 只是兜底地址，旧任务也应有机会重新取得上游直链。
	if taskcommon.ExternalResultURL(originTask) == "" {
		if realtimeResp, done := tryRealtimeFetch(c, originTask, isOpenAIVideoAPI || isOpenAINext); done {
			respBody = realtimeResp
			if len(respBody) != 0 {
				return
			}
		}
	}

	// OpenAI Video API 格式: 走各 adaptor 的 ConvertToOpenAIVideo
	if isOpenAIVideoAPI {
		return openAIVideoRespBody(originTask)
	}
	var data any
	switch {
	case isOpenAINext:
		video := dto.VideoTaskResponse{TaskId: originTask.TaskID, Status: mapTaskStatusToSimple(originTask.Status)}
		switch originTask.Status {
		case model.TaskStatusSuccess:
			video.Url = taskcommon.ExternalResultURL(originTask)
			video.Format = "mp4"
		case model.TaskStatusFailure:
			if reason := strings.TrimSpace(originTask.FailReason); reason != "" {
				video.Error = &dto.VideoTaskError{Message: reason}
			}
		default:
			video.Progress = originTask.Progress
		}
		data = video
	case originTask.Status == model.TaskStatusSuccess:
		return simpleVideoRespBody(originTask, nil, ""), nil
	default:
		data = TaskModel2Dto(originTask)
	}
	respBody, err = common.Marshal(dto.TaskResponse[any]{
		Code: dto.TaskSuccessCode,
		Data: data,
	})
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "marshal_response_failed", http.StatusInternalServerError)
	}
	return
}

// openAIVideoRespBody 用任务所属平台的 adaptor 把 task 转成 OpenAI Video API 响应。
func openAIVideoRespBody(task *model.Task) (respBody []byte, taskResp *dto.TaskError) {
	adaptor := GetTaskAdaptor(task.Platform)
	if adaptor == nil {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("invalid channel id: %d", task.ChannelId), "invalid_channel_id", http.StatusBadRequest)
	}
	converter, ok := adaptor.(channel.OpenAIVideoConverter)
	if !ok {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("not_implemented:%s", task.Platform), "not_implemented", http.StatusNotImplemented)
	}
	openAIVideoData, err := converter.ConvertToOpenAIVideo(task)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "convert_to_openai_video_failed", http.StatusInternalServerError)
	}
	return openAIVideoData, nil
}

// simpleVideoRespBody 构建非 OpenAI Video API 的精简响应体。
// taskResult 可为 nil（走 S3 复用短路时没有上游响应）；非 nil 时会附带
// World Labs 的额外产物地址。format 为空时从结果地址的扩展名推断。
func simpleVideoRespBody(task *model.Task, taskResult *relaycommon.TaskInfo, format string) []byte {
	resultURL := task.GetResultURL()
	if format == "" {
		format = videoFormatFromURL(resultURL)
	}
	out := map[string]any{
		"error":    nil,
		"format":   format,
		"metadata": nil,
		"status":   mapTaskStatusToSimple(task.Status),
		"task_id":  task.TaskID,
		"url":      resultURL,
	}
	// 失败时 FailReason 存的是错误原因而非视频地址：放进 error 字段，url 置空。
	if task.Status == model.TaskStatusFailure {
		out["url"] = nil
		if reason := strings.TrimSpace(task.FailReason); reason != "" {
			out["error"] = map[string]any{"message": reason}
		}
	}
	if taskResult != nil {
		// World Labs 除视频外还会返回网格 / splat / marble 产物
		for key, url := range map[string]string{
			"collider_mesh_url":  taskResult.ColliderMeshUrl,
			"splat_url_500k":     taskResult.SplatUrl500k,
			"splat_url_full_res": taskResult.SplatUrlFullRes,
			"world_marble_url":   taskResult.WorldMarbleUrl,
		} {
			if url != "" {
				out[key] = url
			}
		}
	}
	respBody, _ := common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: out,
	})
	return respBody
}

// tryRealtimeFetch 向上游实时拉取任务最新状态并回写 task。
// 适配器按 task.Platform 从注册表取得（提交时已判定并落库）；取不到时回退到渠道类型。
// done 表示确实完成了一次上游查询；由调用方统一生成响应时，仅更新 task。
//
// 客户端轮询通常比 15 秒一轮的后台轮询更快，所以这里很可能是第一个把任务推进到
// 终态的地方。一旦写入终态，GetAllUnFinishSyncTasks / GetTimedOutUnfinishedTasks
// 都会过滤掉这条任务，后台轮询再也不会碰它——因此结算和退款必须在这里一并完成，
// 否则失败任务的预扣费永远不会退还。
func tryRealtimeFetch(c *gin.Context, task *model.Task, renderInCaller bool) (respBody []byte, done bool) {
	channelModel, err := model.GetChannelById(task.ChannelId, true)
	if err != nil {
		return nil, false
	}

	baseURL := constant.GetChannelBaseURL(channelModel.Type)
	if channelModel.GetBaseURL() != "" {
		baseURL = channelModel.GetBaseURL()
	}
	proxy := channelModel.GetSetting().Proxy

	adaptor := GetTaskAdaptor(task.Platform)
	if adaptor == nil {
		// 历史任务可能没有存平台，回退到渠道类型
		adaptor = GetTaskAdaptor(constant.TaskPlatform(strconv.Itoa(channelModel.Type)))
	}
	if adaptor == nil {
		return nil, false
	}
	adaptor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType:     channelModel.Type,
		ChannelId:       channelModel.Id,
		ChannelBaseUrl:  baseURL,
		ApiKey:          channelModel.Key,
		ChannelSetting:  channelModel.GetSetting(),
		HeadersOverride: channelModel.GetHeaderOverride(),
	}})

	service.AttachChannelTaskScope(common.RequestContext(c), adaptor, channelModel)
	resp, err := adaptor.FetchTask(baseURL, channelModel.Key, task, proxy)
	if err != nil || resp == nil {
		return nil, false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false
	}

	ti, err := adaptor.ParseTaskResult(task, resp, body)
	if err != nil || ti == nil {
		return nil, false
	}
	if ti.PollData != nil {
		body = ti.PollData
	}
	if ti.Status == "" || ti.Status == model.TaskStatusUnknown {
		return nil, false
	}
	// 已完成任务只补取结果地址；上游记录过期或查询失败不能撤销成功态、触发退款。
	if task.Status == model.TaskStatusSuccess && ti.Status != model.TaskStatusSuccess {
		return nil, false
	}
	// Billing retries belong to the persisted polling queue and its CAS claim.
	// A client refresh must not race that claim or settle the reservation again.
	if task.Status == model.TaskStatusSuccess && task.PrivateData.BillingPending {
		return realtimeFetchRespBody(task, ti, task.Data, renderInCaller)
	}

	snap := task.Snapshot()
	if snap.Status != model.TaskStatusSuccess && ti.Status == model.TaskStatusSuccess {
		task.PrivateData.BillingPending = ti.BillingPending
	}
	if len(ti.PluginState) > 0 {
		task.PrivateData.PluginState = ti.PluginState
	}

	// 将上游最新状态更新到 task
	if ti.Status != "" {
		task.Status = model.TaskStatus(ti.Status)
	}
	if ti.Progress != "" {
		task.Progress = ti.Progress
	}
	if task.Status == model.TaskStatusSuccess && ti.Url == "" && ti.RemoteUrl != "" {
		// 上游地址需要凭 API key 才能访问（Gemini files download），先转存再对外给出。
		// 任务提交时用的可能是多 key 渠道里的某一把，优先用任务上存的那一把。
		videoKey := task.PrivateData.Key
		if videoKey == "" {
			videoKey = channelModel.Key
		}
		ti.Url = service.MaterializeRemoteTaskVideo(c, task, ti.RemoteUrl, channelModel.GetBaseURL(), videoKey)
	}
	if strings.HasPrefix(ti.Url, "data:") {
		// data: URI（如 Vertex 转存 S3 失败时的内联视频）留在 Data 里，
		// 结果地址退回内容代理地址，由 /content 端点解码后返回。
		task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
	} else if ti.Url != "" {
		task.PrivateData.ResultURL = ti.Url
	} else if task.Status == model.TaskStatusSuccess {
		// No URL from adaptor — construct proxy URL using public task ID
		task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
	}
	if task.Status == model.TaskStatusFailure && ti.Reason != "" {
		task.FailReason = ti.Reason
	}
	task.Data = service.RedactVideoResponseBody(body)

	// 与轮询循环保持一致：终态一律补齐进度和完成时间，否则任务会以
	// SUCCESS + "20%" + finish_time=0 的形态留在库里。
	isTerminal := task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure
	if isTerminal {
		task.Progress = taskcommon.ProgressComplete
		if task.FinishTime == 0 {
			task.FinishTime = time.Now().Unix()
		}
	}

	if snap.Equal(task.Snapshot()) {
		return realtimeFetchRespBody(task, ti, body, renderInCaller)
	}

	won, err := task.UpdateWithStatus(snap.Status)
	if err != nil {
		logger.LogError(c, fmt.Sprintf("实时查询回写任务 %s 失败: %s", task.TaskID, err.Error()))
		return realtimeFetchRespBody(task, ti, body, renderInCaller)
	}

	// 只有真正赢下终态流转的一方才结算：CAS 失败说明后台轮询或另一个
	// 并发请求已经推进过，结算由它负责，这里重复执行会造成双倍退款。
	if won && isTerminal && snap.Status != task.Status {
		switch task.Status {
		case model.TaskStatusSuccess:
			service.SettleTaskBillingOnComplete(c, adaptor, task, ti)
		case model.TaskStatusFailure:
			if task.Quota != 0 {
				service.RefundTaskQuota(c, task, task.FailReason)
			}
		}
	}

	return realtimeFetchRespBody(task, ti, body, renderInCaller)
}

// realtimeFetchRespBody 构建 tryRealtimeFetch 的返回体。
// 调用者负责渲染时这里只回 done。
func realtimeFetchRespBody(task *model.Task, ti *relaycommon.TaskInfo, body []byte, renderInCaller bool) (respBody []byte, done bool) {
	if renderInCaller {
		return nil, true
	}

	// 上游响应里的 mimeType 比从结果地址后缀推断更可靠，优先采用
	format := detectVideoFormat(body)
	if format == "mp4" {
		format = ""
	}
	return simpleVideoRespBody(task, ti, format), true
}

// videoFormatFromURL 从结果地址的扩展名推断视频格式，默认 mp4。
func videoFormatFromURL(url string) string {
	if url == "" {
		return "mp4"
	}
	withoutQuery := strings.SplitN(url, "?", 2)[0]
	idx := strings.LastIndex(withoutQuery, ".")
	if idx < 0 || idx == len(withoutQuery)-1 {
		return "mp4"
	}
	ext := withoutQuery[idx+1:]
	if strings.Contains(ext, "/") {
		return "mp4"
	}
	return ext
}

// detectVideoFormat 从 Gemini/Vertex 原始响应中探测视频格式
func detectVideoFormat(rawBody []byte) string {
	var raw map[string]any
	if err := common.Unmarshal(rawBody, &raw); err != nil {
		return "mp4"
	}
	respObj, ok := raw["response"].(map[string]any)
	if !ok {
		return "mp4"
	}
	vids, ok := respObj["videos"].([]any)
	if !ok || len(vids) == 0 {
		return "mp4"
	}
	v0, ok := vids[0].(map[string]any)
	if !ok {
		return "mp4"
	}
	mt, ok := v0["mimeType"].(string)
	if !ok || mt == "" || strings.Contains(mt, "mp4") {
		return "mp4"
	}
	return mt
}

// mapTaskStatusToSimple 将内部 TaskStatus 映射为简化状态字符串
func mapTaskStatusToSimple(status model.TaskStatus) string {
	switch status {
	case model.TaskStatusSuccess:
		return "succeeded"
	case model.TaskStatusFailure:
		return "failed"
	case model.TaskStatusNotStart, model.TaskStatusQueued, model.TaskStatusSubmitted:
		return "queued"
	default:
		return "processing"
	}
}

func TaskModel2Dto(task *model.Task) *dto.TaskDto {
	return &dto.TaskDto{
		ID:         task.ID,
		CreatedAt:  task.CreatedAt,
		UpdatedAt:  task.UpdatedAt,
		TaskID:     task.TaskID,
		Platform:   string(task.Platform),
		UserId:     task.UserId,
		Group:      task.Group,
		ChannelId:  task.ChannelId,
		Quota:      task.Quota,
		Action:     constant.NormalizeTaskAction(task.Action),
		Status:     string(task.Status),
		FailReason: task.PublicFailReason(),
		ResultURL:  task.GetResultURL(),
		SubmitTime: task.SubmitTime,
		StartTime:  task.StartTime,
		FinishTime: task.FinishTime,
		Progress:   task.Progress,
		Properties: task.Properties,
		Username:   task.Username,
		Data:       task.PublicData(),
	}
}
