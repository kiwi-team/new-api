package router

import (
	"net/http"

	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"

	// Import oauth package to register providers via init()
	_ "github.com/QuantumNous/new-api/oauth"

	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
)

func SetApiRouter(router *gin.Engine) {
	pricing := router.Group("/api/sync/pricing", middleware.RouteTag("api"), middleware.GlobalAPIRateLimit(), middleware.PricingSyncAuth)
	pricing.GET("/capabilities", controller.PriceCapabilities)
	pricing.POST("/apply", controller.ApplyPricingPublication)
	media := router.Group("/api/storage/media", middleware.RouteTag("api"), middleware.GlobalAPIRateLimit())
	media.GET("/:target/*key", controller.ObjectStorageMedia)
	media.HEAD("/:target/*key", controller.ObjectStorageMedia)
	apiRouter := router.Group("/api")
	apiRouter.Use(middleware.RouteTag("api"))
	apiRouter.Use(gzip.Gzip(gzip.DefaultCompression))
	apiRouter.Use(middleware.AccessTokenAudit())
	apiRouter.Use(middleware.BodyStorageCleanup()) // 清理请求体存储
	apiRouter.Use(middleware.GlobalAPIRateLimit())
	anonymousRequestBodyLimit := middleware.AnonymousRequestBodyLimit()
	{
		apiRouter.GET("/setup", controller.GetSetup)
		apiRouter.POST("/setup", anonymousRequestBodyLimit, controller.PostSetup)
		apiRouter.GET("/status", controller.GetStatus)
		apiRouter.GET("/uptime/status", controller.GetUptimeKumaStatus)
		apiRouter.GET("/models", middleware.UserAuth(), controller.DashboardListModels)
		apiRouter.GET("/status/test", middleware.AdminAuth(), controller.TestStatus)
		apiRouter.GET("/notice", controller.GetNotice)
		apiRouter.GET("/user-agreement", controller.GetUserAgreement)
		apiRouter.GET("/privacy-policy", controller.GetPrivacyPolicy)
		apiRouter.GET("/about", controller.GetAbout)
		//apiRouter.GET("/midjourney", controller.GetMidjourney)
		apiRouter.GET("/home_page_content", controller.GetHomePageContent)
		apiRouter.GET("/pricing", middleware.DisableCache(), middleware.HeaderNavModuleAuth("pricing"), controller.GetPricing)
		apiRouter.PUT("/pricing/model", middleware.RootAuth(), controller.UpdateModelPricing)
		apiRouter.DELETE("/pricing/model", middleware.RootAuth(), controller.DeleteModelPricing)
		apiRouter.POST("/pricing/model/migrate-tiered", middleware.RootAuth(), controller.MigrateTieredModelPricing)
		perfMetricsRoute := apiRouter.Group("/perf-metrics")
		perfMetricsRoute.Use(middleware.DisableCache(), middleware.HeaderNavModulePublicOrUserAuth("pricing"))
		{
			perfMetricsRoute.GET("/summary", controller.GetPerfMetricsSummary)
			perfMetricsRoute.GET("", controller.GetPerfMetrics)
		}
		apiRouter.GET("/rankings", middleware.HeaderNavModuleAuth("rankings"), controller.GetRankings)
		apiRouter.GET("/verification", middleware.EmailVerificationRateLimit(), middleware.TurnstileCheck(), controller.SendEmailVerification)
		apiRouter.GET("/reset_password", middleware.CriticalRateLimit(), middleware.TurnstileCheck(), controller.SendPasswordResetEmail)
		apiRouter.POST("/user/reset", middleware.CriticalRateLimit(), anonymousRequestBodyLimit, controller.ResetPassword)
		// OAuth routes - specific routes must come before :provider wildcard
		apiRouter.POST("/oauth/state", middleware.CriticalRateLimit(), middleware.DisableCache(), middleware.TryUserAuth(), anonymousRequestBodyLimit, controller.GenerateOAuthCode)
		apiRouter.POST("/oauth/email/bind/start", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("account-security"), middleware.EmailVerificationRateLimit(), middleware.DisableCache(), controller.EmailBindStart)
		apiRouter.POST("/oauth/email/bind/resend", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("account-security"), middleware.EmailVerificationRateLimit(), middleware.DisableCache(), controller.EmailBindResend)
		apiRouter.POST("/oauth/email/bind", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("account-security"), middleware.DisableCache(), controller.EmailBind)
		// WeChat uses its existing authorization-code service.
		apiRouter.GET("/oauth/wechat", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.WeChatAuth)
		apiRouter.POST("/oauth/wechat/bind", middleware.UserAuth(), middleware.CriticalRateLimit(), controller.WeChatBind)
		apiRouter.GET("/oauth/telegram/login", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.TelegramLegacyAuth)
		apiRouter.POST("/oauth/telegram/bind/start", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.DisableCache(), controller.TelegramLegacyAuth)
		apiRouter.GET("/oauth/telegram/bind/:flow_token", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.TelegramLegacyAuth)
		// Standard OAuth providers (GitHub, Discord, OIDC, LinuxDO, Telegram) - unified route
		apiRouter.GET("/oauth/:provider", middleware.CriticalRateLimit(), middleware.DisableCache(), middleware.TryUserAuth(), controller.HandleOAuth)
		apiRouter.GET("/ratio_config", middleware.CriticalRateLimit(), controller.GetRatioConfig)

		apiRouter.POST("/stripe/webhook", anonymousRequestBodyLimit, controller.StripeWebhook)
		apiRouter.POST("/creem/webhook", anonymousRequestBodyLimit, controller.CreemWebhook)
		apiRouter.POST("/waffo/webhook", anonymousRequestBodyLimit, controller.WaffoWebhook)
		// :env separates test vs prod URLs so the operator can register each
		// in Pancake's matching webhook slot; handler enforces env match.
		apiRouter.POST("/waffo-pancake/webhook/:env", anonymousRequestBodyLimit, controller.WaffoPancakeWebhook)

		// Universal secure verification routes
		apiRouter.GET("/verify/methods", middleware.UserAuth(), middleware.DisableCache(), controller.GetVerificationMethods)
		apiRouter.POST("/verify", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.UniversalVerify)

		userRoute := apiRouter.Group("/user")
		{
			userRoute.POST("/auth/refresh", middleware.SessionCookieOriginGuard(), middleware.CriticalRateLimit(), middleware.DisableCache(), controller.RefreshAuth)
			userRoute.POST("/auth/logout", middleware.SessionCookieOriginGuard(), middleware.CriticalRateLimit(), middleware.DisableCache(), controller.AuthLogout)
			userRoute.POST("/register", middleware.CriticalRateLimit(), anonymousRequestBodyLimit, middleware.TurnstileCheck(), controller.Register)
			userRoute.GET("/login/encryption-key", middleware.DisableCache(), controller.GetPasswordEncryptionKey)
			userRoute.POST("/login", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, middleware.TurnstileCheck(), controller.Login)
			userRoute.POST("/login/2fa", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.Verify2FALogin)
			userRoute.POST("/login/verify", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.VerifyLogin)
			userRoute.POST("/login/passkey/begin", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.LoginPasskeyBegin)
			userRoute.POST("/login/passkey/finish", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.LoginPasskeyFinish)
			userRoute.POST("/passkey/login/begin", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.PasskeyLoginBegin)
			userRoute.POST("/passkey/login/finish", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.PasskeyLoginFinish)
			//userRoute.POST("/tokenlog", middleware.CriticalRateLimit(), controller.TokenLog)
			userRoute.POST("/epay/notify", anonymousRequestBodyLimit, controller.EpayNotify)
			userRoute.GET("/epay/notify", controller.EpayNotify)
			userRoute.GET("/groups", controller.GetUserGroups)

			selfRoute := userRoute.Group("/")
			selfRoute.Use(middleware.DisableCache(), middleware.UserAuth())
			{
				selfRoute.GET("/sessions", middleware.DisableCache(), controller.GetLoginSessions)
				selfRoute.DELETE("/sessions/:sid", middleware.DisableCache(), controller.DeleteLoginSession)
				selfRoute.POST("/sessions/revoke-others", middleware.DisableCache(), controller.RevokeOtherLoginSessions)
				selfRoute.GET("/self/groups", controller.GetUserGroups)
				selfRoute.GET("/self", controller.GetSelf)
				// 组织标签系统:登录后前端调一次拿菜单 + 顶栏模式,详见 org.md
				selfRoute.GET("/menu", controller.GetUserMenu)
				selfRoute.GET("/models", controller.GetUserModels)
				selfRoute.PUT("/self", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.UpdateSelf)
				selfRoute.DELETE("/self", middleware.DisableCache(), controller.DeleteSelf)
				accessTokenRoute := selfRoute.Group("/access_tokens")
				accessTokenRoute.Use(middleware.DisableCache())
				{
					accessTokenRoute.GET("", controller.ListAccessTokens)
					accessTokenRoute.GET("/catalog", controller.GetAccessTokenCatalog)
					accessTokenRoute.GET("/scopes", controller.GetAccessTokenScopes)
					accessTokenRoute.POST("", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), controller.CreateAccessToken)
					accessTokenRoute.PATCH("/:id", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), controller.UpdateAccessToken)
					accessTokenRoute.DELETE("/:id", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), controller.DeleteAccessToken)
					accessTokenRoute.DELETE("/legacy", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), controller.RevokeLegacyAccessToken)
				}
				selfRoute.GET("/passkey", controller.PasskeyStatus)
				selfRoute.POST("/passkey/register/begin", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.PasskeyRegisterBegin)
				selfRoute.POST("/passkey/register/finish", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.PasskeyRegisterFinish)
				selfRoute.POST("/passkey/verify/begin", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.PasskeyVerifyBegin)
				selfRoute.POST("/passkey/verify/finish", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.PasskeyVerifyFinish)
				selfRoute.DELETE("/passkey", middleware.DisableCache(), controller.PasskeyDelete)
				selfRoute.GET("/aff", controller.GetAffCode)
				selfRoute.GET("/topup/info", controller.GetTopUpInfo)
				selfRoute.GET("/topup/self", controller.GetUserTopUps)
				selfRoute.POST("/topup", middleware.CriticalRateLimit(), controller.TopUp)
				selfRoute.POST("/pay", middleware.CriticalRateLimit(), controller.RequestEpay)
				selfRoute.POST("/amount", controller.RequestAmount)
				selfRoute.POST("/stripe/pay", middleware.CriticalRateLimit(), controller.RequestStripePay)
				selfRoute.POST("/stripe/amount", controller.RequestStripeAmount)
				selfRoute.POST("/creem/pay", middleware.CriticalRateLimit(), controller.RequestCreemPay)
				selfRoute.POST("/waffo/amount", controller.RequestWaffoAmount)
				selfRoute.POST("/waffo/pay", middleware.CriticalRateLimit(), controller.RequestWaffoPay)
				selfRoute.POST("/waffo-pancake/amount", controller.RequestWaffoPancakeAmount)
				selfRoute.POST("/waffo-pancake/pay", middleware.CriticalRateLimit(), controller.RequestWaffoPancakePay)
				selfRoute.POST("/aff_transfer", middleware.UserCriticalRateLimit("aff-transfer"), controller.TransferAffQuota)
				selfRoute.PUT("/setting", controller.UpdateUserSetting)

				// 2FA routes
				selfRoute.GET("/2fa/status", controller.Get2FAStatus)
				selfRoute.POST("/2fa/setup", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.Setup2FA)
				selfRoute.POST("/2fa/enable", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.Enable2FA)
				selfRoute.POST("/2fa/disable", middleware.DisableCache(), controller.Disable2FA)
				selfRoute.POST("/2fa/backup_codes", middleware.DisableCache(), controller.RegenerateBackupCodes)

				// Check-in routes
				selfRoute.GET("/checkin", controller.GetCheckinStatus)
				selfRoute.POST("/checkin", middleware.TurnstileCheck(), controller.DoCheckin)

				// Custom OAuth bindings
				selfRoute.GET("/oauth/bindings", controller.GetUserOAuthBindings)
				selfRoute.DELETE("/oauth/bindings/:provider_id", controller.UnbindCustomOAuth)
			}

			adminRoute := userRoute.Group("/")
			adminRoute.Use(middleware.AdminAuth())
			{
				adminRoute.GET("/", controller.GetAllUsers)
				adminRoute.GET("/topup", controller.GetAllTopUps)
				adminRoute.POST("/topup/complete", controller.AdminCompleteTopUp)
				adminRoute.GET("/search", controller.SearchUsers)
				adminRoute.GET("/:id/oauth/bindings", controller.GetUserOAuthBindingsByAdmin)
				adminRoute.DELETE("/:id/oauth/bindings/:provider_id", controller.UnbindCustomOAuthByAdmin)
				adminRoute.DELETE("/:id/bindings/:binding_type", controller.AdminClearUserBinding)
				adminRoute.GET("/:id", controller.GetUser)
				adminRoute.POST("/", controller.CreateUser)
				adminRoute.POST("/manage", controller.ManageUser)
				adminRoute.PUT("/", controller.UpdateUser)
				adminRoute.DELETE("/:id", controller.DeleteUser)
				// 批量删除用户:root 专属(级联删除其 token 与用户记录)
				adminRoute.POST("/batch/delete", middleware.RootAuth(), controller.DeleteUserBatch)
				adminRoute.DELETE("/:id/reset_passkey", controller.AdminResetPasskey)

				// Admin 2FA routes
				adminRoute.GET("/2fa/stats", controller.Admin2FAStats)
				adminRoute.DELETE("/:id/2fa", controller.AdminDisable2FA)
			}
		}

		// /toio 登录注册入口：走这里注册的用户会被打上 toio_registered 标记
		// （见 controller.Register 对 /toio/register 的路径判断）。
		toioRoot := router.Group("/toio")
		toioRoot.Use(middleware.RouteTag("api"))
		toioRoot.Use(gzip.Gzip(gzip.DefaultCompression))
		toioRoot.Use(middleware.GlobalAPIRateLimit())
		{
			toioRoot.POST("/login", middleware.CriticalRateLimit(), middleware.TurnstileCheck(), controller.Login)
			toioRoot.POST("/register", middleware.CriticalRateLimit(), middleware.TurnstileCheck(), controller.Register)
		}

		// Subscription billing (plans, purchase, admin management)
		subscriptionRoute := apiRouter.Group("/subscription")
		subscriptionRoute.Use(middleware.UserAuth())
		{
			subscriptionRoute.GET("/plans", controller.GetSubscriptionPlans)
			subscriptionRoute.GET("/self", controller.GetSubscriptionSelf)
			subscriptionRoute.PUT("/self/preference", controller.UpdateSubscriptionPreference)
			subscriptionRoute.POST("/balance/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestBalancePay)
			subscriptionRoute.POST("/epay/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestEpay)
			subscriptionRoute.POST("/stripe/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestStripePay)
			subscriptionRoute.POST("/creem/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestCreemPay)
			subscriptionRoute.POST("/waffo-pancake/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestWaffoPancakePay)
		}
		subscriptionAdminRoute := apiRouter.Group("/subscription/admin")
		subscriptionAdminRoute.Use(middleware.AdminAuth())
		{
			subscriptionAdminRoute.GET("/plans", controller.AdminListSubscriptionPlans)
			subscriptionAdminRoute.POST("/plans", controller.AdminCreateSubscriptionPlan)
			subscriptionAdminRoute.PUT("/plans/:id", controller.AdminUpdateSubscriptionPlan)
			subscriptionAdminRoute.PATCH("/plans/:id", controller.AdminUpdateSubscriptionPlanStatus)
			subscriptionAdminRoute.POST("/bind", controller.AdminBindSubscription)
			subscriptionAdminRoute.POST("/plans/:id/subscriptions/reset", controller.AdminResetPlanSubscriptions)

			// User subscription management (admin)
			subscriptionAdminRoute.GET("/users/:id/subscriptions", controller.AdminListUserSubscriptions)
			subscriptionAdminRoute.POST("/users/:id/subscriptions", controller.AdminCreateUserSubscription)
			subscriptionAdminRoute.POST("/users/:id/subscriptions/reset", controller.AdminResetUserSubscriptionsByPlan)
			subscriptionAdminRoute.POST("/user_subscriptions/:id/invalidate", controller.AdminInvalidateUserSubscription)
			subscriptionAdminRoute.DELETE("/user_subscriptions/:id", controller.AdminDeleteUserSubscription)
		}

		// Subscription payment callbacks (no auth)
		apiRouter.POST("/subscription/epay/notify", anonymousRequestBodyLimit, controller.SubscriptionEpayNotify)
		apiRouter.GET("/subscription/epay/notify", controller.SubscriptionEpayNotify)
		apiRouter.GET("/subscription/epay/return", controller.SubscriptionEpayReturn)
		apiRouter.POST("/subscription/epay/return", anonymousRequestBodyLimit, controller.SubscriptionEpayReturn)
		optionRoute := apiRouter.Group("/option")
		optionRoute.Use(middleware.RootAuth())
		{
			optionRoute.GET("/", controller.GetOptions)
			optionRoute.GET("/object_storage", controller.GetObjectStorage)
			optionRoute.PUT("/object_storage", controller.ManageObjectStorage("save"))
			optionRoute.POST("/object_storage/test", controller.ManageObjectStorage("test"))
			optionRoute.POST("/object_storage/activate", controller.ManageObjectStorage("activate"))
			optionRoute.POST("/object_storage/disable", controller.ManageObjectStorage("disable"))
			optionRoute.POST("/records/search", controller.ListStoredOptions)
			optionRoute.POST("/records", controller.ChangeStoredOption)
			optionRoute.PUT("/records", controller.ChangeStoredOption)
			optionRoute.DELETE("/records", controller.ChangeStoredOption)
			optionRoute.GET("/request_policy", controller.GetRequestPolicy)
			optionRoute.PATCH("/request_policy", controller.UpdateRequestPolicy)
			optionRoute.PUT("/", controller.UpdateOption)
			optionRoute.PUT("/passkey/domains", controller.UpdatePasskeyDomains)
			optionRoute.GET("/model_pricing", controller.GetModelPricingConfig)
			optionRoute.GET("/model_pricing/issues", controller.GetModelPricingIssues)
			optionRoute.PATCH("/model_pricing", controller.UpdateModelPricingConfig)
			optionRoute.POST("/model_pricing/convert", controller.PreviewModelPricingConversion)
			optionRoute.POST("/model_pricing/preview", controller.PreviewModelPricing)
			optionRoute.POST("/payment_compliance", controller.ConfirmPaymentCompliance)
			optionRoute.GET("/channel_affinity_cache", controller.GetChannelAffinityCacheStats)
			optionRoute.DELETE("/channel_affinity_cache", controller.ClearChannelAffinityCache)
			optionRoute.POST("/rest_model_ratio", controller.ResetModelRatio)
			//optionRoute.POST("/migrate_console_setting", controller.MigrateConsoleSetting) // 用于迁移检测的旧键，下个版本会删除
			// Import/Export options
			optionRoute.GET("/export", controller.ExportOptionsCSV)
			optionRoute.POST("/import", controller.ImportOptionsCSV)

			optionRoute.GET("/waffo-pancake/catalog", controller.ListWaffoPancakeCatalog)
			optionRoute.POST("/waffo-pancake/pair", controller.CreateWaffoPancakePair)
			optionRoute.POST("/waffo-pancake/save", controller.SaveWaffoPancake)
			optionRoute.POST("/waffo-pancake/subscription-product", controller.CreateWaffoPancakeSubscriptionProduct)
			optionRoute.GET("/waffo-pancake/subscription-product-options", controller.ListWaffoPancakeSubscriptionProductOptions)
		}

		// Custom OAuth provider management (admin only)
		customOAuthRoute := apiRouter.Group("/custom-oauth-provider")
		customOAuthRoute.Use(middleware.RootAuth())
		{
			customOAuthRoute.POST("/discovery", controller.FetchCustomOAuthDiscovery)
			customOAuthRoute.GET("/", controller.GetCustomOAuthProviders)
			customOAuthRoute.GET("/:id", controller.GetCustomOAuthProvider)
			customOAuthRoute.POST("/", controller.CreateCustomOAuthProvider)
			customOAuthRoute.PUT("/:id", controller.UpdateCustomOAuthProvider)
			customOAuthRoute.DELETE("/:id", controller.DeleteCustomOAuthProvider)
		}
		performanceRoute := apiRouter.Group("/performance")
		performanceRoute.Use(middleware.RootAuth())
		{
			performanceRoute.GET("/stats", controller.GetPerformanceStats)
			performanceRoute.DELETE("/disk_cache", controller.ClearDiskCache)
			performanceRoute.POST("/reset_stats", controller.ResetPerformanceStats)
			performanceRoute.POST("/gc", controller.ForceGC)
			performanceRoute.GET("/logs", controller.GetLogFiles)
			performanceRoute.DELETE("/logs", controller.CleanupLogFiles)
		}
		ratioSyncRoute := apiRouter.Group("/ratio_sync")
		ratioSyncRoute.Use(middleware.RootAuth())
		{
			ratioSyncRoute.GET("/channels", controller.GetSyncableChannels)
			ratioSyncRoute.POST("/fetch", controller.FetchUpstreamRatios)
		}
		taskPluginRoute := apiRouter.Group("/plugin/task")
		taskPluginRoute.Use(middleware.RootAuth())
		{
			taskPluginRoute.GET("", controller.ListTaskPlugins)
			taskPluginRoute.POST("", controller.UploadTaskPlugin)
			taskPluginRoute.PUT("", controller.UploadTaskPlugin)
			taskPluginRoute.GET("/runtime/status", controller.GetTaskPluginRuntime)
			taskPluginRoute.GET("/marketplace/sources", controller.GetTaskPluginMarketplaceSources)
			taskPluginRoute.PUT("/marketplace/sources", controller.UpdateTaskPluginMarketplaceSources)
			taskPluginRoute.GET("/:key", controller.GetTaskPlugin)
			taskPluginRoute.GET("/:key/icon", controller.GetTaskPluginIcon)
			taskPluginRoute.GET("/:key/versions", controller.GetTaskPluginVersions)
			taskPluginRoute.POST("/:key/activate", controller.ActivateTaskPlugin)
			taskPluginRoute.POST("/:key/status", controller.SetTaskPluginStatus)
			taskPluginRoute.POST("/:key/dryrun", controller.DryRunTaskPlugin)
			taskPluginRoute.DELETE("/:key/versions/:version", controller.DeleteTaskPluginVersion)
		}
		handlePermissionRoute(apiRouter.Group("", middleware.ChannelAuth()), http.MethodGet, "/task_plugin_options", authz.TaskPluginBind, controller.GetTaskPluginOptions)
		// Channel editors read the instances to bind them; changing them is
		// plugin management, as installing a plugin is.
		handlePermissionRoute(apiRouter.Group("", middleware.AdminAuth()), http.MethodGet, "/request_plugin/instances", authz.TaskPluginBind, controller.GetRequestPluginInstances)
		requestPluginRoute := apiRouter.Group("/request_plugin")
		requestPluginRoute.Use(middleware.RootAuth())
		{
			requestPluginRoute.PUT("/instances", controller.UpdateRequestPluginInstances)
			requestPluginRoute.POST("/dry_run", controller.DryRunRequestPlugins)
		}
		registerChannelRoutes(apiRouter)
		registerAuthzRoutes(apiRouter)
		registerAlertRoutes(apiRouter)
		tokenRoute := apiRouter.Group("/token")
		tokenRoute.Use(middleware.UserAuth())
		tokenRoute.Use(middleware.TokenOperationAudit())
		{
			tokenRoute.GET("/", controller.GetAllTokens)
			tokenRoute.GET("/search", middleware.SearchRateLimit(), controller.SearchTokens)
			tokenRoute.GET("/auto-groups", controller.GetTokenAutoGroups)
			tokenRoute.GET("/:id", controller.GetToken)
			tokenRoute.POST("/:id/key", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.GetTokenKey)
			tokenRoute.POST("/", controller.AddToken)
			tokenRoute.PUT("/", controller.UpdateToken)
			tokenRoute.DELETE("/:id", controller.DeleteToken)
			tokenRoute.POST("/batch", controller.DeleteTokenBatch)
			tokenRoute.POST("/batch/group", controller.BatchSetTokenGroup)
			tokenRoute.POST("/batch/models", controller.BatchAppendTokenModels)
			tokenRoute.POST("/batch/keys", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.GetTokenKeysBatch)
		}

		usageRoute := apiRouter.Group("/usage")
		usageRoute.Use(middleware.CORS(), middleware.CriticalRateLimit())
		{
			tokenUsageRoute := usageRoute.Group("/token")
			tokenUsageRoute.Use(middleware.TokenAuthReadOnly())
			{
				tokenUsageRoute.GET("/", controller.GetTokenUsage)
			}
		}

		redemptionRoute := apiRouter.Group("/redemption")
		redemptionRoute.Use(middleware.AdminAuth())
		{
			redemptionRoute.GET("/", controller.GetAllRedemptions)
			redemptionRoute.GET("/error-logs", middleware.RootAuth(), controller.GetAllErrorLogs)
			redemptionRoute.GET("/search", controller.SearchRedemptions)
			redemptionRoute.GET("/:id", controller.GetRedemption)
			redemptionRoute.POST("/", controller.AddRedemption)
			redemptionRoute.POST("/batch", controller.DeleteRedemptionBatch)
			redemptionRoute.PUT("/", controller.UpdateRedemption)
			redemptionRoute.DELETE("/invalid", controller.DeleteInvalidRedemption)
			redemptionRoute.DELETE("/:id", controller.DeleteRedemption)
		}
		handlePermissionRoute(apiRouter.Group("", middleware.DisableCache(), middleware.AdminAuth()), http.MethodGet, "/audit", authz.AuditRead, controller.GetAuditLogs)
		apiRouter.GET("/audit/self", middleware.DisableCache(), middleware.UserAuth(), controller.GetAuditLogs)
		logRoute := apiRouter.Group("/log")
		logRoute.GET("/", middleware.AdminAuth(), controller.GetAllLogs)
		logRoute.GET("/error-logs", middleware.RootAuth(), controller.GetAllErrorLogs)
		logRoute.GET("/error-logs/summary", middleware.RootAuth(), controller.GetErrorLogSummary)
		logRoute.GET("/error-logs/:id/body", middleware.RootAuth(), controller.GetErrorLogBody)
		logRoute.GET("/error-logs/:id/timing", middleware.RootAuth(), controller.GetErrorLogTiming)
		logRoute.DELETE("/", middleware.AdminAuth(), controller.DeleteHistoryLogs)
		// Legacy synchronous direct-delete route used only by the classic frontend.
		// TODO: remove once the classic frontend is removed; the default frontend uses /system-task/log-cleanup.
		logRoute.GET("/stat", middleware.AdminAuth(), controller.GetLogsStat)
		logRoute.GET("/self/stat", middleware.UserAuth(), controller.GetLogsSelfStat)
		logRoute.GET("/channel_affinity_usage_cache", middleware.AdminAuth(), controller.GetChannelAffinityUsageCacheStats)
		logRoute.GET("/search", middleware.AdminAuth(), controller.SearchAllLogs)
		logRoute.GET("/self", middleware.UserAuth(), controller.GetUserLogs)
		logRoute.GET("/export/stream", middleware.AdminAuth(), controller.ExportAllLogs)
		logRoute.GET("/self/export", middleware.UserAuth(), controller.ExportUserLogs)
		logRoute.GET("/self/search", middleware.UserAuth(), middleware.SearchRateLimit(), controller.SearchUserLogs)

		dataRoute := apiRouter.Group("/data")
		dataRoute.GET("/perf-metrics/summary", middleware.DisableCache(), middleware.AdminAuth(), controller.GetDashboardPerfMetricsSummary)
		dataRoute.GET("/", middleware.AdminAuth(), controller.GetAllQuotaDates)
		dataRoute.GET("/users", middleware.AdminAuth(), controller.GetQuotaDatesByUser)
		dataRoute.GET("/self", middleware.UserAuth(), controller.GetUserQuotaDates)
		dataRoute.GET("/flow", middleware.AdminAuth(), controller.GetAllFlowQuotaDates)
		dataRoute.GET("/flow/self", middleware.UserAuth(), controller.GetUserFlowQuotaDates)
		dataRoute.GET("/statistics", middleware.MixRouterAuth(), controller.GetQuotaDataStatistics)
		dataRoute.GET("/statistics/export", middleware.MixRouterAuth(), controller.ExportQuotaDataStatistics)
		dataRoute.GET("/channel-statistics", middleware.AdminAuth(), controller.GetChannelQuotaStatistics)
		dataRoute.GET("/model-usage-analysis", middleware.UserAuth(), controller.GetModelUsageAnalysis)
		usageAdjustmentRoute := dataRoute.Group("/model-usage-analysis/adjustments")
		usageAdjustmentRoute.Use(middleware.AdminAuth())
		{
			usageAdjustmentRoute.GET("/day", controller.GetUsageDayAdjustmentSnapshot)
			usageAdjustmentRoute.POST("", controller.CreateUsageAdjustment)
			usageAdjustmentRoute.POST("/:id/revert", controller.RevertUsageAdjustment)
		}
		dataRoute.GET("/channel-monitor", middleware.RootAuth(), controller.GetChannelMonitor)
		dataRoute.GET("/project-names", middleware.MixRouterAuth(), controller.GetDistinctProjectNames)
		dataRoute.GET("/token-list", middleware.MixRouterAuth(), controller.GetTokenListForStatistics)
		dataRoute.GET("/channel-list", middleware.RootAuth(), controller.GetQuotaStatisticsChannelList)
		// /api/toio/data/* 路由已删除(组织标签系统替代,详见 org.md)。
		// 同源能力通过 /api/data/statistics 等接口提供,数据范围由 ComputeOrgScope 计算。
		systemTaskRoute := apiRouter.Group("/system-task")
		systemTaskRoute.Use(middleware.RootAuth())
		{
			systemTaskRoute.POST("/log-cleanup", controller.CreateLogCleanupSystemTask)
			systemTaskRoute.GET("/list", controller.ListSystemTasks)
			systemTaskRoute.DELETE("/history", controller.DeleteSystemTaskHistory)
			systemTaskRoute.GET("/current", controller.GetCurrentSystemTask)
			systemTaskRoute.GET("/:task_id", controller.GetSystemTask)
		}
		systemInfoRoute := apiRouter.Group("/system-info")
		systemInfoRoute.Use(middleware.RootAuth())
		{
			systemInfoRoute.GET("/instances", controller.ListSystemInstances)
			systemInfoRoute.GET("/sync", controller.GetNodeSync)
			systemInfoRoute.DELETE("/stale-instances", controller.DeleteStaleSystemInstances)
			systemInfoRoute.DELETE("/instances/:node_name", controller.DeleteStaleSystemInstance)
		}

		logRoute.Use(middleware.CORS(), middleware.CriticalRateLimit())
		{
			logRoute.GET("/token", middleware.TokenAuthReadOnly(), controller.GetLogByKey)
		}

		logRootRoute := apiRouter.Group("/log")
		logRootRoute.Use(middleware.RootAuth())
		{
			logRootRoute.GET("/export", controller.ExportLogsCSV)
			logRootRoute.GET("/error-logs/export", controller.ExportErrorLogsCSV)
			logRootRoute.GET("/:id/request", controller.GetLogRequest)
			logRootRoute.GET("/:id/response", controller.GetLogResponse)
			// header 仅 root 可查；同组复用 RootAuth 中间件
			logRootRoute.GET("/:id/header", controller.GetLogHeader)
			logRootRoute.GET("/error-logs/:id/header", controller.GetErrorLogHeader)
		}
		groupRoute := apiRouter.Group("/group")
		groupRoute.Use(middleware.AdminAuth())
		{
			groupRoute.GET("/", controller.GetGroups)
		}

		// 组织清单只读接口:root 在用户编辑下拉里用。详见 org.md (constant/org.go 是唯一权威)
		orgRoute := apiRouter.Group("/orgs")
		orgRoute.Use(middleware.RootAuth())
		{
			orgRoute.GET("/", controller.GetOrgs)
		}

		prefillGroupRoute := apiRouter.Group("/prefill_group")
		prefillGroupRoute.Use(middleware.AdminAuth())
		{
			prefillGroupRoute.GET("/", controller.GetPrefillGroups)
			prefillGroupRoute.POST("/", controller.CreatePrefillGroup)
			prefillGroupRoute.PUT("/", controller.UpdatePrefillGroup)
			prefillGroupRoute.DELETE("/:id", controller.DeletePrefillGroup)
		}

		mjRoute := apiRouter.Group("/mj")
		mjRoute.GET("/self", middleware.UserAuth(), controller.GetUserMidjourney)
		mjRoute.GET("/", middleware.AdminAuth(), controller.GetAllMidjourney)

		taskRoute := apiRouter.Group("/task")
		{
			taskRoute.GET("/self", middleware.UserAuth(), controller.GetUserTask)
			taskRoute.GET("", middleware.AdminAuth(), controller.GetAllTask)
			taskRoute.GET("/:task_id/artifacts", middleware.UserAuth(), controller.GetDashboardTaskArtifacts)
		}

		vendorRoute := apiRouter.Group("/vendors")
		vendorRoute.Use(middleware.AdminAuth())
		{
			vendorRoute.POST("/operations/preview", controller.PreviewVendorOperation)
			vendorRoute.POST("/operations", controller.ApplyVendorOperation)
			vendorRoute.GET("/", controller.GetAllVendors)
			vendorRoute.GET("/search", controller.SearchVendors)
			vendorRoute.GET("/:id", controller.GetVendorMeta)
			vendorRoute.POST("/", controller.CreateVendorMeta)
			vendorRoute.PUT("/", controller.UpdateVendorMeta)
			vendorRoute.DELETE("/:id", controller.DeleteVendorMeta)
		}

		modelsRoute := apiRouter.Group("/models")
		modelsRoute.Use(middleware.AdminAuth())
		{
			modelsRoute.GET("/sync_upstream/preview", controller.SyncUpstreamPreview)
			modelsRoute.POST("/sync_upstream", controller.SyncUpstreamModels)
			modelsRoute.POST("/delete", controller.BatchDeleteModelMeta)
			modelsRoute.GET("/missing", controller.GetMissingModels)
			modelsRoute.GET("/square_usage", controller.GetModelSquareUsage)
			modelsRoute.GET("/", controller.GetAllModelsMeta)
			modelsRoute.GET("/search", controller.SearchModelsMeta)
			modelsRoute.GET("/:id", controller.GetModelMeta)
			modelsRoute.POST("/", controller.CreateModelMeta)
			modelsRoute.PUT("/", controller.UpdateModelMeta)
			modelsRoute.DELETE("/:id", controller.DeleteModelMeta)
		}

		fileRoute := apiRouter.Group("/file")
		fileRoute.Use(middleware.AdminAuth())
		{
			fileRoute.POST("/upload", controller.UploadFile)
		}
		// Deployments (model deployment management)
		deploymentsRoute := apiRouter.Group("/deployments")
		deploymentsRoute.Use(middleware.AdminAuth())
		{
			deploymentsRoute.GET("/settings", controller.GetModelDeploymentSettings)
			deploymentsRoute.POST("/settings/test-connection", controller.TestIoNetConnection)
			deploymentsRoute.GET("/", controller.GetAllDeployments)
			deploymentsRoute.GET("/search", controller.SearchDeployments)
			deploymentsRoute.POST("/test-connection", controller.TestIoNetConnection)
			deploymentsRoute.GET("/hardware-types", controller.GetHardwareTypes)
			deploymentsRoute.GET("/locations", controller.GetLocations)
			deploymentsRoute.GET("/available-replicas", controller.GetAvailableReplicas)
			deploymentsRoute.POST("/price-estimation", controller.GetPriceEstimation)
			deploymentsRoute.GET("/check-name", controller.CheckClusterNameAvailability)
			deploymentsRoute.POST("/", controller.CreateDeployment)

			deploymentsRoute.GET("/:id", controller.GetDeployment)
			deploymentsRoute.GET("/:id/logs", controller.GetDeploymentLogs)
			deploymentsRoute.GET("/:id/containers", controller.ListDeploymentContainers)
			deploymentsRoute.GET("/:id/containers/:container_id", controller.GetContainerDetails)
			deploymentsRoute.PUT("/:id", controller.UpdateDeployment)
			deploymentsRoute.PUT("/:id/name", controller.UpdateDeploymentName)
			deploymentsRoute.POST("/:id/extend", controller.ExtendDeployment)
			deploymentsRoute.DELETE("/:id", controller.DeleteDeployment)
		}

		// UID 预算管理:从 AdminAuth 降到 UserAuth + PageAuth(client_user_quota)。
		// PageAuth 让系统 admin/root bypass 通过(看全局),mt-admin 走 GetUserMenu 命中此页;
		// controller 内部按 ComputeOrgScope 加 WHERE 过滤数据范围。详见 org.md。
		cuQuotaRoute := apiRouter.Group("/cliend_user_quota")
		cuQuotaRoute.Use(middleware.UserAuth(), middleware.PageAuth(service.PageClientUserQuota))
		{
			cuQuotaRoute.GET("/", controller.GetAllCliendUserQuota)
			cuQuotaRoute.GET("/search", controller.SearchCliendUserQuota)
			cuQuotaRoute.GET("/export", controller.ExportCliendUserQuotaCSV)
			cuQuotaRoute.GET("/logs", controller.GetCliendUserQuotaLogs)
			cuQuotaRoute.GET("/project-allocations", controller.GetCliendUserProjectAllocations)
			cuQuotaRoute.GET("/batch-project-budget", controller.GetBatchProjectBudgetSummary)
			cuQuotaRoute.GET("/:id", controller.GetCliendUserQuota)
			cuQuotaRoute.POST("/", controller.CreateCliendUserQuota)
			cuQuotaRoute.PUT("/", controller.UpdateCliendUserQuota)
			cuQuotaRoute.DELETE("/:id", controller.DeleteCliendUserQuota)
		}

		// 项目预算管理:从 AdminAuth 降到 UserAuth + PageAuth(project)。
		// PageAuth 让系统 admin/root bypass,mt-admin 命中此页;controller 按 ComputeOrgScope 过滤。
		projectRoute := apiRouter.Group("/project")
		projectRoute.Use(middleware.UserAuth(), middleware.PageAuth(service.PageProject))
		{
			projectRoute.GET("/dashboard", controller.GetProjectDashboard)
			projectRoute.GET("/:id/allocations", controller.GetProjectAllocations)
			projectRoute.POST("/:id/allocation", controller.CreateOrUpdateAllocation)
			projectRoute.GET("/:id/statistics", controller.GetProjectStatistics)
			projectRoute.PUT("/:id/status", controller.UpdateProjectStatus)
			projectRoute.PUT("/:id/active-plan", controller.SetActivePlan)
			projectRoute.PUT("/:id", controller.UpdateProject)
			// Allocation plan routes
			projectRoute.GET("/:id/plans", controller.GetProjectPlans)
			projectRoute.POST("/:id/plan", controller.CreateProjectPlan)
			projectRoute.PUT("/plan/:planId", controller.UpdateProjectPlan)
			projectRoute.DELETE("/plan/:planId", controller.DeleteProjectPlan)
			projectRoute.GET("/plan/:planId/allocations", controller.GetPlanAllocations)
			projectRoute.POST("/plan/:planId/allocation", controller.CreateOrUpdatePlanAllocation)
			projectRoute.POST("/allocation/:allocationId/clear", controller.ClearAllocationBudget)
		}
		projectsRoute := apiRouter.Group("/projects")
		projectsRoute.Use(middleware.UserAuth(), middleware.PageAuth(service.PageProject))
		{
			projectsRoute.GET("/", controller.GetProjects)
		}
		// Single project creation route
		apiRouter.POST("/project", middleware.UserAuth(), middleware.PageAuth(service.PageProject), controller.CreateProject)

		// Root-only import/export
		adminRootRoute := apiRouter.Group("/admin")
		adminRootRoute.Use(middleware.RootAuth())
		{
			refunds := adminRootRoute.Group("/uid-refunds", middleware.DisableCache())
			refunds.GET("/history", controller.GetUIDRefundHistory)
			refunds.POST("/preview", controller.PreviewUIDRefund)
			refunds.POST("/commit", middleware.CriticalRateLimit(), controller.CommitUIDRefund)
			adminRootRoute.GET("/export/users", controller.ExportUsersCSV)
			adminRootRoute.GET("/export/tokens", controller.ExportTokensCSV)
			adminRootRoute.GET("/export/channels", controller.ExportChannelsCSV)
			adminRootRoute.POST("/import/users", controller.ImportUsersCSV)
			adminRootRoute.POST("/import/tokens", controller.ImportTokensCSV)
			adminRootRoute.POST("/import/channels", controller.ImportChannelsCSV)
		}

		// Model Route Config - Root only
		modelRouteConfigRoute := apiRouter.Group("/model_route_config")
		modelRouteConfigRoute.Use(middleware.RootAuth())
		{
			modelRouteConfigRoute.GET("/", controller.GetAllModelRouteConfigs)
			modelRouteConfigRoute.GET("/search", controller.SearchModelRouteConfigs)
			modelRouteConfigRoute.GET("/:id", controller.GetModelRouteConfig)
			modelRouteConfigRoute.POST("/", controller.AddModelRouteConfig)
			modelRouteConfigRoute.PUT("/", controller.UpdateModelRouteConfig)
			modelRouteConfigRoute.DELETE("/:id", controller.DeleteModelRouteConfig)
			modelRouteConfigRoute.POST("/batch/delete", controller.BatchDeleteModelRouteConfigs)
			modelRouteConfigRoute.POST("/status", controller.UpdateModelRouteConfigStatus)
		}

		// Debug Module - Root only
		debugRoute := apiRouter.Group("/debug")
		debugRoute.Use(middleware.RootAuth())
		{
			debugRoute.GET("/request-preview-channels", controller.ListChatPreviewChannels)
			debugRoute.POST("/request-previews/channel/:id", controller.CreateChatRequestPreview)
			debugRoute.GET("/request-previews", controller.ListChatRequestPreviews)
			debugRoute.GET("/request-previews/:id", controller.ReadChatRequestPreview)
			debugRoute.GET("/request-previews/:id/body", controller.DownloadChatRequestPreview)
			// 渠道和 Key 信息
			debugRoute.GET("/channels", controller.GetDebugChannels)
			debugRoute.GET("/keys", controller.GetDebugKeys)
			debugRoute.GET("/tags", controller.GetDebugTags)

			// 调试配置
			debugRoute.GET("/configurations", controller.GetDebugConfigurations)
			debugRoute.GET("/configurations/:id", controller.GetDebugConfiguration)
			debugRoute.POST("/configurations", controller.CreateDebugConfiguration)
			debugRoute.PUT("/configurations/:id", controller.UpdateDebugConfiguration)
			debugRoute.DELETE("/configurations/:id", controller.DeleteDebugConfiguration)
			debugRoute.POST("/configurations/:id/execute", controller.ExecuteDebugConfiguration)

			// 直接执行调试请求
			debugRoute.POST("/execute", controller.ExecuteDebugRequest)
			debugRoute.POST("/execute/stream", controller.ExecuteDebugRequestStream)

			// 测试数据（模板的简化版，用于保存调试数据）
			debugRoute.GET("/test-data", controller.GetDebugTestData)
			debugRoute.POST("/test-data", controller.CreateDebugTestData)
			debugRoute.PUT("/test-data/:id", controller.UpdateDebugTestData)
			debugRoute.DELETE("/test-data/:id", controller.DeleteDebugTestData)

			// 调试模板
			debugRoute.GET("/templates", controller.GetDebugTemplates)
			debugRoute.GET("/templates/:id", controller.GetDebugTemplate)
			debugRoute.POST("/templates", controller.CreateDebugTemplate)
			debugRoute.PUT("/templates/:id", controller.UpdateDebugTemplate)
			debugRoute.DELETE("/templates/:id", controller.DeleteDebugTemplate)

			// 调试日志
			debugRoute.GET("/logs", controller.GetDebugLogs)
			debugRoute.GET("/logs/:id", controller.GetDebugLog)
			debugRoute.DELETE("/logs/:id", controller.DeleteDebugLog)
			debugRoute.POST("/logs/batch/tag", controller.BatchTagDebugLogs)
		}

		// 环境同步模块 - Root only
		syncRoute := apiRouter.Group("/sync")
		syncRoute.Use(middleware.RootAuth())
		{
			// 环境管理
			syncRoute.GET("/environments", controller.GetSyncEnvironments)
			syncRoute.GET("/environments/enabled", controller.GetEnabledSyncEnvironments)
			syncRoute.POST("/environments", controller.AddSyncEnvironment)
			syncRoute.PUT("/environments/:id", controller.UpdateSyncEnvironment)
			syncRoute.DELETE("/environments/:id", controller.DeleteSyncEnvironment)
			syncRoute.POST("/environments/:id/test", controller.TestSyncEnvironment)

			// 渠道同步
			syncRoute.POST("/channels/preview", controller.PreviewSyncChannels)
			syncRoute.POST("/channels", controller.SyncChannels)

			// 模型价格同步
			syncRoute.GET("/environments/:id/price-token", controller.ManageEnvironmentPriceToken)
			syncRoute.POST("/environments/:id/price-token", middleware.SessionCookieOriginGuard(), controller.ManageEnvironmentPriceToken)
			syncRoute.GET("/price-authorizations", controller.ManagePriceAuthorizations)
			syncRoute.PUT("/price-authorizations", middleware.SessionCookieOriginGuard(), controller.ManagePriceAuthorizations)
			syncRoute.GET("/pricing-targets", controller.PricingTargets)
			syncRoute.GET("/price-publications", controller.GetPricingDeliveries)
			syncRoute.POST("/price-publications", controller.UpdateModelPricingConfig)
			syncRoute.GET("/price-publications/:id", controller.GetPricingDeliveries)
			syncRoute.POST("/price-publications/:id/retry", controller.RetryPricingDelivery)

			// 同步历史
			syncRoute.GET("/logs", controller.GetSyncLogs)
		}

		// Settlement pricing routes
		settlementRoute := apiRouter.Group("/settlement")
		{
			// 结算配置只读 GET:wl-admin 可见(详见 org.md 4.2.2),系统 admin 自动 bypass
			settlementRoute.GET("/config",
				middleware.UserAuth(),
				middleware.PageAuth(service.PageSettlementConfigReadonly),
				controller.GetSettlementConfigs)

			// 结算配置写操作仍然 root only
			adminSettlementConfig := settlementRoute.Group("/config")
			adminSettlementConfig.Use(middleware.RootAuth())
			{
				adminSettlementConfig.GET("/all", controller.GetAllSettlementConfigsHandler)
				adminSettlementConfig.POST("", controller.CreateSettlementConfigHandler)
				adminSettlementConfig.PUT("", controller.UpdateSettlementConfigHandler)
				adminSettlementConfig.DELETE("/:id", controller.DeleteSettlementConfigHandler)
				adminSettlementConfig.POST("/batch", controller.BatchImportSettlementConfigs)
			}

			// User query endpoints (UserAuth)
			settlementRoute.GET("/config/self", middleware.UserAuth(), controller.GetSelfSettlementConfigs)
			settlementRoute.GET("/bill/self", middleware.UserAuth(), controller.GetSelfSettlementBill)
			settlementRoute.GET("/bill/self/export", middleware.UserAuth(), controller.SelfExportSettlementBillCSV)
			// 账单页 key 筛选下拉框数据源:root 查全部用户的 key,普通用户只查自己的
			settlementRoute.GET("/bill/tokens", middleware.UserAuth(), controller.GetSettlementBillTokenOptions)

			// 账单 admin 端:wl-admin 也能调,controller 内部按 ComputeOrgScope 过滤 user_id
			adminBill := settlementRoute.Group("/bill/admin")
			adminBill.Use(middleware.UserAuth(), middleware.PageAuth(service.PageBill))
			{
				adminBill.GET("", controller.AdminGetSettlementBill)
				adminBill.GET("/export", controller.AdminExportSettlementBillCSV)
			}
		}
	}
}
