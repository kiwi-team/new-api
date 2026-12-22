package model

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
)

// Each instance must keep this directory on persistent storage. The image's
// working directory is /data, which the supplied compose file mounts as a volume.
// No in-memory state is needed to replay files after a process restart.
func quotaDataSpoolDir() string {
	if dir := os.Getenv("QUOTA_DATA_SPOOL_DIR"); dir != "" {
		return filepath.Clean(dir)
	}
	return "quota-data-spool"
}

func syncQuotaDataSpoolDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// v1 scans every *.json file. A different extension keeps old processes
// from claiming v2 events, even if a spool is reused during a rollout.
const (
	quotaUnsentPrefix = "v2-unsent-"
	quotaSpoolSuffix  = ".qevent"
)

func quotaSpoolPrefix() string {
	if quotaQueue != nil {
		return "v2-" + quotaQueue.epoch + "-"
	}
	return "v2-sql-"
}

// A failure of both the queue and durable storage must never authorize
// automated spending actions based on potentially incomplete statistics.
var quotaSpoolFailed atomic.Bool

// A successful return means both the contents and published filename were
// synced. The deadline starts before sending, even if the reply was lost.
func spoolQuotaDataEvent(payload []byte, firstAttempt time.Time, quarantine bool) error {
	dir := quotaDataSpoolDir()
	// The configured parent must exist on the persistent volume. Creating just
	// this directory lets us durably sync its parent even on the first write.
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := syncQuotaDataSpoolDir(filepath.Dir(dir)); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	temporary := f.Name()
	defer os.Remove(temporary)
	_, err = f.Write(payload)
	if err == nil && !quarantine && !firstAttempt.IsZero() {
		err = os.Chtimes(temporary, firstAttempt, firstAttempt)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	// CreateTemp only reserves the temporary name, not any derived final name.
	// Use an independent UUID so a later temporary-name reuse cannot overwrite
	// an earlier accepted event that has not yet been replayed.
	prefix := quotaUnsentPrefix
	if !firstAttempt.IsZero() {
		prefix = quotaSpoolPrefix()
	}
	name := prefix + uuid.NewString() + quotaSpoolSuffix
	if quarantine {
		name += ".quarantined"
	}
	published := filepath.Join(dir, name)
	if err := os.Rename(temporary, published); err != nil {
		return err
	}
	return syncQuotaDataSpoolDir(dir)
}

// Only replay files produced by the current transport. Old or ambiguous
// deliveries are kept for reconciliation instead of being counted twice.
func replayQuotaDataSpool(ctx context.Context) (int, error) {
	dir := quotaDataSpoolDir()
	f, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	count, bytes := 0, 0
	for count < quotaDataBatchSize && bytes < quotaDataBatchBytes {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		entries, err := f.ReadDir(quotaDataBatchSize)
		if err != nil && !errors.Is(err, io.EOF) {
			return count, err
		}
		if len(entries) == 0 {
			break
		}
		for _, entry := range entries {
			if count == quotaDataBatchSize || bytes >= quotaDataBatchBytes {
				break
			}
			name := entry.Name()
			if !entry.Type().IsRegular() || !strings.HasPrefix(name, "v2-") ||
				(!strings.HasSuffix(name, quotaSpoolSuffix) && !strings.HasSuffix(name, ".json")) {
				continue
			}
			path := filepath.Join(dir, name)
			if strings.HasPrefix(name, quotaUnsentPrefix) {
				// Bind the first attempt to a verified destination before I/O.
				// A crash after the send can now only retry this same epoch.
				now := time.Now()
				if err := os.Chtimes(path, now, now); errors.Is(err, os.ErrNotExist) {
					continue
				} else if err != nil {
					return count, err
				}
				name = quotaSpoolPrefix() + uuid.NewString() + quotaSpoolSuffix
				bound := filepath.Join(dir, name)
				if err := os.Rename(path, bound); errors.Is(err, os.ErrNotExist) {
					continue
				} else if err != nil {
					return count, err
				}
				if err := syncQuotaDataSpoolDir(dir); err != nil {
					return count, err
				}
				path = bound
			}
			eventFile, err := os.Open(path)
			if errors.Is(err, os.ErrNotExist) {
				continue // Another consumer already completed this file.
			}
			if err != nil {
				return count, err
			}
			payload, err := io.ReadAll(io.LimitReader(eventFile, quotaDataMaxPayloadBytes+1))
			if err = errors.Join(err, eventFile.Close()); err != nil {
				return count, err
			}
			bytes += len(payload)
			var event QuotaDataEvent
			if len(payload) > quotaDataMaxPayloadBytes {
				err = fmt.Errorf("%w: spool payload too large", errInvalidQuotaDataEvent)
			} else if err = common.Unmarshal(payload, &event); err != nil {
				err = fmt.Errorf("%w: malformed spool JSON", errInvalidQuotaDataEvent)
			} else {
				err = event.validate()
			}
			if err == nil {
				info, statErr := os.Stat(path)
				if errors.Is(statErr, os.ErrNotExist) {
					continue
				}
				if statErr != nil {
					return count, statErr
				}
				// Leave room for the full delivery attempt before the dedup key expires.
				if !strings.HasPrefix(name, quotaSpoolPrefix()) || time.Since(info.ModTime()) >= quotaDataWindow-quotaDeliveryTimeout {
					err = fmt.Errorf("%w: spool source or retry window expired", errInvalidQuotaDataEvent)
				} else {
					attempt, cancel := context.WithTimeout(ctx, quotaDeliveryTimeout)
					err = deliverQuotaDataEvent(attempt, event, payload)
					cancel()
				}
			}
			if errors.Is(err, errInvalidQuotaDataEvent) {
				// Keep malformed/conflicting bytes for repair without blocking the queue.
				if renameErr := os.Rename(path, path+".quarantined"); renameErr != nil && !errors.Is(renameErr, os.ErrNotExist) {
					return count, renameErr
				}
				common.SysError(common.LogText("Quota data spool file quarantined: file=%s", name))
			} else if err != nil {
				return count, err
			} else if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return count, err
			}
			if err := syncQuotaDataSpoolDir(dir); err != nil {
				return count, err
			}
			count++
		}
	}
	return count, nil
}
