package controller

import (
	"context"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/alerting"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func GetAlertPolicy(c *gin.Context) {
	policy, err := model.LoadAlertPolicy(c.Request.Context())
	if err != nil {
		alertError(c, err)
		return
	}
	alertOK(c, policy)
}

func SetAlertPolicy(c *gin.Context) {
	var body struct {
		model.AlertPolicy
		Revision *int64 `json:"revision"`
	}
	if c.ShouldBindJSON(&body) != nil || body.Revision == nil {
		alertError(c, alerting.ErrInvalid)
		return
	}
	policy := body.AlertPolicy
	policy.Revision = *body.Revision
	if policy.Validate() != nil {
		alertError(c, alerting.ErrInvalid)
		return
	}
	saved, err := model.SaveAlertPolicy(c.Request.Context(), policy)
	if err != nil {
		alertError(c, err)
		return
	}
	// A committed policy remains authoritative even if this node cannot open its
	// log store. The health endpoint reports the applied mode and readiness.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 10*time.Second)
	defer cancel()
	if common.RedisEnabled && common.RDB != nil {
		publish, done := context.WithTimeout(ctx, 250*time.Millisecond)
		pipe := common.RDB.Pipeline()
		pipe.Publish(publish, model.AlertRedisKey("policy"), saved.Revision)
		pipe.Publish(publish, model.AlertRedisKey("history-wake"), "policy")
		_, _ = pipe.Exec(publish)
		done()
	}
	model.WakeAlertHistory()
	_ = service.RefreshAlertPolicy(ctx)
	alertOK(c, saved)
}

func ListAlertHistoryCleanup(c *gin.Context) {
	status, err := model.AlertHistoryStatus(c.Request.Context())
	if err != nil {
		alertError(c, err)
		return
	}
	alertOK(c, status)
}

func RequestAlertHistoryCleanup(c *gin.Context) {
	var input struct {
		RequestID  string `json:"request_id"`
		Start, End time.Time
	}
	if c.ShouldBindJSON(&input) != nil || input.Start.IsZero() || input.Start.UnixMilli() < 0 || input.End.IsZero() || !input.Start.Before(input.End) || input.Start.UnixMilli() >= input.End.UnixMilli() {
		alertError(c, alerting.ErrInvalid)
		return
	}
	id, err := uuid.Parse(input.RequestID)
	if err != nil || id == uuid.Nil {
		alertError(c, alerting.ErrInvalid)
		return
	}
	task, err := model.RequestAlertCleanup(c.Request.Context(), alertActor(c).ID, id.String(), input.Start.UTC(), input.End.UTC())
	if err != nil {
		alertError(c, err)
		return
	}
	alertOK(c, task)
}
