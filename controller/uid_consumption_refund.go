package controller

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func uidRefundError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, model.ErrRefundTime):
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Select a refund time that is not in the future"))
	case errors.Is(err, model.ErrRefundAmount):
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Enter a positive USD amount within the refundable balance and quota precision"))
	case errors.Is(err, model.ErrRefundUnavailable), errors.Is(err, gorm.ErrRecordNotFound):
		common.ApiErrorStatus(c, http.StatusConflict, common.NewMessage("Consumption is unavailable or has changed. Refresh and preview again."))
	default:
		common.SysError(fmt.Sprintf("UID refund operation failed: %v", err))
		common.ApiErrorStatus(c, http.StatusInternalServerError, common.NewMessage("Could not process the UID refund"))
	}
}

func GetUIDRefundHistory(c *gin.Context) {
	uid := c.Query("uid")
	if strings.TrimSpace(uid) == "" {
		uidRefundError(c, model.ErrRefundUnavailable)
		return
	}
	page := common.GetPageQuery(c)
	var rows []model.UIDConsumptionRefund
	if err := model.DB.WithContext(c.Request.Context()).Where("client_user_id = ?", uid).Order("id DESC").Offset(page.GetStartIdx()).Limit(page.GetPageSize()).Find(&rows).Error; err != nil {
		uidRefundError(c, err)
		return
	}
	common.ApiSuccess(c, rows)
}

func PreviewUIDRefund(c *gin.Context) {
	var req model.RefundRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		uidRefundError(c, model.ErrRefundUnavailable)
		return
	}
	preview, err := model.PreviewUIDRefund(c.Request.Context(), req, c.GetInt("id"))
	if err != nil {
		uidRefundError(c, err)
		return
	}
	common.ApiSuccess(c, preview)
}

func CommitUIDRefund(c *gin.Context) {
	var req model.RefundRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		uidRefundError(c, model.ErrRefundUnavailable)
		return
	}
	receipt, err := model.CommitUIDRefund(c.Request.Context(), req, c.GetInt("id"))
	if err != nil {
		uidRefundError(c, err)
		return
	}
	if receipt.Replayed {
		markAuditLogged(c)
	} else {
		recordManageAudit(c, "uid.refund", map[string]any{"uid": req.UID, "refund_no": receipt.RefundNo, "quota": receipt.Total})
	}
	common.ApiSuccess(c, receipt)
}
