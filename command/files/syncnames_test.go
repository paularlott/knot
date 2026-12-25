package command_files

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
)

// The same name to look at, with its accent stored two ways.
const (
	composed   = "caf\u00e9"
	decomposed = "cafe\u0301"
)

// oneName skips a test unless dir's disk takes a and b for one name.
func oneName(t *testing.T, dir, a, b string) {
	t.Helper()
	p := filepath.Join(dir, "probe-"+a)
	writeFile(t, p, "")
	defer os.Remove(p)
	if _, err := os.Lstat(filepath.Join(dir, "probe-"+b)); err != nil {
		t.Skipf("the file system keeps %+q and %+q apart", a, b)
	}
}

func putFolder(t *testing.T, client *apiclient.ApiClient, key string) {
	t.Helper()
	if _, err := client.PutFileObject(context.Background(), "sync-test", key, strings.NewReader(""), 0, "", apiclient.FileAttrs{Mode: os.ModeDir | 0755}); err != nil {
		t.Fatal(err)
	}
}

func expectRemote(t *testing.T, client *apiclient.ApiClient, key, want string) {
	t.Helper()
	if c, ok := remoteContent(t, client, "sync-test", key); !ok || c != want {
		t.Errorf("%+q in the bucket: %q %v, want %q", key, c, ok, want)
	}
}

// Two bucket files whose names the disk takes for one: one is kept here, the
// same one each time, and both are left as they are in the bucket, whatever
// becomes of the one here.
func TestSyncLookAlikeFiles(t *testing.T) {
	for _, pair := range [][2]string{{composed, decomposed}, {"Readme", "README"}, {"stra\u00dfe", "STRASSE"}, {"CAF\u00c9", decomposed}} {
		t.Run(pair[1], func(t *testing.T) {
			dir := t.TempDir()
			oneName(t, dir, pair[0], pair[1])
			client, _ := newFilesServer(t)
			state := filepath.Join(t.TempDir(), "state")
			content := map[string]string{pair[0] + ".txt": "content of the one", pair[1] + ".txt": "content of the other"}
			for name, c := range content {
				putRemote(t, client, "sync-test", "la/"+name, c)
			}
			var kept string
			for range 3 {
				out := twoWay(t, client, dir, "sync-test:la", state, true)
				if !logged(out, "skipped: ") {
					t.Errorf("no warning:\n%s", out)
				}
				files := localFiles(t, dir)
				if len(files) != 1 || (kept != "" && files[0] != kept) {
					t.Fatalf("here %+q, before %+q", files, kept)
				}
				kept = files[0]
				if c := readLocal(t, filepath.Join(dir, kept)); c != content[kept] {
					t.Errorf("%+q here holds %q", kept, c)
				}
				for name, c := range content {
					expectRemote(t, client, "la/"+name, c)
				}
			}
			other := pair[0] + ".txt"
			if other == kept {
				other = pair[1] + ".txt"
			}

			writeFile(t, filepath.Join(dir, kept), "edited")
			twoWay(t, client, dir, "sync-test:la", state, true)
			expectRemote(t, client, "la/"+kept, "edited")
			expectRemote(t, client, "la/"+other, content[other])

			// Deleted here, it goes from the bucket alone, and there is
			// room for the other.
			os.Remove(filepath.Join(dir, kept))
			twoWay(t, client, dir, "sync-test:la", state, true)
			if _, ok := remoteContent(t, client, "sync-test", "la/"+kept); ok {
				t.Errorf("%+q not deleted in the bucket", kept)
			}
			expectRemote(t, client, "la/"+other, content[other])
			twoWay(t, client, dir, "sync-test:la", state, true)
			expectKeys(t, localFiles(t, dir), other)
			expectRemote(t, client, "la/"+other, content[other])
		})
	}
}

// Many such pairs, so that some are fetched at the same moment: neither is
// written over the other here, to be sent over it by the next pass.
func TestSyncLookAlikesFetchedAtOnce(t *testing.T) {
	dir := t.TempDir()
	oneName(t, dir, composed, decomposed)
	client, _ := newFilesServer(t)
	state := filepath.Join(t.TempDir(), "state")
	for i := range 40 {
		putRemote(t, client, "sync-test", fmt.Sprintf("fo/%d/%s.txt", i, composed), "composed")
		putRemote(t, client, "sync-test", fmt.Sprintf("fo/%d/%s.txt", i, decomposed), "decomposed")
	}
	for range 3 {
		twoWay(t, client, dir, "sync-test:fo", state, true)
	}
	lost := 0
	for i := range 40 {
		a, _ := remoteContent(t, client, "sync-test", fmt.Sprintf("fo/%d/%s.txt", i, composed))
		b, _ := remoteContent(t, client, "sync-test", fmt.Sprintf("fo/%d/%s.txt", i, decomposed))
		if a != "composed" || b != "decomposed" {
			lost++
			t.Logf("%d: composed holds %q, decomposed %q", i, a, b)
		}
	}
	if lost > 0 {
		t.Errorf("%d of 40 pairs changed in the bucket", lost)
	}
}

// The same while watching, where a change to one is told of by the watcher
// and one in the bucket by the change feed.
func TestSyncWatchLookAlikeFiles(t *testing.T) {
	for _, pair := range [][2]string{{composed, decomposed}, {"Readme", "README"}} {
		t.Run(pair[1], func(t *testing.T) {
			dir := t.TempDir()
			oneName(t, dir, pair[0], pair[1])
			client, _ := newFilesServer(t)
			one, two := pair[0]+".txt", pair[1]+".txt"
			putRemote(t, client, "sync-test", "wl/"+one, "one")
			putRemote(t, client, "sync-test", "wl/"+two, "two")
			var out logBuf
			ev := startWatch(t, client, dir, "sync-test:wl", syncRequest{twoWay: true, del: true, statePath: filepath.Join(t.TempDir(), "s"), log: out.logger()})
			waitUntil(t, "a file here", func() bool { return len(localFiles(t, dir)) == 1 })
			time.Sleep(time.Second) // the watcher tells of the download
			ev.filesChanged()
			time.Sleep(time.Second)
			expectRemote(t, client, "wl/"+one, "one")
			expectRemote(t, client, "wl/"+two, "two")
			kept := localFiles(t, dir)[0]
			other, content := one, "one"
			if kept == one {
				other, content = two, "two"
			}

			writeFile(t, filepath.Join(dir, kept), "edited")
			waitUntil(t, "the edit sent", func() bool {
				c, _ := remoteContent(t, client, "sync-test", "wl/"+kept)
				return c == "edited"
			})
			putRemote(t, client, "sync-test", "wl/"+other, content+" again")
			ev.filesChanged()
			time.Sleep(time.Second)
			if c := readLocal(t, filepath.Join(dir, kept)); c != "edited" {
				t.Errorf("a change to the other in the bucket put %q here", c)
			}

			os.Remove(filepath.Join(dir, kept))
			waitUntil(t, "the deletion made in the bucket", func() bool {
				_, ok := remoteContent(t, client, "sync-test", "wl/"+kept)
				return !ok
			})
			expectRemote(t, client, "wl/"+other, content+" again")
			ev.filesChanged()
			waitUntil(t, "the other coming down", func() bool { return slices.Equal(localFiles(t, dir), []string{other}) })
			expectRemote(t, client, "wl/"+other, content+" again")
			if logged(out.String(), "conflict") {
				t.Errorf("a conflict:\n%s", out.String())
			}
		})
	}
}

// The directory given in another spelling than the disk has: the watcher tells
// of changes by the disk's.
func TestSyncWatchDirectorySpelledOtherwise(t *testing.T) {
	for _, pair := range [][2]string{{decomposed, composed}, {"Dir", "DIR"}} {
		t.Run(pair[1], func(t *testing.T) {
			parent := t.TempDir()
			oneName(t, parent, pair[0], pair[1])
			dir := filepath.Join(parent, pair[0])
			writeFile(t, filepath.Join(dir, "a.txt"), "a")
			client, _ := newFilesServer(t)
			startWatch(t, client, filepath.Join(parent, pair[1]), "sync-test:ds", syncRequest{del: true})
			waitUntil(t, "initial pass", func() bool { _, ok := remoteContent(t, client, "sync-test", "ds/a.txt"); return ok })
			writeFile(t, filepath.Join(dir, "sub", "b.txt"), "b")
			waitUntil(t, "a new file sent", func() bool { _, ok := remoteContent(t, client, "sync-test", "ds/sub/b.txt"); return ok })
			os.Remove(filepath.Join(dir, "a.txt"))
			waitUntil(t, "a deletion made", func() bool { _, ok := remoteContent(t, client, "sync-test", "ds/a.txt"); return !ok })
		})
	}
}

// A bucket file added beside one synced already, whose name the disk takes for
// the same, does not take its place, whichever sorts first.
func TestSyncLookAlikeAddedLater(t *testing.T) {
	for _, names := range [][2]string{{composed, decomposed}, {decomposed, composed}, {"Readme", "README"}} {
		dir := t.TempDir()
		oneName(t, dir, names[0], names[1])
		client, _ := newFilesServer(t)
		state := filepath.Join(t.TempDir(), "state")
		putRemote(t, client, "sync-test", "al/"+names[0], "first")
		twoWay(t, client, dir, "sync-test:al", state, true)
		putRemote(t, client, "sync-test", "al/"+names[1], "second")
		twoWay(t, client, dir, "sync-test:al", state, true)
		if c := readLocal(t, filepath.Join(dir, names[0])); c != "first" {
			t.Errorf("%+q here holds %q", names[0], c)
		}

		// One way up, the file here is the bucket's of that very name.
		writeFile(t, filepath.Join(dir, names[0]), "changed")
		if err := runSync(context.Background(), client, dir, "sync-test:al", true, false); err != nil {
			t.Fatal(err)
		}
		expectRemote(t, client, "al/"+names[0], "changed")
		expectRemote(t, client, "al/"+names[1], "second")

		// And one way down.
		if err := runSync(context.Background(), client, "sync-test:al", dir, true, false); err != nil {
			t.Fatal(err)
		}
		if c := readLocal(t, filepath.Join(dir, names[0])); c != "changed" {
			t.Errorf("after a sync down %+q holds %q", names[0], c)
		}
	}
}

// The one here deleted on both sides while the sync was stopped: the other is
// not taken for it, though it holds the same.
func TestSyncLookAlikeSameContent(t *testing.T) {
	dir := t.TempDir()
	oneName(t, dir, composed, decomposed)
	client, _ := newFilesServer(t)
	state := filepath.Join(t.TempDir(), "state")
	putRemote(t, client, "sync-test", "sc/other", "o")
	putRemote(t, client, "sync-test", "sc/"+composed, "same")
	twoWay(t, client, dir, "sync-test:sc", state, true)
	putRemote(t, client, "sync-test", "sc/"+decomposed, "same")
	os.Remove(filepath.Join(dir, composed))
	client.DeleteFileObject(context.Background(), "sync-test", "sc/"+composed)
	twoWay(t, client, dir, "sync-test:sc", state, true)
	expectRemote(t, client, "sc/"+decomposed, "same")
	expectKeys(t, localFiles(t, dir), decomposed, "other")
}

// Two bucket folders the disk takes for one are one folder here, each file
// going back to the bucket folder it came from.
func TestSyncLookAlikeFolders(t *testing.T) {
	dir := t.TempDir()
	oneName(t, dir, composed, decomposed)
	client, _ := newFilesServer(t)
	state := filepath.Join(t.TempDir(), "state")
	for _, f := range []string{composed, decomposed} {
		putFolder(t, client, "lf/"+f+"/")
		putRemote(t, client, "sync-test", "lf/"+f+"/same.txt", "in "+f)
	}
	putRemote(t, client, "sync-test", "lf/"+composed+"/a.txt", "a")
	putRemote(t, client, "sync-test", "lf/"+decomposed+"/b.txt", "b")
	before := bucketKeys(t, client, "sync-test")
	for range 3 {
		out := twoWay(t, client, dir, "sync-test:lf", state, true)
		if !logged(out, "skipped: ") {
			t.Errorf("no warning:\n%s", out)
		}
		expectKeys(t, bucketKeys(t, client, "sync-test"), before...)
	}
	if files := localFiles(t, dir); len(files) != 3 {
		t.Fatalf("here %+q", files)
	}
	for _, f := range []string{composed, decomposed} {
		expectRemote(t, client, "lf/"+f+"/same.txt", "in "+f)
	}

	writeFile(t, filepath.Join(dir, composed, "b.txt"), "b2")
	os.Remove(filepath.Join(dir, composed, "a.txt"))
	twoWay(t, client, dir, "sync-test:lf", state, true)
	expectRemote(t, client, "lf/"+decomposed+"/b.txt", "b2")
	for _, f := range []string{composed, decomposed} {
		expectRemote(t, client, "lf/"+f+"/same.txt", "in "+f)
	}
	want := slices.DeleteFunc(slices.Clone(before), func(k string) bool { return k == "lf/"+composed+"/a.txt" })
	expectKeys(t, bucketKeys(t, client, "sync-test"), want...)
}

func TestSyncLookAlikeLinks(t *testing.T) {
	dir := t.TempDir()
	oneName(t, dir, composed, decomposed)
	client, _ := newFilesServer(t)
	state := filepath.Join(t.TempDir(), "state")
	putLink := func(key, target string) {
		attrs := apiclient.FileAttrs{Mode: linkMode}
		if _, err := client.PutFileObject(context.Background(), "sync-test", key, strings.NewReader(target), int64(len(target)), "", attrs); err != nil {
			t.Fatal(err)
		}
	}
	putLink("ll/"+composed, "to-composed")
	putLink("ll/"+decomposed, "to-decomposed")
	for range 3 {
		twoWay(t, client, dir, "sync-test:ll", state, true)
		if files, _ := os.ReadDir(dir); len(files) != 1 {
			t.Fatalf("here %v", files)
		}
		expectRemote(t, client, "ll/"+composed, "to-composed")
		expectRemote(t, client, "ll/"+decomposed, "to-decomposed")
	}
}

// A name stored decomposed, with no other like it, is left as it is on both
// sides.
func TestSyncDecomposedName(t *testing.T) {
	client, _ := newFilesServer(t)
	dir := t.TempDir()
	state := filepath.Join(t.TempDir(), "state")
	key := "dn/" + decomposed + "/" + decomposed + ".txt"
	local := filepath.Join(dir, decomposed, decomposed+".txt")
	writeFile(t, local, "here")
	twoWay(t, client, dir, "sync-test:dn", state, true)
	expectKeys(t, bucketKeys(t, client, "sync-test"), "dn/"+decomposed+"/", key)
	putRemote(t, client, "sync-test", key, "there")
	twoWay(t, client, dir, "sync-test:dn", state, true)
	if c := readLocal(t, local); c != "there" {
		t.Errorf("here %q", c)
	}
	expectKeys(t, localFiles(t, dir), decomposed+"/"+decomposed+".txt")
	fresh := t.TempDir()
	if err := runSync(context.Background(), client, "sync-test:dn", fresh, true, false); err != nil {
		t.Fatal(err)
	}
	expectKeys(t, localFiles(t, fresh), decomposed+"/"+decomposed+".txt")
	os.Remove(local)
	twoWay(t, client, dir, "sync-test:dn", state, true)
	if _, ok := remoteContent(t, client, "sync-test", key); ok {
		t.Error("deletion not made in the bucket")
	}
}

// A file renamed only in case is the same file, on both sides.
func TestSyncCaseOnlyRename(t *testing.T) {
	dir := t.TempDir()
	oneName(t, dir, "Readme", "README")
	client, _ := newFilesServer(t)
	state := filepath.Join(t.TempDir(), "state")
	writeFile(t, filepath.Join(dir, "Readme.txt"), "r")
	twoWay(t, client, dir, "sync-test:cr", state, true)
	os.Rename(filepath.Join(dir, "Readme.txt"), filepath.Join(dir, "README.txt"))
	out := twoWay(t, client, dir, "sync-test:cr", state, true)
	if !logged(out, "synced", `"uploaded":0,"downloaded":0`, `"deleted":0`) {
		t.Errorf("something done:\n%s", out)
	}
	// Edited after, it is still the bucket's file.
	writeFile(t, filepath.Join(dir, "README.txt"), "r2")
	twoWay(t, client, dir, "sync-test:cr", state, true)
	expectRemote(t, client, "cr/Readme.txt", "r2")
	// Renamed in the bucket: the content follows, nothing is lost.
	client.DeleteFileObject(context.Background(), "sync-test", "cr/Readme.txt")
	putRemote(t, client, "sync-test", "cr/ReadMe.txt", "r3")
	twoWay(t, client, dir, "sync-test:cr", state, true)
	expectKeys(t, localFiles(t, dir), "README.txt")
	if c := readLocal(t, filepath.Join(dir, "README.txt")); c != "r3" {
		t.Errorf("here %q", c)
	}
	expectKeys(t, bucketKeys(t, client, "sync-test"), "cr/ReadMe.txt")
}

// Names the disk takes for one and knot does not are never written over each
// other: here knot is told that the disk keeps Readme and README apart.
func TestSyncGuardsUnknownLookAlikes(t *testing.T) {
	dir := t.TempDir()
	oneName(t, dir, "Readme", "README")
	client, _ := newFilesServer(t)
	ctx := context.Background()
	remote := map[string]string{
		"g/Readme.txt": "one", "g/README.txt": "two",
		"g/Docs/a.txt": "a", "g/DOCS/a.txt": "A", "g/docs/b.txt": "b",
	}
	for key, c := range remote {
		putRemote(t, client, "sync-test", key, c)
	}
	putFolder(t, client, "g/Docs/")
	putFolder(t, client, "g/DOCS/")
	state := filepath.Join(t.TempDir(), "state")
	sync := func(mode syncMode) string {
		t.Helper()
		var out logBuf
		s := newSyncer(client, syncOptions{mode: mode, dir: dir, bucket: "sync-test", prefix: "g/", del: true, statePath: state, log: out.logger()})
		if err := s.prepare(ctx); err != nil {
			t.Fatal(err)
		}
		s.fold = false
		if mode == modeTwoWay {
			s.base = make(map[string]*baseEntry)
			if err := s.loadBase(s.fullName); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.loadRemote(ctx, true); err != nil {
			t.Fatal(err)
		}
		if err := s.scanLocal(); err != nil {
			t.Fatal(err)
		}
		if err := s.pass(ctx, nil); err != nil {
			t.Fatal(err)
		}
		// What a watcher or the change feed would name is looked at too.
		dirty := map[string]string{"Readme.txt": "Readme.txt", "README.txt": "README.txt", "Docs/a.txt": "Docs/a.txt", "DOCS/a.txt": "DOCS/a.txt", "Docs/": "Docs/", "DOCS/": "DOCS/"}
		ids, _, err := s.gather(ctx, dirty, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.pass(ctx, ids); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	for _, mode := range []syncMode{modeTwoWay, modeTwoWay, modeDown} {
		out := sync(mode)
		if !logged(out, "skipped: ") {
			t.Errorf("no warning:\n%s", out)
		}
		for key, c := range remote {
			expectRemote(t, client, key, c)
		}
		expectKeysWithPrefixIn(t, client, "sync-test", "g/", "g/DOCS/", "g/DOCS/a.txt", "g/Docs/", "g/Docs/a.txt", "g/README.txt", "g/Readme.txt", "g/docs/b.txt")
		for _, f := range localFiles(t, dir) {
			if c := readLocal(t, filepath.Join(dir, f)); c != remote["g/"+f] {
				t.Errorf("%s here holds %q", f, c)
			}
		}
	}
	// Edited here, the one kept is sent as itself.
	i := slices.IndexFunc(localFiles(t, dir), func(f string) bool { return strings.EqualFold(f, "readme.txt") })
	kept := localFiles(t, dir)[i]
	writeFile(t, filepath.Join(dir, kept), "edited")
	remote["g/"+kept] = "edited"
	sync(modeTwoWay)
	for key, c := range remote {
		expectRemote(t, client, key, c)
	}
}

// A copy down does not write one file over another it has just made.
func TestCopyLookAlikes(t *testing.T) {
	for _, pair := range [][2]string{{composed, decomposed}, {"Readme", "README"}} {
		dir := t.TempDir()
		oneName(t, dir, pair[0], pair[1])
		client, _ := newFilesServer(t)
		content := map[string]string{pair[0]: "one", pair[1]: "two", "x/" + pair[0]: "x one", "x/" + pair[1]: "x two", "plain": "p"}
		for name, c := range content {
			putRemote(t, client, "sync-test", "cp/"+name, c)
		}
		// The second time the files are there already, and are replaced.
		for range 2 {
			out, err := capture(t, func() error {
				return runCopy(context.Background(), client, []string{"sync-test:cp/", dir}, true)
			})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, "3 files copied") {
				t.Errorf("reported %q", out)
			}
			files := localFiles(t, dir)
			if len(files) != 3 {
				t.Fatalf("here %+q", files)
			}
			for _, f := range files {
				if c := readLocal(t, filepath.Join(dir, f)); c != content[f] {
					t.Errorf("%+q here holds %q, want %q", f, c, content[f])
				}
			}
		}
	}
}

// Downloads made at once do not write over each other when knot does not know
// that the disk takes their names for one.
func TestSyncGuardsLookAlikesAtOnce(t *testing.T) {
	dir := t.TempDir()
	oneName(t, dir, "Readme", "README")
	client, _ := newFilesServer(t)
	ctx := context.Background()
	for i := range 150 {
		putRemote(t, client, "sync-test", fmt.Sprintf("ao/file%03d", i), "small")
		putRemote(t, client, "sync-test", fmt.Sprintf("ao/FILE%03d", i), "large")
	}
	s := newSyncer(client, syncOptions{mode: modeTwoWay, dir: dir, bucket: "sync-test", prefix: "ao/", statePath: filepath.Join(t.TempDir(), "s"), log: (&logBuf{}).logger()})
	if err := s.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	s.fold = false
	if err := s.loadRemote(ctx, false); err != nil {
		t.Fatal(err)
	}
	// In pairs, so the two of each are fetched at the same moment.
	for i := range 150 {
		if err := s.pass(ctx, []string{fmt.Sprintf("file%03d", i), fmt.Sprintf("FILE%03d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.base) != 150 {
		t.Errorf("%d files taken to be here, want 150", len(s.base))
	}
	for _, f := range localFiles(t, dir) {
		want := "small"
		if strings.HasPrefix(f, "FILE") {
			want = "large"
		}
		if c := readLocal(t, filepath.Join(dir, f)); c != want {
			t.Errorf("%s holds %q", f, c)
		}
	}
}

// rewriteState has the state of a sync kept as an earlier knot did, by the
// path in lower case, with more entries added.
func rewriteState(t *testing.T, state, prefix, dir string, more ...baseEntry) {
	t.Helper()
	open := func() (*recordFile[baseEntry], map[string]baseEntry) {
		f := newRecordFile(state, stateMagic, stateVersion, stateIdentity("tester--sync-test", prefix, dir), baseCodec(prefix))
		held, err := f.load()
		if err != nil || f.otherIdentity != "" {
			t.Fatalf("state: %v %q", err, f.otherIdentity)
		}
		return f, held
	}
	_, held := open()
	old := make(map[string]baseEntry)
	for _, e := range held {
		old[strings.ToLower(strings.TrimPrefix(e.Key, prefix))] = e
	}
	for _, e := range more {
		old[strings.ToLower(strings.TrimPrefix(e.Key, prefix))] = e
	}
	f, _ := open()
	f.update(maps.All(old), func(id string) (baseEntry, bool) { e, ok := old[id]; return e, ok })
	if err := f.save(); err != nil {
		t.Fatal(err)
	}
}

// The state of an earlier knot, by names in lower case, is still that of the
// files here: nothing is deleted or copied for it.
func TestSyncStateOfEarlierKnot(t *testing.T) {
	client, _ := newFilesServer(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oneName(t, dir, "Readme", "README")
	state := filepath.Join(t.TempDir(), "state")
	for _, n := range []string{"Plain.txt", "CAF\u00c9.txt", "Dir E\u0301/Cafe\u0301.txt", "stra\u00dfe", "\u0130stanbul"} {
		writeFile(t, filepath.Join(dir, filepath.FromSlash(n)), "in "+n)
	}
	twoWay(t, client, dir, "sync-test:es", state, true)
	keys, files := bucketKeys(t, client, "sync-test"), localFiles(t, dir)
	rewriteState(t, state, "es/", dir)
	out := twoWay(t, client, dir, "sync-test:es", state, true)
	if !logged(out, "synced", `"uploaded":0,"downloaded":0`, `"deleted":0,"conflicts":0`) {
		t.Errorf("something done:\n%s", out)
	}
	expectKeys(t, bucketKeys(t, client, "sync-test"), keys...)
	expectKeys(t, localFiles(t, dir), files...)
	// And it is known what was synced: a deletion is one.
	os.Remove(filepath.Join(dir, "CAF\u00c9.txt"))
	rewriteState(t, state, "es/", dir)
	twoWay(t, client, dir, "sync-test:es", state, true)
	if _, ok := remoteContent(t, client, "sync-test", "es/CAF\u00c9.txt"); ok {
		t.Error("deletion not made in the bucket")
	}
}

// An earlier knot that took two names for two files, where the disk holds one,
// left a state entry for each. Neither bucket file is changed or deleted.
func TestSyncStateOfEarlierKnotLookAlikes(t *testing.T) {
	for _, then := range []string{"as it was", "first's name", "edited", "deleted"} {
		for _, names := range [][2]string{{composed, decomposed}, {decomposed, composed}} {
			client, _ := newFilesServer(t)
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			oneName(t, dir, composed, decomposed)
			state := filepath.Join(t.TempDir(), "state")
			putRemote(t, client, "sync-test", "el/other", "o")
			putRemote(t, client, "sync-test", "el/"+names[0], "first")
			twoWay(t, client, dir, "sync-test:el", state, true)
			first := *stateEntry(t, state, "el/", dir, "el/"+names[0])
			// The second is downloaded over it, and can have its name.
			putRemote(t, client, "sync-test", "el/"+names[1], "second")
			client.DeleteFileObject(context.Background(), "sync-test", "el/"+names[0])
			if then != "first's name" {
				os.Remove(filepath.Join(dir, names[0]))
			}
			twoWay(t, client, dir, "sync-test:el", state, true)
			putRemote(t, client, "sync-test", "el/"+names[0], "first")
			rewriteState(t, state, "el/", dir, first)

			switch then {
			case "edited":
				writeFile(t, filepath.Join(dir, names[1]), "edited here")
			case "deleted":
				os.Remove(filepath.Join(dir, names[1]))
			}
			for range 2 {
				twoWay(t, client, dir, "sync-test:el", state, true)
				expectRemote(t, client, "el/"+names[0], "first")
				expectRemote(t, client, "el/"+names[1], "second")
			}
			held := make(map[string]bool)
			for _, f := range localFiles(t, dir) {
				held[readLocal(t, filepath.Join(dir, f))] = true
			}
			if then == "edited" && !held["edited here"] || then != "edited" && then != "deleted" && !held["second"] || len(held) > 3 {
				t.Errorf("%s: here %v", then, held)
			}
		}
	}
}

// stateEntry is the entry a state has for a key.
func stateEntry(t *testing.T, state, prefix, dir, key string) *baseEntry {
	t.Helper()
	held, err := newRecordFile(state, stateMagic, stateVersion, stateIdentity("tester--sync-test", prefix, dir), baseCodec(prefix)).load()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range held {
		if e.Key == key {
			return &e
		}
	}
	t.Fatalf("no entry for %+q", key)
	return nil
}
