package command_files

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/middleware"
)

// A copy the server refuses names the bucket path it refused, not the local
// file; a local file that cannot be read is still the one named.
func TestCopyRefusedNamesTheBucketPath(t *testing.T) {
	owner, store := newFilesServer(t)
	ctx := context.Background()
	putRemote(t, owner, "sync-test", "there", "x")

	role := model.NewRole("files-ro", []uint16{model.PermissionUseFiles}, "")
	model.SaveRoleToCache(role)
	reader := &model.User{Id: "u2", Username: "reader", Active: true, Roles: []string{role.Id}}
	p, _ := filestore.PrincipalFor(adminUser)
	if _, err := store.SetGrant(p, "tester--sync-test", filestore.Grant{Type: filestore.GrantUser, Id: reader.Id, Access: filestore.GrantRead}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/files/list/{bucket}", api.HandleListFileObjects)
	mux.HandleFunc("GET /api/files/objects/{bucket}/{key...}", api.HandleGetFileObject)
	mux.HandleFunc("PUT /api/files/objects/{bucket}/{key...}", api.HandlePutFileObject)
	mux.HandleFunc("POST /api/files/uploads/{bucket}/{key...}", api.HandleStartFileUpload)
	mux.HandleFunc("POST /api/files/copy", api.HandleCopyFileObject)
	srv := httptest.NewServer(middleware.KnotVersion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), "user", reader)))
	})))
	t.Cleanup(srv.Close)
	client, err := apiclient.NewClient(srv.URL, "token", true)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	file := filepath.Join(dir, "up", "hi")
	writeFile(t, file, "hi")
	linked := filepath.Join(dir, "linked")
	os.MkdirAll(linked, 0755)
	if err := os.Symlink("hi", filepath.Join(linked, "l")); err != nil {
		t.Fatal(err)
	}
	foldered := filepath.Join(dir, "foldered")
	os.MkdirAll(filepath.Join(foldered, "sub"), 0755)

	const b = "tester--sync-test"
	check := func(want string, recursive bool, args ...string) {
		t.Helper()
		err := runCopy(ctx, client, args, recursive)
		if err == nil || err.Error() != want {
			t.Errorf("copy %v: %v, want %q", args, err, want)
		}
	}

	check(b+":path: access denied", false, file, b+":path")
	check(b+":d/hi: access denied", true, filepath.Join(dir, "up"), b+":d/")
	check(b+":d/l: access denied", true, linked, b+":d/")
	check(b+":d/sub/: access denied", true, foldered, b+":d/")
	// Between buckets it is the destination that is read-only.
	check(b+":copy: access denied", false, b+":there", b+":copy")
	// A bucket that is not shared at all cannot be downloaded from.
	check("tester--other:x: bucket not found", false, "tester--other:x", filepath.Join(dir, "got"))

	old := partedAt
	partedAt = 1
	t.Cleanup(func() { partedAt = old })
	check(b+":big: access denied", false, file, b+":big")
	partedAt = old

	// The local file, when that is what cannot be read.
	if os.Geteuid() != 0 {
		if err := os.Chmod(file, 0); err != nil {
			t.Fatal(err)
		}
		err := runCopy(ctx, client, []string{file, b + ":path"}, false)
		if err == nil || !strings.Contains(err.Error(), file) || strings.Contains(err.Error(), b+":") {
			t.Errorf("unreadable local file: %v", err)
		}
	}
}
