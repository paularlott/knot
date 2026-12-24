package commands_admin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/util/rest"
)

// runFileRestore runs knot admin file restore with args on a server that has
// the buckets of backupWith, empty, and returns what it printed, its error and
// the files the server then has, as bucket:key.
func runFileRestore(t *testing.T, args ...string) (string, error, []string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	model.SetRoleCache(nil)
	store, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	filestore.SetInstance(store)
	defer filestore.SetInstance(nil)

	user := &model.User{Id: "u1", Username: "alice", Active: true, Roles: []string{model.RoleAdminUUID}}
	p, _ := filestore.PrincipalFor(user)
	list := apiclient.FileBucketList{}
	for _, name := range []string{"alice--docs", "alice--other"} {
		b, err := store.CreateBucket(p, name)
		if err != nil {
			t.Fatal(err)
		}
		list.Buckets = append(list.Buckets, apiclient.FileBucketInfo{Id: b.Id, Name: b.Name})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/files/buckets", func(w http.ResponseWriter, r *http.Request) {
		rest.WriteResponse(http.StatusOK, w, r, list)
	})
	mux.HandleFunc("PUT /api/files/objects/{bucket}/{key...}", api.HandlePutFileObject)
	srv := httptest.NewServer(middleware.KnotVersion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), "user", user)))
	})))
	defer srv.Close()

	restore := *fileRestoreCmd // a command keeps the flags it was run with
	root := &cli.Command{
		Name: "knot",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "server", Global: true},
			&cli.StringFlag{Name: "token", Global: true},
			&cli.StringFlag{Name: "alias", Global: true, DefaultValue: "default"},
			&cli.BoolFlag{Name: "tls-skip-verify", Global: true},
		},
		Commands: []*cli.Command{&restore},
	}
	oldArgs, oldStdout := os.Args, os.Stdout
	defer func() { os.Args, os.Stdout = oldArgs, oldStdout }()
	os.Args = append([]string{"knot", "restore", "--server", srv.URL, "--token", "tk_test"}, args...)
	r, w, _ := os.Pipe()
	os.Stdout = w
	printed := make(chan string)
	go func() {
		out, _ := io.ReadAll(r)
		printed <- string(out)
	}()
	err = root.Execute(context.Background())
	w.Close()
	out := <-printed

	var have []string
	for _, b := range list.Buckets {
		objects, lerr := store.ListObjects(p, b.Name, "", "", "", 1000)
		if lerr != nil {
			t.Fatal(lerr)
		}
		for _, o := range objects.Objects {
			have = append(have, strings.TrimPrefix(b.Name, "alice--")+":"+o.Key)
		}
	}
	slices.Sort(have)
	return out, err, have
}

// A bucket's snapshots are read-only on the server: restoring the whole bucket
// leaves them out and says so, and what they hold is restored elsewhere.
func TestRestoreLeavesSnapshotsOut(t *testing.T) {
	const snap = ".snapshots/dir/2026-12-24T020000Z-u3f9a1c/"
	dir := backupWith(t, "", snap+".knot-snapshot.json", snap+"b.txt", snap+"sub/c.txt", ".snapshotsnot/d.txt", "a.txt", "dir/b.txt")
	only := backupWith(t, "", snap+"b.txt")
	bucket := []string{".snapshotsnot/d.txt", "a.txt", "dir/b.txt"}
	in := func(prefix string, keys ...string) (out []string) {
		for _, k := range keys {
			out = append(out, prefix+k)
		}
		return out
	}

	for _, tc := range []struct {
		name string
		args []string
		want []string // the files the server has after
		says string   // in what is printed
		err  string   // in the error, "" for none
	}{
		{"the whole bucket", []string{dir, "alice--docs:/", "-r"}, in("docs:", bucket...), "3 files in .snapshots left out", ""},
		{"the whole bucket, dry run", []string{dir, "alice--docs:/", "-r", "-n"}, nil, "3 files in .snapshots left out", ""},
		{"the whole bucket into another", []string{dir, "alice--docs:/", "-r", "--to", "alice--other"}, in("other:", bucket...), "3 files in .snapshots left out", ""},
		{"the whole bucket into a folder", []string{dir, "alice--docs:/", "-r", "--to", "alice--other:x"}, in("other:x/", bucket...), "3 files in .snapshots left out", ""},
		{"a bucket of only snapshots", []string{only, "alice--docs:/", "-r"}, nil, "", "only snapshots"},
		{"a folder", []string{dir, "alice--docs:dir", "-r"}, []string{"docs:dir/b.txt"}, "1 files restored", ""},
		{"a file of a snapshot", []string{dir, "alice--docs:" + snap + "b.txt", "--to", "alice--docs:dir/"}, []string{"docs:dir/b.txt"}, "1 files restored", ""},
		{"a folder of a snapshot", []string{dir, "alice--docs:" + snap + "sub", "-r", "--to", "alice--other:"}, []string{"other:c.txt"}, "1 files restored", ""},
		{"a snapshot", []string{dir, "alice--docs:" + snap, "-r", "--to", "alice--docs:old"}, in("docs:old/", ".knot-snapshot.json", "b.txt", "sub/c.txt"), "3 files restored", ""},
		{"all snapshots in place", []string{dir, "alice--docs:.snapshots", "-r"}, nil, "", "use --to"},
		{"all snapshots in place, dry run", []string{dir, "alice--docs:.snapshots/", "-r", "-n"}, nil, "", "use --to"},
		{"a file of a snapshot in place", []string{dir, "alice--docs:" + snap + "b.txt"}, nil, "", "use --to"},
		{"into the snapshots", []string{dir, "alice--docs:dir", "-r", "--to", "alice--other:.snapshots/x"}, nil, "", "choose another folder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err, have := runFileRestore(t, tc.args...)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("error %v, want %q", err, tc.err)
			}
			if !slices.Equal(have, tc.want) {
				t.Errorf("the server has %v, want %v", have, tc.want)
			}
			if !strings.Contains(out, tc.says) || tc.says != "" && strings.Contains(out, "  .snapshots/") {
				t.Errorf("printed %q, want %q", out, tc.says)
			}
			if tc.err != "" && strings.Contains(out, "restore") {
				t.Errorf("went on to restore: %q", out)
			}
		})
	}
}
