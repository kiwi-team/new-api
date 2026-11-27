package model

import "gorm.io/gorm"

type AlertEventReceipt struct {
	DedupKey string `gorm:"primaryKey;size:64"`
	EventID  int64
	EventAt  int64 `gorm:"index"` // UTC milliseconds. Pre-upgrade rows have SQL NULL.
}

func LockAlertEvent(tx *gorm.DB, id int64) error {
	return lockForUpdate(tx).Select("id").First(&AlertEvent{}, id).Error
}
