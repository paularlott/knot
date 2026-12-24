package command_files

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/middleware"
)

// What the server refuses a sync, snapshot, rm, cat or ls is named by the
// bucket path that was refused.
func TestFileCommandsNameWhatWasRefused(t *testing.T) {
	owner, store := newFilesServer(t)
	ctx := context.Background()

	role := model.NewRole("files-refused", []uint16{model.PermissionUseFiles}, "")
	model.SaveRoleToCache(role)
	user := &model.User{Id: "u2", Username: "other", Active: true, Roles: []string{role.Id}}
	p, _ := filestore.PrincipalFor(adminUser)
	for name, access := range map[string]string{"ro": filestore.GrantRead, "rw": filestore.GrantWrite, "hidden": ""} {
		testBucket(t, store, name)
		putRemote(t, owner, name, "d/a", name)
		if access != "" {
			if _, err := store.SetGrant(p, "tester--"+name, filestore.Grant{Type: filestore.GrantUser, Id: user.Id, Access: access}); err != nil {
				t.Fatal(err)
			}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/files/buckets/{bucket}", api.HandleGetFileBucket)
	mux.HandleFunc("GET /api/files/list/{bucket}", api.HandleListFileObjects)
	mux.HandleFunc("GET /api/files/objects/{bucket}/{key...}", api.HandleGetFileObject)
	mux.HandleFunc("PUT /api/files/objects/{bucket}/{key...}", api.HandlePutFileObject)
	mux.HandleFunc("DELETE /api/files/objects/{bucket}/{key...}", api.HandleDeleteFileObject)
	mux.HandleFunc("POST /api/files/uploads/{bucket}/{key...}", api.HandleStartFileUpload)
	mux.HandleFunc("POST /api/files/copy", api.HandleCopyFileObject)
	mux.HandleFunc("POST /api/files/snapshot", api.HandleSnapshotFileFolder)
	mux.HandleFunc("GET /api/files/snapshots/{bucket}", api.HandleListFileSnapshots)
	// full, when set, has the server refuse uploads: a sync looks at its
	// access first, so only a change since, or a space's limits, gets that far.
	full := false
	srv := httptest.NewServer(middleware.KnotVersion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if full && (r.Method == http.MethodPut || r.Method == http.MethodPost) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"access denied"}`))
			return
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), "user", user)))
	})))
	t.Cleanup(srv.Close)
	client, err := apiclient.NewClient(srv.URL, "token", true)
	if err != nil {
		t.Fatal(err)
	}

	const ro, rw, hidden = "tester--ro", "tester--rw", "tester--hidden"
	check := func(what, want string, err error) {
		t.Helper()
		if err == nil || err.Error() != want {
			t.Errorf("%s:\n  got  %v\n  want %s", what, err, want)
		}
	}

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "new"), "new")
	full = true
	check("sync up", rw+":up/new: access denied", syncUp(ctx, client, dir, rw, "up/", false, false))
	old := partedAt
	partedAt = 1
	t.Cleanup(func() { partedAt = old })
	check("sync up in parts", rw+":up/new: access denied", syncUp(ctx, client, dir, rw, "up/", false, false))
	partedAt = old
	full = false

	check("sync between buckets", ro+":d/a: access denied", syncBuckets(ctx, client, rw, "d/", ro, "d/", syncRequest{}))

	check("snapshot into a read-only bucket", ro+":copy/: access denied", runSnapshot(ctx, client, rw+":d/", ro+":copy/"))
	check("snapshot into a hidden bucket", rw+":d/ -> "+hidden+":copy/: bucket not found", runSnapshot(ctx, client, rw+":d/", hidden+":copy/"))

	for _, path := range []string{hidden + ":d/a", hidden + ":d/", hidden + ":d/*"} {
		want := path + ": bucket not found"
		check("rm "+path, want, runRemove(ctx, client, []string{path}, true))
		check("cat "+path, want, runCat(ctx, client, []string{path}))
		loc, _ := parseLocation(path)
		_, err := listRemote(ctx, client, loc, false)
		check("ls "+path, want, err)
		check("cp to stdout "+path, want, runCopy(ctx, client, []string{path, "-"}, false))
	}
	check("rm snapshots", hidden+":.snapshots: bucket not found", runRemove(ctx, client, []string{hidden + ":.snapshots"}, true))
	check("snapshot list", hidden+":d: bucket not found", runListSnapshots(ctx, client, hidden+":d", false))

	// A local file that cannot be read is named, and only once.
	if os.Geteuid() != 0 {
		file := filepath.Join(dir, "new")
		if err := os.Chmod(file, 0); err != nil {
			t.Fatal(err)
		}
		s := newSyncer(client, syncOptions{mode: modeUp, dir: dir, bucket: rw})
		err := s.upload(ctx, action{kind: actUpload, id: "new", l: &localFile{rel: "new", size: 3, sha: "unread"}})
		check("unreadable local file", "open "+file+": permission denied", err)
	}
}
