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
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/util/dirwatch"
)

// deleteRig is a watching sync whose passes a test drives itself.
type deleteRig struct {
	t      *testing.T
	s      *syncer
	client *apiclient.ApiClient
	opt    syncOptions
	dir    string
	dirty  map[string]string
}

func rigFile(i int) string { return fmt.Sprintf("d%02d/f%04d.txt", i%20, i) }

// newDeleteRig syncs n files, of which every one is on both sides, and has
// a sync of the mode running.
func newDeleteRig(t *testing.T, n int, mode syncMode) *deleteRig {
	t.Helper()
	client, _ := newFilesServer(t)
	r := &deleteRig{t: t, client: client, dir: filepath.Join(mustReal(t, t.TempDir()), "root"), dirty: map[string]string{}}
	r.opt = syncOptions{mode: modeUp, dir: r.dir, bucket: "sync-test", prefix: "md/", del: true, watching: true, statePath: filepath.Join(t.TempDir(), "state"), log: (&logBuf{}).logger()}
	os.MkdirAll(r.dir, 0o755)
	for i := range n {
		writeFile(t, filepath.Join(r.dir, rigFile(i)), fmt.Sprint(i))
	}
	if err := r.start(); err != nil {
		t.Fatal(err)
	}
	r.opt.mode = mode
	if err := r.start(); err != nil {
		t.Fatal(err)
	}
	r.want(n, n)
	return r
}

// start starts the sync again and makes its first pass.
func (r *deleteRig) start() error {
	r.t.Helper()
	ctx := context.Background()
	r.s = newSyncer(r.client, r.opt)
	if err := r.s.prepare(ctx); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.loadRemote(ctx, true); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.scanLocal(); err != nil {
		r.t.Fatal(err)
	}
	return r.s.pass(ctx, nil)
}

// look brings both sides up to date, as watch does before a pass.
func (r *deleteRig) look() []string {
	r.t.Helper()
	ids, _, err := r.s.gather(context.Background(), r.dirty, false, r.opt.mode != modeUp)
	if err != nil {
		r.t.Fatal(err)
	}
	r.dirty = map[string]string{}
	return ids
}

// step makes a pass, as watch does.
func (r *deleteRig) step() error {
	r.t.Helper()
	return r.s.pass(context.Background(), r.look())
}

// put writes files from to to on one side.
func (r *deleteRig) put(local bool, from, to int) {
	r.t.Helper()
	for i := from; i < to; i++ {
		rel := rigFile(i)
		if local {
			writeFile(r.t, filepath.Join(r.dir, rel), fmt.Sprint(i))
			r.dirty[rel] = rel
		} else {
			putRemote(r.t, r.client, "sync-test", "md/"+rel, fmt.Sprint(i))
		}
	}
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

// eachSide runs a test for each mode and the side its deletions come from.
func eachSide(t *testing.T, n int, f func(t *testing.T, r *deleteRig, local bool)) {
	for _, c := range []struct {
		name  string
		mode  syncMode
		local bool
	}{{"two-way local", modeTwoWay, true}, {"two-way bucket", modeTwoWay, false}, {"up", modeUp, true}, {"down", modeDown, false}} {
		t.Run(c.name, func(t *testing.T) { f(t, newDeleteRig(t, n, c.mode), c.local) })
	}
}

// While watching, deletions pass across as they are made, to the last file.
func TestWatchDeletesEverything(t *testing.T) {
	const files, passes = 3000, 10
	eachSide(t, files, func(t *testing.T, r *deleteRig, local bool) {
		for i := range passes {
			r.remove(local, files*i/passes, files*(i+1)/passes)
			if err := r.step(); err != nil {
				t.Fatal(err)
			}
		}
		r.want(0, 0)
	})
}

// A sync that starts with one side empty deletes nothing on the other. One
// watching holds those deletions, whatever else goes on, until the files are
// back, and then passes deletions on.
func TestEmptySideAtStart(t *testing.T) {
	const files = 30
	eachSide(t, files, func(t *testing.T, r *deleteRig, local bool) {
		r.remove(local, 0, files)
		r.dirty = map[string]string{}
		want := func(n int) {
			t.Helper()
			if local {
				r.want(n, files)
			} else {
				r.want(files, n)
			}
		}
		refused := func(what string, err error, n int) {
			t.Helper()
			why := "is empty: refusing to delete %d files in "
			if r.opt.mode == modeTwoWay && strings.HasPrefix(what, "some") {
				why = "has files again: %d files in " // to be copied back, not deleted
			}
			if !isRefusal(err) || !strings.Contains(err.Error(), fmt.Sprintf(why, n)) {
				t.Errorf("%s: not refused: %v", what, err)
			}
		}
		once := r.opt
		once.watching = false
		refused("once", runEngine(context.Background(), r.client, once, nil), files)
		want(0)

		refused("first pass", r.start(), files)
		for range 2 {
			refused("nothing new", r.step(), files)
		}
		refused("every file looked at", r.s.pass(context.Background(), nil), files)
		want(0)
		// Files put back, and deleted again while others are held.
		r.put(local, 0, 10)
		refused("some put back", r.step(), files-10)
		want(10)
		r.remove(local, 0, 5)
		refused("some deleted again", r.step(), files-10)
		if local {
			r.want(5, files-5)
		} else {
			r.want(files-5, 5)
		}
		r.put(local, 0, 5)
		r.put(local, 10, files)
		if err := r.step(); err != nil {
			t.Errorf("still refused with the files back: %v", err)
		}
		r.want(files, files)
		r.remove(local, 0, files)
		if err := r.step(); err != nil {
			t.Error(err)
		}
		r.want(0, 0)
	})
}

// Asked to, a sync starting with one side empty empties the other.
func TestEmptySideAtStartAllowed(t *testing.T) {
	eachSide(t, 30, func(t *testing.T, r *deleteRig, local bool) {
		r.remove(local, 0, 30)
		r.opt.allowMassDelete = true
		if err := r.start(); err != nil {
			t.Fatal(err)
		}
		r.want(0, 0)
	})
}

// The directory unmounted as a pass looks at it: no file is deleted, also
// when it is back by the time the deletions would be made.
func TestRootGoneDuringPass(t *testing.T) {
	const files = 30
	r := newDeleteRig(t, files, modeTwoWay)
	aside := r.dir + "-aside"
	for i := range files {
		r.dirty[rigFile(i)] = rigFile(i)
	}
	os.Rename(r.dir, aside)
	os.Mkdir(r.dir, 0o755)
	ids := r.look()
	if err := r.s.pass(context.Background(), ids); !errors.Is(err, errRootChanged) {
		t.Errorf("a replaced directory was not noticed: %v", err)
	}
	os.Remove(r.dir)
	if err := r.s.pass(context.Background(), ids); !errors.Is(err, errRootChanged) {
		t.Errorf("a missing directory was not noticed: %v", err)
	}
	os.Rename(aside, r.dir)
	if err := r.s.pass(context.Background(), ids); err != nil {
		t.Error(err)
	}
	r.want(files, files)
}

// The directory unmounted, removed or replaced while watching, with
// something else in its place or nothing: nothing is deleted from the
// bucket, and the sync goes on once it is back. Emptied on purpose, it
// empties the bucket.
func TestRootChangesWhileWatching(t *testing.T) {
	const files = 30
	for _, mode := range []syncMode{modeTwoWay, modeUp} {
		for _, place := range []string{"nothing", "empty", "others"} {
			t.Run(fmt.Sprint(mode, " ", place), func(t *testing.T) {
				r := newDeleteRig(t, files, mode)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				m := NewProjectManager(ctx, t.TempDir(), fixedClient(r.client), (&logBuf{}).logger())
				m.follow = (&fakeEvents{}).follow
				defer m.StopAll()
				name := map[syncMode]string{modeTwoWay: "two-way", modeUp: "upload"}[mode]
				if _, err := m.Start("name = \"p\"\n[[sync]]\nname = \"a\"\nmode = \""+name+"\"\nlocal = \""+filepath.ToSlash(r.dir)+"\"\nremote = \"sync-test:md/\"\n", ""); err != nil {
					t.Fatal(err)
				}
				waitUntil(t, "watching", func() bool { return jobState(m, "p", "a").State == "watching" })

				// What the new place holds is watched and sent.
				aside, others := r.dir+"-aside", 0
				os.Rename(r.dir, aside)
				if place != "nothing" {
					os.Mkdir(r.dir, 0o755)
				}
				if place == "others" {
					writeFile(t, filepath.Join(r.dir, "other.txt"), "o")
					others = 1
				}
				waitUntil(t, "the refusal", func() bool {
					why := "refusing to delete %d files"
					if mode == modeTwoWay && place == "others" {
						why = "has files again: %d files in " // to be copied back
					}
					return strings.Contains(jobState(m, "p", "a").Error, fmt.Sprintf(why, files))
				})
				if err := m.Flush(ctx); err == nil {
					t.Error("the flush reported success with deletions held")
				}
				r.want(others, files+others)

				// Back again.
				os.RemoveAll(r.dir)
				os.Rename(aside, r.dir)
				os.Remove(filepath.Join(r.dir, rigFile(0)))
				writeFile(t, filepath.Join(r.dir, "back.txt"), "b")
				waitUntil(t, "back.txt sent", func() bool { _, ok := remoteContent(t, r.client, "sync-test", "md/back.txt"); return ok })
			})
		}
	}
	t.Run("emptied", func(t *testing.T) {
		r := newDeleteRig(t, files, modeTwoWay)
		r.s = nil
		startWatch(t, r.client, r.dir, "sync-test:md", syncRequest{twoWay: true, del: true, statePath: r.opt.statePath})
		writeFile(t, filepath.Join(r.dir, "ready.txt"), "r")
		waitUntil(t, "watching", func() bool { _, ok := remoteContent(t, r.client, "sync-test", "md/ready.txt"); return ok })
		entries, _ := os.ReadDir(r.dir)
		for _, e := range entries {
			os.RemoveAll(filepath.Join(r.dir, e.Name()))
		}
		waitUntil(t, "the bucket emptied", func() bool { _, n := r.count(); return n == 0 })
	})
}

// flush asks for the local changes to be sent, as watch does.
func (r *deleteRig) flush() error {
	return r.s.flushLocal(context.Background(), nil, make(chan dirwatch.Event), map[string]string{})
}

// A flush passes every deletion on, or says that some are held.
func TestFlushDeletes(t *testing.T) {
	r := newDeleteRig(t, 30, modeTwoWay)
	r.remove(true, 0, 30)
	if err := r.start(); !isRefusal(err) {
		t.Fatalf("not refused: %v", err)
	}
	if err := r.flush(); !isRefusal(err) {
		t.Errorf("not refused: %v", err)
	}
	r.put(true, 0, 30)
	if err := r.flush(); err != nil {
		t.Error(err)
	}
	r.remove(true, 0, 30)
	if err := r.flush(); err != nil {
		t.Error(err)
	}
	r.want(0, 0)
}

// An upload that finds the file changed in the bucket is settled by the
// flush, not left for later.
func TestFlushSettlesChangedInBucket(t *testing.T) {
	r := newDeleteRig(t, 3, modeTwoWay)
	putRemote(t, r.client, "sync-test", "md/"+rigFile(0), "changed there")
	writeFile(t, filepath.Join(r.dir, rigFile(0)), "changed here")
	if err := r.flush(); err != nil {
		t.Fatal(err)
	}
	r.want(4, 4) // both versions, on both sides
}

// A bucket that cannot be read is an error, never an empty one: withdrawn,
// deleted or with storage off.
func TestBucketGoneIsNoDeletion(t *testing.T) {
	for _, c := range []struct {
		name string
		gone func(t *testing.T, r *deleteRig)
	}{
		{"deleted", func(t *testing.T, r *deleteRig) {
			if err := filestore.Get().DeleteBucket(admin, "tester--sync-test", true); err != nil {
				t.Fatal(err)
			}
		}},
		{"storage off", func(t *testing.T, r *deleteRig) { filestore.SetInstance(nil) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDeleteRig(t, 30, modeTwoWay)
			c.gone(t, r)
			ctx := context.Background()
			if _, _, err := r.s.gather(ctx, map[string]string{}, false, true); err == nil {
				t.Error("no error following the bucket")
			}
			r.s.cursor = ""
			if _, _, err := r.s.gather(ctx, map[string]string{}, false, true); err == nil {
				t.Error("no error reading the bucket in full")
			}
			if err := r.s.loadRemote(ctx, false); err == nil {
				t.Error("no error listing the bucket")
			}
			if n := len(localFiles(t, r.dir)); n != 30 {
				t.Errorf("%d of 30 files left", n)
			}
		})
	}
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
