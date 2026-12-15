package router

import (
	"crypto/sha256"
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
