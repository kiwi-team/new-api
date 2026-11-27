package alerting

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"gorm.io/gorm"
)

// BlockedAction is a durable outcome requiring configuration or operator input,
// rather than a transient failure that should repeatedly call the same action.
type BlockedAction struct{ Code string }

func (e *BlockedAction) Error() string { return e.Code }

type ImpactDomain struct {
	Group        string   `json:"group"`
	Model        string   `json:"model"`
	Alternatives []string `json:"alternatives"`
}
type ActionImpact struct {
	Status        string         `json:"status"`
	Reason        string         `json:"reason,omitempty"`
	Domains       []ImpactDomain `json:"domains"`
	ConfigVersion string         `json:"config_version"`
}

// ChannelActionImpact is deliberately conservative. Restricted key routes and
// advanced request constraints cannot be inferred from an ability count; those
// domains return unknown instead of promising a usable alternative.
func ChannelActionImpact(tx *gorm.DB, target MonitoredTarget, spec model.AlertRuleSpec) (ActionImpact, error) {
	impact := ActionImpact{Status: "complete"}
	var channel model.Channel
	if err := tx.First(&channel, target.ID).Error; err != nil {
		return impact, err
	}
	_, _, impact.ConfigVersion = model.ResolveChannelModelIdentity(&channel, target.Model)
	if target.ConfigVersion != "" && target.ConfigVersion != impact.ConfigVersion {
		impact.Status, impact.Reason = "unknown", "channel_changed"
		return impact, nil
	}
	if !channel.GetAutoBan() {
		impact.Status, impact.Reason = "blocked", "automatic_protection_disabled"
		return impact, nil
	}
	if target.Type == "channel_model" {
		var policy model.AlertChannelPolicy
		if err := tx.First(&policy, target.ID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return impact, err
		}
		if policy.ProtectionMode != "scoped" {
			impact.Status, impact.Reason = "blocked", "legacy_protection_conflict"
			return impact, nil
		}
	}
	// Strict sessions and provider-owned file handles may be pinned to one
	// channel regardless of compatible ability rows. Keep these domains unknown
	// until an operator can establish coverage instead of counting false backups.
	affinity := model.CurrentRequestPolicy().Affinity
	strict := affinity.Enabled && (affinity.SessionMode == "strict" || affinity.KeepOnChannelDisabled)
	affectedModels := channel.GetModels()
	if target.Type == "channel_model" {
		affectedModels = []string{target.Model}
	}
	if affinity.Enabled {
		for _, rule := range affinity.Rules {
			if rule.SessionMode != "strict" && !(rule.SessionMode == "" && rule.SkipRetryOnFailure) {
				continue
			}
			if len(rule.ModelRegex) == 0 {
				strict = true
				break
			}
			for _, pattern := range rule.ModelRegex {
				expression, err := regexp.Compile(pattern)
				if err != nil {
					strict = true
					break
				}
				for _, name := range affectedModels {
					if expression.MatchString(name) {
						strict = true
						break
					}
				}
			}
		}
	}
	if strict {
		impact.Status, impact.Reason = "unknown", "restricted_routing_requires_review"
		return impact, nil
	}

	if channel.Type == constant.ChannelTypeGemini || channel.Type == constant.ChannelTypeVertexAi || constant.IsAdvancedCustomChannel(channel.Type) {
		impact.Status, impact.Reason = "unknown", "attachment_routing_requires_review"
		return impact, nil
	}
	var restricted int64
	if err := tx.Model(&model.Token{}).Where("status = ? AND channel_rules <> ? AND channel_rules <> ?", common.TokenStatusEnabled, "", "{}").Count(&restricted).Error; err != nil {
		return impact, err
	}
	if restricted > 0 {
		impact.Status, impact.Reason = "unknown", "restricted_routing_requires_review"
		return impact, nil
	}
	models := channel.GetModels()
	if target.Type == "channel_model" {
		models = []string{target.Model}
	}
	for _, name := range models {
		if strings.Contains(name, "realtime") {
			impact.Status, impact.Reason = "unknown", "long_connection_routing_requires_review"
			return impact, nil
		}
	}
	groups := strings.Split(channel.Group, ",")
	if len(models)*len(groups) > 200 {
		impact.Status, impact.Reason = "unknown", "routing_domain_capacity"
		return impact, nil
	}
	for _, name := range models {
		if strings.Contains(name, "*") {
			impact.Status, impact.Reason = "unknown", "wildcard_coverage"
			return impact, nil
		}
		for _, group := range groups {
			domain := ImpactDomain{Group: group, Model: name, Alternatives: []string{}}
			var abilities []model.Ability
			if err := tx.Where(map[string]any{"group": group, "enabled": true}).Where("model IN ? AND channel_id <> ?", []string{name, ratio_setting.RoutingMatchModelName(name)}, channel.Id).Limit(501).Find(&abilities).Error; err != nil {
				return impact, err
			}
			if len(abilities) > 500 {
				impact.Status, impact.Reason = "unknown", "candidate_capacity"
				return impact, nil
			}
			seen := map[int]bool{}
			for _, ability := range abilities {
				if seen[ability.ChannelId] {
					continue
				}
				seen[ability.ChannelId] = true
				var candidate model.Channel
				if err := tx.First(&candidate, ability.ChannelId).Error; err != nil {
					return impact, err
				}
				// Only compare equivalent transport/settings after excluding pinned
				// attachment and strict-session domains above.
				if candidate.Status != common.ChannelStatusEnabled || candidate.Type != channel.Type || candidate.OtherSettings != channel.OtherSettings {
					continue
				}
				key, _, _ := model.ResolveChannelModelIdentity(&candidate, name)
				keys := []string{model.AlertIdentity("channel", candidate.Id), model.AlertIdentity("channel_model", candidate.Id, "routing", key)}
				var held int64
				if err := tx.Model(&model.AlertDisableHold{}).Where("active = ? AND target_key IN ?", true, keys).Count(&held).Error; err != nil {
					return impact, err
				}
				if held > 0 {
					continue
				}
				if err := tx.Model(&model.AlertChannelModelControl{}).Where("target_key = ? AND manual_paused = ?", keys[1], true).Count(&held).Error; err != nil {
					return impact, err
				}
				if held == 0 {
					domain.Alternatives = append(domain.Alternatives, candidate.Name)
				}
			}
			impact.Domains = append(impact.Domains, domain)
			if spec.ActionGuard == nil || len(domain.Alternatives) < spec.ActionGuard.MinRemainingChannels {
				if spec.ActionGuard == nil || spec.ActionGuard.OnNoAlternative != "isolate_anyway" {
					impact.Status, impact.Reason = "blocked", "no_alternative"
				}
			}
		}
	}
	return impact, nil
}

// An action generated for a set acts on a single frozen member. A later
// worker must still establish that the individual key or channel model is
// currently owned and within the authorized rule scope.
func actionTargetAllowed(ctx context.Context, action string, target MonitoredTarget, rule model.AlertRule, spec model.AlertRuleSpec) (bool, error) {
	scope := spec.Scope
	if target.ID <= 0 {
		return false, nil
	}
	if target.Type == "api_key" {
		switch action {
		case "disable_account_keys":
			if scope.Type != "account" {
				return false, nil
			}
		case "disable_api_key":
			if scope.Type != "api_key" || !(scope.Selector == "all_owned" && scope.IncludeFuture) && !slices.Contains(scope.EntityIDs, target.ID) {
				return false, nil
			}
		default:
			return false, nil
		}
		var token model.Token
		result := model.DB.WithContext(ctx).Select("id").Where("id=? AND user_id=?", target.ID, rule.OwnerUserID).Limit(1).Find(&token)
		return result.RowsAffected == 1, result.Error
	}
	if target.Type != "channel" && target.Type != "channel_model" {
		return false, nil
	}
	if target.Type != scope.Type || action != "disable_"+target.Type || !slices.Contains(scope.ChannelIDs, target.ID) {
		return false, nil
	}
	spec.Scope.ChannelIDs = []int{target.ID}
	current, err := ResolveTargets(ctx, rule, spec)
	return slices.ContainsFunc(current, func(candidate MonitoredTarget) bool {
		return candidate.Key() == target.Key() && candidate.ConfigVersion == target.ConfigVersion
	}), err
}

// Lock the authorized account at the final commit so a concurrent change of
// role or status cannot slip between authorization and activating the hold.
func checkActionPrincipal(db *gorm.DB, rule model.AlertRule, platform, committing bool) error {
	id, code := rule.OwnerUserID, "owner_disabled"
	q := db.Where("status = ?", common.UserStatusEnabled)
	if platform {
		id, code = rule.UpdatedBy, "platform_authorization_revoked"
		q = q.Where("role = ?", common.RoleRootUser)
	}
	if id <= 0 {
		return &BlockedAction{Code: code}
	}
	var err error
	if committing {
		err = model.LockAlertOwner(q, id)
	} else {
		err = q.Select("id").First(&model.User{}, id).Error
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return &BlockedAction{Code: code}
	}
	return err
}

func (e *Engine) ExecuteAction(ctx context.Context, job model.AlertJob, rule model.AlertRule, spec model.AlertRuleSpec, target MonitoredTarget, event model.AlertEvent) (time.Duration, error) {
	if !slices.ContainsFunc(spec.Actions, func(a model.AlertAction) bool { return a.Type == job.Action && a.Target == "matched_entity" }) {
		return 0, &BlockedAction{Code: "action_not_authorized"}
	}
	allowed, err := actionTargetAllowed(ctx, job.Action, target, rule, spec)
	if err != nil {
		return 0, err
	}
	if !allowed {
		return 0, &BlockedAction{Code: "action_target_invalid"}
	}
	platform := spec.ManagementMode == "platform_enforced"
	if err := checkActionPrincipal(model.DB.WithContext(ctx), rule, platform, false); err != nil {
		return 0, err
	}
	hold := model.AlertDisableHold{DedupKey: model.AlertIdentity(event.ID, job.Action, target.Key()), TargetKey: target.Key(), TargetType: target.Type, RuleID: rule.ID, IncidentID: event.IncidentID, OwnerUserID: rule.OwnerUserID, Platform: platform, ConfigVersion: target.ConfigVersion}
	hold.TargetName = target.Name
	if target.Type == "api_key" {
		hold.TokenID = target.ID
	} else if target.Type == "channel" || target.Type == "channel_model" {
		hold.ChannelID, hold.ModelKey = target.ID, target.Model
	} else {
		return 0, &BlockedAction{Code: "action_target_invalid"}
	}
	recovery, err := common.Marshal(spec.Recovery)
	if err != nil {
		return 0, err
	}
	hold.Recovery = string(recovery)
	if spec.Recovery.Mode == "probe" {
		hold.IndependentProbe = true
		hold.NextProbeAt = time.Now().Add(time.Minute).UnixMilli()
	}
	if !e.canDispatch(ctx, true) {
		return 0, model.ErrSystemTaskLockLost
	}
	wait, err := model.PrepareAlertActionTicket(ctx, job, hold.ChannelID, hold.TokenID)
	if err != nil || wait > 0 {
		return wait, err
	}
	if hold.ChannelID > 0 {
		// A single authority covers overlapping channel and model domains. The
		// transaction sees holds committed by the preceding lease owner.
		owner := e.BootID + "-" + job.DedupKey
		ok, err := model.AcquireResourceLease(ctx, "alerts:routing-controls", owner, time.Now().Add(30*time.Second).Unix())
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, errors.New("routing control lease busy")
		}
		defer model.ReleaseResourceLease(context.Background(), "alerts:routing-controls", owner)
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	if err = e.beginDispatch(ctx, job); err != nil {
		return 0, err
	}
	err = model.CommitPreparedAlertHold(ctx, job, &hold, rule, func(tx *gorm.DB) error {
		if hold.ChannelID > 0 {
			impact, err := ChannelActionImpact(tx, target, spec)
			if err != nil {
				return err
			}
			if impact.Status != "complete" {
				return &BlockedAction{Code: impact.Reason}
			}
		}
		return checkActionPrincipal(tx, rule, platform, true)
	})
	if err == nil && hold.TokenID > 0 {
		err = model.InvalidateAlertToken(hold.TokenID)
	}
	return 0, err
}
