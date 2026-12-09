package router

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// accessTokenExemptRoutes are /api routes that never reach dashboard
// authentication, so a personal access token has no rule to satisfy there.
var accessTokenExemptRoutes = []string{
	// Anonymous pages and setup.
	"GET /api/setup",
	"POST /api/setup",
	"GET /api/status",
	"GET /api/uptime/status",
	"GET /api/notice",
	"GET /api/user-agreement",
	"GET /api/privacy-policy",
	"GET /api/about",
	"GET /api/home_page_content",
	"GET /api/ratio_config",
	"GET /api/user/groups",

	// Anonymous account entry points.
	"GET /api/verification",
	"GET /api/reset_password",
	"POST /api/user/reset",
	"POST /api/user/register",
	"GET /api/user/login/encryption-key",
	"POST /api/user/login",
	"POST /api/user/login/2fa",
	"POST /api/user/login/verify",
	"POST /api/user/login/passkey/begin",
	"POST /api/user/login/passkey/finish",
	"POST /api/user/passkey/login/begin",
	"POST /api/user/passkey/login/finish",
	"GET /api/oauth/wechat",
	"GET /api/oauth/telegram/login",
	"GET /api/oauth/telegram/bind/:flow_token",

	// Browser session cookie endpoints.
	"POST /api/user/auth/refresh",
	"POST /api/user/auth/logout",

	// Payment callbacks.
	"POST /api/stripe/webhook",
	"POST /api/creem/webhook",
	"POST /api/waffo/webhook",
	"POST /api/waffo-pancake/webhook/:env",
	"GET /api/user/epay/notify",
	"POST /api/user/epay/notify",
	"GET /api/subscription/epay/notify",
	"POST /api/subscription/epay/notify",
	"GET /api/subscription/epay/return",
	"POST /api/subscription/epay/return",

	// API key authentication (TokenAuthReadOnly).
	"GET /api/usage/token/",
	"GET /api/log/token",
}

// accessTokenHelperRoutes are declared through handlePermissionRoute outside
// channelPermissionRoutes.
var accessTokenHelperRoutes = map[string]authz.Permission{
	"GET /api/task_plugin_options": authz.TaskPluginBind,
	"GET /api/audit":               authz.AuditRead,
}

func newAccessTokenScopeTestEngine(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	// A permission route that is also in the static table panics here.
	require.NotPanics(t, func() {
		SetApiRouter(engine)
		SetDashboardRouter(engine)
		SetRelayRouter(engine)
		SetTaskPluginProtocolRouter(engine)
		SetVideoRouter(engine)
		SetTaskRouter(engine)
	})
	return engine
}

func TestAccessTokenRouteRulesCoverEveryDashboardRoute(t *testing.T) {
	engine := newAccessTokenScopeTestEngine(t)
	exempt := map[string]bool{}
	for _, key := range accessTokenExemptRoutes {
		exempt[key] = true
	}
	registered := map[string]bool{}
	panel := map[string]bool{}
	for _, route := range engine.Routes() {
		if !strings.HasPrefix(route.Path, "/api/") && !strings.HasPrefix(route.Path, "/pg/") {
			continue
		}
		key := route.Method + " " + route.Path
		registered[key] = true
		if !exempt[key] {
			panel[key] = true
		}
	}
	for _, key := range accessTokenExemptRoutes {
		assert.True(t, registered[key], "exempt route %s is no longer registered", key)
	}

	declared := map[string]int{}
	for _, key := range middleware.AccessTokenRouteRuleKeys() {
		declared[key]++
	}
	for key := range panel {
		assert.Equal(t, 1, declared[key], "panel route %s must be declared exactly once", key)
	}
	for key := range declared {
		assert.True(t, panel[key], "declared route %s is not a registered panel route", key)
	}

	permissionRoutes := map[string]authz.Permission{}
	for _, route := range channelPermissionRoutes {
		permissionRoutes[route.method+" "+joinPaths("/api/channel", route.path)] = route.permission
	}
	for key, permission := range accessTokenHelperRoutes {
		permissionRoutes[key] = permission
	}
	for key, permission := range permissionRoutes {
		rule, ok := middleware.AccessTokenRouteRule(key)
		require.True(t, ok, key)
		assert.Equal(t, "scope", rule.Kind(), key)
		assert.Equal(t, service.AccessTokenScopeOf(permission), rule.Scope(), key)
	}
}

func TestAccessTokenCatalogCoversEveryPermission(t *testing.T) {
	catalog := service.AccessTokenCatalog(1, common.RoleRootUser)
	scopes := map[string]bool{}
	resources := map[string]int{}
	for _, group := range catalog {
		for _, resource := range group.Resources {
			resources[resource.Resource]++
			for _, action := range resource.Actions {
				scopes[resource.Resource+":"+action.Action] = true
			}
		}
	}
	for _, permission := range authz.AllPermissions() {
		assert.True(t, scopes[service.AccessTokenScopeOf(permission)], "root catalog lacks %s", service.AccessTokenScopeOf(permission))
	}
	for resource, count := range resources {
		assert.Equal(t, 1, count, "resource %s appears in more than one catalog entry", resource)
	}
}

func TestAccessTokenVerificationScopesAreAllListed(t *testing.T) {
	files, err := filepath.Glob("../service/*.go")
	require.NoError(t, err)
	fileSet := token.NewFileSet()
	var scopes []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fileSet, file, nil, 0)
		require.NoError(t, err)
		for _, declaration := range parsed.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok || general.Tok != token.CONST {
				continue
			}
			for _, spec := range general.Specs {
				value := spec.(*ast.ValueSpec)
				for i, name := range value.Names {
					if !strings.HasPrefix(name.Name, "VerificationScope") || i >= len(value.Values) {
						continue
					}
					literal, ok := value.Values[i].(*ast.BasicLit)
					require.True(t, ok, name.Name)
					scope, err := strconv.Unquote(literal.Value)
					require.NoError(t, err)
					scopes = append(scopes, scope)
				}
			}
		}
	}
	require.NotEmpty(t, scopes)
	for _, scope := range scopes {
		_, listed := service.AccessTokenVerificationScope(scope)
		assert.True(t, listed, "verification scope %s has no access token rule", scope)
	}
}

func TestAlertManagementWithCollectionOff(t *testing.T) {
	// DB and session initialization change process-wide globals.
	if os.Getenv("TEST_ALERT_MANAGEMENT_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAlertManagementWithCollectionOff$")
		cmd.Env = append(os.Environ(), "TEST_ALERT_MANAGEMENT_CHILD=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}
	t.Chdir(t.TempDir())
	t.Setenv("NODE_TYPE", "master")
	t.Setenv("SQL_DSN", "local")
	t.Setenv("SQLITE_PATH", filepath.Join(t.TempDir(), "alert.db"))
	t.Setenv("ALERTING_ENABLED", "true")
	t.Setenv("ALERTING_ACTIONS_ENABLED", "true")
	common.InitEnv()
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.True(t, model.DB.Migrator().HasTable("alert_rules"))
	for _, table := range []string{"alert_lifecycles", "alert_migrations", "alert_worker_checkpoints", "alert_outboxes", "alert_observations"} {
		assert.False(t, model.DB.Migrator().HasTable(table), table)
	}
	require.NoError(t, service.RefreshAlertPolicy(t.Context()))
	assert.False(t, common.AlertCollectionEnabled())
	assert.False(t, common.AlertActionsAllowed())
	r := gin.New()
	registerAlertRoutes(r.Group("/api"))
	for _, role := range []int{common.RoleAdminUser, common.RoleCommonUser, common.RoleRootUser} {
		user := model.User{Username: fmt.Sprintf("alert-%d", role), AffCode: fmt.Sprintf("aff-%d", role), Role: role, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1}
		require.NoError(t, model.DB.Create(&user).Error)
		bundle, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "test")
		require.NoError(t, err)
		call := func(method, path, body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, "https://example.org/api/alerts/"+path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+bundle.AccessToken)
			req.Header.Set("Origin", "https://example.org")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			return rec
		}
		retired := call("POST", "history/disk-space", "{}")
		assert.Equal(t, http.StatusNotFound, retired.Code, "the disk reporting endpoint was retired for every role")
		res := call("GET", "rules", "")
		assert.Equal(t, http.StatusOK, res.Code, res.Body.String())
		settings := call("GET", "settings", "")
		if role != common.RoleRootUser {
			assert.Equal(t, http.StatusForbidden, settings.Code, settings.Body.String())
			for _, route := range []string{"rules", "rules/apply-template", "targets", "targets/import-notification", "history/cleanup"} {
				resp := call("POST", route, "{}")
				assert.Equal(t, http.StatusForbidden, resp.Code, route)
			}
			continue
		}
		require.Equal(t, http.StatusOK, settings.Code, settings.Body.String())
		// Authentication can use the database before the active GORM handle has
		// confirmed the alert schema. Each route group must wait for that check.
		initializedDB := model.DB
		model.DB = initializedDB.WithContext(t.Context())
		for _, route := range []struct{ method, path string }{
			{"GET", "rules"}, {"GET", "settings"}, {"POST", "history/cleanup"},
		} {
			waiting := call(route.method, route.path, "{}")
			assert.Equal(t, http.StatusServiceUnavailable, waiting.Code, route.path)
			assert.NotEmpty(t, waiting.Header().Get("Retry-After"))
		}
		model.DB = initializedDB
		var body struct{ Data model.AlertPolicy }
		require.NoError(t, common.Unmarshal(settings.Body.Bytes(), &body))
		assert.Equal(t, "off", body.Data.Mode)
		assert.EqualValues(t, 72, body.Data.RetentionHours)
		body.Data.RetentionHours = 48
		raw, err := common.Marshal(body.Data)
		require.NoError(t, err)
		res = call("PUT", "settings", string(raw))
		assert.Equal(t, http.StatusOK, res.Code, res.Body.String())
		res = call("PUT", "settings", string(raw))
		assert.Equal(t, http.StatusConflict, res.Code, res.Body.String())
		for _, bad := range []string{`{}`, `{"start":"2026-11-01T00:00:00Z"}`, `{"start":"2026-11-02T00:00:00Z","end":"2026-11-01T00:00:00Z"}`} {
			res = call("POST", "history/cleanup", bad)
			assert.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
		}
	}
}

func TestAlertMutationGuardsRunBeforeHandler(t *testing.T) {
	oldSecure, oldLimit := common.SessionCookieSecure, common.CriticalRateLimitEnable
	common.SessionCookieSecure, common.CriticalRateLimitEnable = true, false
	t.Cleanup(func() { common.SessionCookieSecure, common.CriticalRateLimitEnable = oldSecure, oldLimit })
	router := gin.New()
	group := router.Group("/api/alerts", func(c *gin.Context) { c.Set("id", 1); c.Next() })
	group.Use(alertRequestGuards(middleware.UserCriticalRateLimit("alert-management"))...)
	mutations := 0
	group.POST("/rules", func(c *gin.Context) {
		_, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.AbortWithStatus(http.StatusRequestEntityTooLarge)
			return
		}
		mutations++
		c.Status(http.StatusNoContent)
	})
	for _, tc := range []struct {
		name, origin, body string
		status             int
	}{
		{"cross origin", "https://evil.test", "{}", http.StatusForbidden},
		{"missing origin", "", "{}", http.StatusForbidden},
		{"oversized", "https://panel.example.com", strings.Repeat("x", 128*1024+1), http.StatusRequestEntityTooLarge},
		{"valid", "https://panel.example.com", "{}", http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "https://panel.example.com/api/alerts/rules", strings.NewReader(tc.body))
			if tc.origin != "" {
				request.Header.Set("Origin", tc.origin)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			assert.Equal(t, tc.status, response.Code)
		})
	}
	assert.Equal(t, 1, mutations, "only the allowed, bounded request may reach mutation")
}
