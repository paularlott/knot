package command_files

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/middleware"
)

// snapshotClient is a client of newFilesServer's store that also has the
// managed snapshot routes.
func snapshotClient(t *testing.T) *apiclient.ApiClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/files/snapshots/{bucket}", api.HandleListFileSnapshots)
	mux.HandleFunc("POST /api/files/snapshots/{bucket}", api.HandleTakeFileSnapshot)
	mux.HandleFunc("POST /api/files/snapshots/{bucket}/restore", api.HandleRestoreFileSnapshot)
	mux.HandleFunc("DELETE /api/files/snapshots/{bucket}", api.HandleDeleteFileSnapshot)
	srv := httptest.NewServer(middleware.KnotVersion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), "user", adminUser)))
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
