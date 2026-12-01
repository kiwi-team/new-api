package controller

import (
	"bytes"
	"errors"
	"fmt"
	"github.com/QuantumNous/new-api/middleware"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each side has a separate real database. The synchronous HTTP exchange
// switches the host globals only while the source worker is waiting for its
// receipt. No application goroutines are running in this fixture.
func TestPricingPublicationDatabaseMatrix(t *testing.T) {
	if worker := os.Getenv("TEST_PRICE_WRITER_CHILD"); worker != "" {
		common.SQLitePath = os.Getenv("TEST_PRICE_WRITER_SQLITE")
		common.IsMasterNode = false
		common.OptionMap = map[string]string{}
		require.NoError(t, model.InitDB())
		model.LOG_DB = model.DB
		targetID, err := strconv.Atoi(os.Getenv("TEST_PRICE_WRITER_TARGET"))
		require.NoError(t, err)
		publish := &model.PricePublishOptions{RequestID: "writer-" + worker, EnvironmentIDs: []int{targetID}}
		change := model.ModelPricingChange{ModelName: publish.RequestID, ExpectedVersion: model.ModelPricingVersion(model.PricingValues{}), Pricing: model.PricingValues{"billing_setting.billing_mode": "tiered_expr", "billing_setting.billing_expr": `tier("free",0)`}}
		_, err = model.SavePricingChanges(7, []model.ModelPricingChange{change}, publish, false)
		require.NoError(t, err)
		publish.RequestID += "-race"
		change.ModelName = "shared-write"
		_, err = model.SavePricingChanges(7, []model.ModelPricingChange{change}, publish, false)
		require.True(t, err == nil || errors.Is(err, model.ErrModelPricingConflict), "%v", err)
		return
	}
	for _, dialect := range []struct{ name, dsn string }{{"sqlite", ""}, {"mysql", os.Getenv("TEST_MYSQL_DSN")}, {"postgres", os.Getenv("TEST_POSTGRES_DSN")}} {
		t.Run(dialect.name, func(t *testing.T) {
			if dialect.name != "sqlite" && dialect.dsn == "" {
				t.Skip("database DSN is not configured")
			}
			target := modelManagementDB(t, dialect.name, dialect.dsn)
			tables := []any{&model.SyncEnvironment{}, &model.SystemTask{}, &model.PricingPublication{}, &model.PricingDelivery{}, &model.PricingReceipt{}}
			require.NoError(t, target.AutoMigrate(tables...))
			t.Setenv("PRICING_SYNC_SITE_ID", "")
			token := model.AccessTokenPrefix + strings.Repeat("a", 40)
			root := model.User{Username: "pricing-root", Role: common.RoleRootUser, Status: common.UserStatusEnabled, Group: "default", AffCode: "pr-root"}
			require.NoError(t, target.Create(&root).Error)
			require.NoError(t, target.AutoMigrate(&model.UserAccessToken{}))
			grant := model.UserAccessToken{UserId: root.Id, Name: "pricing", TokenHash: model.AccessTokenFingerprint(token)}
			require.NoError(t, grant.SetScopes([]string{"option:write"}))
			require.NoError(t, target.Create(&grant).Error)
			targetSite, err := model.PricingSiteID()
			require.NoError(t, err)
			require.NotEmpty(t, targetSite)
			name := "Price::Case"
			empty := model.ModelPricingVersion(model.PricingValues{})
			require.NoError(t, model.UpdateModelPricing([]model.ModelPricingChange{
				{ModelName: name, ExpectedVersion: empty, Pricing: model.PricingValues{"ModelPrice": 1.0}},
				{ModelName: "local-only", ExpectedVersion: empty, Pricing: model.PricingValues{"ModelPrice": 3.0}},
			}))
			source := modelManagementDB(t, dialect.name, dialect.dsn)
			require.NoError(t, source.AutoMigrate(tables...))
			sourceSite, err := model.PricingSiteID()
			require.NoError(t, err)
			require.NotEqual(t, sourceSite, targetSite)
			receiver := gin.New()
			receiver.Use(middleware.RootAuth())
			receiver.GET("/api/sync/pricing/capabilities", PriceCapabilities)
			receiver.POST("/api/sync/pricing/apply", ApplyPricingPublication)
			offline := true
			remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if offline {
					w.WriteHeader(503)
					return
				}
				model.DB = target
				defer func() { model.DB = source }()
				receiver.ServeHTTP(w, r)
			}))
			t.Cleanup(remote.Close)
			fetch := system_setting.GetFetchSetting()
			old := fetch.EnableSSRFProtection
			fetch.EnableSSRFProtection = false
			t.Cleanup(func() { fetch.EnableSSRFProtection = old })
			health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/status", r.URL.Path)
				assert.Empty(t, r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(health.Close)
			issue, err := service.TestEnvironmentConnection(t.Context(), &model.SyncEnvironment{ApiUrl: health.URL, RootToken: token})
			require.NoError(t, err)
			assert.Equal(t, "Target HTTPS address is not allowed", issue)
			env := model.SyncEnvironment{Name: "Target", ApiUrl: remote.URL, RootToken: token, NewApiUser: strconv.Itoa(root.Id), Status: 1}
			require.NoError(t, source.Create(&env).Error)
			ignored := model.SyncEnvironment{Name: "Unselected", ApiUrl: "https://other.example.com", Status: 1}
			require.NoError(t, source.Create(&ignored).Error)
			admin := gin.New()
			admin.Use(func(c *gin.Context) { c.Set("id", 7); c.Next() })
			admin.PATCH("/api/option/model_pricing", UpdateModelPricingConfig)
			admin.POST("/api/sync/price-publications", UpdateModelPricingConfig)
			admin.GET("/api/sync/price-publications/:id", GetPricingDeliveries)
			admin.GET("/api/sync/pricing-targets", PricingTargets)
			admin.POST("/api/sync/price-publications/:id/retry", RetryPricingDelivery)
			request := func(method, path string, body any) (int, []byte) {
				b, err := common.Marshal(body)
				require.NoError(t, err)
				w := httptest.NewRecorder()
				admin.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(b)))
				return w.Code, w.Body.Bytes()
			}
			code, body := request("GET", "/api/sync/pricing-targets", nil)
			require.Equal(t, http.StatusOK, code)
			assert.NotContains(t, string(body), token)
			var choices struct {
				Data []struct {
					ID     int
					Ready  bool
					Reason string
				}
			}
			require.NoError(t, common.Unmarshal(body, &choices))
			require.Len(t, choices.Data, 2)
			for _, choice := range choices.Data {
				assert.Equal(t, choice.ID == env.Id, choice.Ready)
				if choice.ID == ignored.Id {
					assert.Equal(t, "Root token is required", choice.Reason)
				}
			}
			expression := `tier("base", p * 2 + c * 8)`
			change := model.ModelPricingChange{ModelName: name, ExpectedVersion: empty, Pricing: model.PricingValues{"billing_setting.billing_mode": "tiered_expr", "billing_setting.billing_expr": expression}}
			opts := model.PricePublishOptions{RequestID: "first", EnvironmentIDs: []int{env.Id}}
			command := gin.H{"changes": []model.ModelPricingChange{change}, "publish": &opts}
			status, data := request("PATCH", "/api/option/model_pricing", command)
			require.Equal(t, 200, status, string(data))
			var result struct {
				Data struct {
					ID int64 `json:"publication_id"`
				}
			}
			require.NoError(t, common.Unmarshal(data, &result))
			id := result.Data.ID
			require.Positive(t, id)
			status, data = request("PATCH", "/api/option/model_pricing", command)
			require.Equal(t, 200, status, string(data))
			var count int64
			require.NoError(t, source.Model(&model.PricingDelivery{}).Count(&count).Error)
			assert.EqualValues(t, 1, count)
			edited := change
			edited.Pricing = model.PricingValues{"billing_setting.billing_mode": "tiered_expr", "billing_setting.billing_expr": `tier("free", 0)`}
			status, _ = request("PATCH", "/api/option/model_pricing", gin.H{"changes": []model.ModelPricingChange{edited}, "publish": opts})
			assert.Equal(t, 409, status, "the request ID is bound to its original command")
			opts.RequestID = "stale"
			status, _ = request("PATCH", "/api/option/model_pricing", command)
			assert.Equal(t, 409, status)
			var job model.PricingDelivery
			load := func() { require.NoError(t, source.First(&job).Error) }
			run := func() { require.NoError(t, service.DispatchPricingDeliveries(t.Context(), remote.Client())); load() }
			run()
			assert.Equal(t, "retry", job.Status)
			retry := func(hash string) {
				status, data := request("POST", fmt.Sprintf("/api/sync/price-publications/%d/retry", id), gin.H{"delivery_id": job.ID, "confirmed_hash": hash})
				require.Equal(t, 200, status, string(data))
			}
			offline = false
			retry("")
			run()
			require.Equal(t, "conflict", job.Status, job.Message)
			require.Equal(t, targetSite, job.TargetSiteID)
			var pinned model.SyncEnvironment
			require.NoError(t, source.First(&pinned, env.Id).Error)
			require.Equal(t, targetSite, pinned.PricingSiteID)
			assert.NotContains(t, job.Payload, token)
			assert.Contains(t, job.CurrentPrice, "ModelPrice")
			status, data = request("GET", fmt.Sprintf("/api/sync/price-publications/%d", id), nil)
			require.Equal(t, 200, status, string(data))
			var history struct {
				Data []struct {
					model.PricingDelivery
					OperatorID int `json:"operator_id"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(data, &history))
			require.Len(t, history.Data, 1)
			assert.Equal(t, 7, history.Data[0].OperatorID)
			assert.Equal(t, job.Payload, history.Data[0].Payload)

			// Review is conditional on the exact price seen in the dialog.
			model.DB = target
			drift, err := model.GetModelPricingSnapshot([]string{name})
			require.NoError(t, err)
			require.NoError(t, model.UpdateModelPricing([]model.ModelPricingChange{{ModelName: name, ExpectedVersion: drift.Entries[0].Version, Pricing: model.PricingValues{"ModelPrice": 1.5}}}))
			model.DB = source
			reviewed := job.ConflictHash
			retry(reviewed)
			run()
			require.Equal(t, "conflict", job.Status, job.Message)
			assert.NotEqual(t, reviewed, job.ConflictHash)
			retry(job.ConflictHash)
			run()
			require.Equal(t, "applied", job.Status, job.Message)
			model.DB = target
			stored, err := model.GetModelPricingSnapshot([]string{name, "local-only"})
			require.NoError(t, err)
			assert.Equal(t, expression, stored.Entries[0].Configured["billing_setting.billing_expr"])
			assert.NotContains(t, stored.Entries[0].Configured, "ModelPrice")
			assert.Equal(t, 3.0, stored.Entries[1].Configured["ModelPrice"])
			actual, ok := billing_setting.GetBillingExpr(name)
			assert.True(t, ok)
			assert.Equal(t, expression, actual)
			cost, _, err := billingexpr.RunExpr(actual, billingexpr.TokenParams{P: 3, C: 2})
			require.NoError(t, err)
			assert.Equal(t, 22.0, cost)
			model.DB = source
			snap, err := model.GetModelPricingSnapshot([]string{name})
			require.NoError(t, err)
			opts.RequestID = "publish-saved"
			status, data = request("POST", "/api/sync/price-publications", gin.H{"changes": []model.ModelPricingChange{{ModelName: name, ExpectedVersion: snap.Entries[0].Version}}, "publish": opts})
			require.Equal(t, 200, status, string(data))
			require.NoError(t, service.DispatchPricingDeliveries(t.Context(), remote.Client()))
			var savedJob model.PricingDelivery
			require.NoError(t, source.Last(&savedJob).Error)
			require.Equal(t, "applied", savedJob.Status, savedJob.Message)
			model.DB = target
			require.NoError(t, target.Model(&model.PricingPublication{}).Count(&count).Error)
			assert.Zero(t, count, "receiving a publication must not create another publication")
			model.DB = source
			deleted := model.ModelPricingChange{ModelName: name, ExpectedVersion: snap.Entries[0].Version, Operation: "delete"}
			opts.RequestID = "deleted"
			status, data = request("PATCH", "/api/option/model_pricing", gin.H{"changes": []model.ModelPricingChange{deleted}, "publish": opts})
			require.Equal(t, 200, status, string(data))
			require.NoError(t, service.DispatchPricingDeliveries(t.Context(), remote.Client()))
			// A delayed copy of the first delivery cannot resurrect the removed price.
			var first model.PriceSnapshot
			require.NoError(t, common.UnmarshalJsonStr(job.Payload, &first))
			input, _ := common.Marshal(model.PriceApplyRequest{Snapshot: first, ExpectedHash: empty})
			post := func(secret string) *http.Response {
				req, err := http.NewRequest("POST", remote.URL+"/api/sync/pricing/apply", bytes.NewReader(input))
				require.NoError(t, err)
				req.Header.Set("X-Pricing-Source", sourceSite)
				req.Header.Set("Authorization", "Bearer "+secret)
				res, err := remote.Client().Do(req)
				require.NoError(t, err)
				return res
			}
			wrong := post(model.AccessTokenPrefix + "invalid")
			assert.Equal(t, 401, wrong.StatusCode)
			wrong.Body.Close()
			duplicate := post(token)
			var reply model.PriceReply
			require.NoError(t, common.DecodeJson(duplicate.Body, &reply))
			duplicate.Body.Close()
			assert.Equal(t, "superseded", reply.Status)
			assert.NotEqual(t, first.Revision, reply.AppliedRevision)
			original := first
			first.SchemaVersion++
			input, _ = common.Marshal(model.PriceApplyRequest{Snapshot: first, ExpectedHash: empty})
			incompatible := post(token)
			assert.Equal(t, 422, incompatible.StatusCode)
			incompatible.Body.Close()
			first = original
			first.Source = "a-different-source"
			input, _ = common.Marshal(model.PriceApplyRequest{Snapshot: first, ExpectedHash: empty})
			denied := post(token)
			assert.Equal(t, 403, denied.StatusCode)
			denied.Body.Close()

			opts.RequestID = "recreated"
			change.Pricing["billing_setting.billing_expr"] = `tier("free", 0)`
			status, data = request("PATCH", "/api/option/model_pricing", gin.H{"changes": []model.ModelPricingChange{change}, "publish": opts})
			require.Equal(t, 200, status, string(data))
			require.NoError(t, service.DispatchPricingDeliveries(t.Context(), remote.Client()))
			model.DB = target
			snap, err = model.GetModelPricingSnapshot([]string{name})
			require.NoError(t, err)
			assert.Equal(t, `tier("free", 0)`, snap.Entries[0].Configured["billing_setting.billing_expr"])
			pluginModel := "regional-plugin"
			require.NoError(t, model.UpdateModelPricing([]model.ModelPricingChange{{ModelName: pluginModel, ExpectedVersion: empty, Pricing: model.PricingValues{"ModelPrice": 2.0}}}))
			model.DB = source
			const pluginKey = "regional-price-variant"
			plugin := `export const meta={apiVersion:1,key:"regional-price-variant",name:"Regional",version:"1.0.0",author:{name:"Test"},models:["regional-plugin"],fetchMode:"per_task",usageSchema:{seconds:{type:"number",unit:"second"}}};
              export function buildSubmitRequest(){return {};}
              export function parseSubmitResponse(){return {};}
              export function buildQueryRequest(){return {};}
              export function parseTaskResult(){return {};}`
			_, err = jsplugin.DefaultRegistry.Register(plugin, jsplugin.Options{})
			require.NoError(t, err)
			t.Cleanup(func() { jsplugin.DefaultRegistry.Unregister(pluginKey) })
			variants := model.PricingValues{billing_setting.PluginBillingExprOption: map[string]any{pluginKey: `tier("plugin",u("seconds") * 2)`}}
			pluginChange := model.ModelPricingChange{ModelName: pluginModel, ExpectedVersion: empty, Pricing: variants}
			opts.RequestID = "plugin"
			// A stale second row rolls back both the first row and its delivery.
			status, _ = request("PATCH", "/api/option/model_pricing", gin.H{"changes": []model.ModelPricingChange{pluginChange, change}, "publish": opts})
			require.Equal(t, 409, status)
			status, data = request("PATCH", "/api/option/model_pricing", gin.H{"changes": []model.ModelPricingChange{pluginChange}, "publish": opts})
			require.Equal(t, 200, status, string(data))
			jsplugin.DefaultRegistry.Unregister(pluginKey)
			require.NoError(t, service.DispatchPricingDeliveries(t.Context(), remote.Client()))
			var variantJob model.PricingDelivery
			require.NoError(t, source.Where("model_name = ?", pluginModel).First(&variantJob).Error)
			assert.Equal(t, "blocked", variantJob.Status)
			assert.Contains(t, variantJob.Message, pluginKey)
			_, err = jsplugin.DefaultRegistry.Register(plugin, jsplugin.Options{})
			require.NoError(t, err)
			status, data = request("POST", fmt.Sprintf("/api/sync/price-publications/%d/retry", variantJob.PublicationID), gin.H{"delivery_id": variantJob.ID})
			require.Equal(t, 200, status, string(data))
			require.NoError(t, service.DispatchPricingDeliveries(t.Context(), remote.Client()))
			model.DB = target
			loaded, err := model.GetModelPricingSnapshot([]string{pluginModel})
			require.NoError(t, err)
			assert.Equal(t, variants[billing_setting.PluginBillingExprOption], loaded.Entries[0].Configured[billing_setting.PluginBillingExprOption])
			assert.Equal(t, 2.0, loaded.Entries[0].Configured["ModelPrice"])
			model.DB = source
			pluginChange.ExpectedVersion = model.ModelPricingVersion(variants)
			pluginChange.Pricing = model.PricingValues{}
			opts.RequestID = "clear-plugin"
			status, data = request("PATCH", "/api/option/model_pricing", gin.H{"changes": []model.ModelPricingChange{pluginChange}, "publish": opts})
			require.Equal(t, 200, status, string(data))
			require.NoError(t, service.DispatchPricingDeliveries(t.Context(), remote.Client()))
			require.NoError(t, source.Model(&model.PricingDelivery{}).Where("environment_id = ?", ignored.Id).Count(&count).Error)
			assert.Zero(t, count)
			model.DB = target
			loaded, err = model.GetModelPricingSnapshot([]string{pluginModel})
			require.NoError(t, err)
			assert.Equal(t, model.PricingValues{"ModelPrice": 2.0}, loaded.Entries[0].Configured)
			model.DB = source
			// Separate processes exercise the database lock independently of the
			// host mutex. Both distinct edits commit, and only one stale editor wins.
			var writers sync.WaitGroup
			var output [2][]byte
			var failures [2]error
			for n := range failures {
				writers.Go(func() {
					cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPricingPublicationDatabaseMatrix$")
					cmd.Env = append(os.Environ(), fmt.Sprintf("TEST_PRICE_WRITER_CHILD=%d", n), "TEST_PRICE_WRITER_SQLITE="+common.SQLitePath, fmt.Sprintf("TEST_PRICE_WRITER_TARGET=%d", env.Id))
					output[n], failures[n] = cmd.CombinedOutput()
				})
			}
			writers.Wait()
			for n := range failures {
				require.NoError(t, failures[n], "%s", output[n])
			}
			require.NoError(t, source.Model(&model.PricingDelivery{}).Where("model_name IN ?", []string{"writer-0", "writer-1", "shared-write"}).Count(&count).Error)
			assert.EqualValues(t, 3, count)
			persisted, err := model.GetModelPricingSnapshot([]string{"writer-0", "writer-1", "shared-write"})
			require.NoError(t, err)
			for _, entry := range persisted.Entries {
				assert.Equal(t, `tier("free",0)`, entry.Configured["billing_setting.billing_expr"])
			}

			// Revoking the environment's root token stops previously enqueued work.
			require.NoError(t, target.Delete(&grant).Error)
			require.NoError(t, service.DispatchPricingDeliveries(t.Context(), remote.Client()))
			var revoked model.PricingDelivery
			require.NoError(t, source.Where("model_name = ?", "writer-0").First(&revoked).Error)
			assert.Equal(t, "blocked", revoked.Status)
			assert.Equal(t, "The target rejected the Root token or its price write permission", revoked.Message)

			// A retry uses the replacement on the existing environment immediately.
			rotated := model.AccessTokenPrefix + strings.Repeat("b", 40)
			replacement := model.UserAccessToken{UserId: root.Id, Name: "rotated", TokenHash: model.AccessTokenFingerprint(rotated), Scopes: grant.Scopes}
			require.NoError(t, target.Create(&replacement).Error)
			require.NoError(t, (&model.SyncEnvironment{Id: env.Id, RootToken: rotated}).Update())
			status, data = request("POST", fmt.Sprintf("/api/sync/price-publications/%d/retry", revoked.PublicationID), gin.H{"delivery_id": revoked.ID})
			require.Equal(t, http.StatusOK, status, string(data))
			require.NoError(t, service.DispatchPricingDeliveries(t.Context(), remote.Client()))
			require.NoError(t, source.First(&revoked, revoked.ID).Error)
			require.Equal(t, "applied", revoked.Status, revoked.Message)
			// An edit cannot transfer an existing Root token to another address.
			moved := model.SyncEnvironment{Id: env.Id, ApiUrl: "https://replacement.example"}
			require.EqualError(t, moved.Update(), "Root token is required")
			require.NoError(t, source.First(&pinned, env.Id).Error)
			assert.Equal(t, remote.URL, pinned.ApiUrl)
			moved.RootToken = model.AccessTokenPrefix + "replacement"
			require.NoError(t, moved.Update())
			pinned = model.SyncEnvironment{}
			require.NoError(t, source.First(&pinned, env.Id).Error)
			assert.Empty(t, pinned.PricingSiteID)
			require.NoError(t, source.Model(&revoked).Updates(map[string]any{"status": "pending", "next_attempt": 0}).Error)
			require.NoError(t, service.DispatchPricingDeliveries(t.Context(), remote.Client()))
			require.NoError(t, source.First(&revoked, revoked.ID).Error)
			assert.Equal(t, "blocked", revoked.Status)
			assert.Equal(t, model.ErrPricingIdentityChanged.Error(), revoked.Message)

		})
	}
}
