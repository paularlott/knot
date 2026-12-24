package command_files

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/syncproject"
)

// refusedServer is the files API for a user with a read-only bucket
// (tester--ro), one written to (tester--rw) and one hidden from them
// (tester--hidden). refuse, when it says so, has a request refused.
func refusedServer(t *testing.T, refuse *func(r *http.Request) bool) *apiclient.ApiClient {
	t.Helper()
	owner, store := newFilesServer(t)
	role := model.NewRole("files-refused-more", []uint16{model.PermissionUseFiles}, "")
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
	mux.HandleFunc("POST /api/files/buckets", api.HandleCreateFileBucket)
	mux.HandleFunc("GET /api/files/buckets/{bucket}", api.HandleGetFileBucket)
	mux.HandleFunc("DELETE /api/files/buckets/{bucket}", api.HandleDeleteFileBucket)
	mux.HandleFunc("POST /api/files/buckets/{bucket}/share", api.HandleShareFileBucket)
	mux.HandleFunc("POST /api/files/buckets/{bucket}/unshare", api.HandleUnshareFileBucket)
	mux.HandleFunc("POST /api/files/buckets/{bucket}/transfer", api.HandleTransferFileBucket)
	mux.HandleFunc("GET /api/files/list/{bucket}", api.HandleListFileObjects)
	mux.HandleFunc("GET /api/files/changes/{bucket}", api.HandleListFileChanges)
	mux.HandleFunc("PUT /api/files/objects/{bucket}/{key...}", api.HandlePutFileObject)
	mux.HandleFunc("POST /api/files/copy", api.HandleCopyFileObject)
	srv := httptest.NewServer(middleware.KnotVersion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if *refuse != nil && (*refuse)(r) {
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
	return client
}

func checkError(t *testing.T, what, want string, err error) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Errorf("%s:\n  got  %v\n  want %s", what, err, want)
	}
}

// A sync that cannot look up or list a bucket names it.
func TestSyncNamesTheBucketRefused(t *testing.T) {
	var refuse func(r *http.Request) bool
	client := refusedServer(t, &refuse)
	ctx := context.Background()
	const hidden, rw, ro = "tester--hidden:d", "tester--rw:d", "tester--ro:d"

	// each runs a sync of the bucket folder in every direction, and as a
	// project's job.
	each := func(path, want string) {
		t.Helper()
		for what, req := range map[string]struct {
			src, dst string
			req      syncRequest
		}{
			"up":            {t.TempDir(), path, syncRequest{}},
			"down":          {path, t.TempDir(), syncRequest{}},
			"two-way":       {t.TempDir(), path, syncRequest{twoWay: true}},
			"watch":         {path, t.TempDir(), syncRequest{watch: true}},
			"from a bucket": {path, "tester--rw:other", syncRequest{}},
			"to a bucket":   {"tester--rw:d", path, syncRequest{}},
		} {
			checkError(t, what+" "+path, want, runSyncRequest(ctx, client, req.src, req.dst, req.req))
		}
		for _, snapshot := range []string{"", "tester--rw:d"} {
			for _, watch := range []bool{false, true} {
				j := &jobRun{
					job:     syncproject.Job{Name: "j", Remote: path, Local: t.TempDir(), Snapshot: snapshot, Mode: syncproject.ModeDownload, Watch: &watch},
					project: &syncproject.Project{},
					log:     log.WithGroup("test"),
					first:   make(chan struct{}),
				}
				checkError(t, "job "+path, want, j.attempt(ctx, fixedClient(client), nil))
			}
		}
	}

	each(hidden, "tester--hidden:d/: bucket not found")
	// The access check refused.
	refuse = func(r *http.Request) bool { return r.URL.Path == "/api/files/buckets/tester--ro" }
	for _, c := range [][2]string{{ro, t.TempDir()}, {t.TempDir(), ro}, {ro, rw}, {rw, ro}} {
		checkError(t, "lookup "+c[0]+" "+c[1], "tester--ro:d/: access denied", runSyncRequest(ctx, client, c[0], c[1], syncRequest{}))
	}
	// The listing refused.
	refuse = func(r *http.Request) bool {
		return r.URL.Path == "/api/files/list/tester--rw" || r.URL.Path == "/api/files/changes/tester--rw"
	}
	checkError(t, "list up", "tester--rw:d/: access denied", runSyncRequest(ctx, client, t.TempDir(), rw, syncRequest{}))
	checkError(t, "list down", "tester--rw:d/: access denied", runSyncRequest(ctx, client, rw, t.TempDir(), syncRequest{}))
	checkError(t, "list watched", "tester--rw:d/: access denied", runSyncRequest(ctx, client, rw, t.TempDir(), syncRequest{watch: true}))
	checkError(t, "list source", "tester--rw:d/: access denied", runSyncRequest(ctx, client, rw, ro, syncRequest{}))
	checkError(t, "list destination", "tester--rw:d/: access denied", runSyncRequest(ctx, client, ro, rw, syncRequest{}))
}

func TestBucketCommandsNameWhatWasRefused(t *testing.T) {
	var refuse func(r *http.Request) bool
	client := refusedServer(t, &refuse)
	ctx := context.Background()
	db := database.GetInstance()
	bob := model.NewUser("bob", "bob@example.test", "x", nil, nil, "", "bash", "UTC", 0, "", 0, 0, 0)
	if err := db.SaveUser(bob, nil); err != nil {
		t.Fatal(err)
	}
	devs := model.NewGroup("devs", "u1", 0, 0, 0, 0)
	if err := db.SaveGroup(devs); err != nil {
		t.Fatal(err)
	}
	const hidden, ro = "tester--hidden", "tester--ro"
	check := func(what, want string, err error) {
		t.Helper()
		checkError(t, what, want, err)
	}

	check("info", hidden+": bucket not found", runBucketInfo(ctx, client, hidden, false))
	check("permissions", hidden+": bucket not found", runBucketPermissions(ctx, client, hidden, true))
	check("delete", hidden+": bucket not found", runBucketDelete(ctx, client, hidden, false))
	for _, who := range [][2]string{{"user", "bob"}, {"group", "devs"}, {"all", ""}} {
		check("share", hidden+": bucket not found", runShare(ctx, client, hidden, who[0], who[1], "read"))
		check("unshare", hidden+": bucket not found", runUnshare(ctx, client, hidden, who[0], who[1]))
	}
	check("transfer", hidden+": bucket not found", runTransfer(ctx, client, hidden, "bob", false))
	// The recipient is not looked at for a bucket that cannot be seen.
	check("transfer to nobody", hidden+": bucket not found", runTransfer(ctx, client, hidden, "nobody", false))

	// Refused: shared with them, but not theirs.
	check("delete", ro+": access denied", runBucketDelete(ctx, client, ro, false))
	check("share", "share "+ro+" with bob: access denied", runShare(ctx, client, ro, "user", "bob", "read"))
	check("share group", "share "+ro+" with devs: access denied", runShare(ctx, client, ro, "group", "devs", "write"))
	check("share all", "share "+ro+" with all users: access denied", runShare(ctx, client, ro, "all", "", "read"))
	check("unshare", "unshare "+ro+" from bob: access denied", runUnshare(ctx, client, ro, "user", "bob"))
	check("unshare all", "unshare "+ro+" from all users: access denied", runUnshare(ctx, client, ro, "all", ""))
	check("transfer", "transfer "+ro+" to bob: access denied", runTransfer(ctx, client, ro, "bob", false))
	refuse = func(r *http.Request) bool { return r.Method == http.MethodGet }
	check("info", ro+": access denied", runBucketInfo(ctx, client, ro, false))
	check("permissions", ro+": access denied", runBucketPermissions(ctx, client, ro, false))
	refuse = nil

	// An unknown user or group is named already.
	check("share unknown user", "user nobody not found", runShare(ctx, client, ro, "user", "nobody", "read"))
	check("share unknown group", "group none not found", runShare(ctx, client, ro, "group", "none", "read"))
	check("unshare unknown user", "user nobody not found", runUnshare(ctx, client, ro, "user", "nobody"))
	check("unshare unknown group", "group none not found", runUnshare(ctx, client, ro, "group", "none"))

	// Creating: about the name or about the user, so worded for either.
	err := runBucketCreate(ctx, client, "Bad Name")
	if err == nil || !strings.HasPrefix(err.Error(), "create bucket Bad Name: ") {
		t.Errorf("create with a bad name: %v", err)
	}
	check("create", "create bucket new: access denied", func() error {
		refuse = func(r *http.Request) bool { return r.Method == http.MethodPost }
		defer func() { refuse = nil }()
		return runBucketCreate(ctx, client, "new")
	}())

	// The owner's refusals.
	if err := runBucketCreate(ctx, client, "mine"); err != nil {
		t.Fatal(err)
	}
	putRemote(t, client, "mine", "a", "x")
	check("delete not empty", "mine: bucket is not empty (use --force to delete it and its files)", runBucketDelete(ctx, client, "mine", false))
	check("transfer without the permission", "transfer mine to bob: no permission to transfer buckets", runTransfer(ctx, client, "mine", "bob", false))
}
