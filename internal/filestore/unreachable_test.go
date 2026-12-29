package filestore

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// unableReplicator has the servers asked for content fail as fail says.
type unableReplicator struct {
	zoneReplicator
	fail func(ctx context.Context, node string) (io.ReadCloser, error) // nil, nil: it answers
}

func (r *unableReplicator) OpenContent(ctx context.Context, node, sha string, offset int64) (io.ReadCloser, error) {
	if c, err := r.fail(ctx, node); c != nil || err != nil {
		return c, err
	}
	return r.zoneReplicator.OpenContent(ctx, node, sha, offset)
}

func (r *unableReplicator) OpenContentBatch(ctx context.Context, node string, _ []string) (io.ReadCloser, error) {
	return nil, errors.New("connection refused")
}

// unread returns a server that knows of the file docs/f of another and doesn't
// hold it, as the servers asked for it do as fail says.
func unread(t *testing.T, content string, fail func(ctx context.Context, node string) (io.ReadCloser, error)) (z *zoneCluster, reader *Store) {
	t.Helper()
	was := replacedWait
	t.Cleanup(func() { replacedWait = was })
	replacedWait = 300 * time.Millisecond
	z = newZones(t, "a0", "a1", "a2")
	reader = z.stores["a2"]
	reader.SetReplicator(&unableReplicator{zoneReplicator{memReplicator{c: z.memCluster, self: "a2"}, z}, fail})
	mustCreate(t, z.stores["a0"], alice, "docs")
	put(t, z.stores["a0"], alice, "docs", "f", content)
	z.waitHeld(5*time.Second, contentSHA(content), "a1")
	return z, reader
}

// A read whose content no server could send says just that, however they failed:
// the cause is for the log.
func TestReadUnreachable(t *testing.T) {
	each(t, func(t *testing.T, content string) {
		for name, fail := range map[string]func(context.Context, string) (io.ReadCloser, error){
			"refused": func(context.Context, string) (io.ReadCloser, error) { return nil, errors.New("connection refused") },
			"not held": func(context.Context, string) (io.ReadCloser, error) {
				return nil, errors.New("stream failed on peer: x")
			},
			"broken off": func(context.Context, string) (io.ReadCloser, error) {
				return io.NopCloser(errReader{io.ErrUnexpectedEOF}), nil
			},
			"timed out": func(context.Context, string) (io.ReadCloser, error) { return nil, context.DeadlineExceeded },
		} {
			t.Run(name, func(t *testing.T) {
				_, s := unread(t, content, fail)
				if _, _, err := s.OpenObject(context.Background(), alice, "docs", "f"); err != ErrUnavailable {
					t.Errorf("the read gave %v", err)
				}
				if _, err := s.ReadContent(context.Background(), contentSHA(content)); err != ErrUnavailable {
					t.Errorf("the read for a backup gave %v", err)
				}
			})
		}
	})
}

// A file replaced while its old content is asked for is read as it is now.
func TestReadReplacedMeanwhile(t *testing.T) {
	each(t, func(t *testing.T, content string) {
		z, s := unread(t, content, func(context.Context, string) (io.ReadCloser, error) {
			return nil, errors.New("stream failed on peer: x")
		})
		replacedWait = 10 * time.Second
		go func() {
			time.Sleep(time.Second)
			s.SetReplicator(&zoneReplicator{memReplicator{c: z.memCluster, self: "a2"}, z})
			z.stores["a0"].PutObject(alice, "docs", "f", strings.NewReader(content+"new"), PutOptions{Size: int64(len(content) + 3)})
		}()
		if got := read(t, s, alice, "docs", "f"); got != content+"new" {
			t.Errorf("read %d bytes", len(got))
		}
	})
}

// What isn't another server's doing is still told apart.
func TestReadFailsForAnotherReason(t *testing.T) {
	each(t, func(t *testing.T, content string) {
		t.Run("cancelled", func(t *testing.T) {
			_, s := unread(t, content, func(ctx context.Context, _ string) (io.ReadCloser, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if _, _, err := s.OpenObject(ctx, alice, "docs", "f"); err != context.DeadlineExceeded {
				t.Errorf("the read gave %v", err)
			}
		})
		t.Run("corrupt", func(t *testing.T) {
			_, s := unread(t, content, func(context.Context, string) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader("other")), nil
			})
			if _, _, err := s.OpenObject(context.Background(), alice, "docs", "f"); !errors.Is(err, ErrContentMismatch) {
				t.Errorf("the read gave %v", err)
			}
		})
	})

	// Large content goes to disk as it comes. A disk that fails is what is
	// reported, also when the server asked next can't be reached.
	content := sized(1, largeSize)
	t.Run("no file", func(t *testing.T) {
		_, s := unread(t, content, func(context.Context, string) (io.ReadCloser, error) { return nil, errors.New("connection refused") })
		idle(t, s)
		os.RemoveAll(s.blobs.tmpDir)
		if _, _, err := s.OpenObject(context.Background(), alice, "docs", "f"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the read gave %v", err)
		}
		os.Mkdir(s.blobs.tmpDir, 0700)
	})
	t.Run("no file left", func(t *testing.T) {
		var dir atomic.Value
		_, s := unread(t, content, func(_ context.Context, node string) (io.ReadCloser, error) {
			tmp, _ := dir.Load().(string)
			if tmp == "" || node == "a1" {
				return nil, errors.New("connection refused")
			}
			cleanDir(tmp)
			return nil, nil
		})
		idle(t, s)
		dir.Store(s.blobs.tmpDir)
		if _, _, err := s.OpenObject(context.Background(), alice, "docs", "f"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the read gave %v", err)
		}
	})
	t.Run("disk full", func(t *testing.T) {
		_, s := unread(t, content, func(context.Context, string) (io.ReadCloser, error) { return nil, nil })
		full := errors.New("no space left on device")
		j := &fetchJob{sha: contentSHA(content), size: largeSize}
		if err := s.fetcher.fetchFrom(context.Background(), s.replicator(), "a0", j, &fullSink{err: full}, false); err != full {
			t.Errorf("the fetch gave %v", err)
		}
	})
}

// idle waits for the fetch that began when the file became known.
func idle(t *testing.T, s *Store) {
	t.Helper()
	waitFor(t, "fetches to finish", func() bool {
		s.fetcher.mu.Lock()
		defer s.fetcher.mu.Unlock()
		return len(s.fetcher.inflight) == 0
	})
}

type fullSink struct {
	memSink
	err error
}

func (f *fullSink) Write([]byte) (int, error) { return 0, f.err }
