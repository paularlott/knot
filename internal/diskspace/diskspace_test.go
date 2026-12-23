package diskspace

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	logtesting "github.com/paularlott/logger/testing"
	"github.com/shirou/gopsutil/v3/disk"
)

// fakeDisk makes every disk report *usage, or an error when it is nil. It
// returns the last path asked for.
func fakeDisk(t *testing.T, usage **disk.UsageStat) *string {
	t.Helper()
	asked := new(string)
	old := diskUsage
	t.Cleanup(func() { diskUsage = old })
	diskUsage = func(path string) (*disk.UsageStat, error) {
		*asked = path
		if *usage == nil {
			return nil, errors.New("unreadable")
		}
		return *usage, nil
	}
	return asked
}

func TestCheck(t *testing.T) {
	dir := t.TempDir()
	var usage *disk.UsageStat
	asked := fakeDisk(t, &usage)

	if err := Check(dir); err != nil {
		t.Fatalf("unreadable: %v", err)
	}
	usage = &disk.UsageStat{}
	if err := Check(dir); err != nil {
		t.Fatalf("size of 0: %v", err)
	}
	usage = &disk.UsageStat{Total: 100 * gb, Free: 128 * mb}
	if err := Check(dir); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	usage.Free--
	if err := Check(dir); err == nil {
		t.Fatal("no error just under the limit")
	}

	// A missing directory is named, and its nearest existing parent checked
	usage.Free = 12 * mb
	missing := filepath.Join(dir, "a", "b")
	want := "not enough disk space in " + missing + ": 12 MB free, at least 128 MB is needed; free some space, then start the server again"
	if err := Check(missing); err == nil || err.Error() != want {
		t.Fatalf("got %v, want %s", err, want)
	}
	if *asked != dir {
		t.Fatalf("checked %s, want %s", *asked, dir)
	}
}

func TestLowLimit(t *testing.T) {
	for _, c := range []struct{ total, want uint64 }{
		{500 * mb, 256 * mb},
		{5000 * mb, 500 * mb},
		{100 * gb, 1 * gb},
	} {
		if got := lowLimit(c.total); got != c.want {
			t.Errorf("lowLimit(%d) = %d, want %d", c.total, got, c.want)
		}
	}
}

func TestWatchedDir(t *testing.T) {
	low := &disk.UsageStat{Total: 100 * gb, Free: gb - 1}
	fine := &disk.UsageStat{Total: 100 * gb, Free: gb}
	start := time.Now()
	w := &watchedDir{dir: t.TempDir()}

	for _, c := range []struct {
		after time.Duration
		usage *disk.UsageStat
		level string // logged, if any
	}{
		{0, fine, ""},
		{1 * time.Minute, low, "warn"},
		{2 * time.Minute, low, ""},
		{60 * time.Minute, low, ""},
		{61 * time.Minute, low, "warn"},
		{62 * time.Minute, nil, ""}, // unreadable changes nothing
		{63 * time.Minute, low, ""},
		{64 * time.Minute, fine, "info"},
		{65 * time.Minute, fine, ""},
		{66 * time.Minute, low, "warn"}, // low again, so no wait for the hour
	} {
		fakeDisk(t, &c.usage)
		log := logtesting.New()
		w.check(log, start.Add(c.after))

		level := ""
		if len(log.Entries) > 0 {
			level = log.Entries[0].Level
		}
		if level != c.level || len(log.Entries) > 1 {
			t.Errorf("after %s: logged %+v, want level %q", c.after, log.Entries, c.level)
		}
	}
}

func TestWatchChecksAtStartAndEnds(t *testing.T) {
	usage := &disk.UsageStat{Total: 100 * gb, Free: 200 * mb}
	fakeDisk(t, &usage)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	log := logtesting.New()
	Watch(ctx, log, t.TempDir(), t.TempDir())
	if len(log.Entries) != 2 {
		t.Fatalf("logged %+v, want a warning for each directory", log.Entries)
	}
}
