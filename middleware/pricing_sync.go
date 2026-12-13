package middleware

import (
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// PricingSyncAuth is installed only on the two inbound price-protocol routes.
func PricingSyncAuth(c *gin.Context) {
	token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	source := c.GetHeader("X-Pricing-Source")
	if !ok || len(c.Request.Header.Values("Authorization")) != 1 || len(c.Request.Header.Values("X-Pricing-Source")) != 1 {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	allowed, err := model.AuthorizePriceSync(c.Request.Context(), token, source)
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	if !allowed {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	c.Set("pricing_source", source)
	c.Next()
}
