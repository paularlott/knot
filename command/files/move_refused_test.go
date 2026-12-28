package command_files

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/middleware"
)

// A move the server refuses names the end that refused it, and says so when
// the files are left in both places.
func TestMoveRefusedNamesTheEndThatRefused(t *testing.T) {
	owner, store := newFilesServer(t)
	ctx := context.Background()

	role := model.NewRole("files-mv", []uint16{model.PermissionUseFiles}, "")
	model.SaveRoleToCache(role)
	user := &model.User{Id: "u2", Username: "mover", Active: true, Roles: []string{role.Id}}
	p, _ := filestore.PrincipalFor(adminUser)
	for name, access := range map[string]string{"ro": filestore.GrantRead, "rw": filestore.GrantWrite, "rw2": filestore.GrantWrite, "hidden": ""} {
		testBucket(t, store, name)
		putRemote(t, owner, name, "a", "x")
		putRemote(t, owner, name, "d/one", "1")
		putRemote(t, owner, name, "d/two", "2")
		if access != "" {
			if _, err := store.SetGrant(p, "tester--"+name, filestore.Grant{Type: filestore.GrantUser, Id: user.Id, Access: access}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// refuse, when set, has the server refuse a request.
	var refuse func(r *http.Request) bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/files/buckets/{bucket}", api.HandleGetFileBucket)
	mux.HandleFunc("GET /api/files/list/{bucket}", api.HandleListFileObjects)
	mux.HandleFunc("POST /api/files/copy", api.HandleCopyFileObject)
	mux.HandleFunc("POST /api/files/move", api.HandleMoveFileObjects)
	mux.HandleFunc("DELETE /api/files/objects/{bucket}/{key...}", api.HandleDeleteFileObject)
	srv := httptest.NewServer(middleware.KnotVersion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse != nil && refuse(r) {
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

	const ro, rw, rw2, hidden = "tester--ro:", "tester--rw:", "tester--rw2:", "tester--hidden:"
	check := func(want string, args ...string) {
		t.Helper()
		err := runMove(ctx, client, args, false)
		if err == nil || err.Error() != want {
			t.Errorf("mv %v:\n  got  %v\n  want %s", args, err, want)
		}
	}
	both := func(from, why, to, what string) string {
		return from + ": " + why + ": copied to " + to + ", but the original could not be removed, so " + what + " in both places"
	}

	// Within one bucket: a file, a folder, a wildcard.
	check(ro+"a: access denied", ro+"a", ro+"b")
	check(ro+"d: access denied", ro+"d", ro+"e")
	check(ro+"d/one: access denied", ro+"d/o*", ro+"e/")
	check(rw+"a -> "+rw+"d/one: a file already exists at the destination", rw+"a", rw+"d/one")

	// Into a read-only bucket it is the destination that refuses.
	check(ro+"new: access denied", rw+"a", ro+"new")
	check(ro+"new/one: access denied", rw+"d", ro+"new")
	check(ro+"new/one: access denied", rw+"d/o*", ro+"new/")

	// Out of one, the copy is made and only the removal is refused.
	check(both(ro+"a", "access denied", rw+"from-ro", "the file is now"), ro+"a", rw+"from-ro")
	check(both(ro+"d/one", "access denied", rw+"folder/one", "2 files are now"), ro+"d", rw+"folder")
	check(both(ro+"d/two", "access denied", rw+"glob/two", "the file is now"), ro+"d/t*", rw+"glob/")

	// A bucket that cannot be seen, at either end.
	check(hidden+"a: bucket not found", hidden+"a", rw+"h")
	check(hidden+"h: bucket not found", rw+"a", hidden+"h")

	// Refused part way through a folder.
	n := 0
	refuse = func(r *http.Request) bool {
		if r.URL.Path == "/api/files/copy" {
			n++
		}
		return r.URL.Path == "/api/files/copy" && n == 2
	}
	check(rw2+"part/two: access denied: nothing was removed, but 1 of 2 files had been copied to "+rw2+"part and remain there", rw+"d", rw2+"part")
	n = 0
	refuse = func(r *http.Request) bool {
		if r.Method == http.MethodDelete {
			n++
		}
		return r.Method == http.MethodDelete && n == 2
	}
	check(both(rw+"d/two", "access denied", rw2+"half/two", "the file is now"), rw+"d", rw2+"half")

	// A file changed after it was copied to the other bucket is not removed.
	refuse = func(r *http.Request) bool {
		if r.Method == http.MethodDelete {
			putRemote(t, owner, "rw", "a", "changed")
		}
		return false
	}
	check(both(rw+"a", "changed while it was being moved", rw2+"changed", "the file is now"), rw+"a", rw2+"changed")
	if got, _ := remoteContent(t, owner, "rw", "a"); got != "changed" {
		t.Errorf("the changed file reads %q", got)
	}
}
