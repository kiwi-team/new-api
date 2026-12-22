package model

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const quotaPartitions = 4

// QuotaDataBatchCheckpoint is a fixed set of cursors, never a batch history.
// Partition numbers start at 1. SQL-only installations pin their mode in row 1.
type QuotaDataBatchCheckpoint struct {
	PartitionID int    `gorm:"primaryKey;autoIncrement:false"`
	Epoch       string `gorm:"size:36;not null"`
	LastSeq     int64  `gorm:"not null"`
	LastDigest  string `gorm:"size:64;not null"`
	UpdatedAt   int64
}

type quotaRedisQueue struct {
	client                                     *redis.Client
	prefix, epoch                              string
	maxEvents, maxBytes, maxBatches, maxWindow int
}

// Assigned once before starting any producer. A runtime Redis error must not
// change the transport selected by the deployment.
var quotaQueue *quotaRedisQueue

// Before activation, no producer may inspect the Redis epoch or fall back
// to the SQL inbox. Only the startup worker transitions this flag to false.
var quotaInitializing atomic.Bool

// Set by the master migration, then owned by the initialization worker.
var quotaSchemaRetry bool

func quotaRedisConfigured() bool {
	return os.Getenv("REDIS_CONN_STRING") != "" && common.GetEnvOrDefaultBool("QUOTA_DATA_REDIS_INGEST_ENABLED", true)
}

// InitQuotaDataQueue selects this process's transport before starting any
// goroutines. A v1 stream, inbox or spool belongs to the remaining v1 nodes.
// Never claim those messages, including quarantined historical records.
func InitQuotaDataQueue() {
	quotaInitializing.Store(true)
	quotaQueue = nil
	if quotaRedisConfigured() {
		quotaQueue = newQuotaRedisQueue(common.RDB, "quota_data:v2")
	}
}

// Only the worker runs this. Do not publish a partially initialized queue.
func activateQuotaDataQueue(ctx context.Context) error {
	if quotaSchemaRetry {
		if err := migrateQuotaDataSchema(DB.WithContext(ctx)); err != nil {
			return err
		}
		quotaSchemaRetry = false
		if err := createQuotaDataClientUserCreatedAtIndex(DB.WithContext(ctx)); err != nil {
			common.SysError(common.LogText("Failed to create quota data client user index: %v", err))
		}
	}
	if quotaQueue != nil && (!common.RedisEnabled || quotaQueue.client == nil) {
		return errors.New("invalid Redis configuration for quota data")
	}
	if err := quotaQueue.initialize(ctx); err != nil {
		return err
	}
	quotaInitializing.Store(false)
	return nil
}

func newQuotaRedisQueue(client *redis.Client, prefix string) *quotaRedisQueue {
	return &quotaRedisQueue{client: client, prefix: prefix,
		maxEvents:  common.GetEnvOrDefault("QUOTA_DATA_MAX_PENDING_EVENTS", 50000),
		maxBytes:   common.GetEnvOrDefault("QUOTA_DATA_MAX_PENDING_BYTES", 64<<20),
		maxBatches: common.GetEnvOrDefault("QUOTA_DATA_MAX_PENDING_BATCHES", 4096),
		maxWindow:  common.GetEnvOrDefault("QUOTA_DATA_MAX_WINDOW_EVENTS", 1000000)}
}

func (q *quotaRedisQueue) key(partition int) string {
	return fmt.Sprintf("%s:{p%d}", q.prefix, partition)
}

func quotaPartition(id string) int {
	hash := sha256.Sum256([]byte(id))
	return int(binary.BigEndian.Uint64(hash[:8])%quotaPartitions) + 1
}

// Serialize first boot via row 1. Persist the epoch before initializing Redis,
// then mark the four partitions ready together. A missing initialized hash
// (including a Redis flush) must never silently reset the sequence.
func (q *quotaRedisQueue) initialize(ctx context.Context) error {
	count, epoch := 1, quotaSQLSource
	if q != nil {
		if min(q.maxBytes, q.maxEvents, q.maxBatches, q.maxWindow) <= 0 {
			return errors.New("quota queue limits must be positive")
		}
		count, epoch = quotaPartitions, uuid.NewString()
	}
	db := DB.WithContext(ctx)
	rows := make([]QuotaDataBatchCheckpoint, count)
	for i := range rows {
		rows[i] = QuotaDataBatchCheckpoint{PartitionID: i + 1, Epoch: epoch}
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		var existing []QuotaDataBatchCheckpoint
		if err := tx.Order("partition_id").Find(&existing).Error; err != nil {
			return err
		}
		if len(existing) == 0 {
			return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error
		}
		return nil
	}); err != nil {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var saved []QuotaDataBatchCheckpoint
		if err := lockForUpdate(tx).Order("partition_id").Find(&saved).Error; err != nil {
			return err
		}
		if len(saved) != count || saved[0].PartitionID != 1 || (saved[0].Epoch == quotaSQLSource) != (q == nil) {
			return errors.New("quota data mode or partition count mismatch")
		}
		if q == nil {
			return nil
		}
		q.epoch = saved[0].Epoch
		if _, err := uuid.Parse(q.epoch); err != nil {
			return errors.New("invalid quota deployment epoch")
		}
		for i, row := range saved {
			if row.PartitionID != i+1 || row.Epoch != q.epoch || row.LastSeq < 0 {
				return errors.New("inconsistent quota partition identity")
			}
			key := q.key(row.PartitionID)
			if row.LastSeq == 0 && row.LastDigest == "" {
				if err := quotaInitPartition.Run(ctx, q.client, []string{key}, row.Epoch).Err(); err != nil {
					return err
				}
				if err := tx.Model(&row).Update("last_digest", "initialized").Error; err != nil {
					return err
				}
			}
			state, err := q.client.HMGet(ctx, key, "epoch", "head", "tail").Result()
			if err != nil {
				return err
			}
			// The cleanup of an already committed batch may finish concurrently.
			head, headErr := strconv.ParseInt(fmt.Sprint(state[1]), 10, 64)
			tail, tailErr := strconv.ParseInt(fmt.Sprint(state[2]), 10, 64)
			if state[0] != row.Epoch || headErr != nil || tailErr != nil || head < 1 ||
				(head != row.LastSeq+1 && head != row.LastSeq) || tail <= row.LastSeq {
				return fmt.Errorf("quota data partition %d does not match SQL checkpoint", row.PartitionID)
			}
		}
		return nil
	})
}

type frozenQuotaBatch struct {
	*quotaBatch
	partition int
	epoch     string
	seq       int64
	digest    string
	ids       []string
}

// Advancing the cursor, updating the hourly buckets and applying UID usage
// are a single atomic operation. A late worker may only repeat cleanup.
func (b *frozenQuotaBatch) commit(ctx context.Context) error {
	first := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if b.seq < 1 {
			return errors.New("invalid quota sequence")
		}
		// A conditional UPDATE is also the first lock on SQLite. On replay,
		// read the winning transaction's digest before allowing cleanup.
		updated := tx.Model(&QuotaDataBatchCheckpoint{}).Where("partition_id = ? AND epoch = ? AND last_seq = ?", b.partition, b.epoch, b.seq-1).
			Updates(map[string]any{"last_seq": b.seq, "last_digest": b.digest})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected == 1 {
			first = true
			return b.persist(tx)
		}
		var cursor QuotaDataBatchCheckpoint
		if err := lockForUpdate(tx).First(&cursor, "partition_id = ?", b.partition).Error; err != nil {
			return err
		}
		if cursor.Epoch != b.epoch || cursor.LastSeq < b.seq {
			return errors.New("quota batch epoch or sequence mismatch")
		}
		if cursor.LastSeq == b.seq && b.digest != cursor.LastDigest {
			return errors.New("quota batch digest mismatch")
		}
		return nil
	})
	if err == nil {
		b.afterCommit(first)
	}
	return err
}
