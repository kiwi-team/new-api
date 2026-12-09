package model

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
)

// RetireAlertTransport discards the previous binary's transport without replaying
// it. Each replica owns its local files. Redis commands tolerate multiple replicas.
func RetireAlertTransport(ctx context.Context) {
	namespace, ok := strings.CutSuffix(AlertRedisKey(""), ":new-api:alerts:v2:")
	if !ok || len(namespace) != 32 {
		return
	}
	if _, err := hex.DecodeString(namespace); err != nil {
		return
	}
	spoolDir := os.Getenv("ALERTING_SPOOL_DIR")
	if spoolDir == "" {
		spoolDir = "alerting-spool"
	}
	// The second and final pass catches writes from the rolling deployment.
	// A later restart also picks up old volumes attached after rollout.
	for pass := range 2 {
		if pass > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
		var cacheErr, fileErr error
		for attempt := range 3 {
			if attempt == 0 || cacheErr != nil {
				cacheErr = nil
				if common.RedisEnabled && common.RDB != nil {
					cacheErr = discardRetiredAlertKeys(ctx, common.RDB, namespace)
				}
			}
			if attempt == 0 || fileErr != nil {
				fileErr = discardRetiredAlertSpool(ctx, spoolDir, namespace)
			}
			if cacheErr == nil && fileErr == nil {
				break
			}
			if attempt < 2 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Minute):
				}
			}
		}
		if (fileErr != nil || cacheErr != nil) && ctx.Err() == nil {
			common.SysError(common.LogText("Unable to remove all retired alert transport data: %v", errors.Join(cacheErr, fileErr)))
		}
	}
}

// Checkpoint only after the old keys have been discarded. A crash may
// repeat a page. The token prevents a superseded owner from moving the cursor.
var updateRetiredAlertCursor = redis.NewScript(`if redis.call('GET',KEYS[1]) ~= ARGV[1] then return 0 end
if ARGV[2] == 'release' then redis.call('DEL',KEYS[1]); return 1 end
if ARGV[2] == '0' then
  redis.call('SET',KEYS[1],'finished','EX',3300)
  redis.call('DEL',KEYS[2])
else
  redis.call('SET',KEYS[2],ARGV[2],'EX',86400)
  redis.call('EXPIRE',KEYS[1],60)
end
return 1`)

func discardRetiredAlertKeys(ctx context.Context, client *redis.Client, namespace string) error {
	if _, err := hex.DecodeString(namespace); len(namespace) != 32 || err != nil {
		return errors.New("invalid retired alert deployment identity")
	}
	prefix := namespace + ":new-api:alerts:v1:"
	control := "{" + namespace + "}:new-api:maintenance:retired-alert-scan:"
	state := []string{control + "lease", control + "cursor"}
	owner := common.GetUUID()
	held, err := client.SetNX(ctx, state[0], owner, time.Minute).Result()
	if err != nil || !held {
		return err
	}
	defer func() {
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = updateRetiredAlertCursor.Run(release, client, state, owner, "release").Err()
	}()
	cursor, err := client.Get(ctx, state[1]).Uint64()
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	expiryOnly := false
	for {
		keys, next, err := client.Scan(ctx, cursor, prefix+"*", 128).Result()
		if err != nil {
			return err
		}
		for batch := range slices.Chunk(keys, 32) {
			// Use individual commands in a pipeline. Old queue names do not
			// share a Redis Cluster hash slot, and one stream can hold 64 MiB.
			if !expiryOnly {
				_, err = client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
					for _, key := range batch {
						pipe.Unlink(ctx, key)
					}
					return nil
				})
				if err != nil && !strings.Contains(strings.ToLower(err.Error()), "unknown command") {
					return err
				}
				expiryOnly = err != nil
			}
			if expiryOnly {
				_, err = client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
					for i, key := range batch {
						pipe.Expire(ctx, key, time.Duration(i+1)*time.Second)
					}
					return nil
				})
				if err != nil {
					return err
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		updated, err := updateRetiredAlertCursor.Run(ctx, client, state, owner, strconv.FormatUint(next, 10)).Int()
		if err != nil || updated == 0 || next == 0 {
			return err
		}
		cursor = next
		// SCAN may visit the entire database even when few keys match. Pace
		// empty pages too, and allow only the elected replica to continue.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func discardRetiredAlertSpool(ctx context.Context, dir, namespace string) error {
	base, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer base.Close()
	owned, err := openRetiredAlertDirectory(base, namespace)
	if err != nil || owned == nil {
		return err
	}
	defer owned.Close()
	quarantine, err := openRetiredAlertDirectory(owned, "quarantine")
	if err != nil {
		return err
	}
	if quarantine != nil {
		defer quarantine.Close()
	}
	accounting, err := os.Stat(quotaDataSpoolDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var firstErr error
	for _, location := range []*os.Root{owned, quarantine} {
		if location == nil {
			continue
		}
		// A reused custom path can point at the live accounting spool.
		// Leave that directory intact regardless of its contents.
		here, err := location.Stat(".")
		if err != nil {
			return err
		}
		if accounting != nil && os.SameFile(here, accounting) {
			continue
		}
		files, err := location.Open(".")
		if err != nil {
			return err
		}
		defer files.Close()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			entries, err := files.ReadDir(64)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			for _, entry := range entries {
				if !entry.Type().IsRegular() {
					continue
				}
				if err := discardRetiredAlertFile(location, entry, location == quarantine); err != nil && firstErr == nil && !errors.Is(err, os.ErrNotExist) {
					firstErr = err
				}
			}
			if len(entries) < 64 {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	return firstErr
}

// Opening each child as its own root prevents a symlink to a sibling
// deployment or an accounting directory from extending cleanup's scope.
func openRetiredAlertDirectory(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = child.Close()
		return nil, err
	}
	return child, nil
}

func discardRetiredAlertFile(root *os.Root, entry os.DirEntry, quarantine bool) error {
	name := entry.Name()
	suffix := ".json"
	if quarantine {
		suffix = ".json.quarantined"
	}
	id, ok := strings.CutSuffix(name, suffix)
	pending, isPending := strings.CutPrefix(name, ".pending-")
	if !ok && !isPending || isPending && quarantine {
		return nil
	}
	if isPending {
		if _, err := strconv.ParseUint(pending, 10, 32); err != nil {
			return nil
		}
	} else {
		// Old final filenames are specifically unhyphenated random UUIDv4s.
		raw, err := hex.DecodeString(id)
		if err != nil || len(raw) != 16 || raw[6]>>4 != 4 || raw[8]>>6 != 2 {
			return nil
		}
	}
	info, err := entry.Info()
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	if quarantine {
		// Poison payloads can be malformed. This directory and double suffix
		// are specific to the retired alert replay worker.
		return root.Remove(name)
	}
	if info.Size() > 32*1024 || isPending && time.Since(info.ModTime()) < 5*time.Minute {
		return nil
	}
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(file, 32*1024+1))
	if err != nil {
		return err
	}
	var observation struct {
		ID, Namespace string
		SourceID      string `json:"source_id"`
	}
	if len(data) > 32*1024 || common.Unmarshal(data, &observation) != nil || len(observation.ID) != 64 || observation.SourceID == "" || observation.Namespace != "health" && observation.Namespace != "usage" {
		return nil
	}
	return root.Remove(name)
}
