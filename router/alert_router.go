package router

import (
	"net/http"

	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
)

func registerAlertRoutes(api *gin.RouterGroup) {
	managementLimit := middleware.UserCriticalRateLimit("alert-management")
	alerts := api.Group("/alerts")
	alerts.Use(middleware.UserAuth(), middleware.DisableCache(), requireAlertSchema)
	alerts.Use(alertRequestGuards(managementLimit)...)
	management := api.Group("/alerts", middleware.RootAuth(), middleware.DisableCache(), requireAlertSchema)
	management.Use(alertRequestGuards(managementLimit)...)
	management.GET("/settings", controller.GetAlertPolicy)
	management.PUT("/settings", controller.SetAlertPolicy)
	management.GET("/history", controller.ListAlertHistoryCleanup)
	management.POST("/history/cleanup", controller.RequestAlertHistoryCleanup)
	alerts.GET("/catalog", controller.AlertCatalog)
	alerts.GET("/rules", controller.ListAlertRules)
	management.POST("/rules", controller.SaveAlertRule)
	management.POST("/rules/preview", controller.PreviewAlertRule)
	management.POST("/rules/backtest", controller.PreviewAlertRule)
	management.POST("/rules/apply-template", controller.SaveAlertRule)
	alerts.GET("/rules/:id", controller.GetAlertRule)
	alerts.GET("/rules/:id/impact", controller.AlertActionImpact)
	alerts.GET("/rules/:id/report", controller.QueryAlertReport)
	management.PATCH("/rules/:id", controller.SaveAlertRule)
	management.DELETE("/rules/:id", controller.DeleteAlertRule)
	management.POST("/rules/:id/pause", controller.SetAlertRulePaused)
	management.POST("/rules/:id/resume", controller.SetAlertRulePaused)
	alerts.GET("/targets", controller.ListAlertTargets)
	management.POST("/targets/import-notification", controller.ImportAlertNotification)
	management.POST("/targets", controller.SaveAlertTarget)
	alerts.GET("/targets/:id", controller.GetAlertTarget)
	management.POST("/targets/:id/test", controller.TestAlertTarget)
	management.PATCH("/targets/:id", controller.SaveAlertTarget)
	management.DELETE("/targets/:id", controller.DeleteAlertTarget)
	alerts.GET("/events", controller.ListAlertEvents)
	alerts.GET("/events/:id", controller.GetAlertEvent)
	alerts.GET("/events/:id/jobs", controller.GetAlertEvent)
	alerts.GET("/incidents", controller.ListAlertIncidents)
	alerts.GET("/incidents/:id", controller.GetAlertIncident)
	alerts.POST("/jobs/:id/retry", controller.RetryAlertJob)
	alerts.GET("/holds", controller.ListAlertHolds)
	alerts.POST("/holds/:id/release", controller.ReleaseAlertHold)
	management.POST("/channels/:id/protection", controller.SetAlertChannelPolicy)
	alerts.POST("/incidents/:id/:operation", controller.HandleAlertIncident)
	alerts.GET("/engine-health", controller.GetAlertEngineHealth)
	alerts.GET("/channel-models", controller.AlertChannelModels)
	alerts.GET("/channels/:id/models", controller.GetAlertChannelModelControls)
	management.POST("/channels/:id/models/control", controller.SetAlertChannelModelControl)
}

func requireAlertSchema(c *gin.Context) {
	if !model.AlertSchemaReady() {
		c.Header("Retry-After", "5")
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Alert storage is initializing. Try again shortly."})
		return
	}
	c.Next()
}

// Keep body/origin validation before rate middleware: Gin middleware may call
// Next internally, so checking Origin after invoking a limiter is too late.
func alertRequestGuards(writeLimit gin.HandlerFunc) []gin.HandlerFunc {
	return []gin.HandlerFunc{
		func(c *gin.Context) {
			if c.Request.Body != nil {
				c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 128*1024)
			}
			if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead && !c.GetBool("use_access_token") {
				middleware.SessionCookieOriginGuard()(c)
				return
			}
			c.Next()
		},
		func(c *gin.Context) {
			if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
				writeLimit(c)
				return
			}
			c.Next()
		},
	}
}
