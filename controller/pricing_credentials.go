package controller

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func priceCredentialError(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	key := "Operation failed"
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		status = http.StatusNotFound
	case errors.Is(err, model.ErrPricingGrantConflict):
		status, key = http.StatusConflict, err.Error()
	case errors.Is(err, model.ErrPricingGrantsInvalid), errors.Is(err, model.ErrPricingAddress):
		status, key = http.StatusBadRequest, err.Error()
	case errors.Is(err, model.ErrPricingTokenKey), errors.Is(err, model.ErrPricingTokenOpen):
		status, key = http.StatusServiceUnavailable, err.Error()
	}
	common.ApiErrorStatus(c, status, common.NewMessage(key))
}

func verifyPricingCredentialChange(c *gin.Context, id int, hash string) bool {
	context, err := common.Marshal(service.PricingCredentialContext{EnvironmentID: id, ChangeHash: hash})
	if err != nil {
		priceCredentialError(c, err)
		return false
	}
	return middleware.RequireSecurityProof(c, service.VerificationOperation{Scope: service.VerificationScopePricingCredential, Context: context}) != nil
}

// ManageEnvironmentPriceToken returns only registration metadata, never the bearer.
func ManageEnvironmentPriceToken(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.AbortWithStatus(400)
		return
	}
	env, err := model.GetSyncEnvironmentById(id)
	if err != nil {
		priceCredentialError(c, err)
		return
	}
	site, err := model.PricingSiteID()
	if err != nil {
		priceCredentialError(c, err)
		return
	}
	if c.Request.Method == http.MethodPost {
		var input struct {
			Version string `json:"version"`
		}
		if common.DecodeStrictJsonBody(http.MaxBytesReader(c.Writer, c.Request.Body, 4096), &input) != nil {
			common.ApiErrorStatus(c, 400, common.NewMessage("Invalid parameters"))
			return
		}
		if input.Version != env.PricingTokenVersion() {
			priceCredentialError(c, model.ErrPricingGrantConflict)
			return
		}
		if !verifyPricingCredentialChange(c, id, input.Version) {
			return
		}
		if err := env.GeneratePricingToken(c.Request.Context(), input.Version); err != nil {
			priceCredentialError(c, err)
			return
		}
		recordManageAudit(c, "pricing.token.generate", map[string]any{"environment_id": id})
	}
	grant, err := env.PricingRegistration(site)
	view := gin.H{"version": env.PricingTokenVersion(), "registration": grant, "configured": env.PricingTokenCiphertext != ""}
	if err != nil {
		if !errors.Is(err, model.ErrPricingTokenOpen) && !errors.Is(err, model.ErrPricingTokenKey) {
			priceCredentialError(c, err)
			return
		}
		view["error"] = err.Error() // Allow authorized rotation after a deployment key change.
	}
	common.ApiSuccess(c, view)
}

func ManagePriceAuthorizations(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ctx := c.Request.Context()
	if c.Request.Method == http.MethodPut {
		var input struct {
			Contents string `json:"contents"`
			Version  string `json:"version"`
		}
		if common.DecodeStrictJsonBody(http.MaxBytesReader(c.Writer, c.Request.Body, 512<<10), &input) != nil || len(input.Version) != 64 {
			common.ApiErrorStatus(c, 400, common.NewMessage("Invalid parameters"))
			return
		}
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(input.Version+"\n"+input.Contents)))
		if !verifyPricingCredentialChange(c, 0, hash) {
			return
		}
		if err := model.SavePricingGrants(ctx, input.Contents, input.Version); err != nil {
			priceCredentialError(c, err)
			return
		}
		recordManageAudit(c, "pricing.authorizations.update", map[string]any{"key": model.PricingTokensOption})
	}
	raw, err := model.PricingGrantConfig(ctx)
	if err != nil {
		priceCredentialError(c, err)
		return
	}
	// A manually entered or legacy row may contain unexpected secrets. Only
	// return validated registration fields, while permitting a protected repair.
	grants, err := model.ParsePricingGrants(raw)
	view := gin.H{"version": fmt.Sprintf("%x", sha256.Sum256([]byte(raw))), "registrations": grants}
	if err != nil {
		view["registrations"] = []model.PricingGrant{}
		view["error"] = model.ErrPricingGrantsInvalid.Error()
	}
	common.ApiSuccess(c, view)
}
