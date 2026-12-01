package controller

import (
	"errors"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

func GetModelPricingConfig(c *gin.Context) {
	snapshot, err := model.GetModelPricingSnapshot(c.QueryArray("model"))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, snapshot)
}

func GetModelPricingIssues(c *gin.Context) {
	issues, err := model.GetModelPricingIssues("")
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, issues)
}

func PreviewModelPricingConversion(c *gin.Context) {
	var request struct {
		ModelName string              `json:"model_name"`
		Pricing   model.PricingValues `json:"pricing"`
	}
	if err := common.DecodeJson(c.Request.Body, &request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}
	preview, err := model.PreviewModelPricingConversion(request.ModelName, request.Pricing)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, preview)
}

func PreviewModelPricing(c *gin.Context) {
	var request struct {
		ModelName string              `json:"model_name"`
		Pricing   model.PricingValues `json:"pricing"`
	}
	if err := common.DecodeJson(c.Request.Body, &request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}
	preview, err := model.PreviewModelPricing(request.ModelName, request.Pricing)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, model.ModelPricingDescription{
		Effective:      preview,
		CacheWriteMode: model.ResolveCacheWriteMode(request.ModelName, request.Pricing),
		BillingDetails: model.ResolveLegacyBillingDetails(request.ModelName, preview, request.Pricing),
	})
}

func UpdateModelPricingConfig(c *gin.Context) {
	var request struct {
		Changes []model.ModelPricingChange `json:"changes"`
		Publish *model.PricePublishOptions `json:"publish"`
	}
	if err := common.DecodeJsonBody(http.MaxBytesReader(c.Writer, c.Request.Body, 4<<20), &request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}
	id, err := model.SavePricingChanges(c.GetInt("id"), request.Changes, request.Publish, c.FullPath() == "/api/sync/price-publications")
	refreshPending := errors.Is(err, model.ErrPricingRefresh)
	if err != nil && !refreshPending {
		status := http.StatusBadRequest
		if errors.Is(err, model.ErrModelPricingConflict) {
			status = http.StatusConflict
		}
		c.JSON(status, gin.H{"success": false, "message": err.Error()})
		return
	}
	names := make([]string, 0, len(request.Changes))
	for _, change := range request.Changes {
		names = append(names, change.ModelName)
	}
	response := gin.H{"updated_models": names, "publication_id": id}
	audit := map[string]any{"models": names, "publication_id": id}
	if id > 0 {
		audit["environment_ids"] = request.Publish.EnvironmentIDs
		var deliveries []model.PricingDelivery
		if err := model.DB.Select("id,environment_id,model_name,operation,status").Where("publication_id = ?", id).Order("environment_id,id").Find(&deliveries).Error; err == nil {
			response["deliveries"] = deliveries
		}
	}
	recordManageAudit(c, "model.pricing.update", audit)
	if refreshPending {
		response["refresh_pending"] = true
		c.JSON(http.StatusAccepted, gin.H{"success": true, "data": response})
		return
	}
	common.ApiSuccess(c, response)
}
