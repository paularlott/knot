package filestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"
)

// contents is every file below prefix with its content, snapshots aside
// unless prefix is in them.
func contents(t *testing.T, s *Store, bucket, prefix string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for after := ""; ; {
		res, err := s.ListObjects(admin, bucket, prefix, "", after, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range res.Objects {
			if !inSnapshots(o.Key) || inSnapshots(prefix) {
				out[o.Key] = read(t, s, admin, bucket, o.Key)
			}
		}
		if !res.IsTruncated {
			return out
		}
		after = res.Next
	}
}

func take(t *testing.T, s *Store, bucket, path string) *SnapshotInfo {
	t.Helper()
	i, err := s.TakeSnapshot(alice, bucket, path)
	if err != nil {
		t.Fatalf("snapshot of %q: %v", path, err)
	}
	return i
}

func listSnaps(t *testing.T, s *Store, bucket, path string) []*SnapshotInfo {
	t.Helper()
	list, total, _, err := s.ListSnapshots(alice, bucket, path, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != len(list) {
		t.Errorf("listed %d of %d", len(list), total)
	}
	return list
}

func snapIds(list []*SnapshotInfo) []string {
	out := []string{}
	for _, i := range list {
		out = append(out, i.Id)
	}
	return out
}

func TestSplitSnapshotKey(t *testing.T) {
	const n = "2026-12-24T020000Z-u3f9a1c"
	for key, want := range map[string][2]string{
		".snapshots/" + n + "/a":                {n, ""},
		".snapshots/" + n + "/":                 {n, ""},
		".snapshots/src/" + n + "/app/a":        {"src/" + n, "src"},
		".snapshots/src/app/" + n + "/a":        {"src/app/" + n, "src/app"},
		".snapshots/src/" + n + "/x/" + n + "/": {"src/" + n, "src"},
		".snapshots/" + n:                       {"", ""}, // a file of that name
		".snapshots/src/a":                      {"", ""},
		"src/" + n + "/a":                       {"", ""},
		".snapshots":                            {"", ""},
	} {
		if id, path := splitSnapshotKey(key); id != want[0] || path != want[1] {
			t.Errorf("%s: %q %q, want %q", key, id, path, want)
		}
	}
	if strings.ContainsAny(n, `<>:"\|?*`) {
		t.Error("the name is not one Windows takes")
	}
}

func TestManagedSnapshotTakeAndList(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "src")
	mustCreate(t, s, alice, "dst")
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	put(t, s, alice, "src", "top", "top")
	put(t, s, alice, "src", "app/", "")
	put(t, s, alice, "src", "app/a", "aa")
	put(t, s, alice, "src", "app/web/b", "bbb")
	put(t, s, alice, "src", ".snapshots-mine/x", "beside it")

	app := take(t, s, "src", "/app/")
	again := take(t, s, "src", "app") // the same second
	now = now.Add(time.Minute)
	web := take(t, s, "src", "app/web")
	now = now.Add(time.Minute)
	whole := take(t, s, "src", "")

	if app.Id == again.Id || !strings.HasPrefix(app.Id, "app/2026-12-24T020000Z-u") || app.Path != "app" || web.Path != "app/web" || whole.Path != "" {
		t.Errorf("ids %q %q %q %q", app.Id, again.Id, web.Id, whole.Id)
	}
	if app.Files != 2 || app.Folders != 1 || app.Bytes != 5 || app.By != "alice" || app.Kind != SnapshotByUser {
		t.Errorf("snapshot %+v", app)
	}
	// The whole bucket holds no snapshots, and what is named much like them.
	want := map[string]string{}
	for k, v := range contents(t, s, "src", "") {
		want[whole.Folder()+k] = v
	}
	got := contents(t, s, "src", whole.Folder())
	manifest := got[whole.Folder()+SnapshotManifest]
	delete(got, whole.Folder()+SnapshotManifest)
	if !reflect.DeepEqual(got, want) || len(got) != 5 {
		t.Errorf("whole bucket snapshot holds %v, want %v", got, want)
	}
	var m Snapshot
	if json.Unmarshal([]byte(manifest), &m); m.SourceBucket != "src" || m.Kind != SnapshotByUser || m.By != "alice" {
		t.Errorf("manifest %s", manifest)
	}

	list := listSnaps(t, s, "src", "")
	if len(list) != 4 || list[0].Id != whole.Id || list[1].Id != web.Id {
		t.Errorf("listed %v", snapIds(list))
	}
	if got := list[1]; !got.Complete || got.Files != 1 || got.Bytes != 3 || got.SourceBucket != "src" || got.SourcePath != "app/web" || !got.TakenAt.Equal(web.TakenAt) {
		t.Errorf("listed as %+v", got)
	}
	if list := listSnaps(t, s, "src", "app"); len(list) != 3 {
		t.Errorf("of app and below: %v", snapIds(list))
	}
	if list := listSnaps(t, s, "src", "app/web"); len(list) != 1 {
		t.Errorf("of app/web: %v", snapIds(list))
	}
	if list := listSnaps(t, s, "src", "ap"); len(list) != 0 {
		t.Errorf("of a folder whose name only starts the same: %v", snapIds(list))
	}
	s.mu.RLock()
	exact, _ := s.snapshotsLocked(bid(s, "src"), "app", false)
	s.mu.RUnlock()
	if len(exact) != 2 {
		t.Errorf("of app alone: %v", snapIds(exact))
	}

	// Pages, one following a snapshot since deleted.
	page, total, next, err := s.ListSnapshots(alice, "src", "", "", 2)
	if err != nil || total != 4 || len(page) != 2 || next == "" {
		t.Fatalf("page %v of %d, %q: %v", snapIds(page), total, next, err)
	}
	if _, err := s.DeleteSnapshot(alice, "src", web.Id); err != nil {
		t.Fatal(err)
	}
	rest, total, next, err := s.ListSnapshots(alice, "src", "", next, 2)
	if err != nil || total != 3 || next != "" || len(rest) != 2 || rest[0].Path != "app" || rest[1].Path != "app" {
		t.Errorf("second page %v of %d, %q: %v", snapIds(rest), total, next, err)
	}

	// An ordinary snapshot of the whole bucket elsewhere leaves them out, and
	// one can still be copied out.
	snap, err := s.SnapshotFolder(alice, "src", "", "dst", "all")
	if err != nil || snap.Files != 4 || snap.Folders != 1 {
		t.Errorf("whole bucket elsewhere: %+v, %v", snap, err)
	}
	if o, _ := s.HeadObject(alice, "dst", "all/"+SnapshotManifest); o == nil || o.Meta[snapshotMetaKey] != "" {
		t.Errorf("an ordinary snapshot's manifest: %+v", o)
	}
	if _, err := s.SnapshotFolder(alice, "src", SnapshotRoot+app.Id, "dst", "app"); err != nil {
		t.Errorf("copying a snapshot out: %v", err)
	}
	if _, err := s.SnapshotFolder(alice, "src", "", "src", "all"); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("an ordinary snapshot of a bucket into itself: %v", err)
	}
}

func TestManagedSnapshotRefusals(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "src")
	put(t, s, alice, "src", "file", "f")
	put(t, s, alice, "src", "bare/", "")
	put(t, s, alice, "src", "deep/"+strings.Repeat("x", 1015), "x")
	put(t, s, alice, "src", "2026-12-24T020000Z-u3f9a1c/a", "a")
	n := len(contents(t, s, "src", ""))
	for path, want := range map[string]error{
		"gone":                         ErrSnapshotEmpty,
		"bare":                         ErrSnapshotEmpty,
		"file":                         ErrSnapshotEmpty,
		"deep":                         ErrInvalidKey,
		"a/../b":                       ErrSnapshotPath,
		".snapshots":                   ErrSnapshotPath,
		".snapshots/x":                 ErrSnapshotPath,
		"2026-12-24T020000Z-u3f9a1c":   ErrSnapshotPath,
		"2026-12-24T020000Z-u3f9a1c/b": ErrSnapshotPath,
	} {
		if _, err := s.TakeSnapshot(alice, "src", path); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", path, err, want)
		}
	}
	if len(contents(t, s, "src", "")) != n || len(contents(t, s, "src", ".snapshots/")) != 0 {
		t.Error("a refused snapshot left files")
	}
	for _, id := range []string{"", "x", "file", "gone/2026-12-24T020000Z-u3f9a1c", ".snapshots"} {
		if _, err := s.DeleteSnapshot(alice, "src", id); !errors.Is(err, ErrNoSuchSnapshot) {
			t.Errorf("delete %q: %v", id, err)
		}
		if _, err := s.RestoreSnapshot(alice, "src", id); !errors.Is(err, ErrNoSuchSnapshot) {
			t.Errorf("restore %q: %v", id, err)
		}
	}
}

// Nothing but the managed snapshots' own functions changes .snapshots.
func TestSnapshotsReadOnly(t *testing.T) {
	grace := contentGrace
	contentGrace = time.Hour
	defer func() { contentGrace = grace }()
	s := newStore(t)
	mustCreate(t, s, alice, "src")
	mustCreate(t, s, alice, "dst")
	put(t, s, alice, "src", "app/a", "aa")
	gone := put(t, s, alice, "src", "gone", "held")
	s.DeleteObject(alice, "src", "gone")
	snap := take(t, s, "src", "app")
	in := snap.Folder() + "a"

	parts := func(key string) error { // an upload begun before knot kept snapshots
		id, err := s.CreateMultipart(alice, "src", "up", PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		dir, _ := s.uploadDir(id)
		up, _ := readUpload(dir)
		up.Key = key
		data, _ := json.Marshal(up)
		os.WriteFile(filepath.Join(dir, "upload.json"), data, 0600)
		if _, err := s.UploadPart(alice, "src", key, id, 1, strings.NewReader("x"), 1, "", nil); !errors.Is(err, ErrSnapshotReadOnly) {
			t.Errorf("part of an upload: %v", err)
		}
		_, err = s.CompleteUpload(alice, "src", key, id, []CompletedPart{{Number: 1}}, PutOptions{})
		if _, err2 := s.CompleteMultipart(alice, "src", key, id, []CompletedPart{{Number: 1}}, ""); !errors.Is(err2, ErrSnapshotReadOnly) {
			t.Errorf("completing an S3 upload: %v", err2)
		}
		if err := s.AbortMultipart(alice, "src", key, id); err != nil {
			t.Errorf("abort: %v", err)
		}
		return err
	}
	for _, p := range []*Principal{alice, admin} {
		for name, try := range map[string]func(key string) error{
			"put": func(k string) error {
				_, err := s.PutObject(p, "src", k, strings.NewReader("x"), PutOptions{Size: 1})
				return err
			},
			"check":     func(k string) error { return s.CheckPut(p, "src", k, 1) },
			"reuse":     func(k string) error { _, err := s.ReuseObject(p, "src", k, gone.SHA256, PutOptions{}); return err },
			"multipart": func(k string) error { _, err := s.CreateMultipart(p, "src", k, PutOptions{}); return err },
			"parts":     parts,
			"copy in":   func(k string) error { _, err := s.CopyObject(p, "src", "app/a", "src", k, nil); return err },
			"attributes": func(k string) error {
				_, err := s.CopyObject(p, "src", in, "src", in, &PutOptions{Meta: map[string]string{"mode": "100600"}})
				return err
			},
			"move in":  func(k string) error { _, err := s.MoveObjects(p, "src", "app/a", k, true); return err },
			"move out": func(k string) error { _, err := s.MoveObjects(p, "src", k, "elsewhere", true); return err },
			"snapshot in": func(k string) error {
				_, err := s.SnapshotFolder(p, "src", "app", "src", k)
				return err
			},
			"move all": func(string) error { _, err := s.MoveObjects(p, "src", ".snapshots", "old", true); return err },
			"delete":   func(string) error { return s.DeleteObject(p, "src", in) },
			"delete manifest": func(string) error {
				return s.DeleteObjectIf(p, "src", snap.Folder()+SnapshotManifest, "")
			},
		} {
			for _, k := range []string{in, snap.Folder() + "new", ".snapshots/x", ".snapshots"} {
				if err := try(k); !errors.Is(err, ErrSnapshotReadOnly) || !errors.Is(err, ErrAccessDenied) {
					t.Errorf("%s %s: %v", name, k, err)
				}
			}
		}
	}
	if got := contents(t, s, "src", snap.Folder()); len(got) != 2 || got[in] != "aa" {
		t.Errorf("snapshot now holds %v", got)
	}
	if got := contents(t, s, "src", ""); len(got) != 1 {
		t.Errorf("bucket now holds %v", got)
	}

	// Copying out works, as does replication, and removing what was in the
	// folder before knot kept snapshots there.
	if _, err := s.CopyObject(bobWith(t, s, "src"), "src", in, "src", "app/back", nil); err != nil {
		t.Errorf("copy out: %v", err)
	}
	old := gone.clone()
	old.Key, old.UpdatedAt = ".snapshots/mine/old", old.UpdatedAt+1
	inside := old.clone()
	inside.Key = snap.Folder() + "b"
	s.Merge(nil, []*Object{old})
	if n, err := s.RestoreObjects([]*Object{inside}); n != 1 || err != nil {
		t.Errorf("restoring a backup: %d, %v", n, err)
	}
	if err := s.DeleteObject(alice, "src", ".snapshots/mine/old"); err != nil {
		t.Errorf("deleting an old file: %v", err)
	}
	if len(listSnaps(t, s, "src", "")) != 1 {
		t.Error("the old file is listed as a snapshot")
	}
	if err := s.DeleteBucket(alice, "src", true); err != nil {
		t.Errorf("deleting the bucket: %v", err)
	}
}

func bobWith(t *testing.T, s *Store, bucket string) *Principal {
	t.Helper()
	if _, err := s.SetGrant(alice, bucket, Grant{Type: GrantUser, Id: "bob", Access: GrantWrite}); err != nil {
		t.Fatal(err)
	}
	return bob
}

func TestManagedSnapshotPermissions(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "src")
	put(t, s, alice, "src", "app/a", "aa")
	snap := take(t, s, "src", "app")
	bobWith(t, s, "src")
	s.SetGrant(alice, "src", Grant{Type: GrantUser, Id: "dave", Access: GrantRead})
	inSpace := *alice
	inSpace.Limit = func(string) int { return AccessOwner }

	for name, c := range map[string]struct {
		p                   *Principal
		list, write, manage error
	}{
		"owner":        {alice, nil, nil, nil},
		"manager":      {admin, nil, nil, nil},
		"writer":       {bob, nil, nil, ErrAccessDenied},
		"limited":      {&inSpace, nil, nil, ErrAccessDenied},
		"reader":       {dave, nil, ErrAccessDenied, ErrAccessDenied},
		"someone else": {carol, ErrNoSuchBucket, ErrNoSuchBucket, ErrNoSuchBucket},
	} {
		check := func(what string, err, want error) {
			t.Helper()
			if !errors.Is(err, want) {
				t.Errorf("%s %s: %v, want %v", name, what, err, want)
			}
		}
		_, _, _, err := s.ListSnapshots(c.p, "src", "", "", 0)
		check("lists", err, c.list)
		_, err = s.SnapshotSchedules(c.p, "src")
		check("lists schedules", err, c.list)
		mine, err := s.TakeSnapshot(c.p, "src", "app")
		check("takes", err, c.write)
		_, err = s.RestoreSnapshot(c.p, "src", snap.Id)
		check("restores", err, c.write)
		id := snap.Id
		if mine != nil {
			id = mine.Id
		}
		_, err = s.DeleteSnapshot(c.p, "src", id)
		check("deletes", err, c.manage)
		_, err = s.SetSnapshotSchedule(c.p, "src", "app", EveryDay, 7)
		check("schedules", err, c.manage)
		s.SetSnapshotSchedule(alice, "src", "app", EveryDay, 7)
		check("unschedules", s.RemoveSnapshotSchedule(c.p, "src", "app"), c.manage)
	}
}

func TestDeleteSnapshot(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "src")
	for i := range writeChunk + 20 {
		put(t, s, alice, "src", fmt.Sprintf("app/%04d", i), "x")
	}
	one, two := take(t, s, "src", "app"), take(t, s, "src", "app")

	// Part way, it is there to be deleted again, and not to be restored.
	var writes atomic.Int32
	afterApply = func() {
		if writes.Add(1) == 2 {
			i, err := s.getSnapshotLocked(bid2(s, "src"), one.Id)
			if err != nil || i.Complete {
				t.Errorf("part way through: %+v, %v", i, err)
			}
		}
	}
	_, err := s.DeleteSnapshot(alice, "src", "/"+one.Id+"/")
	afterApply = nil
	if err != nil {
		t.Fatal(err)
	}
	if list := listSnaps(t, s, "src", ""); len(list) != 1 || list[0].Id != two.Id {
		t.Errorf("left %v", snapIds(list))
	}
	if n := len(contents(t, s, "src", one.Folder())); n != 0 {
		t.Errorf("%d files left", n)
	}
	if _, err := s.DeleteSnapshot(alice, "src", one.Id); !errors.Is(err, ErrNoSuchSnapshot) {
		t.Errorf("deleting it again: %v", err)
	}
	if u := s.Usage("alice"); u.Objects != 2*(writeChunk+20)+1 {
		t.Errorf("usage %+v", u)
	}

	// One never finished, as a server that stopped leaves it.
	left := SnapshotRoot + "app/2026-12-24T020000Z-u3f9a1c"
	if _, _, _, err := s.snapshotOnce(alice, "src", "app", "src", left, 0, &Snapshot{Kind: SnapshotByUser}); err != nil {
		t.Fatal(err)
	}
	list := listSnaps(t, s, "src", "")
	if len(list) != 2 || list[1].Complete || list[1].Kind != SnapshotByUser || list[1].TakenAt.Hour() != 2 {
		t.Fatalf("unfinished snapshot listed as %+v", list[1])
	}
	if _, err := s.RestoreSnapshot(alice, "src", list[1].Id); !errors.Is(err, ErrSnapshotIncomplete) {
		t.Errorf("restoring it: %v", err)
	}
	if _, err := s.DeleteSnapshot(alice, "src", list[1].Id); err != nil {
		t.Errorf("deleting it: %v", err)
	}
	if len(listSnaps(t, s, "src", "")) != 1 || len(contents(t, s, "src", left)) != 0 {
		t.Error("the unfinished snapshot is still there")
	}
}

// bid2 is bid for a caller that holds the store's lock.
func bid2(s *Store, name string) string { return s.byName[name] }

func TestRestoreSnapshot(t *testing.T) {
	for _, path := range []string{"app", ""} {
		t.Run("path "+path, func(t *testing.T) {
			s := newStore(t)
			mustCreate(t, s, alice, "src")
			put(t, s, alice, "src", "app/", "")
			for _, k := range []string{"app/same", "app/changed", "app/removed", "app/sub/removed", "app/mode"} {
				put(t, s, alice, "src", k, "was "+k)
			}
			put(t, s, alice, "src", "app/empty/", "")
			put(t, s, alice, "src", "apple", "beside")
			want := contents(t, s, "src", "")
			snap := take(t, s, "src", path)
			other := take(t, s, "src", "app/sub")
			same, _ := s.HeadObject(alice, "src", "app/same")
			mode, _ := s.HeadObject(alice, "src", "app/mode")

			put(t, s, alice, "src", "app/changed", "now")
			put(t, s, alice, "src", "app/added", "new")
			put(t, s, alice, "src", "app/new/", "")
			s.DeleteObject(alice, "src", "app/removed")
			s.DeleteObject(alice, "src", "app/sub/removed")
			s.DeleteObject(alice, "src", "app/empty/")
			s.CopyObject(alice, "src", "app/mode", "src", "app/mode", &PutOptions{Meta: map[string]string{"mode": "100755"}})
			before := contents(t, s, "src", "")

			res, err := s.RestoreSnapshot(alice, "src", snap.Id)
			if err != nil {
				t.Fatal(err)
			}
			if got := contents(t, s, "src", ""); !reflect.DeepEqual(got, want) {
				t.Errorf("restored to %v\nwant %v", got, want)
			}
			if res.Written != 5 || res.Removed != 2 || res.Kept != 0 || res.Snapshot.Id != snap.Id {
				t.Errorf("result %+v", res)
			}
			// What did not differ was not touched; what did is as it was.
			if o, _ := s.HeadObject(alice, "src", "app/same"); o.UpdatedAt != same.UpdatedAt {
				t.Error("an unchanged file was written")
			}
			if o, _ := s.HeadObject(alice, "src", "app/mode"); !sameFile(o, mode) {
				t.Errorf("attributes not restored: %+v, was %+v", o, mode)
			}
			if res.Before == nil || res.Before.Kind != SnapshotByRestore || res.Before.By != "alice" || res.Before.Path != path {
				t.Fatalf("before %+v", res.Before)
			}
			if len(listSnaps(t, s, "src", "")) != 3 || len(contents(t, s, "src", other.Folder())) != 2 {
				t.Error("snapshots did not survive the restore")
			}

			// Already as the snapshot: nothing to do, or to snapshot.
			if res, err := s.RestoreSnapshot(alice, "src", snap.Id); err != nil || res.Before != nil || res.Written+res.Removed != 0 {
				t.Errorf("restoring again: %+v, %v", res, err)
			}
			// And back.
			if _, err := s.RestoreSnapshot(alice, "src", res.Before.Id); err != nil {
				t.Fatal(err)
			}
			if got := contents(t, s, "src", ""); !reflect.DeepEqual(got, before) {
				t.Errorf("going back gave %v\nwant %v", got, before)
			}

			// Into a folder emptied, there is nothing to snapshot first.
			for k := range contents(t, s, "src", folderPrefix(path)) {
				s.DeleteObject(alice, "src", k)
			}
			n := len(listSnaps(t, s, "src", ""))
			if res, err := s.RestoreSnapshot(alice, "src", snap.Id); err != nil || res.Before != nil || res.Written == 0 {
				t.Errorf("into an empty folder: %+v, %v", res, err)
			}
			if got := contents(t, s, "src", "app/"); got["app/removed"] != "was app/removed" || len(listSnaps(t, s, "src", "")) != n {
				t.Errorf("into an empty folder gave %v", got)
			}
			if rep, err := s.Fsck(t.Context(), FsckOptions{Deep: true}); err != nil || rep.Unresolved() != 0 {
				t.Errorf("fsck: %+v, %v", rep, err)
			}
		})
	}
}

// Writes made while a restore runs are kept, as if made just after it.
func TestRestoreKeepsLaterWrites(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "src")
	for _, k := range []string{"changed", "both", "removed", "gone"} {
		put(t, s, alice, "src", "app/"+k, "was")
	}
	snap := take(t, s, "src", "app")
	put(t, s, alice, "src", "app/changed", "now")
	put(t, s, alice, "src", "app/both", "now")
	put(t, s, alice, "src", "app/added", "now")
	put(t, s, alice, "src", "app/added2", "now")
	s.DeleteObject(alice, "src", "app/removed")
	s.DeleteObject(alice, "src", "app/gone")
	beforeRestoreWrite = func() {
		put(t, s, alice, "src", "app/both", "later")
		put(t, s, alice, "src", "app/removed", "later")
		put(t, s, alice, "src", "app/added2", "later")
		put(t, s, alice, "src", "app/new", "later")
	}
	defer func() { beforeRestoreWrite = nil }()
	res, err := s.RestoreSnapshot(alice, "src", snap.Id)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"app/changed": "was", "app/gone": "was", "app/both": "later", "app/removed": "later", "app/added2": "later", "app/new": "later"}
	if got := contents(t, s, "src", ""); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if res.Written != 2 || res.Removed != 1 || res.Kept != 3 {
		t.Errorf("result %+v", res)
	}
	if got := read(t, s, alice, "src", res.Before.Folder()+"both"); got != "now" {
		t.Errorf("what was replaced reads %q", got)
	}
}

// Files change, and two snapshots are restored at once, over and over: no
// version of a file is ever lost that a snapshot or the folder does not have.
func TestRestoresAndWritesAtOnce(t *testing.T) {
	// Content replaced is held a while, as a server does, so a snapshot can
	// share it.
	grace := contentGrace
	contentGrace = time.Hour
	defer func() { contentGrace = grace }()
	s := newStore(t)
	mustCreate(t, s, alice, "src")
	fill := func(v string) {
		for i := range 40 {
			put(t, s, alice, "src", fmt.Sprintf("app/%02d", i), v)
		}
	}
	fill("one")
	one := take(t, s, "src", "app")
	fill("two")
	two := take(t, s, "src", "app")

	var wg sync.WaitGroup
	for _, id := range []string{one.Id, two.Id, one.Id, two.Id} {
		wg.Go(func() {
			if _, err := s.RestoreSnapshot(alice, "src", id); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	// Restores take turns, so the folder is one snapshot or the other.
	values := map[string]int{}
	for _, v := range contents(t, s, "src", "app/") {
		values[v]++
	}
	if len(values) != 1 || values["one"]+values["two"] != 40 {
		t.Errorf("after restores at once: %v", values)
	}

	stop := make(chan struct{})
	last := map[string]string{}
	wg.Go(func() {
		for n := 0; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			k, v := fmt.Sprintf("app/w%d", rand.IntN(5)), fmt.Sprint("write ", n)
			put(t, s, alice, "src", k, v)
			last[k] = v
		}
	})
	for i := range 6 {
		if _, err := s.RestoreSnapshot(alice, "src", []string{one.Id, two.Id}[i%2]); err != nil {
			t.Error(err)
		}
	}
	close(stop)
	wg.Wait()
	have := map[string]bool{}
	for k, v := range contents(t, s, "src", "app/") {
		have[k+"="+v] = true
	}
	for k, v := range contents(t, s, "src", SnapshotRoot+"app/") {
		if id, _ := splitSnapshotKey(k); id != "" {
			have["app/"+strings.TrimPrefix(k, SnapshotRoot+id+"/")+"="+v] = true
		}
	}
	for k, v := range last {
		if !have[k+"="+v] {
			t.Errorf("the last write of %s, %q, is nowhere", k, v)
		}
	}
}

func TestManagedSnapshotQuota(t *testing.T) {
	var limit atomic.Int64
	s := openStore(t, t.TempDir(), func(string) (int64, error) { return limit.Load(), nil })
	t.Cleanup(s.Close)
	mustCreate(t, s, alice, "src")
	put(t, s, alice, "src", "app/a", strings.Repeat("a", 20000))
	put(t, s, alice, "src", "app/b", strings.Repeat("b", 20000))
	snap := take(t, s, "src", "app") // 80 KB with it
	put(t, s, alice, "src", "app/a", strings.Repeat("c", 30000))
	s.DeleteObject(alice, "src", "app/b")
	all := func() map[string]string {
		m := contents(t, s, "src", "")
		for k, v := range contents(t, s, "src", SnapshotRoot) {
			m[k] = v
		}
		return m
	}
	before, used := all(), s.Usage("alice").UsedBytes

	// The snapshot of the folder first, 30 KB, would fit; the folder restored,
	// 10 KB larger, then would not.
	limit.Store(used + 35000)
	if _, err := s.RestoreSnapshot(alice, "src", snap.Id); !errors.Is(err, ErrQuotaExceeded) {
		t.Errorf("restore without room: %v", err)
	}
	limit.Store(used + 1000)
	if _, err := s.TakeSnapshot(alice, "src", "app"); !errors.Is(err, ErrQuotaExceeded) {
		t.Errorf("snapshot without room: %v", err)
	}
	if got := all(); !reflect.DeepEqual(got, before) || s.Usage("alice").UsedBytes != used {
		t.Error("a refusal changed files")
	}

	// Room taken as the restore begins: the snapshot it took goes too.
	limit.Store(used + 45000)
	defer func() { beforeRestoreWrite = nil }()
	beforeRestoreWrite = func() {
		mustCreate(t, s, alice, "more")
		put(t, s, alice, "more", "x", strings.Repeat("x", 14000))
	}
	if _, err := s.RestoreSnapshot(alice, "src", snap.Id); !errors.Is(err, ErrQuotaExceeded) {
		t.Errorf("restore losing its room: %v", err)
	}
	beforeRestoreWrite = nil
	if got := all(); !reflect.DeepEqual(got, before) {
		t.Error("a restore that lost its room changed files")
	}
	s.DeleteObject(alice, "more", "x")
	if _, err := s.RestoreSnapshot(alice, "src", snap.Id); err != nil {
		t.Errorf("restore with room: %v", err)
	}
}

// A restore that fails part way says so, and the snapshot it took first goes
// back.
func TestRestoreStopsPartWay(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "src")
	n := writeChunk + 50
	for i := range n {
		put(t, s, alice, "src", fmt.Sprintf("app/%04d", i), fmt.Sprint("was ", i))
	}
	snap := take(t, s, "src", "app")
	for i := range n {
		put(t, s, alice, "src", fmt.Sprintf("app/%04d", i), "now")
	}
	put(t, s, alice, "src", "app/added", "now")
	before := contents(t, s, "src", "")
	// The snapshot's last file goes, as deleted by another server.
	beforeRestoreWrite = func() {
		o, _ := s.HeadObject(alice, "src", fmt.Sprintf("%s%04d", snap.Folder(), n-1))
		o.IsDeleted, o.UpdatedAt = true, o.UpdatedAt+1<<40
		s.Merge(nil, []*Object{o})
	}
	_, err := s.RestoreSnapshot(alice, "src", snap.Id)
	beforeRestoreWrite = nil
	var stopped *RestoreStopped
	if !errors.As(err, &stopped) || stopped.Before == "" || !strings.Contains(err.Error(), stopped.Before) {
		t.Fatalf("got %v", err)
	}
	got := contents(t, s, "src", "")
	if len(got) != len(before) || got["app/0000"] != "was 0" || got["app/added"] != "now" {
		t.Errorf("part way it holds %d files", len(got))
	}
	// It is not whole now, so can't be restored again.
	if _, err := s.RestoreSnapshot(alice, "src", snap.Id); !errors.Is(err, ErrSnapshotIncomplete) {
		t.Errorf("restoring a snapshot with a file missing: %v", err)
	}
	if _, err := s.RestoreSnapshot(alice, "src", stopped.Before); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, s, "src", ""); !reflect.DeepEqual(got, before) {
		t.Error("the snapshot taken first did not bring the folder back")
	}
}

// Making and deleting a snapshot is reported as one change, not thousands.
func TestSnapshotChangeReports(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	s, err := Open(Config{Dir: t.TempDir(), Changed: func(changes []BucketChanges) {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range changes {
			if c.Files == nil {
				seen["whole bucket"] = true
			}
			for _, f := range c.Files {
				seen[f.Key] = true
			}
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	mustCreate(t, s, alice, "src")
	for i := range changeMaxKeys + 10 {
		put(t, s, alice, "src", fmt.Sprintf("app/%d", i), "x")
	}
	time.Sleep(changeDebounce + 100*time.Millisecond)
	mu.Lock()
	clear(seen)
	mu.Unlock()
	i := take(t, s, "src", "app")
	s.DeleteSnapshot(alice, "src", i.Id)
	waitFor(t, "a report", func() bool { mu.Lock(); defer mu.Unlock(); return len(seen) > 0 })
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || !seen[i.Folder()] {
		t.Errorf("reported %v", seen)
	}
}

func TestSnapshotListingSpeed(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	s, err := Open(Config{Dir: t.TempDir(), NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	mustCreate(t, s, alice, "src")
	sha := put(t, s, alice, "src", "seed", "x")
	var recs []*Object
	for i := range 5000 {
		o := sha.clone()
		o.Key = fmt.Sprintf("app/%d/%04d", i%50, i)
		recs = append(recs, o)
	}
	s.Merge(nil, recs)
	var last *SnapshotInfo
	for range 50 {
		last = take(t, s, "src", "app")
	}
	// One just deleted leaves the records of its deletion to step over.
	if _, err := s.DeleteSnapshot(alice, "src", last.Id); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if n := len(listSnaps(t, s, "src", "")); n != 49 {
		t.Errorf("listed %d", n)
	}
	took := time.Since(start)
	start = time.Now()
	s.db.View(func(txn *badger.Txn) error { _, err := s.readFolder(txn, bid(s, "src"), SnapshotRoot); return err })
	t.Logf("listed in %v; reading every record takes %v", took, time.Since(start))
	if took > 250*time.Millisecond {
		t.Errorf("listing took %v", took)
	}
}
