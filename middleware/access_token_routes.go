package middleware

import (
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
)

type accessTokenRuleKind int

const (
	// accessTokenRuleScope requires the token to carry scope.
	accessTokenRuleScope accessTokenRuleKind = iota + 1
	// accessTokenRuleAny accepts every valid scoped token; the handler applies
	// its own checks.
	accessTokenRuleAny
	// accessTokenRuleSession rejects every access token, legacy ones included.
	accessTokenRuleSession
	// Branch routes keep legacy access until retirement without granting new scopes.
	accessTokenRuleLegacy
)

type accessTokenRouteRule struct {
	kind  accessTokenRuleKind
	scope string
}

var (
	accessTokenAnyRule     = accessTokenRouteRule{kind: accessTokenRuleAny}
	accessTokenSessionRule = accessTokenRouteRule{kind: accessTokenRuleSession}
	accessTokenLegacyRule  = accessTokenRouteRule{kind: accessTokenRuleLegacy}
)

func accessTokenScopeRule(scope string) accessTokenRouteRule {
	return accessTokenRouteRule{kind: accessTokenRuleScope, scope: scope}
}

// accessTokenRouteRules declares the token rule of every dashboard route that
// is not guarded by RequirePermission, keyed by method and gin full path.
// Casbin-guarded routes declare themselves through
// DeclareAccessTokenPermissionRoute when they are registered.
var accessTokenRouteRules = map[string]accessTokenRouteRule{
	"GET /api/admin/uid-refunds/history":  accessTokenSessionRule,
	"POST /api/admin/uid-refunds/preview": accessTokenSessionRule,
	"POST /api/admin/uid-refunds/commit":  accessTokenSessionRule,

	"GET /api/option/object_storage":           accessTokenSessionRule,
	"PUT /api/option/object_storage":           accessTokenSessionRule,
	"POST /api/option/object_storage/test":     accessTokenSessionRule,
	"POST /api/option/object_storage/activate": accessTokenSessionRule,
	"POST /api/option/object_storage/disable":  accessTokenSessionRule,

	"GET /api/sync/environments/:id/price-token":   accessTokenSessionRule,
	"POST /api/sync/environments/:id/price-token":  accessTokenSessionRule,
	"GET /api/sync/price-authorizations":           accessTokenSessionRule,
	"PUT /api/sync/price-authorizations":           accessTokenSessionRule,
	"GET /api/sync/pricing-targets":                accessTokenScopeRule("option:read"),
	"GET /api/sync/price-publications":             accessTokenScopeRule("option:read"),
	"GET /api/sync/price-publications/:id":         accessTokenScopeRule("option:read"),
	"POST /api/sync/price-publications":            accessTokenScopeRule("option:write"),
	"POST /api/sync/price-publications/:id/retry":  accessTokenScopeRule("option:write"),
	"GET /api/alerts/settings":                     accessTokenSessionRule,
	"PUT /api/alerts/settings":                     accessTokenSessionRule,
	"GET /api/alerts/history":                      accessTokenSessionRule,
	"POST /api/alerts/history/cleanup":             accessTokenSessionRule,
	"GET /api/alerts/catalog":                      accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/rules":                        accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/rules/:id":                    accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/rules/:id/impact":             accessTokenSessionRule,
	"GET /api/alerts/rules/:id/report":             accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/targets":                      accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/targets/:id":                  accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/events":                       accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/events/:id":                   accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/events/:id/jobs":              accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/incidents":                    accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/incidents/:id":                accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/holds":                        accessTokenScopeRule("personal_alert:read"),
	"GET /api/alerts/engine-health":                accessTokenSessionRule,
	"GET /api/alerts/channels/:id/models":          accessTokenSessionRule,
	"POST /api/alerts/channels/:id/models/control": accessTokenSessionRule,
	"GET /api/alerts/channel-models":               accessTokenSessionRule,
	"POST /api/alerts/rules":                       accessTokenSessionRule,
	"PATCH /api/alerts/rules/:id":                  accessTokenSessionRule,
	"DELETE /api/alerts/rules/:id":                 accessTokenSessionRule,
	"POST /api/alerts/rules/backtest":              accessTokenSessionRule,
	"POST /api/alerts/rules/preview":               accessTokenSessionRule,
	"POST /api/alerts/rules/apply-template":        accessTokenSessionRule,
	"POST /api/alerts/rules/:id/pause":             accessTokenSessionRule,
	"POST /api/alerts/rules/:id/resume":            accessTokenSessionRule,
	"POST /api/alerts/targets":                     accessTokenSessionRule,
	"POST /api/alerts/targets/import-notification": accessTokenSessionRule,
	"PATCH /api/alerts/targets/:id":                accessTokenSessionRule,
	"DELETE /api/alerts/targets/:id":               accessTokenSessionRule,
	"POST /api/alerts/targets/:id/test":            accessTokenSessionRule,
	"POST /api/alerts/jobs/:id/retry":              accessTokenScopeRule("personal_alert:write"),
	"POST /api/alerts/incidents/:id/:operation":    accessTokenScopeRule("personal_alert:write"),
	"POST /api/alerts/holds/:id/release":           accessTokenScopeRule("personal_alert:write"),
	"POST /api/alerts/channels/:id/protection":     accessTokenSessionRule,
	// Branch-specific management routes have no delegated token scopes.
	// Keep browser sessions and legacy tokens until their existing retirement deadline.
	"DELETE /api/cliend_user_quota/:id":                          accessTokenLegacyRule,
	"DELETE /api/debug/configurations/:id":                       accessTokenLegacyRule,
	"DELETE /api/debug/logs/:id":                                 accessTokenLegacyRule,
	"DELETE /api/debug/templates/:id":                            accessTokenLegacyRule,
	"DELETE /api/debug/test-data/:id":                            accessTokenLegacyRule,
	"DELETE /api/log/":                                           accessTokenLegacyRule,
	"DELETE /api/model_route_config/:id":                         accessTokenLegacyRule,
	"DELETE /api/pricing/model":                                  accessTokenLegacyRule,
	"DELETE /api/project/plan/:planId":                           accessTokenLegacyRule,
	"DELETE /api/settlement/config/:id":                          accessTokenLegacyRule,
	"DELETE /api/sync/environments/:id":                          accessTokenLegacyRule,
	"GET /api/admin/export/channels":                             accessTokenLegacyRule,
	"GET /api/admin/export/tokens":                               accessTokenLegacyRule,
	"GET /api/admin/export/users":                                accessTokenLegacyRule,
	"GET /api/cliend_user_quota/":                                accessTokenLegacyRule,
	"GET /api/cliend_user_quota/:id":                             accessTokenLegacyRule,
	"GET /api/cliend_user_quota/batch-project-budget":            accessTokenLegacyRule,
	"GET /api/cliend_user_quota/export":                          accessTokenLegacyRule,
	"GET /api/cliend_user_quota/logs":                            accessTokenLegacyRule,
	"GET /api/cliend_user_quota/project-allocations":             accessTokenLegacyRule,
	"GET /api/cliend_user_quota/search":                          accessTokenLegacyRule,
	"GET /api/data/channel-list":                                 accessTokenLegacyRule,
	"GET /api/data/channel-monitor":                              accessTokenLegacyRule,
	"GET /api/data/channel-statistics":                           accessTokenLegacyRule,
	"GET /api/data/model-usage-analysis":                         accessTokenLegacyRule,
	"GET /api/data/model-usage-analysis/adjustments/day":         accessTokenLegacyRule,
	"GET /api/data/project-names":                                accessTokenLegacyRule,
	"GET /api/data/statistics":                                   accessTokenLegacyRule,
	"GET /api/data/statistics/export":                            accessTokenLegacyRule,
	"GET /api/data/token-list":                                   accessTokenLegacyRule,
	"GET /api/debug/request-preview-channels":                    accessTokenLegacyRule,
	"GET /api/debug/request-previews":                            accessTokenLegacyRule,
	"GET /api/debug/request-previews/:id":                        accessTokenLegacyRule,
	"GET /api/debug/request-previews/:id/body":                   accessTokenLegacyRule,
	"POST /api/debug/request-previews/channel/:id":               accessTokenLegacyRule,
	"GET /api/debug/channels":                                    accessTokenLegacyRule,
	"GET /api/debug/configurations":                              accessTokenLegacyRule,
	"GET /api/debug/configurations/:id":                          accessTokenLegacyRule,
	"GET /api/debug/keys":                                        accessTokenLegacyRule,
	"GET /api/debug/logs":                                        accessTokenLegacyRule,
	"GET /api/debug/logs/:id":                                    accessTokenLegacyRule,
	"GET /api/debug/tags":                                        accessTokenLegacyRule,
	"GET /api/debug/templates":                                   accessTokenLegacyRule,
	"GET /api/debug/templates/:id":                               accessTokenLegacyRule,
	"GET /api/debug/test-data":                                   accessTokenLegacyRule,
	"GET /api/log/:id/header":                                    accessTokenLegacyRule,
	"GET /api/log/:id/request":                                   accessTokenLegacyRule,
	"GET /api/log/:id/response":                                  accessTokenLegacyRule,
	"GET /api/log/error-logs":                                    accessTokenLegacyRule,
	"GET /api/log/error-logs/:id/body":                           accessTokenLegacyRule,
	"GET /api/log/error-logs/:id/header":                         accessTokenLegacyRule,
	"GET /api/log/error-logs/:id/timing":                         accessTokenLegacyRule,
	"GET /api/log/error-logs/export":                             accessTokenLegacyRule,
	"GET /api/log/error-logs/summary":                            accessTokenLegacyRule,
	"GET /api/model_route_config/":                               accessTokenLegacyRule,
	"GET /api/model_route_config/:id":                            accessTokenLegacyRule,
	"GET /api/model_route_config/search":                         accessTokenLegacyRule,
	"GET /api/option/export":                                     accessTokenLegacyRule,
	"GET /api/orgs/":                                             accessTokenLegacyRule,
	"GET /api/project/:id/allocations":                           accessTokenLegacyRule,
	"GET /api/project/:id/plans":                                 accessTokenLegacyRule,
	"GET /api/project/:id/statistics":                            accessTokenLegacyRule,
	"GET /api/project/dashboard":                                 accessTokenLegacyRule,
	"GET /api/project/plan/:planId/allocations":                  accessTokenLegacyRule,
	"GET /api/projects/":                                         accessTokenLegacyRule,
	"GET /api/redemption/error-logs":                             accessTokenLegacyRule,
	"GET /api/settlement/bill/admin":                             accessTokenLegacyRule,
	"GET /api/settlement/bill/admin/export":                      accessTokenLegacyRule,
	"GET /api/settlement/bill/self":                              accessTokenLegacyRule,
	"GET /api/settlement/bill/self/export":                       accessTokenLegacyRule,
	"GET /api/settlement/bill/tokens":                            accessTokenLegacyRule,
	"GET /api/settlement/config":                                 accessTokenLegacyRule,
	"GET /api/settlement/config/all":                             accessTokenLegacyRule,
	"GET /api/settlement/config/self":                            accessTokenLegacyRule,
	"GET /api/sync/environments":                                 accessTokenLegacyRule,
	"GET /api/sync/environments/enabled":                         accessTokenLegacyRule,
	"GET /api/sync/logs":                                         accessTokenLegacyRule,
	"GET /api/user/menu":                                         accessTokenLegacyRule,
	"POST /api/admin/import/channels":                            accessTokenLegacyRule,
	"POST /api/admin/import/tokens":                              accessTokenLegacyRule,
	"POST /api/admin/import/users":                               accessTokenLegacyRule,
	"POST /api/cliend_user_quota/":                               accessTokenLegacyRule,
	"POST /api/data/model-usage-analysis/adjustments":            accessTokenLegacyRule,
	"POST /api/data/model-usage-analysis/adjustments/:id/revert": accessTokenLegacyRule,
	"POST /api/debug/configurations":                             accessTokenLegacyRule,
	"POST /api/debug/configurations/:id/execute":                 accessTokenLegacyRule,
	"POST /api/debug/execute":                                    accessTokenLegacyRule,
	"POST /api/debug/execute/stream":                             accessTokenLegacyRule,
	"POST /api/debug/logs/batch/tag":                             accessTokenLegacyRule,
	"POST /api/debug/templates":                                  accessTokenLegacyRule,
	"POST /api/debug/test-data":                                  accessTokenLegacyRule,
	"POST /api/file/upload":                                      accessTokenLegacyRule,
	"POST /api/model_route_config/":                              accessTokenLegacyRule,
	"POST /api/model_route_config/batch/delete":                  accessTokenLegacyRule,
	"POST /api/model_route_config/status":                        accessTokenLegacyRule,
	"POST /api/option/import":                                    accessTokenLegacyRule,
	"POST /api/pricing/model/migrate-tiered":                     accessTokenLegacyRule,
	"POST /api/project":                                          accessTokenLegacyRule,
	"POST /api/project/:id/allocation":                           accessTokenLegacyRule,
	"POST /api/project/:id/plan":                                 accessTokenLegacyRule,
	"POST /api/project/allocation/:allocationId/clear":           accessTokenLegacyRule,
	"POST /api/project/plan/:planId/allocation":                  accessTokenLegacyRule,
	"POST /api/settlement/config":                                accessTokenLegacyRule,
	"POST /api/settlement/config/batch":                          accessTokenLegacyRule,
	"POST /api/sync/channels":                                    accessTokenLegacyRule,
	"POST /api/sync/channels/preview":                            accessTokenLegacyRule,
	"POST /api/sync/environments":                                accessTokenLegacyRule,
	"POST /api/sync/environments/:id/test":                       accessTokenLegacyRule,
	"POST /api/token/batch/group":                                accessTokenLegacyRule,
	"POST /api/token/batch/models":                               accessTokenLegacyRule,
	"POST /api/user/batch/delete":                                accessTokenLegacyRule,
	"PUT /api/cliend_user_quota/":                                accessTokenLegacyRule,
	"PUT /api/debug/configurations/:id":                          accessTokenLegacyRule,
	"PUT /api/debug/templates/:id":                               accessTokenLegacyRule,
	"PUT /api/debug/test-data/:id":                               accessTokenLegacyRule,
	"PUT /api/model_route_config/":                               accessTokenLegacyRule,
	"PUT /api/pricing/model":                                     accessTokenLegacyRule,
	"PUT /api/project/:id":                                       accessTokenLegacyRule,
	"PUT /api/project/:id/active-plan":                           accessTokenLegacyRule,
	"PUT /api/project/:id/status":                                accessTokenLegacyRule,
	"PUT /api/project/plan/:planId":                              accessTokenLegacyRule,
	"PUT /api/settlement/config":                                 accessTokenLegacyRule,
	"PUT /api/sync/environments/:id":                             accessTokenLegacyRule,

	// router/api-router.go: top level
	"GET /api/models":                     accessTokenScopeRule("profile:read"),
	"GET /api/status/test":                accessTokenScopeRule("log:read"),
	"GET /api/pricing":                    accessTokenAnyRule,
	"GET /api/perf-metrics/summary":       accessTokenAnyRule,
	"GET /api/perf-metrics":               accessTokenAnyRule,
	"GET /api/rankings":                   accessTokenAnyRule,
	"POST /api/oauth/state":               accessTokenSessionRule,
	"POST /api/oauth/email/bind/start":    accessTokenScopeRule("account_security:write"),
	"POST /api/oauth/email/bind/resend":   accessTokenScopeRule("account_security:write"),
	"POST /api/oauth/email/bind":          accessTokenScopeRule("account_security:write"),
	"POST /api/oauth/wechat/bind":         accessTokenScopeRule("account_security:write"),
	"POST /api/oauth/telegram/bind/start": accessTokenSessionRule,
	"GET /api/oauth/:provider":            accessTokenSessionRule,
	"GET /api/verify/methods":             accessTokenAnyRule,
	"POST /api/verify":                    accessTokenAnyRule,

	// router/api-router.go: /api/user (self)
	"GET /api/user/sessions":                       accessTokenSessionRule,
	"DELETE /api/user/sessions/:sid":               accessTokenSessionRule,
	"POST /api/user/sessions/revoke-others":        accessTokenSessionRule,
	"GET /api/user/self/groups":                    accessTokenScopeRule("profile:read"),
	"GET /api/user/self":                           accessTokenScopeRule("profile:read"),
	"GET /api/user/models":                         accessTokenScopeRule("profile:read"),
	"PUT /api/user/self":                           accessTokenScopeRule("profile:write"),
	"DELETE /api/user/self":                        accessTokenScopeRule("account_security:write"),
	"GET /api/user/access_tokens":                  accessTokenSessionRule,
	"GET /api/user/access_tokens/catalog":          accessTokenSessionRule,
	"GET /api/user/access_tokens/scopes":           accessTokenSessionRule,
	"POST /api/user/access_tokens":                 accessTokenSessionRule,
	"PATCH /api/user/access_tokens/:id":            accessTokenSessionRule,
	"DELETE /api/user/access_tokens/:id":           accessTokenSessionRule,
	"DELETE /api/user/access_tokens/legacy":        accessTokenSessionRule,
	"GET /api/user/passkey":                        accessTokenScopeRule("account_security:read"),
	"POST /api/user/passkey/register/begin":        accessTokenScopeRule("account_security:write"),
	"POST /api/user/passkey/register/finish":       accessTokenScopeRule("account_security:write"),
	"POST /api/user/passkey/verify/begin":          accessTokenAnyRule,
	"POST /api/user/passkey/verify/finish":         accessTokenAnyRule,
	"DELETE /api/user/passkey":                     accessTokenScopeRule("account_security:write"),
	"GET /api/user/aff":                            accessTokenScopeRule("wallet:read"),
	"GET /api/user/topup/info":                     accessTokenScopeRule("wallet:read"),
	"GET /api/user/topup/self":                     accessTokenScopeRule("wallet:read"),
	"POST /api/user/topup":                         accessTokenScopeRule("wallet:write"),
	"POST /api/user/pay":                           accessTokenScopeRule("wallet:write"),
	"POST /api/user/amount":                        accessTokenScopeRule("wallet:read"),
	"POST /api/user/stripe/pay":                    accessTokenScopeRule("wallet:write"),
	"POST /api/user/stripe/amount":                 accessTokenScopeRule("wallet:read"),
	"POST /api/user/creem/pay":                     accessTokenScopeRule("wallet:write"),
	"POST /api/user/waffo/amount":                  accessTokenScopeRule("wallet:read"),
	"POST /api/user/waffo/pay":                     accessTokenScopeRule("wallet:write"),
	"POST /api/user/waffo-pancake/amount":          accessTokenScopeRule("wallet:read"),
	"POST /api/user/waffo-pancake/pay":             accessTokenScopeRule("wallet:write"),
	"POST /api/user/aff_transfer":                  accessTokenScopeRule("wallet:write"),
	"PUT /api/user/setting":                        accessTokenScopeRule("profile:write"),
	"GET /api/user/2fa/status":                     accessTokenScopeRule("account_security:read"),
	"POST /api/user/2fa/setup":                     accessTokenScopeRule("account_security:write"),
	"POST /api/user/2fa/enable":                    accessTokenScopeRule("account_security:write"),
	"POST /api/user/2fa/disable":                   accessTokenScopeRule("account_security:write"),
	"POST /api/user/2fa/backup_codes":              accessTokenScopeRule("account_security:write"),
	"GET /api/user/checkin":                        accessTokenScopeRule("wallet:read"),
	"POST /api/user/checkin":                       accessTokenScopeRule("wallet:write"),
	"GET /api/user/oauth/bindings":                 accessTokenScopeRule("account_security:read"),
	"DELETE /api/user/oauth/bindings/:provider_id": accessTokenScopeRule("account_security:write"),

	// router/api-router.go: /api/user (admin)
	"GET /api/user/":                                   accessTokenScopeRule("user:read"),
	"GET /api/user/topup":                              accessTokenScopeRule("billing:read"),
	"POST /api/user/topup/complete":                    accessTokenScopeRule("billing:write"),
	"GET /api/user/search":                             accessTokenScopeRule("user:read"),
	"GET /api/user/:id/oauth/bindings":                 accessTokenScopeRule("user:read"),
	"DELETE /api/user/:id/oauth/bindings/:provider_id": accessTokenScopeRule("user:write"),
	"DELETE /api/user/:id/bindings/:binding_type":      accessTokenScopeRule("user:write"),
	"GET /api/user/:id":                                accessTokenScopeRule("user:read"),
	"POST /api/user/":                                  accessTokenScopeRule("user:write"),
	"POST /api/user/manage":                            accessTokenScopeRule("user:write"),
	"PUT /api/user/":                                   accessTokenScopeRule("user:write"),
	"DELETE /api/user/:id":                             accessTokenScopeRule("user:write"),
	"DELETE /api/user/:id/reset_passkey":               accessTokenScopeRule("user:write"),
	"GET /api/user/2fa/stats":                          accessTokenScopeRule("user:read"),
	"DELETE /api/user/:id/2fa":                         accessTokenScopeRule("user:write"),

	// router/api-router.go: /api/subscription
	"GET /api/subscription/plans":                                    accessTokenScopeRule("wallet:read"),
	"GET /api/subscription/self":                                     accessTokenScopeRule("wallet:read"),
	"PUT /api/subscription/self/preference":                          accessTokenScopeRule("wallet:write"),
	"POST /api/subscription/balance/pay":                             accessTokenScopeRule("wallet:write"),
	"POST /api/subscription/epay/pay":                                accessTokenScopeRule("wallet:write"),
	"POST /api/subscription/stripe/pay":                              accessTokenScopeRule("wallet:write"),
	"POST /api/subscription/creem/pay":                               accessTokenScopeRule("wallet:write"),
	"POST /api/subscription/waffo-pancake/pay":                       accessTokenScopeRule("wallet:write"),
	"GET /api/subscription/admin/plans":                              accessTokenScopeRule("billing:read"),
	"POST /api/subscription/admin/plans":                             accessTokenScopeRule("billing:write"),
	"PUT /api/subscription/admin/plans/:id":                          accessTokenScopeRule("billing:write"),
	"PATCH /api/subscription/admin/plans/:id":                        accessTokenScopeRule("billing:write"),
	"POST /api/subscription/admin/bind":                              accessTokenScopeRule("billing:write"),
	"POST /api/subscription/admin/plans/:id/subscriptions/reset":     accessTokenScopeRule("billing:write"),
	"GET /api/subscription/admin/users/:id/subscriptions":            accessTokenScopeRule("billing:read"),
	"POST /api/subscription/admin/users/:id/subscriptions":           accessTokenScopeRule("billing:write"),
	"POST /api/subscription/admin/users/:id/subscriptions/reset":     accessTokenScopeRule("billing:write"),
	"POST /api/subscription/admin/user_subscriptions/:id/invalidate": accessTokenScopeRule("billing:write"),
	"DELETE /api/subscription/admin/user_subscriptions/:id":          accessTokenScopeRule("billing:write"),

	// router/api-router.go: /api/option
	"POST /api/option/records/search":                            accessTokenSessionRule,
	"POST /api/option/records":                                   accessTokenSessionRule,
	"PUT /api/option/records":                                    accessTokenSessionRule,
	"DELETE /api/option/records":                                 accessTokenSessionRule,
	"GET /api/option/":                                           accessTokenScopeRule("option:read"),
	"GET /api/option/request_policy":                             accessTokenScopeRule("option:read"),
	"PATCH /api/option/request_policy":                           accessTokenScopeRule("option:write"),
	"PUT /api/option/":                                           accessTokenScopeRule("option:write"),
	"PUT /api/option/passkey/domains":                            accessTokenScopeRule("option:write"),
	"GET /api/option/model_pricing":                              accessTokenScopeRule("option:read"),
	"GET /api/option/model_pricing/issues":                       accessTokenScopeRule("option:read"),
	"PATCH /api/option/model_pricing":                            accessTokenScopeRule("option:write"),
	"POST /api/option/model_pricing/convert":                     accessTokenScopeRule("option:read"),
	"POST /api/option/model_pricing/preview":                     accessTokenScopeRule("option:read"),
	"POST /api/option/payment_compliance":                        accessTokenSessionRule,
	"GET /api/option/channel_affinity_cache":                     accessTokenScopeRule("option:read"),
	"DELETE /api/option/channel_affinity_cache":                  accessTokenScopeRule("option:write"),
	"POST /api/option/rest_model_ratio":                          accessTokenScopeRule("option:write"),
	"GET /api/option/waffo-pancake/catalog":                      accessTokenScopeRule("option:read"),
	"POST /api/option/waffo-pancake/pair":                        accessTokenScopeRule("option:write"),
	"POST /api/option/waffo-pancake/save":                        accessTokenScopeRule("option:write"),
	"POST /api/option/waffo-pancake/subscription-product":        accessTokenScopeRule("option:write"),
	"GET /api/option/waffo-pancake/subscription-product-options": accessTokenScopeRule("option:read"),

	// router/api-router.go: /api/custom-oauth-provider, /api/ratio_sync
	"POST /api/custom-oauth-provider/discovery": accessTokenScopeRule("option:write"),
	"GET /api/custom-oauth-provider/":           accessTokenScopeRule("option:read"),
	"GET /api/custom-oauth-provider/:id":        accessTokenScopeRule("option:read"),
	"POST /api/custom-oauth-provider/":          accessTokenScopeRule("option:write"),
	"PUT /api/custom-oauth-provider/:id":        accessTokenScopeRule("option:write"),
	"DELETE /api/custom-oauth-provider/:id":     accessTokenScopeRule("option:write"),
	"GET /api/ratio_sync/channels":              accessTokenScopeRule("option:read"),
	"POST /api/ratio_sync/fetch":                accessTokenScopeRule("option:write"),

	// router/api-router.go: /api/performance, /api/system-task, /api/system-info
	"GET /api/performance/stats":                   accessTokenScopeRule("ops:read"),
	"DELETE /api/performance/disk_cache":           accessTokenScopeRule("ops:write"),
	"POST /api/performance/reset_stats":            accessTokenScopeRule("ops:write"),
	"POST /api/performance/gc":                     accessTokenScopeRule("ops:write"),
	"GET /api/performance/logs":                    accessTokenScopeRule("ops:read"),
	"DELETE /api/performance/logs":                 accessTokenScopeRule("ops:write"),
	"POST /api/system-task/log-cleanup":            accessTokenScopeRule("ops:write"),
	"GET /api/system-task/list":                    accessTokenScopeRule("ops:read"),
	"DELETE /api/system-task/history":              accessTokenScopeRule("ops:write"),
	"GET /api/system-task/current":                 accessTokenScopeRule("ops:read"),
	"GET /api/system-task/:task_id":                accessTokenScopeRule("ops:read"),
	"GET /api/system-info/instances":               accessTokenScopeRule("ops:read"),
	"GET /api/system-info/sync":                    accessTokenScopeRule("ops:read"),
	"DELETE /api/system-info/stale-instances":      accessTokenScopeRule("ops:write"),
	"DELETE /api/system-info/instances/:node_name": accessTokenScopeRule("ops:write"),

	// router/api-router.go: /api/plugin/task
	"GET /api/plugin/task":                           accessTokenScopeRule("plugin:read"),
	"POST /api/plugin/task":                          accessTokenScopeRule("plugin:write"),
	"PUT /api/plugin/task":                           accessTokenScopeRule("plugin:write"),
	"GET /api/plugin/task/runtime/status":            accessTokenScopeRule("plugin:read"),
	"GET /api/plugin/task/marketplace/sources":       accessTokenScopeRule("plugin:read"),
	"PUT /api/plugin/task/marketplace/sources":       accessTokenScopeRule("plugin:write"),
	"GET /api/plugin/task/:key":                      accessTokenScopeRule("plugin:read"),
	"GET /api/plugin/task/:key/icon":                 accessTokenScopeRule("plugin:read"),
	"GET /api/plugin/task/:key/versions":             accessTokenScopeRule("plugin:read"),
	"POST /api/plugin/task/:key/activate":            accessTokenScopeRule("plugin:write"),
	"POST /api/plugin/task/:key/status":              accessTokenScopeRule("plugin:write"),
	"POST /api/plugin/task/:key/dryrun":              accessTokenScopeRule("plugin:write"),
	"DELETE /api/plugin/task/:key/versions/:version": accessTokenScopeRule("plugin:write"),
	// router/api-router.go: /api/request_plugin
	"PUT /api/request_plugin/instances": accessTokenScopeRule("plugin:write"),
	"POST /api/request_plugin/dry_run":  accessTokenScopeRule("plugin:write"),

	// router/channel-router.go: the key route is RootAuth, not Casbin-guarded.
	"POST /api/channel/:id/key": accessTokenScopeRule(service.AccessTokenScopeOf(authz.ChannelSecretView)),

	// router/authz-router.go
	"GET /api/authz/catalog": accessTokenScopeRule("user:read"),

	// router/api-router.go: /api/token
	"GET /api/token/":            accessTokenScopeRule("api_key:read"),
	"GET /api/token/search":      accessTokenScopeRule("api_key:read"),
	"GET /api/token/auto-groups": accessTokenScopeRule("api_key:read"),
	"GET /api/token/:id":         accessTokenScopeRule("api_key:read"),
	"POST /api/token/:id/key":    accessTokenScopeRule("api_key:reveal"),
	"POST /api/token/":           accessTokenScopeRule("api_key:write"),
	"PUT /api/token/":            accessTokenScopeRule("api_key:write"),
	"DELETE /api/token/:id":      accessTokenScopeRule("api_key:write"),
	"POST /api/token/batch":      accessTokenScopeRule("api_key:write"),
	"POST /api/token/batch/keys": accessTokenScopeRule("api_key:reveal"),

	// router/api-router.go: /api/redemption
	"GET /api/redemption/":           accessTokenScopeRule("redemption:read"),
	"GET /api/redemption/search":     accessTokenScopeRule("redemption:read"),
	"GET /api/redemption/:id":        accessTokenScopeRule("redemption:read"),
	"POST /api/redemption/":          accessTokenScopeRule("redemption:write"),
	"POST /api/redemption/batch":     accessTokenScopeRule("redemption:write"),
	"PUT /api/redemption/":           accessTokenScopeRule("redemption:write"),
	"DELETE /api/redemption/invalid": accessTokenScopeRule("redemption:write"),
	"DELETE /api/redemption/:id":     accessTokenScopeRule("redemption:write"),

	// router/api-router.go: /api/audit, /api/log, /api/data
	"GET /api/audit/self":                       accessTokenScopeRule("usage:read"),
	"GET /api/log/":                             accessTokenScopeRule("log:read"),
	"GET /api/log/stat":                         accessTokenScopeRule("log:read"),
	"GET /api/log/self/stat":                    accessTokenScopeRule("usage:read"),
	"GET /api/log/channel_affinity_usage_cache": accessTokenScopeRule("log:read"),
	"GET /api/log/search":                       accessTokenScopeRule("log:read"),
	"GET /api/log/self":                         accessTokenScopeRule("usage:read"),
	"GET /api/log/self/search":                  accessTokenScopeRule("usage:read"),
	"GET /api/log/export/stream":                accessTokenScopeRule("log:read"),
	"GET /api/log/export":                       accessTokenScopeRule("log:read"),
	"GET /api/log/self/export":                  accessTokenScopeRule("usage:read"),
	"GET /api/data/":                            accessTokenScopeRule("log:read"),
	"GET /api/data/perf-metrics/summary":        accessTokenScopeRule("log:read"),
	"GET /api/data/users":                       accessTokenScopeRule("log:read"),
	"GET /api/data/self":                        accessTokenScopeRule("usage:read"),
	"GET /api/data/flow":                        accessTokenScopeRule("log:read"),
	"GET /api/data/flow/self":                   accessTokenScopeRule("usage:read"),

	// router/api-router.go: /api/group, /api/prefill_group
	"GET /api/group/":               accessTokenScopeRule("group:read"),
	"GET /api/prefill_group/":       accessTokenScopeRule("group:read"),
	"POST /api/prefill_group/":      accessTokenScopeRule("group:write"),
	"PUT /api/prefill_group/":       accessTokenScopeRule("group:write"),
	"DELETE /api/prefill_group/:id": accessTokenScopeRule("group:write"),

	// router/api-router.go: /api/mj, /api/task
	"GET /api/mj/self":                 accessTokenScopeRule("usage:read"),
	"GET /api/mj/":                     accessTokenScopeRule("log:read"),
	"GET /api/task/self":               accessTokenScopeRule("usage:read"),
	"GET /api/task":                    accessTokenScopeRule("log:read"),
	"GET /api/task/:task_id/artifacts": accessTokenScopeRule("usage:read"),

	// router/api-router.go: /api/vendors, /api/models (admin)
	"POST /api/vendors/operations/preview":  accessTokenScopeRule("model:read"),
	"POST /api/vendors/operations":          accessTokenScopeRule("model:write"),
	"GET /api/vendors/":                     accessTokenScopeRule("model:read"),
	"GET /api/vendors/search":               accessTokenScopeRule("model:read"),
	"GET /api/vendors/:id":                  accessTokenScopeRule("model:read"),
	"POST /api/vendors/":                    accessTokenScopeRule("model:write"),
	"PUT /api/vendors/":                     accessTokenScopeRule("model:write"),
	"DELETE /api/vendors/:id":               accessTokenScopeRule("model:write"),
	"GET /api/models/sync_upstream/preview": accessTokenScopeRule("model:read"),
	"POST /api/models/sync_upstream":        accessTokenScopeRule("model:write"),
	"POST /api/models/delete":               accessTokenScopeRule("model:write"),
	"GET /api/models/missing":               accessTokenScopeRule("model:read"),
	"GET /api/models/square_usage":          accessTokenScopeRule("log:read"),
	"GET /api/models/":                      accessTokenScopeRule("model:read"),
	"GET /api/models/search":                accessTokenScopeRule("model:read"),
	"GET /api/models/:id":                   accessTokenScopeRule("model:read"),
	"POST /api/models/":                     accessTokenScopeRule("model:write"),
	"PUT /api/models/":                      accessTokenScopeRule("model:write"),
	"DELETE /api/models/:id":                accessTokenScopeRule("model:write"),

	// router/api-router.go: /api/deployments
	"GET /api/deployments/settings":                     accessTokenScopeRule("deployment:read"),
	"POST /api/deployments/settings/test-connection":    accessTokenScopeRule("deployment:write"),
	"GET /api/deployments/":                             accessTokenScopeRule("deployment:read"),
	"GET /api/deployments/search":                       accessTokenScopeRule("deployment:read"),
	"POST /api/deployments/test-connection":             accessTokenScopeRule("deployment:write"),
	"GET /api/deployments/hardware-types":               accessTokenScopeRule("deployment:read"),
	"GET /api/deployments/locations":                    accessTokenScopeRule("deployment:read"),
	"GET /api/deployments/available-replicas":           accessTokenScopeRule("deployment:read"),
	"POST /api/deployments/price-estimation":            accessTokenScopeRule("deployment:read"),
	"GET /api/deployments/check-name":                   accessTokenScopeRule("deployment:read"),
	"POST /api/deployments/":                            accessTokenScopeRule("deployment:write"),
	"GET /api/deployments/:id":                          accessTokenScopeRule("deployment:read"),
	"GET /api/deployments/:id/logs":                     accessTokenScopeRule("deployment:read"),
	"GET /api/deployments/:id/containers":               accessTokenScopeRule("deployment:read"),
	"GET /api/deployments/:id/containers/:container_id": accessTokenScopeRule("deployment:read"),
	"PUT /api/deployments/:id":                          accessTokenScopeRule("deployment:write"),
	"PUT /api/deployments/:id/name":                     accessTokenScopeRule("deployment:write"),
	"POST /api/deployments/:id/extend":                  accessTokenScopeRule("deployment:write"),
	"DELETE /api/deployments/:id":                       accessTokenScopeRule("deployment:write"),

	// router/relay-router.go
	"POST /pg/chat/completions": accessTokenSessionRule,
}

var (
	permissionRouteRulesMu sync.RWMutex
	permissionRouteRules   = map[string]accessTokenRouteRule{}
)

// DeclareAccessTokenPermissionRoute records that the Casbin permission guarding
// a route is also the token scope it requires. It runs while routes are
// registered and panics on conflicting declarations.
func DeclareAccessTokenPermissionRoute(method, fullPath string, permission authz.Permission) {
	key := method + " " + fullPath
	rule := accessTokenScopeRule(service.AccessTokenScopeOf(permission))
	if _, ok := accessTokenRouteRules[key]; ok {
		panic(fmt.Sprintf("access token route %s is declared twice", key))
	}
	permissionRouteRulesMu.Lock()
	defer permissionRouteRulesMu.Unlock()
	if existing, ok := permissionRouteRules[key]; ok && existing != rule {
		panic(fmt.Sprintf("access token route %s is declared with %s and %s", key, existing.scope, rule.scope))
	}
	permissionRouteRules[key] = rule
}

// AccessTokenRouteRule returns the rule for "METHOD /full/path".
func AccessTokenRouteRule(key string) (accessTokenRouteRule, bool) {
	if rule, ok := accessTokenRouteRules[key]; ok {
		return rule, true
	}
	permissionRouteRulesMu.RLock()
	defer permissionRouteRulesMu.RUnlock()
	rule, ok := permissionRouteRules[key]
	return rule, ok
}

// AccessTokenRouteRuleKeys lists every declared route key, sorted.
func AccessTokenRouteRuleKeys() []string {
	permissionRouteRulesMu.RLock()
	keys := slices.Collect(maps.Keys(permissionRouteRules))
	permissionRouteRulesMu.RUnlock()
	keys = slices.AppendSeq(keys, maps.Keys(accessTokenRouteRules))
	slices.Sort(keys)
	return keys
}

// Scope returns the token scope the rule requires, or "" for any/session rules.
func (rule accessTokenRouteRule) Scope() string {
	return rule.scope
}

// Kind names the rule category: "scope", "any", "session" or "legacy".
func (rule accessTokenRouteRule) Kind() string {
	switch rule.kind {
	case accessTokenRuleScope:
		return "scope"
	case accessTokenRuleAny:
		return "any"
	case accessTokenRuleSession:
		return "session"
	case accessTokenRuleLegacy:
		return "legacy"
	}
	return ""
}
