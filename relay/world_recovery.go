package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// RecoverWorldSessions scans the node's persistent journal. Only uploading, starting, expired deliveries and
// pending records with a confirmed reservation are eligible for automatic
// settlement. A crash within a money transfer requires ledger reconciliation.
func RecoverWorldSessions(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		cleanWorldSpools(worldSpoolDir(), time.Now())
		dir := common.GetEnvOrDefaultString("WORLD_JOURNAL_DIR", "world-journal")
		files, err := os.ReadDir(dir)
		if err != nil && !os.IsNotExist(err) {
			logger.LogWarn(ctx, "cannot read world journal")
		}
		for _, entry := range files {
			if ctx.Err() != nil {
				return
			}
			if !strings.HasPrefix(entry.Name(), "world_") || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			stat, err := entry.Info()
			if err != nil || !stat.Mode().IsRegular() || time.Since(stat.ModTime()) < 5*time.Minute {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			if err = recoverWorld(ctx, path); err != nil {
				logger.LogWarn(ctx, "world reconciliation pending: "+entry.Name())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func recoverWorld(parent context.Context, path string) error {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	id := strings.TrimSuffix(filepath.Base(path), ".json")
	owner := common.GetUUID()
	key := "recover:" + id
	ok, err := model.AcquireResourceLease(ctx, key, owner, time.Now().Add(time.Minute).Unix())
	if !ok || err != nil {
		return err
	}
	defer model.ReleaseResourceLease(context.Background(), key, owner)
	// Re-read after claiming: another node may already have committed the result.
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var j worldJournal
	if common.Unmarshal(b, &j) != nil || j.WorldID != id {
		return errors.New("invalid journal")
	}
	// A slow download can exceed the five-minute orphan threshold.
	// A crashed sender leaves a bounded grace period, never a second world.
	if j.Status == "delivering" && j.Reactor != nil {
		if j.DeliveryUntil > time.Now().Unix() {
			return nil
		}
		j.Status = "pending"
		j.DeliveryUntil = 0
	}
	// A file-only reservation cannot own a GPU. The serving process must
	// persist "starting" before it can issue POST /sessions. Never infer
	// rejection from a missing ID in a starting or legacy journal.
	if j.Status == "uploading" && j.Reactor != nil && j.ProviderID == "" {
		j.Status = "pending"
		j.CreationRejected = true
		j.Seconds = common.GetPointer(0.)
	}
	if j.Snapshot == nil || (j.Status != "starting" && j.Status != "pending") {
		return errors.New("requires ledger review")
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request, _ = http.NewRequestWithContext(ctx, "GET", "/v1/worlds/realtime", nil)
	for k, v := range map[constant.ContextKey]any{constant.ContextKeyUserId: j.UserID, constant.ContextKeyTokenId: j.TokenID, constant.ContextKeyClientUserId: j.UID, constant.ContextKeyClientScenairo: j.Scenario, constant.ContextKeyProjectId: j.ProjectID, constant.ContextKeyProjectPlanId: j.PlanID, constant.ContextKeyProjectName: j.ProjectName, constant.ContextKeyUsingGroup: j.Group, constant.ContextKeyOriginalModel: j.Model, constant.ContextKeyChannelId: j.ChannelID, constant.ContextKeyRequestStartTime: j.Started} {
		common.SetContextKey(c, k, v)
	}
	c.Set("token_name", j.TokenName)
	c.Set(common.RequestIdKey, j.RequestID)
	c.Set(common.UpstreamRequestIdKey, j.ProviderID)
	info := relaycommon.GenRelayInfoWs(c, nil)
	info.InitChannelMeta(c)
	if j.UpstreamModel != "" {
		info.UpstreamModelName = j.UpstreamModel
	}
	info.RelayFormat = types.RelayFormatWorld
	info.IsStream = true
	info.ClientIsStream = true
	info.BillingSource = j.Funding
	info.SubscriptionId = j.SubscriptionID
	info.FinalPreConsumedQuota = j.ReservedQuota
	info.TieredBillingSnapshot = j.Snapshot
	info.BillingRequestInput = &billingexpr.RequestInput{}
	info.PriceData.GroupRatioInfo.GroupRatio = j.Snapshot.GroupRatio
	// Older Reactor journals may already have ClosedAt but lack the provider's
	// CreatedAt. Fetch both from the original session before settling.
	if !j.confirmed() {
		if j.ProviderID == "" {
			return errors.New("upstream id unavailable")
		}
		channel, err := model.GetChannelById(j.ChannelID, true)
		if err != nil {
			return err
		}
		info.ChannelType = channel.Type
		if j.UpstreamModel == "" && channel.Type == constant.ChannelTypeReactor {
			info.UpstreamModelName = constant.ReactorGenieModel
		}
		info.ChannelBaseUrl = channel.GetBaseURL()
		if info.ChannelBaseUrl == "" {
			info.ChannelBaseUrl = constant.GetChannelBaseURL(channel.Type)
		}
		info.ChannelSetting = channel.GetSetting()
		info.ApiKey = channel.Key
		if channel.ChannelInfo.IsMultiKey {
			keys := channel.GetKeys()
			if j.KeyIndex < 0 || j.KeyIndex >= len(keys) {
				return errors.New("key index changed")
			}
			info.ApiKey = keys[j.KeyIndex]
		}
		if worldAccountFingerprint(info) != j.CredentialFingerprint {
			return errors.New("channel account changed")
		}
		if j.Reactor != nil {
			if info.ChannelType != constant.ChannelTypeReactor {
				return errors.New("world provider changed")
			}
			s, err := openWorldTransport(ctx, info)
			if err != nil {
				return err
			}
			defer s.close()
			if err = j.confirmReactorClosure(ctx, &s.reactor.coordinator, info.ApiKey); err != nil {
				return err
			}
			if !j.confirmed() {
				return nil
			}
		}
		if info.ChannelType == constant.ChannelTypeGemini {
			// Completed worlds may already refuse a live reconnect. Fetch the stored
			// interaction with its original account before attempting to stop it.
			if strings.ContainsAny(j.ProviderID, "/\\?#") || j.ProviderID == "." || j.ProviderID == ".." {
				return errors.New("invalid interaction id")
			}
			resp, e := googleWorldHTTP(ctx, info, http.MethodGet, "/"+url.PathEscape(j.ProviderID), nil)
			if e == nil {
				var record struct {
					ID     string            `json:"id"`
					Status string            `json:"status"`
					Usage  *googleWorldUsage `json:"usage"`
				}
				if resp.StatusCode == 200 && common.DecodeJson(io.LimitReader(resp.Body, 1<<20), &record) == nil && record.ID == j.ProviderID && record.Status == "completed" {
					j.Seconds = record.Usage.seconds()
					j.ProviderUsage = record.Usage
				}
				resp.Body.Close()
			}
		}
		if j.Reactor == nil && !j.confirmed() {
			s, err := openWorldTransport(ctx, info)
			if err != nil {
				return err
			}
			defer s.close()
			if s.google {
				_ = s.conn.SetReadDeadline(time.Now().Add(8 * time.Second))
				err = WriteWorldEvent(s.conn, map[string]any{"event_type": "interaction.connect", "id": j.ProviderID})
				if err == nil {
					err = s.control(dto.WorldCommand{Type: "world.stop"})
				}
			} else {
				go s.reactor.run(info.ApiKey, j.ProviderID, nil)
			}
			if err != nil {
				return err
			}
			for {
				event, err := s.receive()
				if err != nil {
					return err
				}
				if event.Type == "ended" {
					j.Seconds = event.Seconds
					j.ProviderUsage = event.Usage
					break
				}
			}
		}
		if j.Reactor == nil && j.confirmed() {
			j.Status = "pending"
			if err := j.save(); err != nil {
				return err
			}
		}
	}
	if !j.confirmed() {
		return errors.New("upstream meter unavailable")
	}
	// Expressions referring to the original headers/body must be reconciled
	// separately. A journal never contains client credentials or raw prompts.
	used := billingexpr.UsedVars(j.Snapshot.ExprString)
	if used["header"] || used["param"] {
		return errors.New("original pricing context required")
	}
	token, err := model.GetTokenByIds(j.TokenID, j.UserID)
	if err != nil {
		return err
	}
	info.TokenKey = token.Key
	_, err = j.settle(c, info)
	return err
}
