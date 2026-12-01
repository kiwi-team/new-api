package controller

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

func PriceCapabilities(c *gin.Context) {
	site, err := model.PricingSiteID()
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	c.JSON(http.StatusOK, gin.H{"site_id": site, "schema_version": 1})
}

func ApplyPricingPublication(c *gin.Context) {
	source := c.GetHeader("X-Pricing-Source")
	var req model.PriceApplyRequest
	if err := common.DecodeStrictJsonBody(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &req); err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if source == "" || req.Snapshot.Source != source {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	reply, err := model.ApplyPriceSnapshot(req)
	status := http.StatusOK
	switch {
	case errors.Is(err, model.ErrPricingInput):
		status = http.StatusUnprocessableEntity
		reply.Message = err.Error()
	case errors.Is(err, model.ErrModelPricingConflict):
		status = http.StatusConflict
		if reply.Status == "conflict" {
			reply.Message = "Price conflict"
		} else {
			reply.Message = "Price publication source or revision conflicts with the target"
		}
	case errors.Is(err, model.ErrPricingRefresh):
		status = http.StatusAccepted
		reply.Status = "refresh_pending"
		reply.Message = "Price refresh pending"
	case err != nil:
		status = http.StatusServiceUnavailable
		reply.Message = "Price application pending"
	}
	c.JSON(status, reply)
}

func PricingTargets(c *gin.Context) {
	envs, err := model.GetEnabledSyncEnvironments()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	site, err := model.PricingSiteID()
	if err != nil {
		common.ApiErrorStatus(c, http.StatusServiceUnavailable, common.NewMessage("Operation failed"))
		return
	}
	result := make([]gin.H, 0, len(envs))
	for _, env := range envs {
		if env.PricingSiteID == site {
			continue
		}
		reason := env.PricingTargetIssue()
		result = append(result, gin.H{"id": env.Id, "name": env.Name, "ready": reason == "", "reason": reason})
	}
	common.ApiSuccess(c, result)
}

func GetPricingDeliveries(c *gin.Context) {
	type deliveryView struct {
		model.PricingDelivery
		OperatorID int       `json:"operator_id"`
		CreatedAt  time.Time `json:"created_at"`
	}
	query := model.DB.Table("pricing_deliveries").
		Select("pricing_deliveries.id, publication_id, environment_id, environment_name, target_site_id, model_name, operation, status, applied_revision, attempts, next_attempt, message, current_price, conflict_hash, CASE WHEN status = 'conflict' THEN payload ELSE '' END AS payload, pricing_publications.operator_id, pricing_publications.created_at").
		Joins("JOIN pricing_publications ON pricing_publications.id = pricing_deliveries.publication_id").
		Order("publication_id DESC, environment_id, pricing_deliveries.id")
	if id := c.Param("id"); id != "" {
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil || n <= 0 {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		query = query.Where("publication_id = ?", n)
	} else {
		page := common.GetPageQuery(c)
		query = query.Offset(max(0, page.GetStartIdx())).Limit(max(1, page.GetPageSize()))
	}
	var deliveries []deliveryView
	if err := query.Find(&deliveries).Error; err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, deliveries)
}

func RetryPricingDelivery(c *gin.Context) {
	var req struct {
		DeliveryID int64  `json:"delivery_id"`
		Hash       string `json:"confirmed_hash"`
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || common.DecodeJsonBody(c.Request.Body, &req) != nil || req.DeliveryID <= 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	query := model.DB.Model(&model.PricingDelivery{}).Where("id = ? AND publication_id = ?", req.DeliveryID, id)
	updates := map[string]any{"status": "pending", "next_attempt": 0, "message": "", "current_price": "", "conflict_hash": ""}
	if req.Hash != "" {
		query = query.Where("status = ? AND conflict_hash = ?", "conflict", req.Hash)
		updates["expected_hash"] = req.Hash
		updates["confirmed"] = true
	} else {
		query = query.Where("status IN ?", []string{"blocked", "retry", "paused"})
	}
	result := query.Updates(updates)
	if result.Error != nil {
		common.ApiError(c, result.Error)
		return
	}
	if result.RowsAffected != 1 {
		c.JSON(409, gin.H{"success": false, "message": "Price delivery changed; reload before retrying"})
		return
	}
	recordManageAudit(c, "model.pricing.retry", map[string]any{"delivery_id": req.DeliveryID, "publication_id": id})
	common.ApiSuccess(c, nil)
}
