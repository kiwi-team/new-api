package relay

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/shirou/gopsutil/disk"
)

const (
	worldSpoolLimit        = 1 << 30
	worldDiskReserve       = 1 << 30
	worldDiskCheckInterval = 8 << 20
	worldSpoolPrefix       = ".world-media-"
)

var errWorldSpool = errors.New("world media cache unavailable")

// Each connection has one append-only file. Offsets go through the same FIFO
// as in-memory messages, only after WriteAt has published the entire payload.
type worldSpool struct {
	dir           string
	file          *os.File
	size          int64
	checkAt       int64
	removeOnClose bool
}

func worldSpoolDir() string {
	dir := *common.LogDir
	if dir == "" {
		dir = "./logs"
	}
	return filepath.Join(dir, "world-cache")
}

func (s *worldSpool) store(frame *worldWrite) error {
	end := s.size + int64(len(frame.data))
	if end > worldSpoolLimit {
		return errWorldSpool
	}
	if s.file == nil {
		if err := os.MkdirAll(s.dir, 0700); err != nil {
			return errWorldSpool
		}
		f, err := os.CreateTemp(s.dir, worldSpoolPrefix+"*.tmp")
		if err != nil {
			return errWorldSpool
		}
		s.file = f
		// Unix keeps the descriptor usable and frees the storage even on
		// SIGKILL. No second instance can open or clean up this live file.
		if err := os.Remove(f.Name()); err != nil {
			s.removeOnClose = true
			if runtime.GOOS != "windows" {
				return errWorldSpool
			}
		}
	}
	// Consult the backing volume, so all instances leave headroom for logs.
	if end > s.checkAt {
		usage, err := disk.Usage(s.dir)
		if err != nil || usage.Free < worldDiskReserve+worldDiskCheckInterval {
			return errWorldSpool
		}
		s.checkAt = s.size + worldDiskCheckInterval
	}
	if _, err := s.file.WriteAt(frame.data, s.size); err != nil {
		return errWorldSpool
	}
	frame.offset, frame.size = s.size, len(frame.data)
	frame.data = nil
	s.size = end
	return nil
}

func (s *worldSpool) close() {
	if s.file == nil {
		return
	}
	err := s.file.Close()
	if s.removeOnClose {
		err = errors.Join(err, os.Remove(s.file.Name()))
	}
	if err != nil {
		common.SysError(common.LogText("Failed to clean up temporary world media: %v", err))
	}
	s.file = nil
}

// Handle an interrupted create/unlink or a crash on a system that cannot
// unlink open files. Only remove our own stale files, never a whole directory.
func cleanWorldSpools(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		suffix, ok := strings.CutPrefix(name, worldSpoolPrefix)
		if !ok {
			continue
		}
		id, ok := strings.CutSuffix(suffix, ".tmp")
		if !ok || id == "" || strings.Trim(id, "0123456789") != "" {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < time.Hour {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			common.SysError(common.LogText("Failed to remove stale world media: %v", err))
		}
	}
}
