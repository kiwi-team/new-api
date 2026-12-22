package controller

import (
	"net/http"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/task/seedworld"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// PrepareSeedWorld resolves model-less requests before the ordinary token
// model checks and channel selection. A caller cannot supply a routing model
// or use a different token to access another client's world.
func PrepareSeedWorld(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Set("resolved_task_model", constant.SeedWorldModel)
	c.Set("platform", constant.TaskPlatformSeedWorld)
	var id, action string
	switch c.Request.URL.Path {
	case constant.SeedWorldPath + "/worlds":
		return
	case constant.SeedWorldPath + "/sessions":
		var req struct {
			WorldID string `json:"world_id"`
		}
		if common.UnmarshalBodyReusable(c, &req) != nil || req.WorldID == "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "world_id is required"}})
			return
		}
		id, action = req.WorldID, seedworld.Worlds
	default:
		id, action = c.Param("world_id"), seedworld.Worlds
		if id == "" {
			id, action = c.Param("session_id"), seedworld.Sessions
		}
	}
	if !seedworld.ValidResourceID(id) {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid Seed World resource ID"}})
		return
	}
	task, found, err := model.GetTaskForProtocolObservation(c.Request.Context(), c.GetInt("id"), constant.TaskPlatformSeedWorld, id)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "failed to look up Seed World resource"}})
		return
	}
	if !found || task.TaskID != id || task.Action != action || task.Properties.OriginModelName != constant.SeedWorldModel ||
		task.Properties.TokenId != c.GetInt("token_id") || task.Properties.ClientUserId != common.GetContextKeyString(c, constant.ContextKeyClientUserId) ||
		task.Properties.ProjectId != common.GetContextKeyInt(c, constant.ContextKeyProjectId) ||
		task.Properties.PlanId != common.GetContextKeyInt(c, constant.ContextKeyProjectPlanId) {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "Seed World resource not found"}})
		return
	}
	if c.Request.Method == http.MethodPost && task.Status == model.TaskStatusFailure {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "world creation failed"}})
		return
	}
	// Pinned requests skip automatic group selection. Only reuse the
	// original billing group while the token still has access to it.
	group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	if group == "auto" && task.Group != group {
		if slices.Contains(service.GetRequestAutoGroups(c, common.GetContextKeyString(c, constant.ContextKeyUserGroup)), task.Group) {
			group = task.Group
			common.SetContextKey(c, constant.ContextKeyAutoGroup, group)
		}
	}
	if group != task.Group {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": gin.H{"message": "group access denied"}})
		return
	}
	constraints := service.GetChannelConstraints(c)
	if pin, pinned, _ := constraints.ResolvedPin(); pinned && pin.ChannelId != task.ChannelId {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": gin.H{"message": "channel access denied"}})
		return
	}
	constraints.AddPin(dto.ChannelPin{ChannelId: task.ChannelId, Source: dto.PinSourceOriginTask, Rank: dto.PinRankOriginTask, RetryMode: dto.PinRetrySingleAttempt})
	common.SetContextKey(c, constant.ContextKeyOriginTasks, []*model.Task{task})
}

func GetSeedWorldResource(c *gin.Context) {
	tasks, _ := common.GetContextKeyType[[]*model.Task](c, constant.ContextKeyOriginTasks)
	if len(tasks) != 1 || tasks[0].ChannelId != common.GetContextKeyInt(c, constant.ContextKeyChannelId) {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "Seed World resource not found"}})
		return
	}
	task := tasks[0]
	adaptor := &seedworld.Adaptor{}
	ctx := c.Request.Context()
	adaptor.SetTimingContext(ctx)
	result, data, status, err := adaptor.Query(task)
	if err != nil {
		if status < 400 {
			status = http.StatusBadGateway
		}
		c.JSON(status, gin.H{"error": gin.H{"message": "Seed World query failed"}})
		return
	}
	// Repeated reads refresh signed URLs. Only a fresh terminal transition
	// or the arrival of missing usage may settle a task. Client polling must
	// never exhaust the worker's pending-billing retry budget.
	unfinished := task.Status != model.TaskStatusFailure && task.Status != model.TaskStatusSuccess
	usageAvailable := task.PrivateData.BillingPending && result.Status == model.TaskStatusSuccess && len(result.UsageFacts) > 0
	if unfinished || usageAvailable {
		if err := service.ApplyTaskPollResult(ctx, adaptor, task, result, result.PollData); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "failed to update Seed World task"}})
			return
		}
	}
	c.JSON(http.StatusOK, data)
}
