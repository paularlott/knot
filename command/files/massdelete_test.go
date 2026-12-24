package command_files

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/util/dirwatch"
)

// deleteRig is a two-way watching sync whose passes a test drives itself, by
// a clock of its own.
type deleteRig struct {
	t      *testing.T
	s      *syncer
	client *apiclient.ApiClient
	dir    string
	clock  time.Time
	dirty  map[string]string
}

func rigFile(i int) string { return fmt.Sprintf("d%02d/f%04d.txt", i%20, i) }

// newDeleteRig syncs n files, of which every one is on both sides.
func newDeleteRig(t *testing.T, n int) *deleteRig {
	t.Helper()
	client, _ := newFilesServer(t)
	r := &deleteRig{t: t, client: client, dir: mustReal(t, t.TempDir()), clock: time.Now(), dirty: map[string]string{}}
	for i := range n {
		writeFile(t, filepath.Join(r.dir, rigFile(i)), fmt.Sprint(i))
	}
	r.start(filepath.Join(t.TempDir(), "state"))
	if err := r.s.pass(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	r.want(n, n)
	return r
}

// start makes the syncer, as a sync starting does before its first pass.
func (r *deleteRig) start(state string) {
	r.t.Helper()
	ctx := context.Background()
	r.s = newSyncer(r.client, syncOptions{mode: modeTwoWay, dir: r.dir, bucket: "sync-test", prefix: "md/", del: true, watching: true, statePath: state, log: (&logBuf{}).logger()})
	r.s.now = func() time.Time { return r.clock }
	if err := r.s.prepare(ctx); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.loadRemote(ctx, true); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.scanLocal(); err != nil {
		r.t.Fatal(err)
	}
}

// step lets d go by and makes a pass, as watch does.
func (r *deleteRig) step(d time.Duration) error {
	r.t.Helper()
	r.clock = r.clock.Add(d)
	ids, full, err := r.s.gather(context.Background(), r.dirty, false, true)
	if err != nil {
		r.t.Fatal(err)
	}
	r.dirty = map[string]string{}
	if full {
		r.t.Fatal("the change feed was read again in full")
	}
	return r.s.pass(context.Background(), ids)
}

// settle makes the pass that follows deletions having ended.
func (r *deleteRig) settle() error {
	r.t.Helper()
	r.s.quiet = true
	return r.step(deleteQuiet)
}

func (r *deleteRig) write(i int) {
	rel := rigFile(i)
	writeFile(r.t, filepath.Join(r.dir, rel), fmt.Sprint(i))
	r.dirty[rel] = rel
}

// remove deletes files from to to on one side.
func (r *deleteRig) remove(local bool, from, to int) {
	r.t.Helper()
	for i := from; i < to; i++ {
		rel := rigFile(i)
		if local {
			if err := os.Remove(filepath.Join(r.dir, rel)); err != nil {
				r.t.Fatal(err)
			}
			r.dirty[rel] = rel
		} else if err := r.client.DeleteFileObject(context.Background(), "sync-test", "md/"+rel); err != nil {
			r.t.Fatal(err)
		}
	}
}

// count is the files each side holds.
func (r *deleteRig) count() (local, remote int) {
	r.t.Helper()
	objects, _, err := listAll(context.Background(), r.client, "sync-test", "md/", "")
	if err != nil {
		r.t.Fatal(err)
	}
	for _, o := range objects {
		if !strings.HasSuffix(o.Key, "/") {
			remote++
		}
	}
	return len(localFiles(r.t, r.dir)), remote
}

func (r *deleteRig) want(local, remote int) {
	r.t.Helper()
	if l, b := r.count(); l != local || b != remote {
		r.t.Fatalf("%d files here and %d in the bucket, want %d and %d", l, b, local, remote)
	}
}

func isRefusal(err error) bool {
	var m *massDeleteError
	return errors.As(err, &m)
}

// eachSide runs a test deleting here, then in the bucket. left is what the
// side not deleted from holds.
func eachSide(t *testing.T, n int, f func(t *testing.T, r *deleteRig, local bool, left func() int)) {
	for _, local := range []bool{true, false} {
		name := "bucket"
		if local {
			name = "local"
		}
		t.Run(name, func(t *testing.T) {
			r := newDeleteRig(t, n)
			f(t, r, local, func() int {
				l, b := r.count()
				if local {
					return b
				}
				return l
			})
		})
	}
}

// Everything deleted over 1 s or 10 s, a pass every settleTime meanwhile:
// nothing goes from the other side.
func TestMassDeleteFastWipe(t *testing.T) {
	const files = 3000
	for _, over := range []time.Duration{time.Second, 10 * time.Second} {
		t.Run(over.String(), func(t *testing.T) {
			eachSide(t, files, func(t *testing.T, r *deleteRig, local bool, left func() int) {
				passes := int(over / settleTime)
				for i := range passes {
					r.remove(local, files*i/passes, files*(i+1)/passes)
					r.step(settleTime)
				}
				err := r.settle()
				if n := left(); n != files {
					t.Errorf("%d of %d files left", n, files)
				}
				if !isRefusal(err) {
					t.Errorf("not refused: %v", err)
				}
			})
		})
	}
}

// Deletions that never pause wait for deleteWait, and are then made.
func TestMassDeleteWaitIsBounded(t *testing.T) {
	r := newDeleteRig(t, 600)
	i := 0
	for went := time.Duration(0); went < deleteWait; went += 5 * time.Second {
		r.remove(true, i, i+20)
		i += 20
		r.step(5 * time.Second)
	}
	r.want(600-i, 600)
	r.remove(true, i, i+20)
	if err := r.step(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	r.want(600-i-20, 600-i-20)
}

// Refused deletions are looked at again as one, by every pass: they do not go
// in slices while nothing changes, nor as more are added. As files are put
// back they wait, still reported, and what is left is judged afresh.
func TestMassDeleteRefusedJudgedWhole(t *testing.T) {
	const files = 100
	r := newDeleteRig(t, files)
	r.remove(true, 0, 60)
	if err := r.step(settleTime); err != nil {
		t.Errorf("an error before the deletions were judged: %v", err)
	}
	if err := r.settle(); !isRefusal(err) {
		t.Fatalf("not refused: %v", err)
	}
	for i := range 5 {
		r.remove(true, 60+i, 61+i)
		if err := r.step(settleTime); !isRefusal(err) {
			t.Errorf("not reported while more are added: %v", err)
		}
		if err := r.step(time.Hour); !isRefusal(err) {
			t.Errorf("let go by time: %v", err)
		}
	}
	r.want(35, files)

	for i := range 58 {
		r.write(i)
	}
	if err := r.step(settleTime); !isRefusal(err) {
		t.Errorf("not reported while files are put back: %v", err)
	}
	r.want(93, files)
	if err := r.settle(); err != nil {
		t.Errorf("the 7 left are refused: %v", err)
	}
	r.want(93, 93)
}

// A bucket emptied, then refilled from an older snapshot without the newest
// files: those go too once the refill has ended, and nothing is reported.
func TestMassDeletePartialRefill(t *testing.T) {
	const files, refilled = 400, 340
	r := newDeleteRig(t, files)
	r.remove(false, 0, files)
	r.step(settleTime)
	if err := r.settle(); !isRefusal(err) {
		t.Fatalf("not refused: %v", err)
	}
	for i := range refilled {
		putRemote(t, r.client, "sync-test", "md/"+rigFile(i), fmt.Sprint(i))
		if i == refilled*3/4 {
			if err := r.step(settleTime); !isRefusal(err) {
				t.Errorf("not reported during the refill: %v", err)
			}
			if l, _ := r.count(); l != files {
				t.Errorf("%d files deleted during the refill", files-l)
			}
		}
	}
	r.step(settleTime)
	if err := r.settle(); err != nil {
		t.Errorf("after the refill: %v", err)
	}
	r.want(refilled, refilled)
}

// Ordinary deletions go: a few files and a small folder at once, a larger
// folder once it has gone.
func TestMassDeleteOrdinaryUse(t *testing.T) {
	r := newDeleteRig(t, 200) // 10 files to a folder
	os.RemoveAll(filepath.Join(r.dir, "d00"))
	for i := 0; i < 200; i += 20 {
		r.dirty[rigFile(i)] = rigFile(i)
	}
	r.dirty["d00/"] = "d00/"
	if err := r.step(settleTime); err != nil {
		t.Fatal(err)
	}
	r.want(190, 190)
	if _, ok := remoteContent(t, r.client, "sync-test", "md/d00/"); ok {
		t.Error("the folder itself was not deleted")
	}

	// A larger one goes after deleteQuiet.
	for i := range 200 {
		if i%20 >= 1 && i%20 <= 3 {
			r.remove(true, i, i+1)
		}
	}
	r.step(settleTime)
	r.want(160, 190)
	if err := r.settle(); err != nil {
		t.Fatal(err)
	}
	r.want(160, 160)
}

// Files renamed, all of them, and replaced by others, as a branch switch
// does, are not a mass deletion; nor is a few deleted after.
func TestMassDeleteRenames(t *testing.T) {
	const files = 100
	for _, moved := range []int{files, 60} {
		r := newDeleteRig(t, files)
		for i := range moved {
			r.write(files + i)
		}
		r.remove(true, 0, moved)
		if err := r.step(settleTime); err != nil {
			t.Fatal(err)
		}
		if err := r.settle(); err != nil {
			t.Fatalf("%d moved: %v", moved, err)
		}
		r.want(files, files)
		r.remove(true, files, files+20)
		r.step(settleTime)
		if err := r.settle(); err != nil {
			t.Fatalf("20 deleted after %d moved: %v", moved, err)
		}
		r.want(files-20, files-20)
	}
}

// Started again in the middle of a deletion, a sync holds what was waiting.
func TestMassDeleteRestart(t *testing.T) {
	const files = 300
	r := newDeleteRig(t, files)
	state := r.s.opt.statePath
	r.remove(true, 0, 100)
	r.step(settleTime)
	r.start(state)
	if err := r.s.pass(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	r.remove(true, 100, 250)
	r.step(settleTime)
	if err := r.settle(); !isRefusal(err) {
		t.Errorf("not refused: %v", err)
	}
	r.want(50, files)
	// And again once refused.
	r.start(state)
	if err := r.s.pass(context.Background(), nil); !isRefusal(err) {
		t.Errorf("not refused by the first pass: %v", err)
	}
	r.want(50, files)
}

// flush asks for the local changes to be sent, as watch does.
func (r *deleteRig) flush(ctx context.Context) error {
	return r.s.flushLocal(ctx, nil, make(chan dirwatch.Event), map[string]string{})
}

// A flush makes the deletions that wait, or says that they were not made:
// refused, or out of time.
func TestMassDeleteFlush(t *testing.T) {
	r := newDeleteRig(t, 100)
	r.remove(true, 0, 30)
	short, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := r.flush(short); err == nil {
		t.Error("success with deletions waiting")
	}
	r.want(70, 100)
	if err := r.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.want(70, 70)

	writeFile(t, filepath.Join(r.dir, "new.txt"), "n")
	r.remove(true, 30, 80)
	for range 2 {
		if err := r.flush(context.Background()); !isRefusal(err) {
			t.Errorf("not refused: %v", err)
		}
	}
	r.want(21, 71)
}

// An upload that finds the file changed in the bucket is settled by the
// flush, not left for later.
func TestFlushSettlesChangedInBucket(t *testing.T) {
	r := newDeleteRig(t, 3)
	putRemote(t, r.client, "sync-test", "md/"+rigFile(0), "changed there")
	writeFile(t, filepath.Join(r.dir, rigFile(0)), "changed here")
	if err := r.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.want(4, 4) // both versions, on both sides
}

// The same through a project really watching: a wipe on either side while
// passes run loses nothing, and the flush says so.
func TestMassDeleteWatching(t *testing.T) {
	const files = 300
	eachSide(t, files, func(t *testing.T, r *deleteRig, local bool, left func() int) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m := NewProjectManager(ctx, t.TempDir(), fixedClient(r.client), (&logBuf{}).logger())
		ev := &fakeEvents{}
		m.follow = ev.follow
		defer m.StopAll()
		if _, err := m.Start("name = \"p\"\n[[sync]]\nname = \"a\"\nlocal = \""+filepath.ToSlash(r.dir)+"\"\nremote = \"sync-test:md/\"\n", ""); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "watching", func() bool { return jobState(m, "p", "a").State == "watching" })
		for i := 0; i < files; i += 25 {
			r.remove(local, i, i+25)
			ev.filesChanged()
			time.Sleep(100 * time.Millisecond)
		}
		if err := m.Flush(ctx); err == nil {
			t.Error("the flush reported success")
		}
		waitUntil(t, "the refusal", func() bool {
			return strings.Contains(jobState(m, "p", "a").Error, fmt.Sprintf("refusing to delete %d of the %d", files, files))
		})
		if n := left(); n != files {
			t.Errorf("%d of %d files left", n, files)
		}
	})
}

// A job that failed has changes it could not send: a flush says so.
func TestFlushFailedJob(t *testing.T) {
	client, _ := newFilesServer(t)
	p := parseProject(t, "name = \"p\"\n[[sync]]\nname = \"a\"\nlocal = \""+filepath.ToSlash(t.TempDir())+"\"\nremote = \"no-such-bucket:x/\"\n")
	r := startProject(context.Background(), fixedClient(client), p, false, (&logBuf{}).logger(), (&fakeEvents{}).follow)
	defer r.stop()
	waitUntil(t, "failed", func() bool { return r.status().Jobs[0].State == "failed" })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := r.flush(ctx); err == nil {
		t.Error("success from a job that never synced")
	}
}
