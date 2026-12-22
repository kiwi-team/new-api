package middleware

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

// ChannelAuth retains administrator audit and PAT checks. Suppliers have an
// independent allowlist, never an intermediate role in the privilege ladder.
func ChannelAuth() gin.HandlerFunc {
	return func(c *gin.Context) { authHelper(c, common.RoleChannelProvider) }
}

func providerChannelRoute(c *gin.Context) bool {
	switch c.Request.Method + " " + c.FullPath() {
	case "GET /api/channel/", "GET /api/channel/search", "GET /api/channel/:id",
		"GET /api/task_plugin_options", "GET /api/channel/default_base_urls",
		"POST /api/channel/:id/plugin_login", "POST /api/channel/:id/plugin_login/continue", "POST /api/channel/plugin_login/callback", "GET /api/channel/test/:id",
		"GET /api/channel/update_balance/:id", "GET /api/channel/fetch_models/:id",
		"POST /api/channel/", "PUT /api/channel/", "DELETE /api/channel/:id",
		"POST /api/channel/:id/status", "POST /api/channel/fetch_models", "POST /api/channel/multi_key/manage":
		return true
	}
	return false
}

func providerRouteAllowed(c *gin.Context, minRole int, token bool) bool {
	if minRole == common.RoleChannelProvider {
		return providerChannelRoute(c) && (!token || !requestAccessTokenLookup(c).legacy)
	}
	if minRole != common.RoleCommonUser || token {
		return false
	}
	switch c.Request.Method + " " + c.FullPath() {
	case "GET /api/user/self", "PUT /api/user/self", "GET /api/user/menu",
		"GET /api/user/sessions", "DELETE /api/user/sessions/:sid", "POST /api/user/sessions/revoke-others",
		"GET /api/user/access_tokens", "GET /api/user/access_tokens/catalog", "GET /api/user/access_tokens/scopes",
		"POST /api/user/access_tokens", "PATCH /api/user/access_tokens/:id", "DELETE /api/user/access_tokens/:id", "DELETE /api/user/access_tokens/legacy",
		"GET /api/verify/methods", "POST /api/verify", "GET /api/user/passkey", "DELETE /api/user/passkey",
		"POST /api/user/passkey/register/begin", "POST /api/user/passkey/register/finish",
		"POST /api/user/passkey/verify/begin", "POST /api/user/passkey/verify/finish",
		"GET /api/user/2fa/status", "POST /api/user/2fa/setup", "POST /api/user/2fa/enable",
		"POST /api/user/2fa/disable", "POST /api/user/2fa/backup_codes",
		"GET /api/user/oauth/bindings", "DELETE /api/user/oauth/bindings/:provider_id",
		"POST /api/oauth/email/bind/start", "POST /api/oauth/email/bind/resend", "POST /api/oauth/email/bind",
		"POST /api/oauth/wechat/bind", "POST /api/oauth/telegram/bind/start", "POST /api/oauth/telegram/bind":
		return true
	}
	return false
}
