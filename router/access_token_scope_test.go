package router

import (
	"context"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel/task/suno"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// accessTokenExemptRoutes are /api routes that never reach dashboard
// authentication, so a personal access token has no rule to satisfy there.
var accessTokenExemptRoutes = []string{
	"GET /api/storage/media/:target/*key",
	"HEAD /api/storage/media/:target/*key",
	"GET /api/sync/pricing/capabilities",
	"POST /api/sync/pricing/apply",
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

	// Ark's native API prefix is authenticated by the relay (TokenAuth).
	"POST /api/v3/seed_world/worlds",
	"GET /api/v3/seed_world/worlds/:world_id",
	"POST /api/v3/seed_world/sessions",
	"GET /api/v3/seed_world/sessions/:session_id",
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

func TestDashboardPerfMetricsRequiresAdminReadAccess(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserAccessToken{}, &model.AuditLog{}, &model.PerfMetric{}))
	engine := gin.New()
	SetApiRouter(engine)
	for _, tc := range []struct {
		name, scope string
		role, want  int
	}{
		{"guest", "", 0, http.StatusUnauthorized},
		{"member", "log:read", common.RoleCommonUser, http.StatusForbidden},
		{"admin-profile", "profile:read", common.RoleAdminUser, http.StatusForbidden},
		{"admin-log", "log:read", common.RoleAdminUser, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/data/perf-metrics/summary", nil)
			if tc.role != 0 {
				user := model.User{Username: tc.name, AffCode: tc.name, Role: tc.role, Group: "default", Status: common.UserStatusEnabled}
				require.NoError(t, model.DB.Create(&user).Error)
				suffix, err := common.GenerateRandomCharsKey(43)
				require.NoError(t, err)
				raw := model.AccessTokenPrefix + suffix
				token := model.UserAccessToken{Name: tc.name, TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
				require.NoError(t, token.SetScopes([]string{tc.scope}))
				require.NoError(t, model.CreateUserAccessToken(user.Id, &token, service.AccessTokenMaxPerUser))
				req.Header.Set("Authorization", "Bearer "+raw)
			}
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, req)
			assert.Equal(t, tc.want, recorder.Code)
			assert.Contains(t, recorder.Header().Get("Cache-Control"), "no-store")
		})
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

func TestPricePublicationRoutesRequireRoot(t *testing.T) {
	if os.Getenv("TEST_PRICING_AUTH_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPricePublicationRoutesRequireRoot$")
		cmd.Env = append(os.Environ(), "TEST_PRICING_AUTH_CHILD=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}
	t.Chdir(t.TempDir())
	t.Setenv("NODE_TYPE", "master")
	t.Setenv("SQL_DSN", "local")
	t.Setenv("SQLITE_PATH", filepath.Join(t.TempDir(), "pricing.db"))
	t.Setenv("CRYPTO_SECRET", "pricing session test key")
	common.InitEnv()
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	engine := newAccessTokenScopeTestEngine(t)
	send := func(method, path, token, body, proof string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://example.org/api/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Security-Proof", proof)
		req.Header.Set("Origin", "https://example.org")
		req.Header.Set("X-Pricing-Source", "source")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}
	run := func(method, path, token string) *httptest.ResponseRecorder {
		return send(method, path, token, "{}", "")
	}
	assert.Equal(t, 401, run("POST", "sync/pricing/apply", "old-price-only-token").Code)
	for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser, common.RoleRootUser} {
		user := model.User{Username: fmt.Sprintf("price-%d", role), AffCode: fmt.Sprintf("pr-%d", role), Role: role, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, Password: "test-password-hash"}
		require.NoError(t, model.DB.Create(&user).Error)
		auth, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "test")
		require.NoError(t, err)
		got := run("GET", "sync/pricing-targets", auth.AccessToken)
		if role == common.RoleRootUser {
			assert.Equal(t, 200, got.Code, got.Body.String())
			assert.Equal(t, http.StatusNotFound, run("POST", "sync/model-prices", auth.AccessToken).Code)
			assert.Equal(t, 401, run("GET", "sync/pricing/capabilities", auth.AccessToken).Code)
			assert.Equal(t, 401, run("POST", "sync/pricing/apply", auth.AccessToken).Code)
			assert.Equal(t, 200, run("GET", "sync/price-authorizations", auth.AccessToken).Code)
			token := model.AccessTokenPrefix + "option-write"
			grant := model.UserAccessToken{UserId: user.Id, Name: "root", TokenHash: model.AccessTokenFingerprint(token)}
			require.NoError(t, grant.SetScopes([]string{"option:write"}))
			require.NoError(t, model.DB.Create(&grant).Error)
			assert.Equal(t, 401, run("POST", "sync/pricing/apply", token).Code)
			assert.Equal(t, 403, run("GET", "sync/price-authorizations", token).Code)
			assert.Equal(t, 403, run("PUT", "sync/price-authorizations", token).Code)
			assert.Equal(t, 403, run("POST", "sync/environments/1/price-token", token).Code)
			env := model.SyncEnvironment{Name: "Price-only target", ApiUrl: "https://target.example", Status: 1}
			require.NoError(t, env.Insert())
			issueProof := func(id int, hash string) string {
				identity, err := service.ParseAccessToken(auth.AccessToken)
				require.NoError(t, err)
				ctx, err := common.Marshal(service.PricingCredentialContext{EnvironmentID: id, ChangeHash: hash})
				require.NoError(t, err)
				binding, err := service.BindVerificationOperation(service.VerificationOperation{Scope: service.VerificationScopePricingCredential, Context: ctx})
				require.NoError(t, err)
				proof, _, err := service.IssueSecurityProof(identity, service.VerificationMethodPassword, binding)
				require.NoError(t, err)
				return proof
			}
			path := fmt.Sprintf("sync/environments/%d/price-token", env.Id)
			version := env.PricingTokenVersion()
			body := fmt.Sprintf(`{"version":"%s"}`, version)
			assert.Equal(t, 403, send("POST", path, auth.AccessToken, body, "").Code)
			res := send("POST", path, auth.AccessToken, body, issueProof(env.Id, version))
			require.Equal(t, 200, res.Code, res.Body.String())
			saved, err := model.GetSyncEnvironmentById(env.Id)
			require.NoError(t, err)
			bearer, err := saved.PricingToken()
			require.NoError(t, err)
			assert.NotContains(t, res.Body.String(), bearer)
			assert.NotContains(t, res.Body.String(), saved.PricingTokenCiphertext)
			assert.Contains(t, res.Body.String(), fmt.Sprintf("%x", sha256.Sum256([]byte(bearer))))
			assert.NotEqual(t, 200, run("GET", "sync/environments", bearer).Code)
			version = fmt.Sprintf("%x", sha256.Sum256([]byte("[]")))
			hash := fmt.Sprintf("%x", sha256.Sum256([]byte(version+"\n[]")))
			body = fmt.Sprintf(`{"version":"%s","contents":"[]"}`, version)
			proof := issueProof(0, hash)
			assert.Equal(t, 403, send("PUT", "sync/price-authorizations", auth.AccessToken, body, "").Code)
			assert.Equal(t, 403, send("PUT", "sync/price-authorizations", auth.AccessToken, strings.Replace(body, "[]", "[ ]", 1), proof).Code)
			res = send("PUT", "sync/price-authorizations", auth.AccessToken, body, proof)
			require.Equal(t, 200, res.Code, res.Body.String())
			res = send("PUT", "sync/price-authorizations", auth.AccessToken, body, proof)
			assert.Equal(t, 403, res.Code)
			assert.Contains(t, res.Body.String(), "SECURITY_PROOF_CONSUMED")
			// A legacy configuration containing a bearer is repairable without
			// returning that bearer to the browser.
			require.NoError(t, model.DB.Model(&model.Option{}).Where(&model.Option{Key: model.PricingTokensOption}).Update("value", fmt.Sprintf(`[{"token":"%s"}]`, bearer)).Error)
			res = run("GET", "sync/price-authorizations", auth.AccessToken)
			require.Equal(t, 200, res.Code)
			assert.NotContains(t, res.Body.String(), bearer)
			assert.Contains(t, res.Body.String(), model.ErrPricingGrantsInvalid.Error())
			assert.Equal(t, 400, send("PUT", "option/", auth.AccessToken, `{"key":"PRICING_SYNC_TOKENS","value":"[]"}`, "").Code)

			continue
		}
		assert.Equal(t, 403, got.Code)
		assert.Equal(t, 401, run("GET", "sync/pricing/capabilities", auth.AccessToken).Code)
		assert.Equal(t, 401, run("POST", "sync/pricing/apply", auth.AccessToken).Code)
		assert.Equal(t, 403, run("POST", "sync/price-publications", auth.AccessToken).Code)
		assert.Equal(t, 403, run("POST", "sync/price-publications/1/retry", auth.AccessToken).Code)
	}
}

// OPTIONS_TEST_DSN can point at a disposable MySQL or PostgreSQL database.
// Run in a child since session keys, configuration and DB handles are process-wide.
func TestStoredOptionManagement(t *testing.T) {
	if os.Getenv("OPTIONS_TEST_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.v", "-test.run=^TestStoredOptionManagement$")
		cmd.Env = append(os.Environ(), "OPTIONS_TEST_CHILD=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		for line := range strings.SplitSeq(string(out), "\n") {
			if strings.Contains(line, "database version:") {
				t.Log(line)
			}
		}
		return
	}
	t.Chdir(t.TempDir())
	dsn := os.Getenv("OPTIONS_TEST_DSN")
	if dsn == "" {
		dsn = "local"
	}
	t.Setenv("SQL_DSN", dsn)
	t.Setenv("LOG_SQL_DSN", "")
	t.Setenv("SQLITE_PATH", filepath.Join(t.TempDir(), "records.db"))
	t.Setenv("NODE_TYPE", "master")
	logOptions := []common.LogOption{common.SaveErrorLog, common.SaveRequestResponse, common.SaveRequestHeaders}
	for _, key := range logOptions {
		t.Setenv(string(key), "true")
	}
	common.InitEnv()
	require.NoError(t, model.InitDB())
	require.NoError(t, model.InitLogDB())
	model.DB = model.DB.Begin()
	require.NoError(t, model.DB.Error)
	defer model.DB.Rollback()
	model.LOG_DB = model.DB
	model.InitOptionMap()
	t.Setenv("CRYPTO_SECRET", "dedicated storage test key")
	versionQuery := "SELECT version()"
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		versionQuery = "SELECT sqlite_version()"
	}
	var version string
	require.NoError(t, model.DB.Raw(versionQuery).Scan(&version).Error)
	t.Log("database version:", version)
	engine := newAccessTokenScopeTestEngine(t)
	call := func(token, method, suffix, body string, proof ...string) *httptest.ResponseRecorder {
		path := "records" + suffix
		if strings.HasPrefix(suffix, "object_storage") || suffix == "export" {
			path = suffix
		}
		req := httptest.NewRequest(method, "https://example.org/api/option/"+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if len(proof) > 0 {
			req.Header.Set("X-Security-Proof", proof[0])
		}
		req.Header.Set("Origin", "https://example.org")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}
	var root string
	for _, role := range []int{common.RoleGuestUser, common.RoleCommonUser, common.RoleLeaderUser, common.RoleAdminUser, common.RoleRootUser} {
		token := ""
		if role != common.RoleGuestUser {
			user := model.User{Username: fmt.Sprintf("option-%d", role), AffCode: fmt.Sprintf("op-%d", role), Role: role, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, Password: "test-password-hash"}
			require.NoError(t, model.DB.Create(&user).Error)
			bundle, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "test")
			require.NoError(t, err)
			token = bundle.AccessToken
			if role == common.RoleRootUser {
				root = token
				token = model.AccessTokenPrefix + strings.Repeat("d", 40)
				grant := model.UserAccessToken{UserId: user.Id, Name: "options", TokenHash: model.AccessTokenFingerprint(token)}
				require.NoError(t, grant.SetScopes([]string{"option:read", "option:write"}))
				require.NoError(t, model.DB.Create(&grant).Error)
			}
		}
		want := http.StatusForbidden
		if role == common.RoleGuestUser {
			want = http.StatusUnauthorized
		}
		for _, op := range []struct{ method, suffix string }{{"POST", "/search"}, {"POST", ""}, {"PUT", ""}, {"DELETE", ""}, {"GET", "object_storage"}, {"PUT", "object_storage"}, {"POST", "object_storage/activate"}, {"POST", "object_storage/test"}, {"POST", "object_storage/disable"}} {
			assert.Equal(t, want, call(token, op.method, op.suffix, "{}").Code, "%d %v", role, op)
		}
	}
	request := func(method, suffix, body string, status int, success bool) []byte {
		rec := call(root, method, suffix, body)
		require.Equal(t, status, rec.Code, "%s", rec.Body.Bytes())
		var result struct{ Success bool }
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
		require.Equal(t, success, result.Success, "%s", rec.Body.Bytes())
		return rec.Body.Bytes()
	}
	for _, option := range logOptions {
		key := string(option)
		assert.Equal(t, "false", common.OptionMap[key])
		assert.False(t, option.Enabled(), "legacy environment variable %s must not turn on capture", key)
		require.NoError(t, model.UpdateOption(key, "true"))
		assert.True(t, option.Enabled())
		require.Error(t, model.UpdateOption(key, "invalid"))
		assert.True(t, option.Enabled())
		request("PUT", "", fmt.Sprintf(`{"key":%q,"value":"false"}`, key), 200, true)
		assert.False(t, option.Enabled())
		// Simulate another node enabling and then deleting the override.
		require.NoError(t, model.DB.Model(&model.Option{Key: key}).Update("value", "true").Error)
		require.NoError(t, model.LoadOptionsFromDatabase())
		assert.True(t, option.Enabled())
		require.NoError(t, model.DB.Delete(&model.Option{Key: key}).Error)
		require.NoError(t, model.LoadOptionsFromDatabase())
		assert.Equal(t, "false", common.OptionMap[key])
		assert.False(t, option.Enabled())
	}
	request("GET", "object_storage", "", 200, true)
	request("PUT", "object_storage", "{}", 400, false)
	require.NoError(t, model.DB.Create(&model.Option{Key: "\tS3sK ", Value: "storage-secret-needle"}).Error)
	rawSearch := request("POST", "/search", `{"keyword":"storage-secret-needle"}`, 200, true)
	assert.NotContains(t, string(rawSearch), "storage-secret-needle")
	request("PUT", "", `{"key":" S3SK ","value":"new-value"}`, 400, false)
	assert.NotContains(t, call(root, "GET", "export", "").Body.String(), "storage-secret-needle")
	const draft = `{"revision":0,"target":{"driver":"aliyun-oss","name":"OSS","region":"cn-hangzhou","bucket":"unit-test-bucket","credential_mode":"static"},"credential_action":"replace","credentials":{"access_key":"test-ak","secret_key":"write-only-key"}}`
	request("PUT", "object_storage", draft, 200, true)
	request("PUT", "object_storage", draft, 409, false)
	request("POST", "object_storage/test", `{"revision":1,"id":"missing"}`, 400, false)
	const disable = `{"revision":1,"id":""}`
	request("POST", "object_storage/activate", disable, 403, false)
	request("POST", "object_storage/disable", disable, 403, false)
	identity, err := service.ParseAccessToken(root)
	require.NoError(t, err)
	bindingContext, err := common.Marshal(map[string]string{"change_hash": fmt.Sprintf("%x", sha256.Sum256([]byte("disable\n"+disable)))})
	require.NoError(t, err)
	binding, err := service.BindVerificationOperation(service.VerificationOperation{Scope: service.VerificationScopeStorage, Context: bindingContext})
	require.NoError(t, err)
	proof, _, err := service.IssueSecurityProof(identity, service.VerificationMethodPassword, binding)
	require.NoError(t, err)
	assert.Equal(t, 403, call(root, "POST", "object_storage/activate", disable, proof).Code)
	assert.Equal(t, 200, call(root, "POST", "object_storage/disable", disable, proof).Code)
	assert.Equal(t, 403, call(root, "POST", "object_storage/disable", disable, proof).Code)
	rawStorage := request("POST", "/search", `{"keyword":"unit-test-bucket"}`, 200, true)
	assert.NotContains(t, string(rawStorage), "unit-test-bucket")
	assert.NotContains(t, call(root, "GET", "export", "").Body.String(), "unit-test-bucket")
	request("PUT", "", `{"key":"object_storage.config","value":"{}"}`, 400, false)
	view := request("GET", "object_storage", "", 200, true)
	assert.Contains(t, string(view), "unit-test-bucket")
	assert.NotContains(t, string(view), "write-only-key")
	const first = `{"key":"option/Foo_1","value":"line 1\nPercent%!_"}`
	request("POST", "", first, 200, true)
	request("POST", "", `{"key":"option/Foo_1","value":"replaced"}`, 409, false)
	request("POST", "", `{"key":"option/Foo_2","value":"another"}`, 200, true)
	for _, tc := range []struct {
		keyword string
		total   int
		key     string
	}{
		{"on/foo_", 2, "option/Foo_1"}, {"percent%!_", 1, "option/Foo_1"}, {"other", 1, "option/Foo_2"},
	} {
		raw, err := common.Marshal(map[string]string{"keyword": tc.keyword})
		require.NoError(t, err)
		body := request("POST", "/search?page_size=1", string(raw), 200, true)
		var result struct {
			Data struct {
				Items []model.StoredOption
				Total int
			}
		}
		require.NoError(t, common.Unmarshal(body, &result))
		require.Len(t, result.Data.Items, 1)
		assert.Equal(t, tc.total, result.Data.Total)
		assert.Equal(t, tc.key, result.Data.Items[0].Key)
	}
	request("PUT", "", `{"key":"option/Foo_1"}`, 400, false)
	request("PUT", "", `{"key":"option/Foo_1","value":""}`, 200, true)
	assert.Contains(t, common.OptionMap, "option/Foo_1")
	assert.Empty(t, common.OptionMap["option/Foo_1"])
	request("DELETE", "", first, 200, true)
	assert.NotContains(t, common.OptionMap, "option/Foo_1")
	request("PUT", "", first, 404, false)
	request("DELETE", "", first, 404, false)
	request("POST", "", `{"key":"   ","value":""}`, 400, false)
	request("DELETE", "", `{"key":"passkey.rp_id"}`, 400, false)
	request("POST", "", `{"key":"LegacyAccessTokenRetireAt","value":"0"}`, 400, false)
	request("POST", "", `{"key":"claude.default_max_tokens","value":"{\"default\":-1}"}`, 200, false)
	// A coordinated setting still uses its normal write path in the table editor.
	require.NoError(t, model.UpdateOption("ServerAddress", "https://example.org"))
	request("PUT", "", `{"key":"ServerAddress","value":"https://other.example.org"}`, 200, true)
	assert.Equal(t, "https://other.example.org", common.OptionMap["ServerAddress"])
	request("DELETE", "", `{"key":"ServerAddress"}`, 400, false)
	request("POST", "", `{"key":"SystemName","value":"option override"}`, 200, true)
	assert.Equal(t, "option override", common.SystemName)
	defaultName, _ := model.StoredOptionDefault("SystemName")
	request("DELETE", "", `{"key":"SystemName"}`, 200, true)
	assert.Equal(t, defaultName, common.SystemName)
	// Simulate a different node removing persisted overrides since our last load.
	request("POST", "", `{"key":"SystemName","value":"remote override"}`, 200, true)
	require.NoError(t, model.LoadOptionsFromDatabase())
	require.NoError(t, model.DB.Where(map[string]any{"key": []string{"SystemName", "option/Foo_2"}}).Delete(&model.Option{}).Error)
	require.NoError(t, model.LoadOptionsFromDatabase())
	assert.Equal(t, defaultName, common.SystemName)
	assert.NotContains(t, common.OptionMap, "option/Foo_2")
}

func TestChannelProviderAccess(t *testing.T) {
	// Exercise real session verification, PAT resolution and the registered routes.
	if os.Getenv("TEST_PROVIDER_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestChannelProviderAccess$")
		cmd.Env = append(os.Environ(), "TEST_PROVIDER_CHILD=1", "SQL_DSN=local", "LOG_SQL_DSN=", "REDIS_CONN_STRING=")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}
	t.Chdir(t.TempDir())
	t.Setenv("NODE_TYPE", "master")
	t.Setenv("SQLITE_PATH", filepath.Join(t.TempDir(), "provider.db"))
	t.Setenv("GLOBAL_API_RATE_LIMIT", "1000")
	gin.SetMode(gin.TestMode)
	common.InitEnv()
	require.NoError(t, i18n.Init())
	ratio_setting.InitRatioSettings()
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, authz.Init(model.DB))
	common.MemoryCacheEnabled = true
	engine := gin.New()
	SetApiRouter(engine)
	account := func(name string, role int) (int, string) {
		user := model.User{Username: name, Password: "test-password", AffCode: name, Role: role, Group: "default", Status: common.UserStatusEnabled, AuthVersion: 1}
		require.NoError(t, model.DB.Create(&user).Error)
		bundle, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "test")
		require.NoError(t, err)
		return user.Id, bundle.AccessToken
	}
	id, a := account("supplier-a", common.RoleChannelProvider)
	_, b := account("supplier-b", common.RoleChannelProvider)
	_, member := account("member", common.RoleCommonUser)
	_, admin := account("operator", common.RoleAdminUser)
	_, root := account("owner", common.RoleRootUser)
	pat := func(scope string) string {
		scopes, err := service.NormalizeAccessTokenScopes(id, common.RoleChannelProvider, []string{scope})
		require.NoError(t, err)
		suffix, err := common.GenerateRandomCharsKey(43)
		require.NoError(t, err)
		raw := model.AccessTokenPrefix + suffix
		token := model.UserAccessToken{Name: scope, TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
		require.NoError(t, token.SetScopes(scopes))
		require.NoError(t, model.CreateUserAccessToken(id, &token, service.AccessTokenMaxPerUser))
		return raw
	}
	read, create := pat("channel:read"), pat("channel:sensitive_write")
	for _, scope := range []string{"usage:read", "channel:secret_view", "api_key:write", "wallet:read", "user:write"} {
		_, err := service.NormalizeAccessTokenScopes(id, common.RoleChannelProvider, []string{scope})
		assert.ErrorIs(t, err, service.ErrAccessTokenScopeForbidden)
	}
	call := func(token, method, path, body string, want int, proofs ...string) string {
		t.Helper()
		req := httptest.NewRequest(method, "https://example.org/api/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if len(proofs) > 0 {
			req.Header.Set("X-Security-Proof", proofs[0])
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, want, rec.Code, "%s %s: %s", method, path, rec.Body.String())
		return rec.Body.String()
	}
	const createUser = `{"role":2,"username":"new-supplier","password":"Strong-Test-Password9"}`
	call(admin, "POST", "user/", createUser, 403)
	assert.Contains(t, call(root, "POST", "user/", createUser, 403), "SECURITY_PROOF_REQUIRED")
	identity, err := service.ParseAccessToken(root)
	require.NoError(t, err)
	binding, err := service.BindVerificationOperation(service.VerificationOperation{Scope: service.VerificationScopeAdminUserCreate, Context: []byte(`{"role":2}`)})
	require.NoError(t, err)
	proof, err := service.CompleteSecurityVerification(identity, binding, "password")
	require.NoError(t, err)
	assert.Contains(t, call(root, "POST", "user/", createUser, 200, proof.ProofToken), `"success":true`)
	var newSupplier model.User
	require.NoError(t, model.DB.Where("username = ?", "new-supplier").First(&newSupplier).Error)
	assert.Equal(t, common.RoleChannelProvider, newSupplier.Role)
	assert.Contains(t, call(root, "POST", "user/", createUser, 403, proof.ProofToken), "SECURITY_PROOF_CONSUMED")
	const body = `{"mode":"single","channel":{"id":99,"type":1,"name":"private-a","models":"gpt-4o-mini","key":"test-key","owner_user_id":999,"group":"vip","status":2,"ratio":8,"priority":999,"weight":77,"balance":90,"used_quota":123,"setting":"{\"proxy\":\"http://localhost\"}","settings":"{}"}}`
	call(member, "GET", "channel/", "", 403)
	call(read, "POST", "channel/", body, 403)
	call(create, "GET", "channel/", "", 403)
	for _, p := range []string{"log/self", "log/self/export", "token/", "user/models", "user/topup/self", "data/self", "channel/test", "channel/ops", "channel/update_balance", "channel/channel-name-list", "channel/models_enabled", "audit/self", "user/"} {
		call(a, "GET", p, "", 403)
	}
	call(a, "POST", "channel/fix", "{}", 403)
	call(a, "DELETE", "channel/disabled", "", 403)
	assert.NotContains(t, call(a, "GET", "user/self", "", 200), `"used_quota"`)
	assert.Contains(t, call(a, "GET", "user/menu", "", 200), `"channel"`)
	result := call(create, "POST", "channel/", body, 200)
	require.Contains(t, result, `"success":true`)
	var ch model.Channel
	require.NoError(t, model.DB.Where("name = ?", "private-a").First(&ch).Error)
	require.Equal(t, id, ch.OwnerUserID)
	assert.NotEqual(t, 99, ch.Id)
	assert.Equal(t, "default", ch.Group)
	assert.EqualValues(t, 100, ch.GetWeight())
	assert.Zero(t, ch.GetPriority())
	assert.Zero(t, ch.UsedQuota)
	assert.Zero(t, ch.Balance)
	assert.Empty(t, ch.GetSetting().Proxy)
	chosen, err := model.GetRandomSatisfiedChannel("default", "gpt-4o-mini", 0, nil)
	require.NoError(t, err)
	require.NotNil(t, chosen)
	assert.Equal(t, ch.Id, chosen.Id)
	cid := strconv.Itoa(ch.Id)
	require.NoError(t, model.DB.Model(&ch).Updates(map[string]any{"balance": 55, "used_quota": 666, "priority": 8}).Error)
	for _, path := range []string{"channel/", "channel/search?keyword=private", "channel/?tag_mode=true&owner_user_id=" + strconv.Itoa(id)} {
		own := call(read, "GET", path, "", 200)
		assert.Contains(t, own, "private-a")
		assert.Contains(t, own, `"balance":55`)
		assert.Contains(t, own, `"used_quota":666`)
		assert.NotContains(t, own, "test-key")
		other := call(b, "GET", path, "", 200)
		assert.Contains(t, other, `"total":0`)
		assert.Contains(t, other, `"type_counts":{}`)
		assert.NotContains(t, other, "private-a")
	}
	for _, path := range []string{"channel/", "channel/test/", "channel/update_balance/", "channel/fetch_models/"} {
		call(b, "GET", path+cid, "", 404)
	}
	// Use the real supplier client with a local TLS fixture for the upstream.
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/dashboard/billing/subscription":
			_, _ = io.WriteString(w, `{"hard_limit_usd":50}`)
		case "/v1/dashboard/billing/usage":
			_, _ = io.WriteString(w, `{"total_usage":500}`)
		case "/suno/fetch":
			_, _ = io.WriteString(w, "supplier task")
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-4o-mini"}]}`)
		case "/v1/chat/completions":
			_, _ = io.WriteString(w, `{"id":"chatcmpl-test","model":"gpt-4o-mini","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		default:
			t.Errorf("unexpected upstream path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	client := service.SupplierHTTPClient()
	oldTransport := client.Transport
	transport := upstream.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	client.Transport = transport
	defer func() { client.Transport = oldTransport; transport.CloseIdleConnections() }()
	for _, enabled := range []bool{false, true} {
		previous := common.RequestTimingEnabled
		common.RequestTimingEnabled = enabled
		adaptor := &suno.TaskAdaptor{}
		service.AttachChannelTaskScope(t.Context(), adaptor, &ch)
		resp, err := adaptor.FetchTask("https://supplier.invalid", "test-key", nil, "")
		common.RequestTimingEnabled = previous
		require.NoError(t, err)
		result, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		assert.Equal(t, "supplier task", string(result))
	}
	assert.Contains(t, call(a, "GET", "channel/update_balance/"+cid, "", 200), `"balance":45`)
	assert.Contains(t, call(a, "GET", "channel/fetch_models/"+cid, "", 200), "gpt-4o-mini")
	assert.Contains(t, call(a, "GET", "channel/test/"+cid+"?model=gpt-4o-mini", "", 200), `"success":true`)
	call(b, "POST", "channel/"+cid+"/status", `{"status":2}`, 404)
	call(b, "POST", "channel/multi_key/manage", `{"channel_id":`+cid+`,"action":"get_key_status"}`, 404)
	call(b, "DELETE", "channel/"+cid, "", 404)
	patch := `{"id":` + cid + `,"name":"updated","group":"vip","priority":117,"owner_user_id":987,"used_quota":111}`
	call(b, "PUT", "channel/", patch, 404)
	assert.Contains(t, call(a, "PUT", "channel/", patch, 200), `"success":true`)
	require.NoError(t, model.DB.First(&ch, ch.Id).Error)
	assert.Equal(t, id, ch.OwnerUserID)
	assert.Equal(t, "updated", ch.Name)
	assert.Equal(t, "default", ch.Group)
	assert.EqualValues(t, 8, ch.GetPriority())
	assert.EqualValues(t, 666, ch.UsedQuota)
	assert.Contains(t, call(a, "GET", "channel/test/"+cid+"?model=not-configured", "", 200), `"success":false`)
	assert.Contains(t, call(a, "POST", "channel/", strings.Replace(body, `"type":1`, `"type":1,"base_url":"https://127.0.0.1"`, 1), 200), `"success":false`)
	assert.Contains(t, call(a, "PUT", "channel/", `{"id":`+cid+`,"base_url":"https://api.openai.com"}`, 200), `"success":false`)
	assert.Contains(t, call(a, "PUT", "channel/", `{"id":`+cid+`,"test_model":"missing"}`, 200), `"success":false`)
	write := pat("channel:write")
	assert.Contains(t, call(write, "PUT", "channel/", `{"id":`+cid+`,"key":"not-allowed"}`, 200), `"success":false`)
	assert.Contains(t, call(a, "POST", "channel/"+cid+"/status", `{"status":2}`, 200), `"data":true`)
	assert.Contains(t, call(a, "POST", "channel/"+cid+"/status", `{"status":1}`, 200), `"data":true`)
	call(a, "POST", "channel/"+cid+"/status", `{"status":2}`, 200)
	call(root, "POST", "channel/"+cid+"/status", `{"status":2}`, 200)
	call(a, "POST", "channel/"+cid+"/status", `{"status":1}`, 200)
	require.NoError(t, model.DB.First(&ch, ch.Id).Error)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, ch.Status)
	assert.Contains(t, call(root, "GET", "channel/", "", 200), "updated")
	call(a, "DELETE", "channel/"+cid, "", 200)
	call(a, "GET", "channel/"+cid, "", 404)
	const aws = `{"mode":"single","channel":{"type":33,"name":"cloud","key":"access|secret|us-east-1","models":"claude","group":"default","model_mapping":"{\"claude\":\"example\"}","status":1,"auto_ban":1,"settings":"{}"}}`
	require.Contains(t, call(create, "POST", "channel/", aws, 200), `"success":true`)
	assert.Contains(t, call(admin, "GET", "channel/?owner_user_id="+strconv.Itoa(id), "", 200), "cloud")
	assert.NotContains(t, call(root, "GET", "channel/?owner_user_id=0", "", 200), "cloud")
	assert.NotContains(t, call(a, "GET", "channel/", "", 200), "secret")
	const multi = `{"mode":"multi_to_single","multi_key_mode":"polling","channel":{"type":1,"name":"pool","key":"short1\nshort2","models":"demo"}}`
	require.Contains(t, call(a, "POST", "channel/", multi, 200), `"success":true`)
	var pool model.Channel
	require.NoError(t, model.DB.Where("name = ?", "pool").First(&pool).Error)
	require.Equal(t, id, pool.OwnerUserID)
	action := `{"channel_id":` + strconv.Itoa(pool.Id) + `,"action":"get_key_status"}`
	call(b, "POST", "channel/multi_key/manage", action, 404)
	status := call(a, "POST", "channel/multi_key/manage", action, 200)
	assert.Contains(t, status, `"total":2`)
	assert.NotContains(t, status, "short")
	call(a, "POST", "channel/"+strconv.Itoa(pool.Id)+"/key", "{}", 403)

	// Exercise the registered API for each provider, including types whose
	// credentials or configuration differ from the OpenAI form.
	const pluginSource = `
export const meta = {apiVersion: 1, key: "provider-login", name: "Provider login", version: "1.0.0", author: {name: "Test"},
  baseUrl: "https://8.8.8.8", relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat"}]};
export function login(ctx, input) {
  if (input === null) return {type: "fields", session: {}, fields: [{name: "token", label: "Token", type: "password", required: true}]};
  return {type: "done", credential: {token: input.fields.token}, headers: {Authorization: "Bearer " + input.fields.token}};
}
`
	_, err = jsplugin.DefaultRegistry.Register(pluginSource, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister("provider-login") })
	options := call(a, "GET", "task_plugin_options", "", 200)
	require.Contains(t, options, "provider-login")
	assert.NotContains(t, options, "usageSchema")
	call(a, "GET", "request_plugin/instances", "", 403)
	for typ, name := range constant.ChannelTypeNames {
		if typ == constant.ChannelTypeUnknown {
			continue
		}
		t.Run(name, func(t *testing.T) {
			upstream := "https://8.8.8.8"
			in := model.Channel{Type: typ, Name: "type-" + strconv.Itoa(typ), Models: "supplier-model", Key: "private-key", BaseURL: &upstream}
			switch typ {
			case constant.ChannelTypeAzure:
				in.Other, in.OtherSettings = "2024-10-21", `{"azure_responses_version":"2025-04-01-preview"}`
			case constant.ChannelTypeAws, constant.ChannelTypeAwsV2:
				in.BaseURL, in.Key, in.OtherSettings = nil, "api-key|us-east-1", `{"aws_key_type":"api_key"}`
			case constant.ChannelTypeVertexAi:
				in.BaseURL, in.Other = nil, `{"default":"us-central1"}`
				in.OtherSettings = `{"vertex_key_type":"api_key","vertex_project_id":"project","vertex_api_version":"v1beta1"}`
			case constant.ChannelTypeCodex:
				in.Key = `{"access_token":"test-credential","account_id":"example"}`
			case constant.ChannelTypeAdvancedCustom:
				in.OtherSettings = `{"advanced_custom":{"advanced_routes":[{"incoming_path":"/v1/chat/completions","upstream_path":"/chat"}]}}`
			case constant.ChannelTypeTaskPlugin:
				in.BaseURL, in.Key = nil, ""
				in.Setting = common.GetPointer(`{"task_plugin_key":"provider-login"}`)
			}
			payload, err := common.Marshal(gin.H{"mode": "single", "channel": in})
			require.NoError(t, err)
			require.Contains(t, call(create, "POST", "channel/", string(payload), 200), `"success":true`)
			var saved model.Channel
			require.NoError(t, model.DB.Where("name = ?", in.Name).First(&saved).Error)
			assert.Equal(t, typ, saved.Type)
			assert.Equal(t, id, saved.OwnerUserID)
			assert.Equal(t, in.Other, saved.Other)
			if in.OtherSettings != "" {
				assert.JSONEq(t, in.OtherSettings, saved.OtherSettings)
			}
			path := "channel/" + strconv.Itoa(saved.Id)
			info := call(read, "GET", path, "", 200)
			assert.NotContains(t, info, "private-key")
			if typ == constant.ChannelTypeAzure {
				assert.Contains(t, info, "2025-04-01-preview")
				for _, edit := range []string{`"other":"changed"`, `"settings":"{}"`} {
					assert.Contains(t, call(write, "PUT", "channel/", `{"id":`+strconv.Itoa(saved.Id)+","+edit+"}", 200), `"success":false`)
				}
			}
			if typ == constant.ChannelTypeTaskPlugin {
				assert.Equal(t, "provider-login", saved.GetSetting().TaskPluginKey)
				assert.Equal(t, upstream, saved.GetBaseURL())
				assert.Contains(t, call(b, "POST", path+"/plugin_login", "{}", 200), `"success":false`)
				assert.Equal(t, common.ChannelStatusAutoDisabled, saved.Status)
				started := call(a, "POST", path+"/plugin_login", "{}", 200)
				var login struct {
					Data struct {
						Flow string `json:"flow"`
					} `json:"data"`
				}
				require.NoError(t, common.UnmarshalJsonStr(started, &login))
				require.NotEmpty(t, login.Data.Flow)
				step, err := common.Marshal(gin.H{"flow": login.Data.Flow, "input": gin.H{"fields": gin.H{"token": "upstream-credential"}}})
				require.NoError(t, err)
				resume := path + "/plugin_login/continue"
				assert.Contains(t, call(b, "POST", resume, string(step), 200), `"success":false`)
				result := call(a, "POST", resume, string(step), 200)
				require.Contains(t, result, `"success":true`)
				assert.NotContains(t, result, "upstream-credential")
				assert.Contains(t, call(a, "POST", resume, string(step), 200), `"success":false`)
				require.NoError(t, model.DB.First(&saved, saved.Id).Error)
				assert.Equal(t, common.ChannelStatusEnabled, saved.Status)
				assert.NotContains(t, call(read, "GET", path, "", 200), "upstream-credential")
			}
		})
	}
	// A provider may be deployed before the console catalog and the channel
	// name map know its ID. Both accounts use the same API and provider fields.
	for _, actor := range []struct {
		name, token string
		owner       int
	}{{"root", root, 0}, {"supplier", create, id}} {
		in := model.Channel{
			Name: actor.name + "-future", Type: 9999, Models: "future-model", Key: "future-key", Other: "future-region",
			Setting:       common.GetPointer(`{"future_endpoint_mode":"regional"}`),
			OtherSettings: `{"future_options":{"revision":"v2"}}`,
		}
		payload, err := common.Marshal(gin.H{"mode": "single", "channel": in})
		require.NoError(t, err)
		require.Contains(t, call(actor.token, "POST", "channel/", string(payload), 200), `"success":true`)
		var saved model.Channel
		require.NoError(t, model.DB.Where("name = ?", in.Name).First(&saved).Error)
		assert.Equal(t, actor.owner, saved.OwnerUserID)
		assert.Equal(t, in.Type, saved.Type)
		assert.Equal(t, in.Other, saved.Other)
		require.NotNil(t, saved.Setting)
		assert.JSONEq(t, *in.Setting, *saved.Setting)
		assert.JSONEq(t, in.OtherSettings, saved.OtherSettings)
		path := "channel/" + strconv.Itoa(saved.Id)
		call(b, "GET", path, "", 404)
		if actor.owner == 0 {
			call(a, "GET", path, "", 404)
			continue
		}
		assert.Contains(t, call(read, "GET", path, "", 200), "future_endpoint_mode")
		negative := `{"id":` + strconv.Itoa(saved.Id) + `,"type":-1,"key":"future-key"}`
		assert.Contains(t, call(a, "PUT", "channel/", negative, 200), `"success":false`)
		updated := call(a, "PUT", "channel/", `{"id":`+strconv.Itoa(saved.Id)+`,"name":"renamed","settings":"{\"future_options\":{\"revision\":\"v3\"}}"}`, 200)
		assert.Contains(t, updated, `"success":true`)
		assert.Contains(t, updated, "future_endpoint_mode")
		assert.Contains(t, updated, "v3")
		assert.NotContains(t, updated, "future-key")
	}
	for _, fields := range []string{
		`"type":0`, `"type":-1`, `"type":4`,
		`"type":3,"base_url":"https://127.0.0.1"`, `"type":79,"base_url":"http://8.8.8.8"`,
		`"type":74,"base_url":"https://8.8.8.8","settings":"{\"advanced_custom\":{\"advanced_routes\":[{\"incoming_path\":\"/v1/chat/completions\",\"upstream_path\":\"https://127.0.0.1/chat\"}]}}"`,
	} {
		request := `{"mode":"single","channel":{"name":"invalid","models":"m","key":"key",` + fields + "}}"
		assert.Contains(t, call(create, "POST", "channel/", request, 200), `"success":false`, fields)
	}
}

func TestUIDRefundRootSession(t *testing.T) {
	if os.Getenv("TEST_UID_REFUND_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUIDRefundRootSession$")
		cmd.Env = append(os.Environ(), "TEST_UID_REFUND_CHILD=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}
	t.Chdir(t.TempDir())
	t.Setenv("NODE_TYPE", "master")
	t.Setenv("SQL_DSN", "local")
	t.Setenv("SQLITE_PATH", filepath.Join(t.TempDir(), "uid.db"))
	t.Setenv("QUOTA_DATA_SPOOL_DIR", t.TempDir())
	t.Setenv("LOG_SQL_DSN", "")
	common.InitEnv()
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	engine := newAccessTokenScopeTestEngine(t)
	paths := map[string]string{"preview": "POST", "commit": "POST", "history": "GET"}
	payload := model.RefundRequest{UID: "abc"}
	var response string
	call := func(path, token string) int {
		body, err := common.Marshal(payload)
		require.NoError(t, err)
		req := httptest.NewRequest(paths[path], "https://example.org/api/admin/uid-refunds/"+path+"?uid=abc", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		response = rec.Body.String()
		return rec.Code
	}
	for path := range paths {
		assert.Equal(t, http.StatusUnauthorized, call(path, ""), path)
	}
	for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser, common.RoleRootUser} {
		user := model.User{Username: fmt.Sprintf("refund-%d", role), AffCode: fmt.Sprintf("ref-%d", role), Role: role, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1}
		require.NoError(t, model.DB.Create(&user).Error)
		auth, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "test")
		require.NoError(t, err)
		if role != common.RoleRootUser {
			for path := range paths {
				assert.Equal(t, http.StatusForbidden, call(path, auth.AccessToken), path)
			}
			continue
		}
		assert.Equal(t, http.StatusOK, call("history", auth.AccessToken))
		assert.Equal(t, http.StatusBadRequest, call("preview", auth.AccessToken))
		assert.Equal(t, http.StatusConflict, call("commit", auth.AccessToken))

		// Project the result through the same consume log, hourly aggregation,
		// dashboard endpoints and UID statistics a real user would see.
		common.LogConsumeEnabled, common.DataExportEnabled = true, true
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
		ctx.Set(common.RequestIdKey, "purchase")
		ctx.Set("username", user.Username)
		const unit = 500000
		model.RecordConsumeLog(ctx, user.Id, model.RecordConsumeLogParams{ClientUserId: "abc", ModelName: "model", Quota: 500 * unit, PromptTokens: 25})
		require.NoError(t, model.SaveQuotaDataCache())
		payload.CreatedAt = common.GetTimestamp()
		payload.Reason, payload.AmountUSD = "private credit note", "100"
		require.Equal(t, http.StatusOK, call("preview", auth.AccessToken), response)
		var result struct {
			Data model.RefundPreview `json:"data"`
		}
		require.NoError(t, common.UnmarshalJsonStr(response, &result))
		require.EqualValues(t, 400*unit, result.Data.MonthlyUsed-int64(result.Data.Refund.RefundQuota))
		payload.RefundNo = result.Data.Refund.RefundNo
		require.Equal(t, http.StatusOK, call("commit", auth.AccessToken), response)
		require.Equal(t, http.StatusOK, call("history", auth.AccessToken))
		assert.Contains(t, response, payload.RefundNo)
		assert.Contains(t, response, payload.Reason)
		stats, err := model.SumUsedQuota(0, 0, 0, "", "", "", 0, "", []string{"abc"})
		require.NoError(t, err)
		assert.Equal(t, 400*unit, stats.Quota)
		assert.Equal(t, 1, stats.Rpm)
		assert.Equal(t, 25, stats.Tpm)
		var after model.User
		require.NoError(t, model.DB.First(&after, user.Id).Error)
		assert.Equal(t, user.Quota, after.Quota)
		raw := model.AccessTokenPrefix + "refund"
		grant := model.UserAccessToken{UserId: user.Id, Name: "root", TokenHash: model.AccessTokenFingerprint(raw)}
		require.NoError(t, grant.SetScopes([]string{"option:write", "log:read"}))
		require.NoError(t, model.DB.Create(&grant).Error)
		for path := range paths {
			assert.Equal(t, http.StatusForbidden, call(path, raw), path)
		}
	}
}
