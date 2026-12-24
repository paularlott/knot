package command_files

import (
	"context"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/filestore"
)

// setQuiet sets how long the bucket is to be quiet for, for a test.
func setQuiet(t *testing.T, d time.Duration) {
	prev := refillQuiet
	refillQuiet = d
	t.Cleanup(func() { refillQuiet = prev })
}

// newHeldRig is a two-way sync started with files here and an empty bucket.
func newHeldRig(t *testing.T, files int) *deleteRig {
	t.Helper()
	r := newDeleteRig(t, files, modeTwoWay)
	r.remove(false, 0, files)
	r.held(r.start(), "is empty: refusing to delete", files)
	r.want(files, 0)
	return r
}

// held checks that a pass held back files, saying why.
func (r *deleteRig) held(err error, why string, files int) {
	r.t.Helper()
	if !isRefusal(err) || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), fmt.Sprintf("%d files in ", files)) {
		r.t.Fatalf("want %d files held, %q: %v", files, why, err)
	}
}

const again = "has files again"

// quiet has the bucket last changed long enough ago.
func (r *deleteRig) quiet() { r.s.changedAt = r.s.changedAt.Add(-refillQuiet) }

func (r *deleteRig) ok(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

// Files held back are not deleted by the next start, once some files are back
// in the bucket, however often the sync starts.
func TestHeldFilesSurviveRestart(t *testing.T) {
	const files = 30
	r := newHeldRig(t, files)
	for range 2 { // still empty: held, and not sent
		r.held(r.start(), "is empty: refusing to delete", files)
		r.held(r.step(), "is empty: refusing to delete", files)
		r.want(files, 0)
	}
	r.put(false, 0, 10) // part of an older snapshot
	r.held(r.start(), again, 20)
	r.want(files, 10)
	r.held(r.start(), again, 20) // all in the bucket is known already
	r.put(false, 10, 15)
	r.held(r.start(), again, 15)
	r.want(files, 15)
	r.quiet()
	r.ok(r.step())
	r.want(files, files)
	r.ok(r.start())
	r.want(files, files)
}

// Released, the files held back are sent with their folders, once, and are
// files as any other: deleted there, they are deleted here.
func TestHeldFilesUploaded(t *testing.T) {
	const files = 30
	r := newHeldRig(t, files)
	os.Mkdir(filepath.Join(r.dir, "new"), 0o755)
	r.put(false, 0, 1)
	r.held(r.step(), again, files-1)

	var out logBuf
	r.s.log = out.logger()
	r.quiet()
	r.ok(r.step())
	r.want(files, files)
	if !logged(out.String(), "uploaded the files held back", fmt.Sprintf(`"files":%d`, files-1)) {
		t.Errorf("not logged:\n%s", out.String())
	}
	if _, ok := remoteContent(t, r.client, "sync-test", "md/d05/"); !ok {
		t.Error("a folder of files held back has no marker")
	}
	for id, b := range r.s.base {
		if b.Held || b.Refilled {
			t.Errorf("%s is still held", id)
		}
	}
	r.ok(r.step())
	if len(r.s.holding) != 0 {
		t.Errorf("still looking at %v", r.s.holding)
	}

	r.remove(false, 5, 25)
	r.ok(r.step())
	r.want(10, 10)
	r.remove(false, 0, 3)
	r.ok(r.start())
	r.want(7, 7)
}

// Nothing is sent while the bucket goes on changing, nor before it has been
// asked, nor once it is empty again.
func TestHeldFilesWaitForQuiet(t *testing.T) {
	const files = 30
	r := newHeldRig(t, files)
	for i := range 5 {
		r.put(false, i, i+1)
		r.quiet() // but for what this pass finds
		r.held(r.step(), again, files-i-1)
	}
	r.want(files, 5)
	r.held(r.step(), again, files-5)

	// A look at the local files alone does not know what the bucket did.
	r.put(false, 5, 6)
	r.s.changedAt = time.Now().Add(-refillQuiet)
	r.s.askedAt = r.s.changedAt
	r.held(r.s.pass(context.Background(), nil), again, files-5)
	r.want(files, 6)

	// Nor does a flush wait, or send or delete them.
	r.held(r.flush(), again, files-5)
	r.want(files, 6)

	r.step()
	r.remove(false, 0, 6)
	r.quiet()
	r.held(r.step(), "is empty: refusing to delete", files-6)
	r.quiet()
	r.held(r.step(), "is empty: refusing to delete", files-6)
	r.held(r.start(), "is empty: refusing to delete", files-6)
	r.want(files-6, 0)
}

// A file held back that comes back in the bucket, is changed or is deleted
// here is synced as any other. One sent from here does not fill the bucket.
func TestHeldFilesChange(t *testing.T) {
	const files = 30
	r := newHeldRig(t, files)
	edit := func(i int, content string) {
		writeFile(t, filepath.Join(r.dir, rigFile(i)), content)
		r.dirty[rigFile(i)] = rigFile(i)
	}
	edit(0, "edited here")
	r.held(r.step(), "is empty: refusing to delete", files-1)
	writeFile(t, filepath.Join(r.dir, "new.txt"), "new")
	r.dirty["new.txt"] = "new.txt"
	r.remove(true, 1, 3)
	r.held(r.step(), "is empty: refusing to delete", files-3)
	r.want(files-1, 2)
	for range 2 {
		r.quiet()
		r.held(r.step(), "is empty: refusing to delete", files-3)
		r.held(r.start(), "is empty: refusing to delete", files-3)
	}
	r.want(files-1, 2)

	putRemote(t, r.client, "sync-test", "md/"+rigFile(3), "older")
	putRemote(t, r.client, "sync-test", "md/"+rigFile(4), "older")
	edit(4, "newer here")
	r.held(r.step(), again, files-5)
	if c := readLocal(t, filepath.Join(r.dir, rigFile(3))); c != "older" {
		t.Errorf("a file back in another version is %q", c)
	}
	r.want(files, 5) // both versions of the one changed on both sides
	r.quiet()
	r.ok(r.step())
	r.want(files, files)
	for _, i := range []int{1, 2} {
		if _, ok := remoteContent(t, r.client, "sync-test", "md/"+rigFile(i)); ok {
			t.Errorf("%s came back", rigFile(i))
		}
	}
}

// Files never held are deleted as ever, also while others are held.
func TestHeldFilesOnly(t *testing.T) {
	const files = 30
	r := newDeleteRig(t, files, modeTwoWay)
	r.remove(false, 0, files-1) // the sync stopped, the bucket not empty
	r.ok(r.start())
	r.want(1, 1)

	r = newHeldRig(t, files)
	r.put(false, 0, 10)
	r.step()
	r.remove(false, 0, 5)
	r.held(r.step(), again, 20)
	r.want(25, 5)
	r.remove(false, 5, 8)
	r.held(r.start(), again, 20)
	r.quiet()
	r.ok(r.step())
	r.want(22, 22)
}

// The last file held is not the one file that may go, and files held stay so
// when the directory was unmounted and mounted again.
func TestHeldFilesAtLaterStarts(t *testing.T) {
	r := newHeldRig(t, 5)
	r.remove(true, 0, 4)
	r.dirty = map[string]string{}
	r.held(r.start(), "is empty: refusing to delete", 1)
	r.want(1, 0)

	r = newHeldRig(t, 30)
	r.opt.replaced = true
	r.held(r.start(), "is empty: refusing to delete", 30)
	r.put(false, 0, 10)
	r.held(r.start(), again, 20)
	r.want(30, 10)
}

// Asked to, a sync deletes the files held back.
func TestHeldFilesAllowMassDelete(t *testing.T) {
	for _, back := range []int{0, 10} {
		r := newHeldRig(t, 30)
		r.put(false, 0, back)
		r.opt.allowMassDelete = true
		r.ok(r.start())
		r.want(back, back)
	}
}

// A single pass waits for the bucket to go quiet, and leaves the files held
// when it does not.
func TestHeldFilesSinglePass(t *testing.T) {
	const files = 30
	setQuiet(t, 500*time.Millisecond)
	r := newDeleteRig(t, files, modeTwoWay)
	r.remove(false, 0, files)
	r.opt.watching = false
	once := func() error { return runEngine(context.Background(), r.client, r.opt, nil) }
	for range 2 {
		r.held(once(), "is empty: refusing to delete", files)
	}
	r.want(files, 0)

	r.put(false, 0, 10)
	r.opt.dryRun = true
	r.held(once(), again, 20)
	r.opt.dryRun = false

	restoring := time.AfterFunc(200*time.Millisecond, func() { r.client.DeleteFileObject(context.Background(), "sync-test", "md/"+rigFile(9)) })
	defer restoring.Stop()
	r.held(once(), again, 21)
	r.want(files, 9)

	r.ok(once())
	r.want(files, files)
	r.remove(false, 0, 20)
	r.ok(once())
	r.want(10, 10)
}

// A real restore of an older snapshot while watching, in a sync project: the
// files it lacks are sent once it is over, and the status is then clear.
func TestHeldFilesWatchRestore(t *testing.T) {
	const files, older = 60, 40
	setQuiet(t, 2*time.Second)
	client, store := newFilesServer(t)
	dir := mustReal(t, t.TempDir())
	p, _ := filestore.PrincipalFor(adminUser)
	start := func() (*ProjectManager, *fakeEvents) {
		m, ev := NewProjectManager(context.Background(), t.TempDir(), fixedClient(client), (&logBuf{}).logger()), &fakeEvents{}
		m.follow = ev.follow
		if _, err := m.Start("name = \"p\"\n[[sync]]\nname = \"a\"\nlocal = \""+filepath.ToSlash(dir)+"\"\nremote = \"sync-test:md/\"\n", ""); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "watching", func() bool { return jobState(m, "p", "a").State == "watching" })
		return m, ev
	}
	remote := func() (n int) {
		for _, k := range ownKeys(t, client, "sync-test") {
			if strings.HasPrefix(k, "md/") && !strings.HasSuffix(k, "/") {
				n++
			}
		}
		return n
	}
	for i := range older {
		writeFile(t, filepath.Join(dir, rigFile(i)), "old")
	}
	m, _ := start()
	waitUntil(t, "the files sent", func() bool { return remote() == older })
	snap, err := store.TakeSnapshot(p, "tester--sync-test", "md")
	if err != nil {
		t.Fatal(err)
	}
	for i := older - 1; i < files; i++ {
		writeFile(t, filepath.Join(dir, rigFile(i)), "newer")
	}
	waitUntil(t, "the rest sent", func() bool {
		c, _ := remoteContent(t, client, "sync-test", "md/"+rigFile(older-1))
		return remote() == files && c == "newer"
	})
	m.StopAll()

	for _, k := range ownKeys(t, client, "sync-test") {
		if err := store.DeleteObject(p, "tester--sync-test", k); err != nil {
			t.Fatal(err)
		}
	}
	m, ev := start()
	if s := jobState(m, "p", "a"); !strings.Contains(s.Error, fmt.Sprintf("is empty: refusing to delete %d files", files)) {
		t.Errorf("status %+v", s)
	}
	if _, err := store.RestoreSnapshot(p, "tester--sync-test", snap.Id); err != nil {
		t.Fatal(err)
	}
	ev.filesChanged()
	waitUntil(t, "the refill seen", func() bool { return strings.Contains(jobState(m, "p", "a").Error, again) })
	began := time.Now()
	if err := m.Flush(context.Background()); err == nil || time.Since(began) > time.Second {
		t.Errorf("a flush with files held: %v after %s", err, time.Since(began))
	}
	m.StopAll()
	if n := len(localFiles(t, dir)); n != files || remote() != older {
		t.Fatalf("stopped part way: %d files here, %d there", n, remote())
	}

	m, _ = start()
	defer m.StopAll()
	waitUntil(t, "the files held back sent", func() bool { return remote() == files })
	waitUntil(t, "a clear status", func() bool { return jobState(m, "p", "a").Error == "" })
	if n := len(localFiles(t, dir)); n != files {
		t.Errorf("%d files here", n)
	}
	if c := readLocal(t, filepath.Join(dir, rigFile(older-1))); c != "old" {
		t.Errorf("the restored version was not brought here: %q", c)
	}
}

// Snapshots in a bucket do not fill it.
func TestHeldFilesSnapshotsDoNotCount(t *testing.T) {
	client, store, _, _ := newSnapshotted(t)
	dir := mustReal(t, t.TempDir())
	r := &deleteRig{t: t, client: client, dir: dir, dirty: map[string]string{}}
	r.opt = syncOptions{mode: modeTwoWay, dir: dir, bucket: "sync-test", del: true, watching: true, statePath: filepath.Join(t.TempDir(), "s"), log: (&logBuf{}).logger()}
	r.ok(r.start())
	files := len(localFiles(t, dir))
	putRemote(t, client, "sync-test", "other/x", "x")
	takeSnapshot(t, store, "other")
	for _, k := range ownKeys(t, client, "sync-test") {
		if err := client.DeleteFileObject(context.Background(), "sync-test", k); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		r.held(r.start(), "is empty: refusing to delete", files)
		r.quiet()
		r.held(r.step(), "is empty: refusing to delete", files)
	}
	if n := len(localFiles(t, dir)); n != files || len(ownKeys(t, client, "sync-test")) != 0 {
		t.Errorf("%d files here, %v there", n, ownKeys(t, client, "sync-test"))
	}
}

// A state file as knot 0.48.3 wrote it is read, and what is held is kept
// through appends and the file written afresh.
func TestHeldState(t *testing.T) {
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
	released, _ := hex.DecodeString("4b4e535301076200702f002f6409399869370000000105612e74787403abababababababababababababababababababababababababababababababab06068280d0e2c6bfce972fa403071231ac155b")
	os.WriteFile(path, released, 0o600)
	f, m := open()
	want := map[string]baseEntry{"a.txt": {Key: "p/a.txt", SHA: strings.Repeat("ab", 32), Size: 3, LocalSize: 3, LocalMtime: 1700000000000000001, Mode: 0o644, LocalIno: 7, LocalCtime: 9}}
	if !maps.Equal(m, want) {
		t.Fatalf("read %+v", m)
	}
	for _, afresh := range []bool{false, true} {
		e := want["a.txt"]
		e.Held, e.Refilled = true, afresh
		want["a.txt"], want["d/"] = e, baseEntry{Key: "p/d/", Mode: 0o755, Held: true}
		f.update(maps.All(want), func(id string) (baseEntry, bool) { e, ok := want[id]; return e, ok })
		f.afresh = afresh
		if err := f.save(); err != nil {
			t.Fatal(err)
		}
		if f, m = open(); !maps.Equal(m, want) {
			t.Errorf("afresh %v: read %+v", afresh, m)
		}
	}
}
