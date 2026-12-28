package command_files

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
)

// releasedHeld is a state file as the first build to hold files wrote it.
const releasedHeld = "4b4e535301076200702f002f6409399869370000000105612e7478740fabababababababababababababababababababababababababababababababab06068280d0e2c6bfce972fa40307120130f9ca"

const emptyDir = "root is empty: refusing to delete"

// newHeldThereRig is a two-way sync started with files in the bucket and an
// empty directory.
func newHeldThereRig(t *testing.T, files int) *deleteRig {
	t.Helper()
	r := newDeleteRig(t, files, modeTwoWay)
	r.empty(files)
	r.held(r.start(), emptyDir, files)
	r.want(0, files)
	return r
}

// empty deletes the first files here, the sync being stopped.
func (r *deleteRig) empty(files int) {
	r.remove(true, 0, files)
	r.dirty = map[string]string{}
}

// quietHere has the directory last changed long enough ago, and looks at all
// of it, as watch does then.
func (r *deleteRig) quietHere() error {
	r.t.Helper()
	r.s.there.changedAt = r.s.there.changedAt.Add(-refillQuiet)
	return r.rescan()
}

func (r *deleteRig) rescan() error {
	r.t.Helper()
	if _, _, err := r.s.gather(context.Background(), map[string]string{}, true, true); err != nil {
		r.t.Fatal(err)
	}
	r.dirty = map[string]string{}
	return r.s.pass(context.Background(), nil)
}

// write puts a file here as an edit does, for the next pass to see.
func (r *deleteRig) write(rel, content string) {
	writeFile(r.t, filepath.Join(r.dir, rel), content)
	r.dirty[rel] = rel
}

// Files in the bucket held back are neither deleted nor downloaded, however
// often the sync starts, and downloaded once the directory has files again.
func TestHeldThereSurviveRestart(t *testing.T) {
	const files = 30
	r := newHeldThereRig(t, files)
	for range 2 {
		r.held(r.start(), emptyDir, files)
		r.held(r.quietHere(), emptyDir, files)
		r.want(0, files)
	}
	r.put(true, 0, 10)
	r.held(r.start(), again, 20)
	r.want(10, files)
	r.held(r.start(), again, 20) // all here is known already
	r.put(true, 10, 15)
	r.held(r.start(), again, 15)
	r.want(15, files)
	r.ok(r.quietHere())
	r.want(files, files)
	r.ok(r.start())
	r.want(files, files)

	// All back at once, the disk mounted again: nothing is held.
	r = newHeldThereRig(t, files)
	r.put(true, 0, files)
	r.ok(r.start())
	r.want(files, files)
	if len(r.s.there.holding) != 0 {
		t.Errorf("holding %v", r.s.there.holding)
	}
}

// Released, the files are downloaded with their folders, once, and are files
// as any other: deleted on either side, they are deleted on the other.
func TestHeldThereDownloaded(t *testing.T) {
	const files = 30
	r := newHeldThereRig(t, files)
	for _, d := range []string{"d05", "d06"} { // folders with files, and nothing
		os.RemoveAll(filepath.Join(r.dir, d))
	}
	r.put(true, 0, 1)
	r.held(r.step(), again, files-1)
	var out logBuf
	r.s.log = out.logger()
	r.ok(r.quietHere())
	r.want(files, files)
	if !logged(out.String(), "downloaded the files held back", fmt.Sprintf(`"files":%d`, files-1)) {
		t.Errorf("not logged:\n%s", out.String())
	}
	r.ok(r.rescan())
	for id, b := range r.s.base {
		if b.HeldThere || b.Refilled {
			t.Errorf("%s is still held", id)
		}
	}
	if len(r.s.there.holding) != 0 {
		t.Errorf("still looking at %v", r.s.there.holding)
	}
	r.remove(true, 5, 15)
	r.ok(r.step())
	r.want(20, 20)
	r.remove(false, 15, 25)
	r.ok(r.step())
	r.want(10, 10)
	r.remove(true, 0, 3)
	r.ok(r.start())
	r.want(7, 7)
}

// Nothing is downloaded while the directory goes on changing, a file in it
// growing included, nor by a flush, nor once it is empty again.
func TestHeldThereWaitForQuiet(t *testing.T) {
	const files = 30
	r := newHeldThereRig(t, files)
	for i := range 5 {
		r.put(true, i, i+1)
		r.dirty = map[string]string{} // found by looking at every file
		r.held(r.quietHere(), again, files-i-1)
	}
	for i := range 3 {
		writeFile(t, filepath.Join(r.dir, "big"), strings.Repeat("x", 10+i))
		r.held(r.quietHere(), again, files-5)
	}
	r.want(6, files+1)
	// What the watcher tells of counts as well.
	r.s.there.changedAt = r.s.there.changedAt.Add(-refillQuiet)
	r.write("big", "changed")
	r.step()
	r.held(r.rescan(), again, files-5)

	r.held(r.flush(), again, files-5)
	r.want(6, files+1)

	r.remove(true, 0, 5) // files that came back, deleted: passed on
	os.Remove(filepath.Join(r.dir, "big"))
	r.held(r.quietHere(), emptyDir, files-5)
	r.want(0, files-5)
	r.held(r.quietHere(), emptyDir, files-5)
	r.held(r.start(), emptyDir, files-5)
	r.want(0, files-5)
}

// A file held back that comes back here, or is changed or deleted in the
// bucket, is synced as any other, once the directory has files again.
func TestHeldThereChange(t *testing.T) {
	const files = 30
	r := newHeldThereRig(t, files)
	putRemote(t, r.client, "sync-test", "md/"+rigFile(0), "changed there")
	putRemote(t, r.client, "sync-test", "md/new.txt", "new there")
	r.remove(false, 1, 3)
	r.held(r.step(), emptyDir, files-3)
	r.want(0, files-1)
	for range 2 {
		r.held(r.quietHere(), emptyDir, files-3)
		r.held(r.start(), emptyDir, files-3)
	}
	r.want(0, files-1)

	r.write(rigFile(3), "older")
	r.write(rigFile(4), "older")
	putRemote(t, r.client, "sync-test", "md/"+rigFile(4), "newer there")
	r.held(r.step(), again, files-4) // the one put back can be half written
	if c, _ := remoteContent(t, r.client, "sync-test", "md/"+rigFile(3)); c != "3" {
		t.Errorf("a file held was replaced before it was quiet, by %q", c)
	}
	r.want(3, files) // both versions of the one changed on both sides
	r.ok(r.quietHere())
	r.both(rigFile(3), "older", "3")
	r.want(files+1, files+1)
	for _, i := range []int{1, 2} {
		if _, err := os.Stat(filepath.Join(r.dir, rigFile(i))); err == nil {
			t.Errorf("%s came back", rigFile(i))
		}
	}
}

// A copy put here after the file was downloaded is an edit, and one put here
// as it is downloaded is not replaced.
func TestHeldThereTooEarly(t *testing.T) {
	r := newHeldThereRig(t, 5)
	r.put(true, 0, 1)
	r.held(r.step(), again, 4)
	r.ok(r.quietHere())
	r.write(rigFile(1), "their copy")
	r.ok(r.step())
	if c, _ := remoteContent(t, r.client, "sync-test", "md/"+rigFile(1)); c != "their copy" {
		t.Errorf("the bucket has %q", c)
	}
	for _, rel := range []string{"late.txt", "late-link"} {
		meta := map[string]string{}
		if rel == "late-link" {
			if !linksSupported {
				continue
			}
			meta[apiclient.FileModeMeta] = apiclient.FormatFileMode(linkMode)
		}
		putRemote(t, r.client, "sync-test", "md/"+rel, "target")
		if len(meta) > 0 {
			if _, err := r.client.CopyFileObject(context.Background(), apiclient.FileCopyRequest{SourceBucket: "sync-test", SourceKey: "md/" + rel, DestBucket: "sync-test", DestKey: "md/" + rel, Meta: meta}); err != nil {
				t.Fatal(err)
			}
		}
		local := filepath.Join(r.dir, rel)
		_, err := fetchFile(context.Background(), r.client, "sync-test", "md/"+rel, local, func(*apiclient.FileObjectInfo) bool {
			writeFile(t, local, "their copy")
			return r.s.unchangedSince(rel, nil)
		})
		if !errors.Is(err, errChangedHere) || readLocal(t, local) != "their copy" {
			t.Errorf("%s: %v, %q here", rel, err, readLocal(t, local))
		}
	}
	expectKeys(t, localFiles(t, r.dir), rigFile(0), rigFile(1), rigFile(2), rigFile(3), rigFile(4), "late-link", "late.txt")
}

// Another directory put in the place of the synced one: empty, its files stay
// held; with files already, the rest are downloaded once it is quiet.
func TestHeldThereReplaced(t *testing.T) {
	const files = 30
	r := newDeleteRig(t, files, modeTwoWay)
	r.empty(files)
	r.opt.replaced = true
	r.held(r.start(), emptyDir, files)
	r.held(r.quietHere(), emptyDir, files)
	r.want(0, files)
	r.write("other.txt", "o")
	r.put(true, 0, 10)
	r.held(r.start(), again, 20)

	r = newDeleteRig(t, files, modeTwoWay)
	r.empty(20)
	r.opt.replaced = true
	r.held(r.start(), again, 20)
	r.want(10, files)
	r.opt.replaced = false
	r.held(r.start(), again, 20)
	r.ok(r.quietHere())
	r.want(files, files)

	r.empty(1) // even one file, the directory being another
	r.opt.replaced = true
	r.held(r.start(), again, 1)
}

// Files never held are deleted as ever, also while others are; the last file
// held stays; asked to, all held are deleted; without --delete, or without
// the state, all are downloaded.
func TestHeldThereOnly(t *testing.T) {
	const files = 30
	r := newDeleteRig(t, files, modeTwoWay)
	r.empty(files - 1)
	r.ok(r.start())
	r.want(1, 1)
	r.remove(true, files-1, files)
	r.dirty = map[string]string{}
	r.ok(r.start()) // the one file of a folder may go
	r.want(0, 0)

	r = newHeldThereRig(t, files)
	r.put(true, 0, 10)
	r.step()
	r.remove(true, 0, 5)
	r.held(r.step(), again, 20)
	r.want(5, 25)

	r = newHeldThereRig(t, 5)
	r.remove(false, 0, 4)
	r.held(r.start(), emptyDir, 1)
	r.want(0, 1)

	for _, back := range []int{0, 10} {
		r = newHeldThereRig(t, files)
		r.put(true, 0, back)
		r.opt.allowMassDelete = true
		r.ok(r.start())
		r.want(back, back)
	}
	for _, how := range []func(r *deleteRig){
		func(r *deleteRig) { r.opt.del = false },
		func(r *deleteRig) { os.Remove(r.opt.statePath) },
	} {
		r = newHeldThereRig(t, files)
		how(r)
		r.ok(r.start())
		r.want(files, files)
	}
}

// What the sync leaves out does not fill the directory.
func TestHeldThereExcluded(t *testing.T) {
	const files = 30
	r := newHeldThereRig(t, files)
	r.opt.excludes = func(rel string, _ bool) bool { return strings.HasSuffix(rel, ".log") }
	writeFile(t, filepath.Join(r.dir, "a.log"), "l")
	os.Mkdir(filepath.Join(r.dir, "folder"), 0o755)
	r.held(r.start(), emptyDir, files)
	r.held(r.quietHere(), emptyDir, files)
	r.want(1, files)

	client, _, _, _ := newSnapshotted(t)
	dir := filepath.Join(mustReal(t, t.TempDir()), "root")
	r = &deleteRig{t: t, client: client, dir: dir, dirty: map[string]string{}}
	r.opt = syncOptions{mode: modeTwoWay, dir: dir, bucket: "sync-test", del: true, watching: true, statePath: filepath.Join(t.TempDir(), "s"), log: (&logBuf{}).logger()}
	r.ok(r.start())
	n := len(localFiles(t, dir))
	for _, f := range localFiles(t, dir) {
		os.Remove(filepath.Join(dir, f))
	}
	writeFile(t, filepath.Join(dir, ".snapshots", "x"), "x")
	r.held(r.start(), emptyDir, n)
	r.held(r.quietHere(), emptyDir, n)
}

// Files held one way and later the other: each is judged by its own mark.
func TestHeldBothWays(t *testing.T) {
	const files = 30
	r := newHeldRig(t, files)
	r.put(false, 0, 10)
	r.held(r.start(), again, 20)
	// The directory emptied: what the bucket lacks is gone from both, and
	// what it has is held there.
	r.empty(files)
	r.held(r.start(), emptyDir, 10)
	r.want(0, 10)
	r.put(true, 0, 5)
	r.held(r.start(), again, 5)
	r.ok(r.quietHere())
	r.want(10, 10)
	// And the first way again.
	r.remove(false, 0, 10)
	r.held(r.start(), "is empty: refusing to delete", 10)
	r.put(false, 0, 5)
	r.held(r.step(), again, 5)
	r.quiet()
	r.ok(r.step())
	r.want(10, 10)

	// Held here, then back in the bucket and deleted here: a deletion as any.
	r = newHeldRig(t, files)
	r.put(false, 0, files)
	r.empty(10)
	r.ok(r.start())
	r.want(20, 20)
	// And held there, then back here and deleted in the bucket.
	r = newHeldThereRig(t, files)
	r.put(true, 0, files)
	r.remove(false, 0, 10)
	r.ok(r.start())
	r.want(20, 20)

	// Some held each way at once: the directory replaced by one with files.
	r = newHeldRig(t, files)
	r.put(false, 0, 15)
	r.held(r.start(), again, 15)
	r.empty(5)
	r.opt.replaced = true
	err := r.start()
	if !isRefusal(err) || !strings.Contains(err.Error(), "15 files in "+r.dir) || !strings.Contains(err.Error(), "5 files in sync-test:md/") {
		t.Fatalf("held both ways: %v", err)
	}
	r.want(25, 15)
	r.quiet()
	r.ok(r.quietHere())
	r.want(files, files)
}

// The state the first build to hold files wrote is read, and the new mark is
// kept with the others.
func TestHeldThereState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	open := func() (*recordFile[baseEntry], map[string]baseEntry) {
		t.Helper()
		f := newRecordFile(path, stateMagic, stateVersion, stateIdentity("b", "p/", "/d"), baseCodec("p/"))
		m, err := f.load()
		if err != nil || f.lost {
			t.Fatalf("load: %v, lost %v", err, f.lost)
		}
		return f, maps.Clone(m)
	}
	data, _ := hex.DecodeString(releasedHeld)
	os.WriteFile(path, data, 0o600)
	f, m := open()
	e := baseEntry{Key: "p/a.txt", SHA: strings.Repeat("ab", 32), LocalSize: 3, LocalMtime: 1700000000000000001, Mode: 0o644, LocalIno: 7, LocalCtime: 9, Held: true, Refilled: true}
	if m["a.txt"] != e {
		t.Fatalf("read %+v", m)
	}
	e.Held, e.HeldThere = false, true
	m["b.txt"], m["d/"] = e, baseEntry{Key: "p/d/", Mode: 0o755, HeldThere: true}
	f.update(maps.All(m), func(id string) (baseEntry, bool) { e, ok := m[id]; return e, ok })
	if err := f.save(); err != nil {
		t.Fatal(err)
	}
	if _, got := open(); !maps.Equal(got, m) {
		t.Errorf("read %+v", got)
	}
}

// A single pass waits for the directory to go quiet, and leaves the files
// held when it does not.
func TestHeldThereSinglePass(t *testing.T) {
	const files = 30
	setQuiet(t, 500*time.Millisecond)
	r := newDeleteRig(t, files, modeTwoWay)
	r.empty(files)
	r.opt.watching = false
	once := func() error { return runEngine(context.Background(), r.client, r.opt, nil) }
	for range 2 {
		r.held(once(), emptyDir, files)
	}
	r.want(0, files)
	r.put(true, 0, 10)
	copying := time.AfterFunc(200*time.Millisecond, func() { writeFile(t, filepath.Join(r.dir, rigFile(10)), "10") })
	defer copying.Stop()
	r.held(once(), again, 19)
	r.want(11, files)
	r.ok(once())
	r.want(files, files)
}

// A space starting with an empty folder: without the state, as when its disk
// is new, the files come down; with it they are held, until some are back.
func TestHeldThereSpaceStart(t *testing.T) {
	const files, back = 30, 10
	setQuiet(t, 2*time.Second)
	client, _ := newFilesServer(t)
	dir := filepath.Join(mustReal(t, t.TempDir()), "work")
	home := func() {
		h := t.TempDir()
		t.Setenv("HOME", h)
		t.Setenv("XDG_CONFIG_HOME", h)
		t.Setenv("APPDATA", h)
	}
	start := func() *ProjectManager {
		m := NewProjectManager(context.Background(), t.TempDir(), fixedClient(client), (&logBuf{}).logger())
		m.follow = (&fakeEvents{}).follow
		if _, err := m.Start("name = \"p\"\n[[sync]]\nname = \"a\"\nlocal = \""+filepath.ToSlash(dir)+"\"\nremote = \"sync-test:md/\"\n", ""); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "watching", func() bool { return jobState(m, "p", "a").State == "watching" })
		return m
	}
	here := func() int { return len(localFiles(t, dir)) }
	there := func() (n int) {
		for _, k := range bucketKeys(t, client, "sync-test") {
			if !strings.HasSuffix(k, "/") {
				n++
			}
		}
		return n
	}
	for i := range files {
		putRemote(t, client, "sync-test", "md/"+rigFile(i), fmt.Sprint(i))
	}
	for range 2 { // the disk, and so the state, new each time
		home()
		os.RemoveAll(dir)
		m := start()
		if s := jobState(m, "p", "a"); here() != files || s.Error != "" {
			t.Fatalf("%d files here: %+v", here(), s)
		}
		m.StopAll()
	}

	for range 2 { // the state kept, the folder new
		os.RemoveAll(dir)
		m := start()
		began := time.Now()
		if err := m.Flush(context.Background()); err == nil || time.Since(began) > time.Second {
			t.Errorf("a flush with files held: %v after %s", err, time.Since(began))
		}
		if s := jobState(m, "p", "a"); here() != 0 || there() != files || !strings.Contains(s.Error, fmt.Sprintf("is empty: refusing to delete %d files", files)) {
			t.Fatalf("%d files here, %d there: %+v", here(), there(), s)
		}
		m.StopAll()
	}
	m := start()
	defer func() { m.StopAll() }()
	for i := range back {
		writeFile(t, filepath.Join(dir, rigFile(i)), fmt.Sprint(i))
	}
	waitUntil(t, "the refill seen", func() bool { return strings.Contains(jobState(m, "p", "a").Error, again) })
	m.StopAll()
	if here() >= files || there() != files {
		t.Fatalf("stopped part way: %d files here, %d there", here(), there())
	}
	m = start()
	waitUntil(t, "the files held back downloaded", func() bool { return here() == files })
	waitUntil(t, "a clear status", func() bool { return jobState(m, "p", "a").Error == "" })
	if there() != files {
		t.Errorf("%d files there", there())
	}
}
