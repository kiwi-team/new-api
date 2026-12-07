package model

import (
	"errors"
	"os"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"
)

const syncSiteIdentity = "SyncEnvironmentIdentity"

var ErrPricingIdentityChanged = errors.New("Price publication site identity changed")

// Price grants and site identities have dedicated management paths.
func IsPricingSyncOption(key string) bool {
	key = strings.TrimSpace(key)
	return strings.EqualFold(key, PricingTokensOption) || strings.EqualFold(key, syncSiteIdentity) || strings.EqualFold(key, "PRICING_SYNC_SITE_ID") || strings.EqualFold(key, "PRICING_SYNC_TARGETS")
}

// PricingSiteID gives replicas sharing a database one stable identity. Adopt the
// old identity once on upgrade so existing receipts and pending deliveries still match.
func PricingSiteID() (string, error) {
	var saved Option
	found := DB.Where(&Option{Key: syncSiteIdentity}).Limit(1).Find(&saved)
	if found.Error != nil || found.RowsAffected != 0 {
		return saved.Value, found.Error
	}
	var previous Option
	found = DB.Where(&Option{Key: "PRICING_SYNC_SITE_ID"}).Limit(1).Find(&previous)
	if found.Error != nil {
		return "", found.Error
	}
	legacy := previous.Value
	if found.RowsAffected == 0 {
		legacy = strings.TrimSpace(os.Getenv("PRICING_SYNC_SITE_ID"))
	}
	if legacy == "" || len(legacy) > 128 || strings.ContainsAny(legacy, "\r\n") {
		legacy = uuid.NewString()
	}
	if err := DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&Option{Key: syncSiteIdentity, Value: legacy}).Error; err != nil {
		return "", err
	}
	err := DB.Where(&Option{Key: syncSiteIdentity}).Take(&saved).Error
	return saved.Value, err
}
