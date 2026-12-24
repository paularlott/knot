package command_files

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
)

// both checks that both sides have a file with one content and, beside it,
// exactly one copy, with the other.
func (r *deleteRig) both(rel, named, beside string) {
	r.t.Helper()
	ext := filepath.Ext(rel)
	stem := strings.TrimSuffix(rel, ext) + ".conflict-"
	copies := func(names []string) (out []string) {
		for _, n := range names {
			if n = strings.TrimPrefix(n, "md/"); strings.HasPrefix(n, stem) && strings.HasSuffix(n, ext) {
				out = append(out, n)
			}
		}
		return out
	}
	here, there := copies(localFiles(r.t, r.dir)), copies(bucketKeys(r.t, r.client, "sync-test"))
	if len(here) != 1 || len(there) != 1 || here[0] != there[0] {
		r.t.Fatalf("copies of %s: %v here, %v there", rel, here, there)
	}
	for name, want := range map[string]string{rel: named, here[0]: beside} {
		if c := readLocal(r.t, filepath.Join(r.dir, name)); c != want {
			r.t.Errorf("%s here is %q, want %q", name, c, want)
		}
		if c, _ := remoteContent(r.t, r.client, "sync-test", "md/"+name); c != want {
			r.t.Errorf("%s there is %q, want %q", name, c, want)
		}
	}
}

// eachHeld runs a test for each side held: put puts a file on the other,
// settle makes the pass that settles what is quiet.
func eachHeld(t *testing.T, files int, f func(t *testing.T, r *deleteRig, put func(i int, content string), settle func() error)) {
	t.Run("here", func(t *testing.T) {
		r := newHeldRig(t, files)
		f(t, r, func(i int, content string) { putRemote(t, r.client, "sync-test", "md/"+rigFile(i), content) }, func() error {
			if err := r.step(); !isRefusal(err) {
				return err
			}
			r.quiet()
			return r.step()
		})
	})
	t.Run("there", func(t *testing.T) {
		r := newHeldThereRig(t, files)
		f(t, r, func(i int, content string) { r.write(rigFile(i), content) }, func() error {
			if err := r.rescan(); !isRefusal(err) {
				return err
			}
			return r.quietHere()
		})
	})
}

// A file held that comes back with other content is kept both ways, once: not
// again by later passes or starts, or when what was put back changes, which is
// then a change as any.
func TestHeldKeptBothWays(t *testing.T) {
	const files = 30
	eachHeld(t, files, func(t *testing.T, r *deleteRig, put func(int, string), settle func() error) {
		var out logBuf
		r.s.log = out.logger()
		put(0, "older")
		put(1, "older")
		put(2, "2") // the same
		r.ok(settle())
		check := func(named string) {
			t.Helper()
			r.both(rigFile(0), named, "0")
			r.both(rigFile(1), "older", "1")
			r.want(files+2, files+2)
		}
		check("older")
		if !logged(out.String(), "kept the files held back beside", `"files":2`) {
			t.Errorf("not logged:\n%s", out.String())
		}
		for range 2 {
			r.ok(r.start())
			r.ok(r.rescan())
		}
		check("older")
		for id, b := range r.s.base {
			if b.Held || b.HeldThere || b.Refilled {
				t.Errorf("%s is still held", id)
			}
		}
		put(0, "older still")
		r.ok(r.step())
		check("older still")
		r.write(rigFile(0), "edited")
		r.ok(r.step())
		check("edited")
	})
}

// What was held is in the bucket's or the directory's copy before the other
// version replaces it: with the uploads failing, or a pass cut short before
// the state is saved, neither is lost, and one copy is made in the end.
func TestHeldKeptBothWaysCutShort(t *testing.T) {
	const files = 5
	eachHeld(t, files, func(t *testing.T, r *deleteRig, put func(int, string), settle func() error) {
		put(0, "older")
		for i := 1; i < files; i++ {
			put(i, string(rune('0'+i)))
		}
		state, err := os.ReadFile(r.opt.statePath)
		if err != nil {
			t.Fatal(err)
		}
		failPuts.Store(true)
		defer failPuts.Store(false)
		settle()
		for range 2 {
			// Killed: the state is as it was before that pass.
			os.WriteFile(r.opt.statePath, state, 0o600)
			r.start()
			if err := r.quietHere(); err == nil || isRefusal(err) {
				t.Fatalf("no upload failed: %v", err)
			}
			all := map[string]bool{}
			for _, f := range localFiles(t, r.dir) {
				all[readLocal(t, filepath.Join(r.dir, f))] = true
			}
			for _, k := range bucketKeys(t, r.client, "sync-test") {
				c, _ := remoteContent(t, r.client, "sync-test", k)
				all[c] = true
			}
			if !all["older"] || !all["0"] {
				t.Fatalf("a version is lost: %v", all)
			}
		}
		failPuts.Store(false)
		r.start()
		r.ok(r.quietHere())
		r.ok(r.rescan())
		r.both(rigFile(0), "older", "0")
		r.want(files+1, files+1)
	})
}

// The same content put back with another time or mode is not another version,
// nor is a file seen half written that ends as it was.
func TestHeldBackAsItWas(t *testing.T) {
	const files = 5
	r := newHeldThereRig(t, files)
	r.write(rigFile(0), "")
	r.held(r.step(), again, files)
	r.write(rigFile(0), "0")
	r.write(rigFile(1), "1")
	os.Chmod(filepath.Join(r.dir, rigFile(1)), 0o600)
	os.Chtimes(filepath.Join(r.dir, rigFile(1)), time.Unix(1, 0), time.Unix(1, 0))
	r.held(r.step(), again, files-2)
	r.ok(r.quietHere())
	r.want(files, files)

	r = newHeldRig(t, files)
	for i := range files {
		putRemote(t, r.client, "sync-test", "md/"+rigFile(i), string(rune('0'+i)))
	}
	if _, err := r.client.CopyFileObject(context.Background(), apiclient.FileCopyRequest{SourceBucket: "sync-test", SourceKey: "md/" + rigFile(0), DestBucket: "sync-test", DestKey: "md/" + rigFile(0), Meta: map[string]string{apiclient.FileModeMeta: apiclient.FormatFileMode(0o600)}}); err != nil {
		t.Fatal(err)
	}
	r.ok(r.step())
	r.want(files, files)
}

// Files never held, and all of them with --allow-mass-delete, are brought
// across as ever, with no copies.
func TestNotHeldNotKept(t *testing.T) {
	eachHeld(t, 5, func(t *testing.T, r *deleteRig, put func(int, string), _ func() error) {
		put(0, "older")
		r.opt.allowMassDelete = true
		r.ok(r.start())
		r.want(1, 1)
		if c := readLocal(t, filepath.Join(r.dir, rigFile(0))); c != "older" {
			t.Errorf("here is %q", c)
		}
	})
	r := newDeleteRig(t, 5, modeTwoWay)
	putRemote(t, r.client, "sync-test", "md/"+rigFile(0), "changed there")
	r.write(rigFile(1), "changed here")
	r.ok(r.step())
	r.want(5, 5)
}

// Starting with files held and the other side refilled does not wait for it
// to go quiet: a watching job goes on, and waits as it watches; a single pass
// with nothing left to hold has nothing to wait for.
func TestHeldStartDoesNotWait(t *testing.T) {
	const files = 10
	setQuiet(t, time.Hour)
	r := newHeldRig(t, files)
	putRemote(t, r.client, "sync-test", "md/"+rigFile(0), "0")
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	opt := r.opt
	opt.onPass = func(_ passCounts, err error) {
		select {
		case first <- err:
		default:
		}
	}
	done := make(chan error, 1)
	go func() { done <- runEngine(ctx, r.client, opt, (&fakeEvents{}).follow) }()
	select {
	case err := <-first:
		r.held(err, again, files-1)
	case <-time.After(10 * time.Second):
		t.Error("a watching sync's first pass waited")
	}
	cancel()
	<-done
	r.want(files, 1)

	r.put(false, 1, files)
	r.opt.watching = false
	ended := make(chan error, 1)
	go func() { ended <- runEngine(context.Background(), r.client, r.opt, nil) }()
	select {
	case err := <-ended:
		r.ok(err)
	case <-time.After(10 * time.Second):
		t.Fatal("a single pass waited with every file back")
	}
	r.want(files, files)
}

// A job whose folder was made from a snapshot syncs it as it is from then on:
// emptied, it is not made again over the files here, and one restored, which
// has no manifest, is not waited for.
func TestHeldJobWithSnapshot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("APPDATA", home)
	client, _ := newFilesServer(t)
	putRemote(t, client, "sync-test", "tmpl/a", "a")
	dir := mustReal(t, t.TempDir())
	r := &deleteRig{t: t, client: client, dir: dir}
	start := func() *ProjectManager {
		t.Helper()
		m := NewProjectManager(context.Background(), t.TempDir(), fixedClient(client), (&logBuf{}).logger())
		m.follow = (&fakeEvents{}).follow
		if _, err := m.Start("name = \"p\"\n[[sync]]\nname = \"a\"\nlocal = \""+filepath.ToSlash(dir)+"\"\nremote = \"sync-test:md/\"\nsnapshot = \"sync-test:tmpl/\"\n", ""); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "watching", func() bool { return jobState(m, "p", "a").State == "watching" })
		return m
	}
	m := start()
	for i := range 10 {
		writeFile(t, filepath.Join(dir, rigFile(i)), "work")
	}
	waitUntil(t, "the work sent", func() bool { _, n := r.count(); return n == 12 }) // with the template's, and the manifest
	m.StopAll()

	client.DeleteFileObject(context.Background(), "sync-test", "md/"+snapshotManifest)
	began := time.Now()
	start().StopAll()
	if d := time.Since(began); d > 10*time.Second {
		t.Errorf("a folder without a manifest was waited for: %s", d)
	}

	for _, k := range bucketKeys(t, client, "sync-test") {
		if strings.HasPrefix(k, "md/") {
			client.DeleteFileObject(context.Background(), "sync-test", k)
		}
	}
	m = start()
	if s := jobState(m, "p", "a"); !strings.Contains(s.Error, "is empty: refusing to delete 11 files") {
		t.Errorf("status %+v", s)
	}
	m.StopAll()
	r.want(11, 0)

	// A new disk has the folder made for it as ever.
	os.RemoveAll(home)
	for _, f := range localFiles(t, dir) {
		os.Remove(filepath.Join(dir, f))
	}
	start().StopAll()
	if got := readLocal(t, filepath.Join(dir, "a")); got != "a" {
		t.Errorf("a = %q", got)
	}
}
