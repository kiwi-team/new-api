package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func newPricingHTTPClient() *http.Client {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	protected := protectedFetchDialer{resolver: net.DefaultResolver, dialContext: dialer.DialContext, getProtection: currentFetchProtection}
	transport := &http.Transport{DialContext: protected.DialContext, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, TLSHandshakeTimeout: 5 * time.Second, IdleConnTimeout: 30 * time.Second}
	return &http.Client{Transport: transport, Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func priceEndpoint(env *model.SyncEnvironment, path string) (string, error) {
	endpoint, err := url.Parse(strings.TrimRight(env.ApiUrl, "/") + path)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || ValidateSSRFProtectedFetchURL(endpoint.String()) != nil {
		return "", errors.New("Target HTTPS address is not allowed")
	}
	return endpoint.String(), nil
}

var (
	errPricePeerUnreachable = errors.New("Target environment is unreachable")
	errPricePeerTemporary   = errors.New("Target temporarily unavailable")
	errPriceCredential      = errors.New("The target rejected the price sync token, source site or IP address")
	errPriceCapabilities    = errors.New("The target does not support price sync")
)

func pricePeerIdentity(ctx context.Context, env *model.SyncEnvironment, client *http.Client) (string, error) {
	endpoint, err := priceEndpoint(env, "/api/sync/pricing/capabilities")
	if err != nil {
		return "", err
	}
	token, err := env.PricingToken()
	if err != nil {
		return "", err
	}
	source, err := model.PricingSiteID()
	if err != nil {
		return "", errors.New("Cannot load target environment")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", errors.New("Invalid target address")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Pricing-Source", source)
	resp, err := client.Do(req)
	if err != nil {
		return "", errPricePeerUnreachable
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return "", errPriceCredential
	case resp.StatusCode >= 500 || resp.StatusCode == 429 || resp.StatusCode == 408:
		return "", errPricePeerTemporary
	case resp.StatusCode != http.StatusOK:
		return "", errPriceCapabilities
	}
	var capabilities struct {
		Site    string `json:"site_id"`
		Version int    `json:"schema_version"`
	}
	if common.DecodeJsonBody(io.LimitReader(resp.Body, 4096), &capabilities) != nil || capabilities.Site == "" || len(capabilities.Site) > 128 || strings.ContainsAny(capabilities.Site, "\r\n") || capabilities.Version != 1 {
		return "", errPriceCapabilities
	}
	return capabilities.Site, nil
}

// TestEnvironmentConnection verifies pricing authorization. An older or HTTP
// deployment can still report ordinary connectivity via its public status endpoint.
func TestEnvironmentConnection(ctx context.Context, env *model.SyncEnvironment) (pricingIssue string, err error) {
	client := newPricingHTTPClient()
	defer client.CloseIdleConnections()
	remote, err := pricePeerIdentity(ctx, env, client)
	if err != nil {
		if !errors.Is(err, model.ErrPricingTokenMissing) && !errors.Is(err, errPriceCapabilities) && !strings.HasPrefix(strings.ToLower(env.ApiUrl), "http://") {
			return "", err
		}
		if err := testEnvironmentStatus(ctx, client, env.ApiUrl); err != nil {
			return "", err
		}
		return err.Error(), nil
	}
	local, err := model.PricingSiteID()
	if err != nil {
		return "", errors.New("Cannot load target environment")
	}
	if err := env.BindPricingSite(ctx, remote); err != nil {
		if errors.Is(err, model.ErrPricingIdentityChanged) {
			return "", err
		}
		return "", errors.New("Cannot load target environment")
	}
	if remote == local {
		return "", model.ErrPricingIdentityChanged
	}
	return "", nil
}

func StartPricingDeliveries(ctx context.Context) {
	client := newPricingHTTPClient()
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		if err := DispatchPricingDeliveries(ctx, client); err != nil && ctx.Err() == nil {
			common.SysError("price delivery: " + err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func DispatchPricingDeliveries(ctx context.Context, client *http.Client) error {
	now := time.Now().Unix()
	var ids []int64
	db := model.DB.WithContext(ctx)
	due := db.Model(&model.PricingDelivery{}).Where("status IN ? AND next_attempt <= ?", []string{"pending", "retry", "sending", "paused"}, now)
	if err := due.Session(&gorm.Session{}).Order("next_attempt,id").Limit(32).Pluck("id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		lease := uuid.NewString()
		claimed := due.Session(&gorm.Session{}).Where("id = ?", id).Updates(map[string]any{"lease": lease, "status": "sending", "next_attempt": time.Now().Add(time.Minute).Unix()})
		if claimed.Error != nil {
			return claimed.Error
		}
		if claimed.RowsAffected == 0 {
			continue
		}
		// A conflict may have been reviewed since the initial scan. Use the
		// conditions attached to the lease we actually acquired.
		var job model.PricingDelivery
		if err := db.Where("id = ? AND lease = ?", id, lease).Take(&job).Error; err != nil {
			return err
		}
		status, reply := deliverPrice(ctx, job, client)
		current := ""
		if reply.Current != nil {
			encoded, _ := common.Marshal(reply.Current)
			current = string(encoded)
		}
		delay := min(1800, 5<<min(job.Attempts, 9))
		updates := map[string]any{"status": status, "message": reply.Message, "current_price": current, "applied_revision": reply.AppliedRevision, "conflict_hash": reply.Hash, "lease": "", "attempts": job.Attempts + 1, "next_attempt": time.Now().Unix() + int64(delay+rand.IntN(delay/4+1))}
		if status == "paused" {
			updates["attempts"] = job.Attempts
			updates["next_attempt"] = time.Now().Unix() + 30
		}
		if err := db.Model(&job).Where("lease = ?", lease).Updates(updates).Error; err != nil {
			return err
		}
	}
	return nil
}

func deliverPrice(ctx context.Context, job model.PricingDelivery, client *http.Client) (string, model.PriceReply) {
	var env model.SyncEnvironment
	err := model.DB.WithContext(ctx).First(&env, job.EnvironmentID).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return "blocked", model.PriceReply{Message: "Target environment was removed"}
	case err != nil:
		return "retry", model.PriceReply{Message: "Cannot load target environment"}
	case env.Status != 1:
		return "paused", model.PriceReply{Message: "Target environment is disabled"}
	}
	if job.TargetURL != "" && job.TargetURL != strings.TrimRight(env.ApiUrl, "/") {
		return "blocked", model.PriceReply{Message: model.ErrPricingIdentityChanged.Error()}
	}
	if issue := env.PricingTargetIssue(); issue != "" {
		return "blocked", model.PriceReply{Message: issue}
	}
	endpoint, err := priceEndpoint(&env, "/api/sync/pricing/apply")
	if err != nil {
		return "blocked", model.PriceReply{Message: err.Error()}
	}
	local, err := model.PricingSiteID()
	if err != nil {
		return "retry", model.PriceReply{Message: "Cannot load target environment"}
	}
	var snapshot model.PriceSnapshot
	if common.UnmarshalJsonStr(job.Payload, &snapshot) != nil || snapshot.Source != local || snapshot.Target != job.TargetSiteID {
		return "blocked", model.PriceReply{Message: model.ErrPricingIdentityChanged.Error()}
	}
	remote := env.PricingSiteID
	if remote == "" {
		remote, err = pricePeerIdentity(ctx, &env, client)
		if err != nil {
			if errors.Is(err, errPricePeerUnreachable) || errors.Is(err, errPricePeerTemporary) {
				return "retry", model.PriceReply{Message: err.Error()}
			}
			return "blocked", model.PriceReply{Message: err.Error()}
		}
	}
	if snapshot.Target != "" && snapshot.Target != remote {
		return "blocked", model.PriceReply{Message: model.ErrPricingIdentityChanged.Error()}
	}
	if env.PricingSiteID == "" {
		if err := env.BindPricingSite(ctx, remote); err != nil {
			if errors.Is(err, model.ErrPricingIdentityChanged) {
				return "blocked", model.PriceReply{Message: err.Error()}
			}
			return "retry", model.PriceReply{Message: "Cannot load target environment"}
		}
	}
	if remote == local {
		return "blocked", model.PriceReply{Message: model.ErrPricingIdentityChanged.Error()}
	}
	if snapshot.Target == "" {
		// Freeze the discovered recipient before sending. A lost receipt or a
		// restarted worker must replay the exact same snapshot to that site.
		snapshot.Target = remote
		payload, err := common.Marshal(snapshot)
		if err != nil {
			return "blocked", model.PriceReply{Message: "Invalid stored price publication"}
		}
		saved := model.DB.WithContext(ctx).Model(&job).Where("lease = ?", job.Lease).Updates(map[string]any{"target_site_id": remote, "payload": string(payload)})
		if saved.Error != nil || saved.RowsAffected != 1 {
			return "retry", model.PriceReply{Message: "Cannot load target environment"}
		}
	}
	body, err := common.Marshal(model.PriceApplyRequest{Snapshot: snapshot, ExpectedHash: job.ExpectedHash, Confirmed: job.Confirmed})
	if err != nil {
		return "blocked", model.PriceReply{Message: "Invalid stored price publication"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "blocked", model.PriceReply{Message: "Invalid target address"}
	}
	req.Header.Set("Content-Type", "application/json")
	token, err := env.PricingToken()
	if err != nil {
		return "blocked", model.PriceReply{Message: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Pricing-Source", snapshot.Source)
	response, err := client.Do(req)
	if err != nil {
		return "retry", model.PriceReply{Message: "Target environment is unreachable"}
	}
	defer response.Body.Close()
	if response.StatusCode >= 500 || response.StatusCode == 429 || response.StatusCode == 408 {
		return "retry", model.PriceReply{Message: "Target temporarily unavailable"}
	}
	if response.StatusCode == 401 || response.StatusCode == 403 {
		return "blocked", model.PriceReply{Message: errPriceCredential.Error()}
	}
	var reply model.PriceReply
	data, err := io.ReadAll(io.LimitReader(response.Body, 1024*1024+1))
	if err != nil || len(data) > 1024*1024 || common.Unmarshal(data, &reply) != nil || reply.Site != snapshot.Target || reply.Model != snapshot.Model || reply.Revision != snapshot.Revision {
		return "blocked", model.PriceReply{Message: "Target returned an incompatible price receipt"}
	}
	switch {
	case response.StatusCode == 200 && (reply.Status == "applied" || reply.Status == "superseded"):
		return reply.Status, reply
	case response.StatusCode == http.StatusAccepted && reply.Status == "refresh_pending":
		return "retry", reply
	case response.StatusCode == 409 && reply.Status == "conflict" && len(reply.Hash) == 64:
		return "conflict", reply
	default:
		return "blocked", reply
	}
}
