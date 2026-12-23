// Package diskspace watches the free space of the disks holding BadgerDB
// databases. BadgerDB maps its files into memory, so a write to a full disk
// kills the server rather than returning an error.
package diskspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/paularlott/logger"
	"github.com/shirou/gopsutil/v3/disk"
)

const (
	mb = 1 << 20
	gb = 1 << 30

	// minStart is the least free space to open a database. After a hard kill,
	// BadgerDB writes out its unsaved data as it opens: up to 64 MB for each
	// database, plus overhead.
	minStart = 128 * mb

	minLow = 256 * mb // free space below this is always low
	maxLow = 1 * gb   // free space of this or more is never low

	checkInterval = time.Minute
	warnInterval  = time.Hour
)

// diskUsage is replaced in tests.
var diskUsage = disk.Usage

// Check returns an error when the disk dir is on has too little free space to
// open a database there. Free space that can't be read is not an error.
func Check(dir string) error {
	free, _, ok := space(dir)
	if !ok || free >= minStart {
		return nil
	}
	return fmt.Errorf("not enough disk space in %s: %s free, at least %s is needed; free some space, then start the server again",
		absolute(dir), format(free), format(minStart))
}

// Watch logs a warning while a disk holding one of dirs is low on space, until
// ctx is done.
func Watch(ctx context.Context, log logger.Logger, dirs ...string) {
	if len(dirs) == 0 {
		return
	}

	watched := make([]*watchedDir, len(dirs))
	for i, dir := range dirs {
		watched[i] = &watchedDir{dir: absolute(dir)}
	}

	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	for {
		for _, w := range watched {
			w.check(log, time.Now())
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type watchedDir struct {
	dir      string
	low      bool
	warnedAt time.Time
}

func (w *watchedDir) check(log logger.Logger, now time.Time) {
	free, total, ok := space(w.dir)
	if !ok {
		return
	}

	if free >= lowLimit(total) {
		if w.low {
			w.low = false
			log.Info("disk space is no longer low", "path", w.dir, "free", format(free))
		}
		return
	}

	if !w.low || now.Sub(w.warnedAt) >= warnInterval {
		w.low = true
		w.warnedAt = now
		log.Warn("disk space is low, the server can stop when the disk is full", "path", w.dir, "free", format(free))
	}
}

// lowLimit is the free space under which a disk of total bytes is low.
func lowLimit(total uint64) uint64 {
	return max(min(total/10, maxLow), minLow)
}

// space returns the free and total bytes of the disk dir is on, or would be on
// once created. ok is false when they can't be read.
func space(dir string) (free, total uint64, ok bool) {
	dir = absolute(dir)
	for {
		_, err := os.Stat(dir)
		parent := filepath.Dir(dir)
		if !errors.Is(err, fs.ErrNotExist) || parent == dir {
			break
		}
		dir = parent
	}

	usage, err := diskUsage(dir)
	// Some special filesystems report a size of 0
	if err != nil || usage == nil || usage.Total == 0 {
		return 0, 0, false
	}
	return usage.Free, usage.Total, true
}

func absolute(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

func format(n uint64) string {
	if n >= gb {
		return fmt.Sprintf("%.1f GB", float64(n)/gb)
	}
	return fmt.Sprintf("%d MB", n/mb)
}
