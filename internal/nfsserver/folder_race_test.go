package nfsserver

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

// A mkdir whose lookup began before another server made the folder, and
// finishes after that server's change was told of, must not record the
// folder as empty: what was made in it elsewhere would be known absent.
func TestMkdirRacingAChangeDoesNotHideEntries(t *testing.T) {
	fsys, _ := newTestFS(t)
	fsys.writer = "me"
	fsys.Live(true)
	b, err := fsys.bucket("data")
	if err != nil {
		t.Fatal(err)
	}
	sb := &slowBackend{Backend: fsys.backend, key: "own", asked: make(chan struct{}), release: make(chan struct{})}
	fsys.backend = sb

	done := make(chan error, 1)
	go func() { done <- fsys.MkdirAll("data/own", 0755) }()
	<-sb.asked
	// Meanwhile another server makes own/ and own/x/, and says so.
	for _, k := range []string{"own/", "own/x/"} {
		if _, err := sb.Backend.Put(context.Background(), "data", k, strings.NewReader(""), 0, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	fsys.Changed([]string{b.Id}, []FileChanged{{BucketId: b.Id, Key: "own/", Writer: "other"}, {BucketId: b.Id, Key: "own/x/", Writer: "other"}})
	close(sb.release)
	if err := <-done; err != nil && !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}

	if _, err := fsys.Stat("data/own/x"); err != nil {
		t.Fatalf("a folder made elsewhere is hidden by the mkdir here: %v", err)
	}
	if fsys.knownAbsent("data", "own/x") {
		t.Fatal("known absent though it was made elsewhere")
	}
}

// busyStatBackend fails a lookup of one key once, as a server too busy to
// answer (a 503, a timeout).
type busyStatBackend struct {
	Backend
	key   string
	fails atomic.Int32
}

func (f *busyStatBackend) Stat(ctx context.Context, bucket, key string) (*Stat, error) {
	if key == f.key && f.fails.Add(-1) >= 0 {
		return nil, errors.New("unexpected status code: 503")
	}
	return f.Backend.Stat(ctx, bucket, key)
}

// A lookup the server could not answer for a moment is asked again, rather
// than the folder's handle being stale or its name not found.
func TestTransientLookupFailureIsRetried(t *testing.T) {
	fsys, _ := newTestFS(t)
	fsys.Live(true)
	if err := fsys.MkdirAll("data/own/B1-0", 0755); err != nil {
		t.Fatal(err)
	}
	h := newHandler(fsys)
	fh := h.ToHandle(fsys, []string{"data", "own", "B1-0"})
	fb := &busyStatBackend{Backend: fsys.backend, key: "own/B1-0"}
	fsys.backend = fb
	fsys.forget("data", "own/B1-0", false)
	fb.fails.Store(2)
	if _, _, err := h.FromHandle(fh); err != nil {
		t.Fatalf("handle stale over a lookup the server could not answer: %v", err)
	}
	fsys.forget("data", "own/B1-0", false)
	fb.fails.Store(2)
	if _, err := fsys.Stat("data/own/B1-0"); err != nil {
		t.Fatalf("not found over a lookup the server could not answer: %v", err)
	}
}

// movingBackend runs a function as a move finishes.
type movingBackend struct {
	Backend
	moved func()
}

func (m *movingBackend) Move(ctx context.Context, bucket, from, to string) error {
	err := m.Backend.Move(ctx, bucket, from, to)
	m.moved()
	return err
}

// A file written at its old name by another client, once a rename here had
// moved it, is a new file there: neither lost nor hidden by the rename, though
// the change is told of before the rename is done.
func TestFileWrittenBehindARenameIsSeen(t *testing.T) {
	fsys, _ := newTestFS(t)
	fsys.writer = "me"
	fsys.Live(true)
	writeFile(t, fsys, "data/old/f", "one")
	if err := fsys.Commit("data/old/f"); err != nil {
		t.Fatal(err)
	}
	b, err := fsys.bucket("data")
	if err != nil {
		t.Fatal(err)
	}
	names(t, fsys, "data") // the folders there are known
	mb := &movingBackend{Backend: fsys.backend}
	mb.moved = func() {
		if _, err := mb.Backend.Put(context.Background(), "data", "old/f", strings.NewReader("two"), 3, "", nil); err != nil {
			t.Error(err)
		}
		fsys.Changed([]string{b.Id}, []FileChanged{{BucketId: b.Id, Key: "old/f", Writer: "other"}})
		names(t, fsys, "data")
	}
	fsys.backend = mb
	if err := fsys.Rename("data/old", "data/new"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, fsys, "data/new/f"); got != "one" {
		t.Errorf("the renamed file reads %q", got)
	}
	if _, err := fsys.Stat("data/old"); err != nil {
		t.Errorf("the folder written to since is hidden: %v", err)
	}
	if got := readFile(t, fsys, "data/old/f"); got != "two" {
		t.Errorf("the file written since reads %q", got)
	}
}
