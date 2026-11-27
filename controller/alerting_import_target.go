package controller

import (
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/alerting"

	"github.com/gin-gonic/gin"
)

func ImportAlertNotification(c *gin.Context) {
	actor := alertActor(c)
	var input struct {
		OwnerUserID int  `json:"owner_user_id"`
		Feishu      bool `json:"feishu"`
	}
	if c.ShouldBindJSON(&input) != nil {
		alertError(c, alerting.ErrInvalid)
		return
	}
	if input.OwnerUserID == 0 {
		input.OwnerUserID = actor.ID
	}
	target, err := alerting.ImportLegacyNotification(c.Request.Context(), actor, service.AlertTargetVault, input.OwnerUserID, input.Feishu)
	if err != nil {
		alertError(c, err)
		return
	}
	alertOK(c, target)
}
