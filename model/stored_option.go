package model

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	groupedOptionKeys = slices.Concat(passkeyDomainOptionKeys, pricingStorageKeys)
	ErrOptionExists   = common.NewMessage("This configuration key already exists")
	ErrOptionMissing  = common.NewMessage("Configuration entry not found")
	ErrOptionManaged  = common.NewMessage("This configuration is managed separately")
)

type StoredOption struct {
	Option
	ReadOnly  bool `json:"read_only" gorm:"-"`
	CanDelete bool `json:"can_delete" gorm:"-"`
}

// Coordinated rows can be edited through their normal validated writer, which
// may also update sibling rows. They cannot be created or deleted in isolation.
func IsGroupedOption(key string) bool {
	return slices.Contains(groupedOptionKeys, key)
}

func IsManagedOption(key string) bool {
	trimmed := strings.TrimSpace(key)
	if IsStorageOption(trimmed) || IsPricingSyncOption(trimmed) || strings.HasPrefix(strings.ToLower(trimmed), "payment_setting.compliance_") {
		return true
	}
	// Preserve dedicated writers even on case-insensitive database collations.
	for _, canonical := range groupedOptionKeys {
		if key != canonical && strings.EqualFold(trimmed, canonical) {
			return true
		}
	}
	for _, reserved := range []string{request_plugin_setting.InstancesOption, AlertPolicyOption, alertStatisticsBoundary,
		legacyAccessTokenRetireAtKey, TaskPluginGatewayIDKey, "metadata_sync_lock", "ResendKeyConfigured"} {
		if strings.EqualFold(trimmed, reserved) {
			return true
		}
	}
	return false
}

func SearchStoredOptions(ctx context.Context, keyword string, page *common.PageInfo) error {
	// SQL TRIM has different whitespace semantics from Go across the three
	// engines. Identify historical spellings by key before searching values,
	// so neither result rows nor their counts can disclose a protected value.
	db := DB.WithContext(ctx).Model(&Option{}).Session(&gorm.Session{})
	var candidates []string
	if err := db.Where("LOWER("+commonKeyCol+") LIKE ? OR LOWER("+commonKeyCol+") LIKE ?", "%s3%", "%"+ObjectStorageOption+"%").Pluck("key", &candidates).Error; err != nil {
		return err
	}
	hidden := slices.DeleteFunc(candidates, func(k string) bool { return !IsStorageOption(k) })
	q := db.Where("LOWER(TRIM("+commonKeyCol+")) NOT IN ?", storageOptionKeys).
		Where("LOWER(TRIM("+commonKeyCol+")) NOT IN ?", []string{strings.ToLower(syncSiteIdentity), strings.ToLower(PricingTokensOption), "pricing_sync_site_id", "pricing_sync_targets"})
	if len(hidden) > 0 {
		q = q.Where(commonKeyCol+" NOT IN ?", hidden)
	}
	if keyword != "" {
		pattern := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(keyword) + "%"
		q = q.Where("(LOWER("+commonKeyCol+") LIKE LOWER(?) ESCAPE '!' OR LOWER(value) LIKE LOWER(?) ESCAPE '!')", pattern, pattern)
	}
	var count int64
	if err := q.Count(&count).Error; err != nil {
		return err
	}
	page.SetTotal(int(count))
	page.Page = min(max(1, page.Page), max(1, (page.Total+page.PageSize-1)/page.PageSize))
	var rows []StoredOption
	if err := q.Order(clause.OrderByColumn{Column: clause.Column{Name: "key"}}).
		Offset(page.GetStartIdx()).Limit(page.PageSize).Find(&rows).Error; err != nil {
		return err
	}
	for i := range rows {
		rows[i].ReadOnly = IsManagedOption(rows[i].Key)
		rows[i].CanDelete = !rows[i].ReadOnly && !IsGroupedOption(rows[i].Key)
	}
	page.SetItems(rows)
	return nil
}

func StoredOptionDefault(key string) (string, bool) {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	value, ok := optionDefaults[key]
	return value, ok
}

func resetStoredOption(key string) error {
	common.OptionMapRWMutex.Lock()
	defer common.OptionMapRWMutex.Unlock()
	value, builtin := optionDefaults[key]
	err := applyOptionValueLocked(key, value)
	if !builtin {
		delete(common.OptionMap, key)
	}
	delete(persistedOptionKeys, key)
	return err
}

// A nil value removes the stored override. Creation and replacement have
// distinct preconditions, checked in the same transaction as the change.
func ChangeStoredOption(ctx context.Context, key string, value *string, create bool) error {
	if strings.TrimSpace(key) == "" || (create && value == nil) {
		return common.NewMessage("Invalid parameters")
	}
	if IsManagedOption(key) || IsGroupedOption(key) {
		return ErrOptionManaged
	}
	optionWriteMu.Lock()
	defer optionWriteMu.Unlock()
	effective, builtin := StoredOptionDefault(key)
	if value != nil {
		effective = *value
	}
	if value != nil || builtin {
		if err := validateOptionValue(key, effective); err != nil {
			return err
		}
	}
	// Legacy JSON setters decode straight into live state. Check their shape
	// before committing an override or touching that state.
	var target any
	switch key {
	case "AutoGroups":
		target = new([]string)
	case "Chats", "PayMethods":
		target = new([]map[string]string)
	case "GroupGroupRatio":
		target = new(map[string]map[string]float64)
	case "TopupGroupRatio", "VideoRatio":
		target = new(map[string]float64)
	case "UserUsableGroups":
		target = new(map[string]string)
	}
	if target != nil {
		if err := common.UnmarshalJsonStr(effective, target); err != nil {
			return common.NewMessage("Invalid parameters")
		}
	}
	var policy *RequestPolicySnapshot
	if IsRequestPolicyOption(key) {
		requestPolicyOptionMutex.Lock()
		defer requestPolicyOptionMutex.Unlock()
		values := maps.Clone(CurrentRequestPolicy().Options)
		values[key] = effective
		var err error
		if policy, err = BuildRequestPolicy(values); err != nil {
			return err
		}
	}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var old Option
		if create {
			err := tx.Create(&Option{Key: key, Value: effective}).Error
			if err != nil {
				if translator, ok := tx.Dialector.(gorm.ErrorTranslator); ok && errors.Is(translator.Translate(err), gorm.ErrDuplicatedKey) {
					return ErrOptionExists
				}
				return err
			}
		} else {
			err := lockForUpdate(tx).Where(map[string]any{"key": key}).Take(&old).Error
			if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && key != old.Key) {
				// Some MySQL collations match a different stored spelling.
				return ErrOptionMissing
			}
			if err != nil {
				return err
			}
			if value == nil {
				err = tx.Delete(&old).Error
			} else {
				err = tx.Model(&old).Update("value", effective).Error
			}
			if err != nil {
				return err
			}
		}
		if key == "DataExportEnabled" && old.Value != effective {
			if err := saveAlertStatisticsBoundary(tx); err != nil {
				return err
			}
		}
		return bumpSyncTopic(tx, SyncTopicOptions)
	})
	if err != nil {
		return err
	}
	if value == nil {
		err = resetStoredOption(key)
	} else {
		err = updateOptionMap(key, effective)
	}
	if err == nil && policy != nil {
		requestPolicySnapshot.Store(policy)
	}
	if err == nil && isRequestGzipOption(key) {
		common.RefreshRelayRequestGzip()
	}
	return err
}
