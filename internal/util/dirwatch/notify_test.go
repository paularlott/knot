package dirwatch

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Folders that cannot be watched are reported together, once per Add, not
// one by one; excluded folders are not watched at all.
func TestNotifyUnwatchedReported(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"a", "b/c", "d", "skip/me"} {
		os.MkdirAll(filepath.Join(dir, d), 0755)
	}
	calls, gotFailed, gotTotal := 0, 0, 0
	w, err := NewNotify(Options{
		Root:     dir,
		Excluded: func(rel string, isDir bool) bool { return rel == "skip" },
		Unwatched: func(failed, total int, firstErr error) {
			calls++
			gotFailed, gotTotal = failed, total
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.Close() // every Add fails
	w.Add(dir)
	if calls != 1 || gotFailed != 5 || gotTotal != 5 {
		t.Errorf("Unwatched called %d times with %d of %d, want once with 5 of 5", calls, gotFailed, gotTotal)
	}
}

// A file written in a folder added later is reported.
func TestNotifyEvents(t *testing.T) {
	dir := t.TempDir()
	w, err := NewNotify(Options{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.Add(dir)
	sub := filepath.Join(dir, "sub")
	os.Mkdir(sub, 0755)
	w.Add(sub)
	f := filepath.Join(sub, "f.txt")
	os.WriteFile(f, []byte("x"), 0644)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-w.Events():
			if ev.Path == f {
				return
			}
		case <-deadline:
			t.Fatal("no event for a file in an added folder")
		}
	}
}

// Folders added while fsnotify is still reporting them are all watched: a file
// written in each later is reported. Each is made in a folder of its own, where
// the two cross most often.
func TestNotifyEveryNewFolderWatched(t *testing.T) {
	const folders = 500
	dir := t.TempDir()
	for i := range folders {
		if err := os.Mkdir(filepath.Join(dir, strconv.Itoa(i)), 0755); err != nil {
			t.Fatal(err)
		}
	}
	w, err := NewNotify(Options{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.Add(dir)

	waiting := map[string]bool{}
	for i := range folders {
		sub := filepath.Join(dir, strconv.Itoa(i), "sub")
		if err := os.Mkdir(sub, 0755); err != nil {
			t.Fatal(err)
		}
		w.Add(sub)
		waiting[filepath.Join(sub, "f.txt")] = true
		for more := true; more; {
			select {
			case <-w.Events():
			default:
				more = false
			}
		}
	}
	// Every folder is reported and watched before the files are written.
	for quiet := false; !quiet; {
		select {
		case <-w.Events():
		case <-time.After(300 * time.Millisecond):
			quiet = true
		}
	}

	for f := range waiting {
		if err := os.WriteFile(f, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.After(5 * time.Second)
	for len(waiting) > 0 {
		select {
		case ev := <-w.Events():
			delete(waiting, ev.Path)
		case <-deadline:
			t.Fatalf("no event for a file in %d of %d added folders", len(waiting), folders)
		}
	}
}

func TestLimitHintOpenFiles(t *testing.T) {
	if h := LimitHint(syscall.EMFILE, 10); !strings.Contains(h, "ulimit -n") {
		t.Errorf("open file limit hint: %q", h)
	}
}
