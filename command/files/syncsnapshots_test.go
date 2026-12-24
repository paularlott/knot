package command_files

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/middleware"
)

// newSnapshotted makes a bucket of a, proj/b and in/.snapshots/c, with a
// snapshot of each of proj and the whole, returning their folders.
func newSnapshotted(t *testing.T) (client *apiclient.ApiClient, store *filestore.Store, proj, whole string) {
	t.Helper()
	client, store = newFilesServer(t)
	testBucket(t, store, "sync-copy")
	for _, k := range []string{"a", "proj/b", "in/.snapshots/c"} {
		putRemote(t, client, "sync-test", k, k)
	}
	return client, store, takeSnapshot(t, store, "proj"), takeSnapshot(t, store, "")
}

func takeSnapshot(t *testing.T, store *filestore.Store, path string) string {
	t.Helper()
	p, _ := filestore.PrincipalFor(adminUser)
	snap, err := store.TakeSnapshot(p, "tester--sync-test", path)
	if err != nil {
		t.Fatal(err)
	}
	return snap.Folder()
}

// ownKeys is the files of a bucket that are in no snapshot, without folders.
func ownKeys(t *testing.T, client *apiclient.ApiClient, bucket string) []string {
	t.Helper()
	return slices.DeleteFunc(bucketKeys(t, client, bucket), func(k string) bool {
		return apiclient.InFileSnapshots(k) || strings.HasSuffix(k, "/")
	})
}

// snapshotKeys is the files in the snapshots.
func snapshotKeys(t *testing.T, client *apiclient.ApiClient) []string {
	t.Helper()
	return slices.DeleteFunc(bucketKeys(t, client, "sync-test"), func(k string) bool { return !apiclient.InFileSnapshots(k) })
}

// A sync of a whole bucket leaves out its snapshots and a local folder of
// their name, but not one of that name further down.
func TestSyncWholeBucketLeavesSnapshots(t *testing.T) {
	for _, mode := range []string{"up", "down", "two-way"} {
		t.Run(mode, func(t *testing.T) {
			client, _, _, _ := newSnapshotted(t)
			snaps := snapshotKeys(t, client)
			dir := t.TempDir()
			for _, k := range []string{"a", "proj/b", "in/.snapshots/c"} {
				writeFile(t, filepath.Join(dir, k), k)
			}
			writeFile(t, filepath.Join(dir, ".snapshots", "mine"), "mine")
			src, dst, req := dir, "sync-test:", syncRequest{del: true, excludes: []string{"*.log"}}
			switch mode {
			case "down":
				src, dst = dst, src
			case "two-way":
				req.twoWay, req.statePath = true, filepath.Join(t.TempDir(), "s")
			}
			if mode != "down" {
				writeFile(t, filepath.Join(dir, "new"), "new")
				writeFile(t, filepath.Join(dir, "x.log"), "log")
			} else {
				putRemote(t, client, "sync-test", "new", "new")
				putRemote(t, client, "sync-test", "x.log", "log")
			}
			for range 2 {
				if err := runSyncRequest(context.Background(), client, src, dst, req); err != nil {
					t.Fatal(err)
				}
			}
			local, remote := []string{".snapshots/mine", "a", "in/.snapshots/c", "new", "proj/b"}, []string{"a", "in/.snapshots/c", "new", "proj/b"}
			if mode == "down" {
				remote = append(remote, "x.log")
			} else {
				local = append(local, "x.log")
			}
			expectKeys(t, localFiles(t, dir), local...)
			expectKeys(t, ownKeys(t, client, "sync-test"), remote...)
			if got := snapshotKeys(t, client); !slices.Equal(got, snaps) {
				t.Errorf("the snapshots are %v, were %v", got, snaps)
			}
		})
	}
}

// Watching, a snapshot taken and changes to a local folder of the name are
// passed over, and other changes made.
func TestSyncWatchWholeBucketLeavesSnapshots(t *testing.T) {
	client, store, _, _ := newSnapshotted(t)
	dir := t.TempDir()
	var out logBuf
	ev := startWatch(t, client, dir, "sync-test:", syncRequest{twoWay: true, del: true, statePath: filepath.Join(t.TempDir(), "s"), log: out.logger()})
	here := func(name string) func() bool {
		return func() bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	}
	waitUntil(t, "initial pass", here("proj/b"))

	takeSnapshot(t, store, "proj")
	snaps := snapshotKeys(t, client)
	putRemote(t, client, "sync-test", "after", "after")
	ev.filesChanged()
	waitUntil(t, "a file after a snapshot", here("after"))

	writeFile(t, filepath.Join(dir, ".snapshots", "mine"), "mine")
	writeFile(t, filepath.Join(dir, "mine"), "mine")
	waitUntil(t, "a local file", func() bool { _, ok := remoteContent(t, client, "sync-test", "mine"); return ok })
	os.RemoveAll(filepath.Join(dir, ".snapshots"))
	os.Remove(filepath.Join(dir, "mine"))
	waitUntil(t, "a local deletion", func() bool { _, ok := remoteContent(t, client, "sync-test", "mine"); return !ok })

	expectKeys(t, localFiles(t, dir), "a", "after", "in/.snapshots/c", "proj/b")
	if got := snapshotKeys(t, client); !slices.Equal(got, snaps) {
		t.Errorf("the snapshots are %v, were %v", got, snaps)
	}
	if log := out.String(); strings.Contains(log, ".snapshots/20") || strings.Contains(log, "incomplete") {
		t.Errorf("logged:\n%s", log)
	}
}

// A bucket holding only snapshots is empty.
func TestSyncOnlySnapshotsIsEmpty(t *testing.T) {
	client, _, _, _ := newSnapshotted(t)
	for _, k := range ownKeys(t, client, "sync-test") {
		if err := client.DeleteFileObject(context.Background(), "sync-test", k); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	for _, k := range []string{"x", "y"} {
		writeFile(t, filepath.Join(dir, k), k)
		putRemote(t, client, "sync-copy", k, k)
	}
	for _, dst := range []string{dir, "sync-copy:"} {
		err := runSyncRequest(context.Background(), client, "sync-test:", dst, syncRequest{del: true})
		if err == nil || !strings.Contains(err.Error(), "is empty: refusing to delete 2 files") {
			t.Errorf("to %s: %v", dst, err)
		}
	}
	expectKeys(t, localFiles(t, dir), "x", "y")
	expectKeys(t, bucketKeys(t, client, "sync-copy"), "x", "y")
}

// The state of an earlier two-way sync can list files in .snapshots: they
// are forgotten, and left where they are on whichever side has them.
func TestSyncTwoWayForgetsSnapshots(t *testing.T) {
	client, _, proj, whole := newSnapshotted(t)
	snaps := snapshotKeys(t, client)
	dir, state := mustReal(t, t.TempDir()), filepath.Join(t.TempDir(), "s")
	twoWay(t, client, dir, "sync-test:", state, true)

	// As the state was: one on both sides, one gone from here and one from
	// the bucket, and their folders.
	load := func() *syncer {
		s := newSyncer(client, syncOptions{mode: modeTwoWay, dir: dir, bucket: "sync-test", statePath: state, log: (&logBuf{}).logger()})
		if err := s.prepare(context.Background()); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := load()
	for _, rel := range []string{proj + "b", whole + "a", ".snapshots/mine/m"} {
		e := &baseEntry{Key: rel}
		if rel != whole+"a" {
			writeFile(t, filepath.Join(dir, rel), "b")
			l, _ := os.Lstat(filepath.Join(dir, rel))
			e.LocalSize, e.LocalMtime = l.Size(), l.ModTime().UnixNano()
		}
		if r, err := client.HeadFileObject(context.Background(), "sync-test", rel); err == nil {
			e.SHA, e.Size = r.SHA256, r.Size
		}
		s.base[rel] = e
		s.base[filepath.ToSlash(filepath.Dir(rel))+"/"] = &baseEntry{Key: filepath.ToSlash(filepath.Dir(rel)) + "/", Mode: 0o755}
	}
	s.baseDirt = true
	if err := s.saveBase(); err != nil {
		t.Fatal(err)
	}
	before := localFiles(t, dir)

	twoWay(t, client, dir, "sync-test:", state, true)
	expectKeys(t, localFiles(t, dir), before...)
	if got := snapshotKeys(t, client); !slices.Equal(got, snaps) {
		t.Errorf("the snapshots are %v, were %v", got, snaps)
	}
	for id := range load().base {
		if apiclient.InFileSnapshots(id) {
			t.Errorf("%s is still in the state", id)
		}
	}
}

// Between buckets, the snapshots of a whole one are left out on both sides.
func TestSyncBucketsLeavesSnapshots(t *testing.T) {
	client, _, proj, whole := newSnapshotted(t)
	ctx := context.Background()
	snaps := snapshotKeys(t, client)
	del := syncRequest{del: true}
	sync := func(from, to string) {
		t.Helper()
		if err := runSyncRequest(ctx, client, from, to, del); err != nil {
			t.Fatalf("%s to %s: %v", from, to, err)
		}
	}
	sync("sync-test:", "sync-copy:")
	expectKeys(t, bucketKeys(t, client, "sync-copy"), "a", "in/.snapshots/c", "proj/b")

	// Onto the bucket with snapshots, from one with a folder of that name.
	putRemote(t, client, "sync-copy", "d/a", "a2")
	putRemote(t, client, "sync-copy", "d/.snapshots/x", "x")
	sync("sync-copy:d", "sync-test:")
	expectKeys(t, ownKeys(t, client, "sync-test"), "a")

	// Out of the snapshots, over the bucket they are in.
	sync("sync-test:"+whole, "sync-test:")
	expectKeys(t, ownKeys(t, client, "sync-test"), "a", "in/.snapshots/c", "proj/b")
	if c, _ := remoteContent(t, client, "sync-test", "a"); c != "a" {
		t.Errorf("a = %q", c)
	}
	sync("sync-test:"+proj, "sync-copy:p")
	expectKeysWithPrefixIn(t, client, "sync-copy", "p/", "p/b")
	if got := snapshotKeys(t, client); !slices.Equal(got, snaps) {
		t.Errorf("the snapshots are %v, were %v", got, snaps)
	}
	if err := runSyncRequest(ctx, client, "sync-test:", "sync-test:sub", del); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Errorf("a bucket into itself: %v", err)
	}
}

// A folder in the snapshots can be synced from, and nothing to it.
func TestSyncInSnapshots(t *testing.T) {
	client, _, proj, _ := newSnapshotted(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second) // a watch not refused runs on
	defer cancel()
	dir := t.TempDir()
	if err := runSyncRequest(ctx, client, "sync-test:"+proj, dir, syncRequest{}); err != nil {
		t.Fatal(err)
	}
	if got := readLocal(t, filepath.Join(dir, "b")); got != "proj/b" {
		t.Errorf("b = %q", got)
	}
	for name, err := range map[string]error{
		"up":        runSyncRequest(ctx, client, dir, "sync-test:"+proj, syncRequest{}),
		"dry run":   runSyncRequest(ctx, client, dir, "sync-test:.snapshots", syncRequest{dryRun: true}),
		"watching":  runSyncRequest(ctx, client, dir, "sync-test:.snapshots/x", syncRequest{watch: true}),
		"two ways":  runSyncRequest(ctx, client, "sync-test:"+proj, dir, syncRequest{twoWay: true, statePath: filepath.Join(t.TempDir(), "s")}),
		"in bucket": runSyncRequest(ctx, client, "sync-test:in", "sync-test:.snapshots/in", syncRequest{}),
	} {
		if err == nil || !strings.Contains(err.Error(), "snapshots are read-only") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A project's folder can start from a managed snapshot.
func TestSyncProjectFromManagedSnapshot(t *testing.T) {
	client, _, proj, _ := newSnapshotted(t)
	dir := t.TempDir()
	if err := runProject(context.Background(), fixedClient(client), parseProject(t, `
[[sync]]
local = "`+filepath.ToSlash(dir)+`"
remote = "sync-test:work/"
snapshot = "sync-test:`+proj+`"
watch = false
`), nil); err != nil {
		t.Fatal(err)
	}
	expectKeys(t, localFiles(t, dir), "b")
	expectKeysWithPrefixIn(t, client, "sync-test", "work/", "work/"+snapshotManifest, "work/b")
}

// Snapshots of many times the bucket's files cost a watching sync nothing:
// they are stepped past, not read.
func TestSyncStepsPastSnapshots(t *testing.T) {
	_, store := newFilesServer(t)
	p, _ := filestore.PrincipalFor(adminUser)
	for i := range 1100 {
		putRemoteDirect(t, store, p, "many/"+rigFile(i))
	}
	for range 4 {
		takeSnapshot(t, store, "")
	}
	var requests atomic.Int64
	count := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			h(w, r.WithContext(context.WithValue(r.Context(), "user", adminUser)))
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/files/list/{bucket}", count(api.HandleListFileObjects))
	mux.HandleFunc("GET /api/files/changes/{bucket}", count(api.HandleListFileChanges))
	srv := httptest.NewServer(middleware.KnotVersion(mux))
	defer srv.Close()
	client, err := apiclient.NewClient(srv.URL, "token", true)
	if err != nil {
		t.Fatal(err)
	}
	s := newSyncer(client, syncOptions{mode: modeDown, dir: t.TempDir(), bucket: "sync-test", log: (&logBuf{}).logger()})
	if err := s.loadRemote(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	// The cursor, a page that meets the snapshots, and two of the files.
	if n := requests.Load(); len(s.remote) != 1100 || n > 4 {
		t.Errorf("%d files read in %d requests", len(s.remote), n)
	}
}
