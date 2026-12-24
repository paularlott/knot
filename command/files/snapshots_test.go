package command_files

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/middleware"
)

// snapshotClient is a client of newFilesServer's store that also has the
// managed snapshot routes.
func snapshotClient(t *testing.T) *apiclient.ApiClient {
	t.Helper()
	return snapshotClientAs(t, adminUser, nil)
}

// snapshotClientAs is snapshotClient for a user, with before, if given,
// called ahead of every request.
func snapshotClientAs(t *testing.T, user *model.User, before func(r *http.Request)) *apiclient.ApiClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/files/snapshots/{bucket}", api.HandleListFileSnapshots)
	mux.HandleFunc("POST /api/files/snapshots/{bucket}", api.HandleTakeFileSnapshot)
	mux.HandleFunc("POST /api/files/snapshots/{bucket}/restore", api.HandleRestoreFileSnapshot)
	mux.HandleFunc("DELETE /api/files/snapshots/{bucket}", api.HandleDeleteFileSnapshot)
	mux.HandleFunc("GET /api/files/list/{bucket}", api.HandleListFileObjects)
	mux.HandleFunc("DELETE /api/files/objects/{bucket}/{key...}", api.HandleDeleteFileObject)
	srv := httptest.NewServer(middleware.KnotVersion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if before != nil {
			before(r)
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), "user", user)))
	})))
	t.Cleanup(srv.Close)
	client, err := apiclient.NewClient(srv.URL, "token", true)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestManagedSnapshots(t *testing.T) {
	client, _ := newFilesServer(t)
	snaps := snapshotClient(t)
	ctx := context.Background()
	putRemote(t, client, "sync-test", "proj/a", "one")
	putRemote(t, client, "sync-test", "top", "top")

	for _, from := range []string{"sync-test:proj/", "sync-test:"} {
		if err := runTakeSnapshot(ctx, snaps, from); err != nil {
			t.Fatal(err)
		}
	}
	list := func(folder string) []apiclient.FileManagedSnapshot {
		t.Helper()
		_, l, err := listSnapshots(ctx, snaps, folder)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	of := list("sync-test:proj")
	if len(of) != 1 || of[0].Path != "proj" || len(list("sync-test:")) != 2 {
		t.Fatalf("listed %+v", of)
	}

	putRemote(t, client, "sync-test", "proj/a", "two")
	if err := runRestoreSnapshot(ctx, snaps, "sync-test:"+of[0].Id); err != nil {
		t.Fatal(err)
	}
	if c, _ := remoteContent(t, client, "sync-test", "proj/a"); c != "one" {
		t.Errorf("restored to %q", c)
	}
	// By its folder too.
	if err := runDeleteSnapshot(ctx, snaps, "sync-test:"+of[0].Folder); err != nil {
		t.Fatal(err)
	}
	if n := len(list("sync-test:")); n != 2 { // the whole bucket's, and the restore's
		t.Errorf("%d snapshots left", n)
	}

	for want, err := range map[string]error{
		"not a pattern":      runTakeSnapshot(ctx, snaps, "sync-test:proj/*"),
		"not a bucket path":  runTakeSnapshot(ctx, snaps, "./local"),
		"is empty":           runTakeSnapshot(ctx, snaps, "sync-test:gone"),
		"give the snapshot":  runDeleteSnapshot(ctx, snaps, "sync-test:"),
		"snapshot not found": runRestoreSnapshot(ctx, snaps, "sync-test:"+of[0].Id),
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want an error containing %q", err, want)
		}
	}
}

// A command on a whole bucket is on its own files, not its snapshots.
func TestWholeBucketLeavesSnapshots(t *testing.T) {
	client, store := newFilesServer(t)
	testBucket(t, store, "other")
	ctx := context.Background()
	for _, k := range []string{".a", ".snapshots-mine/x", "proj/a", "top"} {
		putRemote(t, client, "sync-test", k, k)
	}
	p, _ := filestore.PrincipalFor(adminUser)
	snap, err := store.TakeSnapshot(p, "tester--sync-test", "")
	if err != nil {
		t.Fatal(err)
	}

	keys := func(path string) (out []string) {
		t.Helper()
		loc, _ := requireRemote(path)
		files, _, err := remoteSources(ctx, client, loc, true, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			out = append(out, f.key)
		}
		return out
	}
	want := []string{".a", ".snapshots-mine/x", "proj/a", "top"}
	if got := keys("sync-test:"); !reflect.DeepEqual(got, want) {
		t.Errorf("the whole bucket is %v, want %v", got, want)
	}
	if got := keys("sync-test:*"); !reflect.DeepEqual(got, want) {
		t.Errorf("everything in it is %v, want %v", got, want)
	}
	if got := keys("sync-test:" + snap.Folder()); len(got) != 5 {
		t.Errorf("the snapshot is %v", got)
	}

	// More snapshots than a page of the listing: they are passed over.
	for i := range 1100 {
		putRemoteDirect(t, store, p, "many/"+strings.Repeat("0", i%7)+string(rune('a'+i%26))+strings.Repeat("x", i/26))
	}
	if _, err := store.TakeSnapshot(p, "tester--sync-test", "many"); err != nil {
		t.Fatal(err)
	}
	if got := keys("sync-test:"); len(got) < 1000 || got[len(got)-1] != "top" || got[1] != ".snapshots-mine/x" {
		t.Errorf("with many, %d files, %v", len(got), got[:2])
	}

	mustCopy(t, client, true, "sync-test:"+snap.Folder()+"proj", "other:out/")
	expectKeysWithPrefixIn(t, client, "other", "out/", "out/a")
	if err := runMove(ctx, client, []string{"sync-test:" + snap.Folder() + "proj", "other:out2"}, false); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("moving a snapshot's files: %v", err)
	}
}

func putRemoteDirect(t *testing.T, store *filestore.Store, p *filestore.Principal, key string) {
	t.Helper()
	if _, err := store.PutObject(p, "tester--sync-test", key, strings.NewReader("x"), filestore.PutOptions{Size: 1}); err != nil {
		t.Fatal(err)
	}
}

// rm on the .snapshots folder deletes snapshots whole, and what else is there.
func TestRemoveSnapshots(t *testing.T) {
	const incomplete = "app/2026-12-24T020000Z-u3f9a1c"
	ctx := context.Background()
	var p *filestore.Principal
	type env struct {
		client               *apiclient.ApiClient
		store                *filestore.Store
		whole, app, sub, lib string // ids of snapshots
	}
	setup := func(t *testing.T) *env {
		t.Helper()
		put, store := newFilesServer(t)
		p, _ = filestore.PrincipalFor(adminUser)
		e := &env{client: snapshotClient(t), store: store}
		for _, k := range []string{"app/a", "app/sub/b", "lib/c", "top"} {
			putRemote(t, put, "sync-test", k, k)
		}
		putRemote(t, put, "sync-test", "app/", "") // so its snapshots hold a marker of their own folder
		for path, id := range map[string]*string{"": &e.whole, "app": &e.app, "app/sub": &e.sub, "lib": &e.lib} {
			s, err := store.TakeSnapshot(p, "tester--sync-test", path)
			if err != nil {
				t.Fatal(err)
			}
			*id = s.Id
		}
		// One never finished, and files from before the folder was reserved:
		// no request can make them, so they come as from a backup.
		o, err := store.HeadObject(p, "tester--sync-test", "app/a")
		if err != nil {
			t.Fatal(err)
		}
		var recs []*filestore.Object
		for _, k := range []string{incomplete + "/a", "old.txt", "app/old", "zzz/old"} {
			c := *o
			c.Key = filestore.SnapshotRoot + k
			recs = append(recs, &c)
		}
		if n, err := store.RestoreObjects(recs); err != nil || n != len(recs) {
			t.Fatalf("adding files: %d, %v", n, err)
		}
		return e
	}
	// left is what .snapshots holds: snapshot ids, and other files.
	left := func(t *testing.T, e *env) (out []string) {
		t.Helper()
		seen := map[string]bool{}
		for _, k := range bucketKeys(t, e.client, "sync-test") {
			if !apiclient.InFileSnapshots(k) {
				continue
			}
			name := strings.TrimPrefix(k, filestore.SnapshotRoot)
			if id, inside := snapshotOf(k); inside {
				name = id
			}
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
		slices.Sort(out)
		return out
	}
	sorted := func(s ...string) []string { slices.Sort(s); return s }

	for name, c := range map[string]struct {
		args []string
		want func(e *env) []string
	}{
		"all":        {[]string{".snapshots"}, func(*env) []string { return nil }},
		"all, slash": {[]string{".snapshots/"}, func(*env) []string { return nil }},
		"a folder's": {[]string{".snapshots/app"}, func(e *env) []string { return sorted(e.whole, e.lib, "old.txt", "zzz/old") }},
		"slash":      {[]string{".snapshots/app/"}, func(e *env) []string { return sorted(e.whole, e.lib, "old.txt", "zzz/old") }},
		"one": {[]string{".snapshots/APP"}, func(e *env) []string {
			return sorted(e.whole, e.sub, e.lib, incomplete, "old.txt", "app/old", "zzz/old")
		}},
		"one, slash": {[]string{".snapshots/APP/"}, func(e *env) []string {
			return sorted(e.whole, e.sub, e.lib, incomplete, "old.txt", "app/old", "zzz/old")
		}},
		"unfinished":     {[]string{".snapshots/" + incomplete}, func(e *env) []string { return sorted(e.whole, e.app, e.sub, e.lib, "old.txt", "app/old", "zzz/old") }},
		"other files":    {[]string{".snapshots/zzz", ".snapshots/old.txt"}, func(e *env) []string { return sorted(e.whole, e.app, e.sub, e.lib, incomplete, "app/old") }},
		"twice":          {[]string{".snapshots/app", ".snapshots"}, func(*env) []string { return nil }},
		"files wildcard": {[]string{".snapshots/*.txt"}, func(e *env) []string { return sorted(e.whole, e.app, e.sub, e.lib, incomplete, "app/old", "zzz/old") }},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			var args []string
			for _, a := range c.args {
				args = append(args, "sync-test:"+strings.Replace(a, "APP", e.app, 1))
			}
			if err := runRemove(ctx, e.client, args, true); err != nil {
				t.Fatal(err)
			}
			if got, want := left(t, e), c.want(e); !slices.Equal(got, want) {
				t.Errorf("left %v, want %v", got, want)
			}
			for _, k := range []string{"app/a", "app/sub/b", "lib/c", "top"} {
				if _, err := e.store.HeadObject(p, "tester--sync-test", k); err != nil {
					t.Errorf("%s: %v", k, err)
				}
			}
		})
	}

	t.Run("refused", func(t *testing.T) {
		e := setup(t)
		before := bucketKeys(t, e.client, "sync-test")
		for _, c := range []struct {
			arg       string
			recursive bool
			want      string
		}{
			{".snapshots/" + e.app + "/a", false, "is inside a snapshot, which can only be deleted whole: knot file snapshot delete sync-test:" + e.app},
			{".snapshots/" + e.whole + "/app/", true, "knot file snapshot delete sync-test:" + e.whole},
			{".snapshots/" + e.whole + "/*", true, "knot file snapshot delete sync-test:" + e.whole},
			{".snapshots", false, ".snapshots is a folder, use -r to delete it"},
			{".snapshots/app/", false, "use -r to delete it"},
			{".snapshots/" + e.app, false, "use -r to delete it"},
			{".snapshots/*", true, "matches files inside snapshots"},
			{".snapshots/app/*", true, "matches files inside snapshots"},
			{".snapshots/*/*/*", false, "matches files inside snapshots"},
			{".snapshots/none", true, "no such file or folder"},
			{".snapshots/app/2026-12-24T020000Z-u000000", true, "no such file or folder"},
		} {
			// Good arguments before it are not acted on.
			err := runRemove(ctx, e.client, []string{"sync-test:top", "sync-test:.snapshots/old.txt", "sync-test:" + c.arg}, c.recursive)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: %v, want an error containing %q", c.arg, err, c.want)
			}
		}
		if got := bucketKeys(t, e.client, "sync-test"); !slices.Equal(got, before) {
			t.Errorf("deleted something: %v left of %v", got, before)
		}
	})

	t.Run("the bucket", func(t *testing.T) {
		e := setup(t)
		had := left(t, e)
		if err := runRemove(ctx, e.client, []string{"sync-test:"}, true); err != nil {
			t.Fatal(err)
		}
		if got := left(t, e); !slices.Equal(got, had) {
			t.Errorf("snapshots left %v, had %v", got, had)
		}
	})

	t.Run("by a writer", func(t *testing.T) {
		e := setup(t)
		role := model.NewRole("files-rm", []uint16{model.PermissionUseFiles}, "")
		model.SaveRoleToCache(role)
		writer := &model.User{Id: "u2", Username: "writer", Active: true, Roles: []string{role.Id}}
		if _, err := e.store.SetGrant(p, "tester--sync-test", filestore.Grant{Type: filestore.GrantUser, Id: writer.Id, Access: filestore.GrantWrite}); err != nil {
			t.Fatal(err)
		}
		before := bucketKeys(t, e.client, "sync-test")
		deletes := 0
		client := snapshotClientAs(t, writer, func(r *http.Request) {
			if r.Method == http.MethodDelete {
				deletes++
			}
		})
		err := runRemove(ctx, client, []string{"tester--sync-test:top", "tester--sync-test:.snapshots"}, true)
		if err == nil || !strings.Contains(err.Error(), "access denied") || deletes != 1 {
			t.Errorf("%v, after %d deletes", err, deletes)
		}
		if got := bucketKeys(t, e.client, "sync-test"); !slices.Equal(got, before) {
			t.Errorf("deleted something: %v left of %v", got, before)
		}
	})

	t.Run("gone meanwhile", func(t *testing.T) {
		e := setup(t)
		once := false
		client := snapshotClientAs(t, adminUser, func(r *http.Request) {
			if r.Method == http.MethodDelete && !once {
				once = true
				for _, id := range []string{e.whole, e.app} {
					if _, err := e.store.DeleteSnapshot(p, "tester--sync-test", id); err != nil {
						t.Error(err)
					}
				}
				if err := e.store.DeleteObject(p, "tester--sync-test", ".snapshots/old.txt"); err != nil {
					t.Error(err)
				}
			}
		})
		if err := runRemove(ctx, client, []string{"sync-test:.snapshots"}, true); err != nil {
			t.Fatal(err)
		}
		if got := left(t, e); len(got) != 0 {
			t.Errorf("left %v", got)
		}
	})

	// Files past snapshots larger than a page of the listing are found.
	t.Run("many files", func(t *testing.T) {
		e := setup(t)
		for i := range 1100 {
			putRemoteDirect(t, e.store, p, fmt.Sprintf("app/many/%04d", i))
		}
		if _, err := e.store.TakeSnapshot(p, "tester--sync-test", "app"); err != nil {
			t.Fatal(err)
		}
		if err := runRemove(ctx, e.client, []string{"sync-test:.snapshots"}, true); err != nil {
			t.Fatal(err)
		}
		if got := left(t, e); len(got) != 0 {
			t.Errorf("left %v", got)
		}
	})
}

// The command takes a snapshot when given a path, and has the rest by name.
func TestSnapshotCommandForms(t *testing.T) {
	saved := os.Args
	t.Cleanup(func() { os.Args = saved })
	for args, want := range map[string]string{
		"b:src":         "snapshot b:src ",
		"b: b2:x":       "snapshot b: b2:x",
		"list b:":       "list b:",
		"restore b:x/y": "restore b:x/y",
		"delete b:x/y":  "delete b:x/y",
	} {
		got := ""
		stub := func(c *cli.Command, args ...string) *cli.Command {
			s := *c
			s.Run = func(_ context.Context, cmd *cli.Command) error {
				got = s.Name
				for _, a := range args {
					got += " " + cmd.GetStringArg(a)
				}
				return nil
			}
			return &s
		}
		snapshot := stub(snapshotCmd, "folder", "new-folder")
		snapshot.Commands = []*cli.Command{stub(snapshotListCmd, "folder"), stub(snapshotRestoreCmd, "snapshot"), stub(snapshotDeleteCmd, "snapshot")}
		root := &cli.Command{Name: "file", Commands: []*cli.Command{snapshot}}
		os.Args = append([]string{"file", "snapshot"}, strings.Fields(args)...)
		if err := root.Execute(context.Background()); err != nil || got != want {
			t.Errorf("%s: ran %q, %v, want %q", args, got, err, want)
		}
	}
}
