package model

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const ObjectStorageOption = "object_storage.config"

var ErrStorageConflict = errors.New("Storage configuration changed")
var storageOptionKeys = []string{"s3ak", "s3sk", "s3endpoint", "s3bucket", "s3region", ObjectStorageOption}

func IsStorageOption(key string) bool {
	return slices.Contains(storageOptionKeys, strings.ToLower(strings.TrimSpace(key)))
}

func ReadStorageOption(ctx context.Context) (Option, error) {
	var row Option
	if DB == nil {
		return row, errors.New("Storage database unavailable")
	}
	err := DB.WithContext(ctx).Where(&Option{Key: ObjectStorageOption}).Limit(1).Find(&row).Error
	return row, err
}

// An empty previous value denotes a first write. The unique option key and
// the conditional update prevent a completed probe from publishing stale edits.
func ReplaceStorageOption(ctx context.Context, previous, next string) error {
	db := DB.WithContext(ctx)
	if previous == "" {
		err := db.Create(&Option{Key: ObjectStorageOption, Value: next}).Error
		if tr, ok := db.Dialector.(gorm.ErrorTranslator); err != nil && ok && errors.Is(tr.Translate(err), gorm.ErrDuplicatedKey) {
			return ErrStorageConflict
		}
		return err
	}
	q := db.Model(&Option{}).Where(&Option{Key: ObjectStorageOption}).Where("value = ?", previous).Update("value", next)
	if q.Error == nil && q.RowsAffected != 1 {
		return ErrStorageConflict
	}
	return q.Error
}

// Import the short-lived standalone table on upgrade. Its primary key was 1.
// The option takes precedence on every subsequent startup.
func MigrateStorageOption(db *gorm.DB) error {
	table := db.NamingStrategy.TableName("ObjectStorageConfig")
	if !db.Migrator().HasTable(table) {
		return nil
	}
	var count int64
	if err := db.Model(&Option{}).Where(&Option{Key: ObjectStorageOption}).Count(&count).Error; err != nil || count != 0 {
		return err
	}
	var old struct {
		Revision int64
		Document string
	}
	q := db.Table(table).Where("id = ?", 1).Limit(1).Find(&old)
	if q.Error != nil || q.RowsAffected == 0 {
		return q.Error
	}
	var doc map[string]json.RawMessage
	if old.Revision <= 0 || common.UnmarshalJsonStr(old.Document, &doc) != nil || doc == nil {
		return errors.New("invalid legacy object storage configuration")
	}
	doc["revision"], _ = common.Marshal(old.Revision)
	data, err := common.Marshal(doc)
	if err != nil {
		return err
	}
	return db.Clauses(clause.OnConflict{DoNothing: true}).Create(&Option{Key: ObjectStorageOption, Value: string(data)}).Error
}

func LegacyStorageValues() map[string]string {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	v := map[string]string{}
	for _, key := range []string{"S3Bucket", "S3Region", "S3Endpoint", "S3AK", "S3SK"} {
		v[key] = common.OptionMap[key]
	}
	return v
}
