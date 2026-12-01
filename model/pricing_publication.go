package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"

	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
)

const (
	priceMode      = "billing_setting.billing_mode"
	priceExpr      = "billing_setting.billing_expr"
	pluginExpr     = billing_setting.PluginBillingExprOption
	priceTimestamp = "ModelPriceUpdateTime"
)

type PricingPublication struct {
	ID         int64     `json:"id"`
	OperatorID int       `gorm:"uniqueIndex:uidx_price_request" json:"operator_id"`
	RequestID  string    `gorm:"size:64;uniqueIndex:uidx_price_request" json:"request_id"`
	Digest     string    `gorm:"size:64" json:"-"`
	CreatedAt  time.Time `json:"created_at"`
}

type PricingDelivery struct {
	ID              int64  `json:"id"`
	PublicationID   int64  `gorm:"index;uniqueIndex:uidx_pricing_delivery" json:"publication_id"`
	EnvironmentID   int    `gorm:"uniqueIndex:uidx_pricing_delivery" json:"environment_id"`
	EnvironmentName string `json:"environment_name"`
	TargetURL       string `gorm:"size:512" json:"-"`
	TargetSiteID    string `gorm:"size:128" json:"target_site_id"`
	ModelKey        string `gorm:"size:64;uniqueIndex:uidx_pricing_delivery" json:"-"`
	ModelName       string `gorm:"type:text" json:"model_name"`
	Operation       string `gorm:"size:16" json:"operation"`
	Payload         string `json:"payload"`
	ExpectedHash    string `gorm:"size:64" json:"-"`
	Confirmed       bool   `json:"-"`
	AppliedRevision string `gorm:"size:32" json:"applied_revision,omitempty"`
	Status          string `gorm:"size:24;index:idx_price_due" json:"status"`
	Attempts        int    `json:"attempts"`
	NextAttempt     int64  `gorm:"index:idx_price_due" json:"next_attempt"`
	Lease           string `gorm:"size:64" json:"-"`
	Message         string `gorm:"type:text" json:"message"`
	CurrentPrice    string `json:"current_price,omitempty"`
	ConflictHash    string `gorm:"size:64" json:"conflict_hash,omitempty"`
}

type PricingReceipt struct {
	ModelKey    string `gorm:"primaryKey;size:64"`
	Source      string `gorm:"size:128"`
	Revision    int64
	Digest      string `gorm:"size:64"`
	AppliedHash string `gorm:"size:64"`
	ManagedBase bool
}

type PricePublishOptions struct {
	RequestID      string `json:"request_id"`
	EnvironmentIDs []int  `json:"environment_ids"`
}

type PriceBase struct {
	Kind       string `json:"kind"`
	Expression string `json:"expression,omitempty"`
}

type PriceSnapshot struct {
	SchemaVersion int            `json:"schema_version"`
	Source        string         `json:"source_site_id"`
	Target        string         `json:"target_site_id"`
	Model         string         `json:"model_name"`
	Revision      string         `json:"revision"`
	Operation     string         `json:"operation"`
	Base          *PriceBase     `json:"base,omitempty"`
	Plugins       map[string]any `json:"plugin_expressions,omitzero"`
}

type PriceApplyRequest struct {
	Confirmed    bool          `json:"confirmed,omitempty"`
	Snapshot     PriceSnapshot `json:"snapshot"`
	ExpectedHash string        `json:"expected_target_hash"`
}

type PriceReply struct {
	Site            string        `json:"target_site_id"`
	Model           string        `json:"model_name"`
	Revision        string        `json:"revision"`
	AppliedRevision string        `json:"applied_revision,omitempty"`
	Status          string        `json:"status"`
	Message         string        `json:"message,omitempty"`
	Current         PricingValues `json:"current,omitempty"`
	Hash            string        `json:"hash,omitempty"`
}

func (p PriceSnapshot) controlsBase() bool {
	return p.Operation == "delete" || (p.Base != nil && p.Base.Kind == "expression")
}

// Use the exact UTF-8 spelling regardless of the database's collation.
func pricingModelKey(name string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(name))) }

func scopedPrice(price PricingValues, base bool) PricingValues {
	if base {
		return maps.Clone(price)
	}
	result := PricingValues{}
	if variants, ok := price[pluginExpr]; ok {
		result[pluginExpr] = variants
	}
	return result
}

func (p PriceSnapshot) price(current PricingValues, previouslyManaged bool) PricingValues {
	result := PricingValues{}
	if p.Operation == "delete" {
		return result
	}
	if p.Base.Kind == "local" && !previouslyManaged {
		result = maps.Clone(current)
		delete(result, pluginExpr)
	}
	if p.Base.Kind == "expression" {
		result[priceMode] = "tiered_expr"
		result[priceExpr] = p.Base.Expression
	}
	if len(p.Plugins) > 0 {
		result[pluginExpr] = p.Plugins
	}
	return result
}

func writeStoredPricing(values map[string]map[string]any, name string, price PricingValues, deleted bool) error {
	before := modelPricingValues(values, name)
	draft := maps.Clone(price)
	delete(draft, "TieredPrice")
	if err := validateModelPricing(name, draft, before); err != nil {
		return err
	}
	replaceModelPricing(values, name, draft)
	if tiers, ok := price["TieredPrice"]; ok {
		values["TieredPrice"][name] = tiers
	} else {
		delete(values["TieredPrice"], name)
	}
	if deleted {
		delete(values[priceTimestamp], name)
	} else {
		values[priceTimestamp][name] = time.Now().Unix()
	}
	return nil
}

var errReloadCommittedPricing = errors.New("reload committed pricing")
var ErrPricingRefresh = errors.New("prices saved; runtime refresh pending")
var errPricingReplay = errors.New("pricing request already committed")
var ErrPricingInput = errors.New("invalid pricing request")

// reservePricePublication runs under the common options write lock, so assigned
// revisions follow commit order on every replica of this source site.
func reservePricePublication(tx *gorm.DB, operator int, site string, changes []ModelPricingChange, publish *PricePublishOptions, existingOnly bool) (int64, []SyncEnvironment, error) {
	var targets []SyncEnvironment
	ids := slices.Clone(publish.EnvironmentIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	digest := ModelPricingVersion(PricingValues{"changes": changes, "targets": ids, "existing": existingOnly})
	var prior PricingPublication
	result := lockForUpdate(tx).Where("operator_id = ? AND request_id = ?", operator, publish.RequestID).Limit(1).Find(&prior)
	if result.Error != nil {
		return 0, nil, result.Error
	}
	if result.RowsAffected > 0 {
		if prior.Digest != digest {
			return 0, nil, ErrModelPricingConflict
		}
		return prior.ID, nil, errReloadCommittedPricing
	}
	if err := lockForUpdate(tx).Where("id IN ? AND status = ?", ids, 1).Order("id").Find(&targets).Error; err != nil {
		return 0, nil, err
	}
	if len(targets) != len(ids) {
		return 0, nil, errors.New("selected environments changed; reload before saving")
	}
	seenSites := map[string]bool{site: true}
	addresses := map[string]bool{}
	for _, target := range targets {
		address := strings.TrimRight(target.ApiUrl, "/")
		if target.PricingTargetIssue() != "" || addresses[address] || target.PricingSiteID != "" && seenSites[target.PricingSiteID] {
			return 0, nil, fmt.Errorf("invalid or duplicate price sync target: %s", target.Name)
		}
		addresses[address] = true
		seenSites[target.PricingSiteID] = true
	}
	publication := PricingPublication{OperatorID: operator, RequestID: publish.RequestID, Digest: digest}
	if err := tx.Create(&publication).Error; err != nil {
		return 0, nil, err
	}
	return publication.ID, targets, nil
}

func SavePricingChanges(operator int, changes []ModelPricingChange, publish *PricePublishOptions, existingOnly bool) (int64, error) {
	if len(changes) == 0 || publish != nil && len(changes) > 1000 {
		return 0, fmt.Errorf("%w: select 1 to 1000 models", ErrPricingInput)
	}
	publishing := publish != nil && len(publish.EnvironmentIDs) > 0
	var site string
	if publishing {
		var err error
		site, err = PricingSiteID()
		if err != nil {
			return 0, err
		}
	}
	if existingOnly && !publishing {
		return 0, errors.New("select a target environment")
	}
	if publishing && (site == "" || len(site) > 128 || len(publish.RequestID) == 0 || len(publish.RequestID) > 64 || len(publish.EnvironmentIDs) > 100 || len(changes)*len(publish.EnvironmentIDs) > 1000) {
		return 0, errors.New("invalid price publication or missing pricing site ID")
	}
	var id int64
	err := mutatePricingOptions(publish != nil, func(tx *gorm.DB, values map[string]map[string]any) error {
		var targets []SyncEnvironment
		if publishing {
			var err error
			id, targets, err = reservePricePublication(tx, operator, site, changes, publish, existingOnly)
			if err != nil {
				return err
			}
		}
		seen := map[string]bool{}
		hasDelivery := false
		for _, change := range changes {
			name := change.ModelName
			if publishing && len(name) > 512 || strings.TrimSpace(name) == "" || seen[name] {
				return errors.New("invalid or duplicate pricing model")
			}
			seen[name] = true
			before := storedPricing(values, name)
			if ModelPricingVersion(before) != change.ExpectedVersion {
				return fmt.Errorf("%w: %s", ErrModelPricingConflict, name)
			}
			deleting := change.Operation == "delete"
			switch change.Operation {
			case "delete", "migrate":
				if change.Reset || len(change.Pricing) > 0 {
					return errors.New("pricing operation conflicts with draft or reset")
				}
			case "":
				if change.Reset && publishing {
					return errors.New("reset cannot be published")
				}
			default:
				return errors.New("invalid pricing operation")
			}
			price := maps.Clone(change.Pricing)
			if existingOnly {
				if change.Operation != "" || change.Reset || len(price) > 0 {
					return errors.New("republish requires a saved model version")
				}
				price = maps.Clone(before)
			}
			if price == nil {
				price = PricingValues{}
			}
			if _, supplied := price["TieredPrice"]; supplied && !existingOnly {
				return errors.New("legacy tiers cannot be supplied in a pricing draft")
			}
			if !existingOnly && !change.Reset {
				if err := validateModelPricing(name, price, before); err != nil {
					return err
				}
			}
			if change.Reset {
				price = modelPricingValues(defaultPricingMaps(), name)
			}
			if change.Operation == "migrate" {
				encoded, err := common.Marshal(before["TieredPrice"])
				if err != nil {
					return err
				}
				var tiers []ratio_setting.PriceTier
				if err := common.Unmarshal(encoded, &tiers); err != nil {
					return err
				}
				expression, err := LegacyTierExpression(name, tiers, effectiveModelPricing(values, name))
				if err != nil {
					return err
				}
				price = scopedPrice(before, false)
				price[priceMode] = "tiered_expr"
				price[priceExpr] = expression
			}
			expression, _ := price[priceExpr].(string)
			expressionMode := price[priceMode] == "tiered_expr" && expression != ""
			if expressionMode && (publish != nil || change.Operation == "migrate") {
				price = scopedPrice(price, false)
				price[priceMode] = "tiered_expr"
				price[priceExpr] = expression
			} else if tiers, ok := before["TieredPrice"]; ok && !deleting && !change.ClearLegacyTiers {
				price["TieredPrice"] = tiers
			}
			if deleting {
				price = PricingValues{}
			}
			if !existingOnly {
				if err := writeStoredPricing(values, name, price, deleting); err != nil {
					return err
				}
			}
			if !publishing || change.LocalOnly {
				continue
			}
			hasDelivery = true
			if err := enqueueModelPrice(tx, id, site, targets, name, before, price, deleting); err != nil {
				return err
			}
		}
		if publishing && !hasDelivery {
			return errors.New("select at least one model to publish")
		}
		return nil
	})
	return id, err
}

// enqueueModelPrice freezes the post-save expression and the pre-save
// comparison scope for each selected destination inside the local transaction.
func enqueueModelPrice(tx *gorm.DB, id int64, site string, targets []SyncEnvironment, name string, before, price PricingValues, deleting bool) error {
	snapshot := PriceSnapshot{SchemaVersion: 1, Source: site, Model: name, Revision: strconv.FormatInt(id, 10), Operation: "delete"}
	if !deleting {
		expression, _ := price[priceExpr].(string)
		expressionMode := price[priceMode] == "tiered_expr" && expression != ""
		snapshot.Operation = "upsert"
		snapshot.Base = &PriceBase{Kind: "local"}
		if expressionMode {
			snapshot.Base = &PriceBase{Kind: "expression", Expression: expression}
		}
		variants, _ := price[pluginExpr].(map[string]any)
		snapshot.Plugins = variants
		if snapshot.Plugins == nil {
			snapshot.Plugins = map[string]any{}
		}
		if !expressionMode && len(variants) == 0 && before[pluginExpr] == nil {
			return errors.New("only explicit model or plugin expressions can be published")
		}
	}
	for _, target := range targets {
		snapshot.Target = target.PricingSiteID
		payload, err := common.Marshal(snapshot)
		if err != nil {
			return err
		}
		if len(payload) > 512*1024 {
			return errors.New("price snapshot is too large")
		}
		delivery := PricingDelivery{
			PublicationID: id, ModelName: name, ModelKey: pricingModelKey(name),
			EnvironmentID: target.Id, TargetURL: strings.TrimRight(target.ApiUrl, "/"), EnvironmentName: target.Name, TargetSiteID: snapshot.Target,
			Operation: snapshot.Operation, Payload: string(payload), Status: "pending",
			ExpectedHash: ModelPricingVersion(scopedPrice(before, snapshot.controlsBase())),
		}
		if err := tx.Create(&delivery).Error; err != nil {
			return err
		}
	}
	return nil
}

func ApplyPriceSnapshot(request PriceApplyRequest) (PriceReply, error) {
	p := request.Snapshot
	site, err := PricingSiteID()
	if err != nil {
		return PriceReply{}, err
	}
	reply := PriceReply{Site: site, Model: p.Model, Revision: p.Revision}
	if hash, err := hex.DecodeString(request.ExpectedHash); err != nil || len(hash) != sha256.Size {
		return reply, ErrPricingInput
	}
	rev, err := strconv.ParseInt(p.Revision, 10, 64)
	if err != nil || rev <= 0 || strconv.FormatInt(rev, 10) != p.Revision || p.SchemaVersion != 1 || p.Source == "" || len(p.Source) > 128 || p.Target == "" || p.Target != reply.Site || p.Source == p.Target || len(p.Model) > 512 || strings.TrimSpace(p.Model) == "" {
		return reply, ErrPricingInput
	}
	switch p.Operation {
	case "upsert":
		if p.Base == nil || p.Plugins == nil || (p.Base.Kind != "expression" && p.Base.Kind != "local") || (p.Base.Kind == "expression") != (p.Base.Expression != "") {
			return reply, ErrPricingInput
		}
	case "delete":
		if p.Base != nil || p.Plugins != nil {
			return reply, ErrPricingInput
		}
	default:
		return reply, ErrPricingInput
	}
	digest := ModelPricingVersion(PricingValues{"snapshot": p})
	key := pricingModelKey(p.Model)
	err = mutatePricingOptions(true, func(tx *gorm.DB, values map[string]map[string]any) error {
		var rec PricingReceipt
		if err := lockForUpdate(tx).Where("model_key = ?", key).Limit(1).Find(&rec).Error; err != nil {
			return err
		}
		if rec.Revision > 0 {
			if rec.Source != p.Source || (rec.Revision == rev && rec.Digest != digest) {
				return ErrModelPricingConflict
			}
			if rec.Revision > rev {
				reply.AppliedRevision = strconv.FormatInt(rec.Revision, 10)
				reply.Status = "superseded"
				return errPricingReplay
			}
			if rec.Revision == rev {
				reply.AppliedRevision = p.Revision
				reply.Status = "applied"
				return errReloadCommittedPricing
			}
		}
		current := storedPricing(values, p.Model)
		scope := p.controlsBase() || rec.ManagedBase
		actual := scopedPrice(current, scope)
		hash := ModelPricingVersion(actual)
		desired := p.price(current, rec.ManagedBase)
		accepted := hash == request.ExpectedHash || hash == ModelPricingVersion(scopedPrice(desired, scope))
		if rec.Revision == 0 {
			accepted = accepted || len(actual) == 0
		} else {
			scopeExpanded := p.controlsBase() && !rec.ManagedBase
			unchanged := !scopeExpanded && ModelPricingVersion(scopedPrice(current, rec.ManagedBase)) == rec.AppliedHash
			accepted = unchanged || hash == ModelPricingVersion(scopedPrice(desired, scope)) || (request.Confirmed || scopeExpanded) && hash == request.ExpectedHash
		}
		if !accepted {
			reply.Status = "conflict"
			reply.Current = actual
			reply.Hash = hash
			return ErrModelPricingConflict
		}
		if p.Operation == "upsert" {
			incoming := scopedPrice(desired, p.controlsBase())
			if err := validateModelPricing(p.Model, incoming, PricingValues{}); err != nil {
				return fmt.Errorf("%w: %v", ErrPricingInput, err)
			}
		}
		if err := writeStoredPricing(values, p.Model, desired, p.Operation == "delete"); err != nil {
			return fmt.Errorf("%w: %v", ErrPricingInput, err)
		}
		rec = PricingReceipt{ModelKey: key, Revision: rev, Source: p.Source, Digest: digest, ManagedBase: p.controlsBase(), AppliedHash: ModelPricingVersion(scopedPrice(desired, p.controlsBase()))}
		if err := tx.Save(&rec).Error; err != nil {
			return err
		}
		reply.AppliedRevision = p.Revision
		reply.Status = "applied"
		return nil
	})
	if errors.Is(err, errPricingReplay) {
		err = nil
	}
	return reply, err
}
