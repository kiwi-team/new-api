package model

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestAlertPolicyDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
			case "mysql", "postgres":
				dsn := os.Getenv("TEST_" + strings.ToUpper(dialect) + "_DSN")
				if dsn == "" {
					t.Skip("dedicated test database was not configured")
				}
				if dialect == "mysql" {
					driver = mysql.Open(dsn)
				} else {
					driver = postgres.Open(dsn)
				}
			}
			// A private table prefix keeps simultaneous matrix runs independent.
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "alert_policy_" + strings.ReplaceAll(common.GetUUID(), "-", "")[:10] + "_"}})
			require.NoError(t, err)
			versionQuery := "SELECT VERSION()"
			if dialect == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			t.Logf("%s %s", dialect, version)
			pool, err := db.DB()
			require.NoError(t, err)
			if dialect == "sqlite" {
				pool.SetMaxOpenConns(1)
			}
			prev, prevType := DB, common.MainDatabaseType()
			DB = db
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			t.Cleanup(func() {
				DB = prev
				common.SetMainDatabaseType(prevType)
				assert.NoError(t, db.Migrator().DropTable(&Option{}))
				assert.NoError(t, pool.Close())
			})
			require.NoError(t, db.AutoMigrate(&Option{}))
			require.NoError(t, db.Create(&Option{Key: "LogConsumeEnabled", Value: "true"}).Error)
			current, err := LoadAlertPolicy(t.Context())
			require.NoError(t, err)
			assert.Equal(t, DefaultAlertPolicy(), current)
			old := Option{Key: AlertPolicyOption, Value: `{"revision":0,"mode":"off","retention_hours":96,"cleanup_interval_minutes":180,"min_free_bytes":268435456,"capacity_bytes":1,"table_capacity_bytes":{"retired_table":-1}}`}
			require.NoError(t, db.Create(&old).Error)
			current, err = LoadAlertPolicy(t.Context())
			require.NoError(t, err, "retired threshold settings cannot invalidate a saved policy")
			assert.EqualValues(t, 96, current.RetentionHours)
			assert.EqualValues(t, 180, current.CleanupIntervalMinutes)
			current, err = SaveAlertPolicy(t.Context(), current)
			require.NoError(t, err)
			assert.EqualValues(t, 1, current.Revision)
			for range 2 {
				require.NoError(t, db.AutoMigrate(&Option{}))
			}
			acquired, err := LoadAlertPolicy(t.Context())
			require.NoError(t, err)
			assert.Equal(t, current, acquired)
			var wg sync.WaitGroup
			ch := make(chan error, 2)
			for _, hours := range []int64{24, 48} {
				wg.Go(func() {
					candidate := current
					candidate.RetentionHours = hours
					_, err := SaveAlertPolicy(t.Context(), candidate)
					ch <- err
				})
			}
			wg.Wait()
			close(ch)
			var updated, conflicts int
			for result := range ch {
				switch {
				case result == nil:
					updated++
				case errors.Is(result, ErrAlertConflict):
					conflicts++
				default:
					require.NoError(t, result)
				}
			}
			require.Equal(t, 1, updated)
			require.Equal(t, 1, conflicts)
			latest, err := LoadAlertPolicy(t.Context())
			require.NoError(t, err)
			require.EqualValues(t, 2, latest.Revision)
			latest.CleanupIntervalMinutes = 90
			latest, err = SaveAlertPolicy(t.Context(), latest)
			require.NoError(t, err)
			assert.EqualValues(t, 3, latest.Revision)
			latest.RetentionHours = 0
			_, err = SaveAlertPolicy(t.Context(), latest)
			require.Error(t, err)
			saved, err := LoadAlertPolicy(t.Context())
			require.NoError(t, err)
			assert.NotZero(t, saved.RetentionHours)
			assert.EqualValues(t, 90, saved.CleanupIntervalMinutes)
			var persisted Option
			require.NoError(t, db.Where(map[string]any{"key": AlertPolicyOption}).Take(&persisted).Error)
			var fields map[string]any
			require.NoError(t, common.UnmarshalJsonStr(persisted.Value, &fields))
			assert.NotContains(t, fields, "min_free_bytes")
			assert.NotContains(t, fields, "capacity_bytes")
			assert.NotContains(t, fields, "table_capacity_bytes")
			var original Option
			require.NoError(t, db.Where(map[string]any{"key": "LogConsumeEnabled"}).Take(&original).Error)
			assert.Equal(t, "true", original.Value)
			t.Run("admission", testAlertAdmissionReplicas)
		})
	}
}

// Two gateway replicas reuse the same primary revision, still enforcing holds
// created before the upgrade and newly armed subjects after a lease expires.
func testAlertAdmissionReplicas(t *testing.T) {
	db := DB
	ctx := t.Context()
	tables := []any{&AlertAdmissionGuard{}, &AlertDisableHold{}, &AlertChannelModelControl{}, &AlertAudit{}, &SystemInstance{}}
	require.NoError(t, db.AutoMigrate(tables...))
	t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(tables...)) })
	rdb := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: rdb.Addr(), MaxRetries: -1})
	last := admissions.Swap(nil)
	priorRedis, priorEnabled, priorControls := common.RDB, common.RedisEnabled, common.AlertingControlsEnabled
	prefix, _ := alertRedisPrefix.Load().(string)
	t.Cleanup(func() {
		common.RDB, common.RedisEnabled, common.AlertingControlsEnabled = priorRedis, priorEnabled, priorControls
		alertRedisPrefix.Store(prefix)
		admissions.Store(last)
		_ = client.Close()
	})
	common.RDB, common.RedisEnabled, common.AlertingControlsEnabled = client, true, true
	alertRedisPrefix.Store("replica-test:")
	info, err := common.Marshal(map[string]any{"runtime": map[string]any{"alerting_boot_id": common.AlertingBootID, "alert_admission_lease_seconds": 30}})
	require.NoError(t, err)
	nodes := []SystemInstance{{NodeName: "upgraded", Info: string(info), LastSeenAt: time.Now().Unix()}, {NodeName: "old", Info: "{}", LastSeenAt: time.Now().Unix()}}
	require.NoError(t, db.Create(&nodes).Error)
	require.NoError(t, refreshAdmission(ctx))
	assert.LessOrEqual(t, time.Until(admissions.Load().until), 3*time.Second, "mixed fleets must honor the old writer's commit delay")
	// The next gateway starts after the last old writer has retired.
	require.NoError(t, db.Delete(&nodes[1]).Error)
	admissions.Store(nil)
	rdb.FastForward(4 * time.Second)
	require.NoError(t, db.Create(&AlertDisableHold{TokenID: 41, Active: true, DedupKey: "old-key-hold"}).Error)
	require.NoError(t, db.Create(&AlertChannelModelControl{ChannelID: 71, TargetKey: "old-manual-hold", ManualPaused: true}).Error)
	revisionReads, queries := 0, 0
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test_admission_authority", func(tx *gorm.DB) {
		queries++
		if _, ok := tx.Statement.Dest.(*AlertAdmissionGuard); ok {
			revisionReads++
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove("test_admission_authority")) })
	for replica := range 2 {
		if replica == 1 {
			// A second gateway starting ten seconds later can still use the
			// first gateway's revision, without reading the primary again.
			rdb.FastForward(10 * time.Second)
		}
		admissions.Store(nil)
		require.NoError(t, refreshAdmission(ctx))
		until := time.Until(admissions.Load().until)
		assert.Positive(t, until)
		assert.LessOrEqual(t, until, 30*time.Second)
		assert.True(t, alertAdmissionRequired(guardSubject(0, 41)))
		assert.True(t, alertAdmissionRequired(guardSubject(71, 0)))
		assert.False(t, alertAdmissionRequired(guardSubject(72, 0)))
	}
	require.Equal(t, 1, revisionReads)
	active := AlertDisableHold{ChannelID: 72, Active: true, DedupKey: "added-hold"}
	require.NoError(t, withAlertAdmissionChange(ctx, 72, 0, true, func(tx *gorm.DB) error { return tx.Create(&active).Error }))
	// Previously issued negative proofs must have expired before a new hold commits.
	assert.True(t, alertAdmissionRequired(guardSubject(72, 0)))
	rdb.FastForward(AlertAdmissionLease)
	require.NoError(t, refreshAdmission(ctx))
	assert.True(t, alertAdmissionRequired(guardSubject(72, 0)))
	assert.False(t, alertAdmissionRequired(guardSubject(73, 0)))
	require.Equal(t, 2, revisionReads)
	// The normal cached HTTP dispatch and token checks do no SQL, and still
	// honor a business-channel disable received through ordinary cache sync.
	priorMemory := common.MemoryCacheEnabled
	channelSyncLock.Lock()
	priorChannels, priorGroups := channelsIDM, group2model2channels
	group2model2channels = nil
	channelsIDM = map[int]*Channel{73: {Id: 73, Status: common.ChannelStatusEnabled}}
	channelSyncLock.Unlock()
	common.MemoryCacheEnabled = true
	t.Cleanup(func() {
		common.MemoryCacheEnabled = priorMemory
		channelSyncLock.Lock()
		channelsIDM, group2model2channels = priorChannels, priorGroups
		channelSyncLock.Unlock()
	})
	before := queries
	require.NoError(t, CheckChannelModelAvailability(ctx, 73, "model-a"))
	held, err := AlertTokenHeld(ctx, 73)
	require.NoError(t, err)
	assert.False(t, held)
	CacheUpdateChannelStatus(73, common.ChannelStatusManuallyDisabled)
	require.ErrorContains(t, CheckChannelModelAvailability(ctx, 73, "model-a"), "disabled")
	require.Equal(t, before, queries)
	// An issuer delayed past its lease cannot overwrite a newer revision.
	key := AlertRedisKey("{admission}:revision")
	rdb.FastForward(admissionRefreshAhead)
	published, err := publishAdmissionCertificate.Run(ctx, client, []string{key, key + ":refresh"}, "stale-issuer", 0, 1000).Int()
	require.NoError(t, err)
	require.Zero(t, published)
	require.NoError(t, client.Close())
	admissions.Store(nil)
	require.NoError(t, refreshAdmission(ctx))
	assert.True(t, alertAdmissionRequired(guardSubject(72, 0)))
	assert.False(t, alertAdmissionRequired(guardSubject(73, 0)))
	require.Equal(t, 3, revisionReads)
	_, err = ReleaseAlertHold(ctx, active.ID, 1, true)
	require.NoError(t, err)
	// Simulate a writer interrupted after arming but before the control transaction.
	ticket := AlertAdmissionGuard{Subject: guardSubject(74, 0) + "#orphan", ExpiresAt: time.Now().Add(-time.Minute).UnixMilli()}
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&ticket).Error; err != nil {
			return err
		}
		return bumpAlertAdmissionRevision(tx)
	}))
	admissions.Store(nil)
	require.NoError(t, refreshAdmission(ctx))
	assert.False(t, alertAdmissionRequired(guardSubject(72, 0)))
	assert.True(t, alertAdmissionRequired(guardSubject(74, 0)))
	require.NoError(t, refreshAdmission(ctx))
	assert.False(t, alertAdmissionRequired(guardSubject(74, 0)))
	assert.True(t, alertAdmissionRequired(guardSubject(0, 41)))

}

func TestAlertIngressDropsWithoutWaitingAndBoundsInFlight(t *testing.T) {
	var q AlertQueue
	q.mu.Lock()
	q.offer(AlertObservation{}, 0)
	q.mu.Unlock()
	require.EqualValues(t, 1, q.Dropped())

	for range 4096 {
		q.offer(AlertObservation{}, 0)
	}
	batch, bytes := q.take(time.Now())
	require.Len(t, batch, 500)
	q.offer(AlertObservation{}, 0)
	require.EqualValues(t, 2, q.Dropped(), "the in-flight batch still counts against the queue")
	q.release(len(batch), bytes)
	q.offer(AlertObservation{}, 0)
	require.EqualValues(t, 2, q.Dropped())

	delivered := 0
	q.Drain(time.Now().Add(31*time.Second), func(AlertObservation) { delivered++ })
	assert.Zero(t, delivered)
	assert.Zero(t, q.bytes)
	assert.Zero(t, q.count)

	item := AlertObservation{ModelKey: strings.Repeat("a", 768*1024)}
	for range 11 {
		q.offer(item, 0)
	}
	assert.Equal(t, 10, q.count, "the byte limit applies before the row limit")
	batch, bytes = q.take(time.Now())
	require.Len(t, batch, 1)
	assert.LessOrEqual(t, bytes, 1024*1024)
	q.release(len(batch), bytes)
}

func TestRetiredAlertTransport(t *testing.T) {
	ctx := t.Context()
	namespace, other := common.GetUUID(), common.GetUUID()
	base := t.TempDir()
	spool := filepath.Join(base, namespace)
	quarantine := filepath.Join(spool, "quarantine")
	sibling := filepath.Join(base, other)
	for _, dir := range []string{quarantine, sibling} {
		require.NoError(t, os.MkdirAll(dir, 0700))
	}
	t.Setenv("QUOTA_DATA_SPOOL_DIR", filepath.Join(base, "accounting"))
	oldData := []byte(`{"id":"` + strings.Repeat("b", 64) + `","namespace":"health","source_id":"final-request"}`)
	oldFile := filepath.Join(spool, common.GetUUID()+".json")
	oldPoison := filepath.Join(quarantine, common.GetUUID()+".json.quarantined")
	oldTemporary := filepath.Join(spool, ".pending-775")
	freshTemporary := filepath.Join(spool, ".pending-776")
	foreignFile := filepath.Join(spool, common.GetUUID()+".json")
	otherFile := filepath.Join(sibling, common.GetUUID()+".json")
	symlink := filepath.Join(spool, common.GetUUID()+".json")
	for path, data := range map[string][]byte{oldFile: oldData, oldPoison: []byte("{"), oldTemporary: oldData, freshTemporary: oldData, foreignFile: []byte(`{"event_id":"accounting"}`), otherFile: oldData} {
		require.NoError(t, os.WriteFile(path, data, 0600))
	}
	before := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(oldTemporary, before, before))
	require.NoError(t, os.Symlink(otherFile, symlink))
	require.NoError(t, discardRetiredAlertSpool(ctx, base, namespace))
	require.NoError(t, discardRetiredAlertSpool(ctx, base, namespace))
	for _, path := range []string{oldFile, oldPoison, oldTemporary} {
		assert.NoFileExists(t, path)
	}
	for _, path := range []string{freshTemporary, foreignFile, otherFile, symlink} {
		assert.FileExists(t, path)
	}
	// Never follow a deployment-level symlink, even inside the configured root.
	alias := common.GetUUID()
	require.NoError(t, os.Symlink(other, filepath.Join(base, alias)))
	require.NoError(t, discardRetiredAlertSpool(ctx, base, alias))
	assert.FileExists(t, otherFile)
	t.Setenv("QUOTA_DATA_SPOOL_DIR", sibling)
	require.NoError(t, discardRetiredAlertSpool(ctx, base, other))
	assert.FileExists(t, otherFile)

	server := miniredis.RunT(t)
	opts := &redis.Options{Addr: server.Addr()}
	if uri := os.Getenv("TEST_ALERT_RETIRED_REDIS_URL"); uri != "" {
		var err error
		opts, err = redis.ParseURL(uri)
		require.NoError(t, err)
	}
	client := redis.NewClient(opts)
	t.Cleanup(func() { _ = client.Close() })
	prefix := namespace + ":new-api:alerts:v1:"
	keys := []string{prefix + "ingest:health", prefix + "due:action", prefix + "ready:notify:P3", prefix + "metric:window", prefix + "notify-limit:old-destination", namespace + ":new-api:alerts:v2:leader", other + ":new-api:alerts:v1:ingest:health", namespace + ":quota-data:stream"}
	after := prefix + "next-rollout"
	state := "{" + namespace + "}:new-api:maintenance:retired-alert-scan:"
	t.Cleanup(func() {
		_ = client.Del(context.Background(), append(keys, after, state+"lease", state+"cursor")...).Err()
	})
	require.NoError(t, client.XAdd(ctx, &redis.XAddArgs{Stream: keys[0], Values: []string{"event", "test"}}).Err())
	require.NoError(t, client.ZAdd(ctx, keys[1], &redis.Z{Score: 1, Member: "ready"}).Err())
	require.NoError(t, client.XAdd(ctx, &redis.XAddArgs{Stream: keys[2], Values: []string{"job", "test"}}).Err())
	for _, key := range keys[3:] {
		require.NoError(t, client.Set(ctx, key, "live", time.Hour).Err())
	}
	require.NoError(t, discardRetiredAlertKeys(ctx, client, namespace))
	require.Zero(t, client.Exists(ctx, keys[:5]...).Val())
	require.EqualValues(t, len(keys[5:]), client.Exists(ctx, keys[5:]...).Val())
	// A concurrently starting replica skips an already-completed sweep.
	require.NoError(t, client.Set(ctx, after, "late", time.Minute).Err())
	require.NoError(t, discardRetiredAlertKeys(ctx, client, namespace))
	require.EqualValues(t, 1, client.Exists(ctx, after).Val())
	require.Error(t, discardRetiredAlertKeys(ctx, client, "*"))
}
