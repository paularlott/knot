package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/service"
)

// lockTransport grants the zone's locks, or refuses them all.
type lockTransport struct {
	nopTransport
	refuse   error
	locked   []string
	unlocked []string
}

func (l *lockTransport) LockResource(id string) (string, error) {
	if l.refuse != nil {
		return "", l.refuse
	}
	l.locked = append(l.locked, id)
	return "lock", nil
}
func (l *lockTransport) UnlockResource(id, token string)       { l.unlocked = append(l.unlocked, id) }
func (*lockTransport) IsLeader() bool                          { return false }
func (*lockTransport) BroadcastEvent(e *service.EventEnvelope) {}

func snapshotRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/files/snapshots/{bucket}", HandleListFileSnapshots)
	mux.HandleFunc("POST /api/files/snapshots/{bucket}", HandleTakeFileSnapshot)
	mux.HandleFunc("POST /api/files/snapshots/{bucket}/restore", HandleRestoreFileSnapshot)
	mux.HandleFunc("DELETE /api/files/snapshots/{bucket}", HandleDeleteFileSnapshot)
	mux.HandleFunc("GET /api/files/snapshot-schedules/{bucket}", HandleListFileSnapshotSchedules)
	mux.HandleFunc("PUT /api/files/snapshot-schedules/{bucket}", HandleSetFileSnapshotSchedule)
	mux.HandleFunc("DELETE /api/files/snapshot-schedules/{bucket}", HandleDeleteFileSnapshotSchedule)
}

func TestManagedSnapshotHandlers(t *testing.T) {
	var events []string
	model.AuditHook = func(e *model.AuditLogEntry) { events = append(events, e.Event+": "+e.Details) }
	t.Cleanup(func() { model.AuditHook = nil })
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{
		Audit:    config.AuditConfig{Routing: "external"},
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
		Zone:     "z-files-snapshots",
	})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	prevTransport := service.GetTransport()
	t.Cleanup(func() { service.SetTransport(prevTransport) })
	lock := &lockTransport{}
	service.SetTransport(lock)
	model.SetRoleCache(nil)

	quota := int64(0)
	store, err := filestore.Open(filestore.Config{Dir: t.TempDir(), Quota: func(string) (int64, error) { return quota, nil }})
	if err != nil {
		t.Fatal(err)
	}
	filestore.SetInstance(store)
	t.Cleanup(func() {
		filestore.SetInstance(nil)
		store.Close()
	})

	role := model.NewRole("files-snapshots-"+t.Name(), []uint16{model.PermissionUseFiles, model.PermissionShareBuckets}, "")
	model.SaveRoleToCache(role)
	db := database.GetInstance()
	mk := func(id string) *model.User {
		u := &model.User{Id: id, Username: strings.ReplaceAll(id, "-", ""), Email: id + "@test.local", Active: true, Roles: []string{role.Id}}
		if err := db.SaveUser(u, nil); err != nil {
			t.Fatal(err)
		}
		return u
	}
	alice, bob, carol, dave := mk("ms-alice"), mk("ms-bob"), mk("ms-carol"), mk("ms-dave")
	ap, _ := filestore.PrincipalFor(alice)
	if _, err := store.CreateBucket(ap, "msalice--src"); err != nil {
		t.Fatal(err)
	}
	store.SetGrant(ap, "msalice--src", filestore.Grant{Type: filestore.GrantUser, Id: bob.Id, Access: filestore.GrantWrite})
	store.SetGrant(ap, "msalice--src", filestore.Grant{Type: filestore.GrantUser, Id: dave.Id, Access: filestore.GrantRead})
	put := func(k, v string) {
		t.Helper()
		if _, err := store.PutObject(ap, "msalice--src", k, strings.NewReader(v), filestore.PutOptions{Size: int64(len(v))}); err != nil {
			t.Fatal(err)
		}
	}
	put("app/a", "one")
	put("app/b", "b")

	mux := http.NewServeMux()
	snapshotRoutes(mux)
	mux.HandleFunc("PUT /api/files/objects/{bucket}/{key...}", HandlePutFileObject)
	call := func(user *model.User, method, path, body string, want int, out any) string {
		t.Helper()
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, filesRequest(method, "/api/files/"+path, body, user))
		if rr.Code != want {
			t.Fatalf("%s %s %s as %s: %d %s, want %d", method, path, body, user.Username, rr.Code, rr.Body.String(), want)
		}
		if out != nil {
			if err := json.Unmarshal(rr.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return rr.Body.String()
	}
	const full = "msalice--src"

	// Take: a writer may, a reader may not, a stranger sees no bucket.
	var snap apiclient.FileManagedSnapshot
	call(bob, "POST", "snapshots/"+full, `{"path":"app/"}`, 201, &snap)
	if snap.Path != "app" || snap.Files != 2 || snap.Bytes != 4 || snap.Kind != "user" || snap.TakenBy != "msbob" || snap.TakenById != bob.Id || !snap.Complete ||
		snap.TakenAt.IsZero() || snap.Folder != ".snapshots/"+snap.Id+"/" {
		t.Errorf("taken %+v", snap)
	}
	call(dave, "POST", "snapshots/"+full, `{"path":"app"}`, 403, nil)
	call(carol, "POST", "snapshots/"+full, `{"path":"app"}`, 404, nil)
	call(alice, "POST", "snapshots/src", `{"path":"gone"}`, 404, nil)
	call(alice, "POST", "snapshots/src", `{"path":".snapshots"}`, 400, nil)
	call(alice, "POST", "snapshots/src", `{`, 400, nil)
	quota = 5
	call(alice, "POST", "snapshots/src", `{"path":"app"}`, 413, nil)
	quota = 0

	// List, by a reader, in pages.
	var whole apiclient.FileManagedSnapshot
	call(alice, "POST", "snapshots/src", `{}`, 201, &whole)
	var list apiclient.FileManagedSnapshotList
	call(dave, "GET", "snapshots/"+full, "", 200, &list)
	if list.Total != 2 || len(list.Snapshots) != 2 || list.Next != "" {
		t.Errorf("list %+v", list)
	}
	list = apiclient.FileManagedSnapshotList{}
	call(dave, "GET", "snapshots/"+full+"?limit=1", "", 200, &list)
	if len(list.Snapshots) != 1 || list.Next == "" {
		t.Errorf("first page %+v", list)
	}
	list = apiclient.FileManagedSnapshotList{}
	call(dave, "GET", "snapshots/"+full+"?path=app", "", 200, &list)
	if len(list.Snapshots) != 1 || list.Snapshots[0] != snap {
		t.Errorf("of a folder %+v, want %+v", list, snap)
	}
	list = apiclient.FileManagedSnapshotList{}
	if body := call(dave, "GET", "snapshots/"+full+"?path=none", "", 200, &list); !strings.Contains(body, `"snapshots":[]`) {
		t.Errorf("no snapshots: %s", body)
	}
	call(carol, "GET", "snapshots/"+full, "", 404, nil)

	// Read-only to the ordinary routes.
	if body := call(alice, "PUT", "objects/src/"+snap.Folder+"a", "x", 403, nil); !strings.Contains(body, "read-only") {
		t.Errorf("a write to a snapshot: %s", body)
	}

	// Restore.
	put("app/a", "two")
	put("app/new", "new")
	id, _ := json.Marshal(apiclient.FileRestoreSnapshotRequest{Id: snap.Id})
	call(dave, "POST", "snapshots/"+full+"/restore", string(id), 403, nil)
	call(carol, "POST", "snapshots/"+full+"/restore", string(id), 404, nil)
	call(alice, "POST", "snapshots/src/restore", `{"id":"nothing"}`, 404, nil)
	quota = 1
	call(alice, "POST", "snapshots/src/restore", string(id), 413, nil)
	quota = 0
	lock.refuse = service.ErrLockHeld
	call(alice, "POST", "snapshots/src/restore", string(id), 409, nil)
	lock.refuse = nil
	var res apiclient.FileRestoreSnapshotResponse
	call(bob, "POST", "snapshots/"+full+"/restore", string(id), 200, &res)
	if res.Snapshot != snap || res.Before == nil || res.Before.Kind != "restore" || res.Before.TakenBy != "msbob" || res.Written != 1 || res.Removed != 1 || res.Kept != 0 {
		t.Errorf("restored %+v", res)
	}
	if o, err := store.HeadObject(ap, full, "app/a"); err != nil || o.Size != 3 {
		t.Errorf("after the restore: %+v, %v", o, err)
	}
	if len(lock.locked) == 0 || len(lock.locked) != len(lock.unlocked) {
		t.Errorf("locked %v, unlocked %v", lock.locked, lock.unlocked)
	}
	if body := call(bob, "POST", "snapshots/"+full+"/restore", string(id), 200, nil); strings.Contains(body, "before") {
		t.Errorf("nothing to restore: %s", body)
	}

	// Delete: the owner only.
	q := "?id=" + url.QueryEscape(snap.Id)
	call(bob, "DELETE", "snapshots/"+full+q, "", 403, nil)
	call(alice, "DELETE", "snapshots/src"+q, "", 200, nil)
	call(alice, "DELETE", "snapshots/src"+q, "", 404, nil)
	call(alice, "DELETE", "snapshots/src", "", 404, nil)

	// Schedules.
	var sch apiclient.FileSnapshotSchedule
	body := call(alice, "PUT", "snapshot-schedules/src", `{"path":"app/"}`, 200, &sch)
	if sch.Path != "app" || sch.Every != "daily" || sch.Keep != 7 || sch.SetBy != "msalice" || sch.NextRun.IsZero() || strings.Contains(body, "last_") {
		t.Errorf("schedule %s", body)
	}
	call(bob, "PUT", "snapshot-schedules/"+full, `{"path":"app"}`, 403, nil)
	call(alice, "PUT", "snapshot-schedules/src", `{"path":"app","every":"yearly"}`, 400, nil)
	call(alice, "PUT", "snapshot-schedules/src", `{"path":"app","keep":1000}`, 400, nil)
	var schedules apiclient.FileSnapshotScheduleList
	call(dave, "GET", "snapshot-schedules/"+full, "", 200, &schedules)
	if len(schedules.Schedules) != 1 || schedules.Schedules[0].Path != "app" {
		t.Errorf("schedules %+v", schedules)
	}
	call(carol, "GET", "snapshot-schedules/"+full, "", 404, nil)
	call(bob, "DELETE", "snapshot-schedules/"+full+"?path=app", "", 403, nil)
	call(alice, "DELETE", "snapshot-schedules/src?path=app", "", 200, nil)
	call(alice, "DELETE", "snapshot-schedules/src?path=app", "", 404, nil)
	if body := call(dave, "GET", "snapshot-schedules/"+full, "", 200, nil); !strings.Contains(body, `"schedules":[]`) {
		t.Errorf("no schedules: %s", body)
	}
	// What was done is in the audit log, once each, and what was refused isn't.
	want := []string{
		"Bucket Snapshot: Took a snapshot of app in bucket msalice--src",
		"Bucket Snapshot: Took a snapshot of bucket msalice--src",
		"Bucket Snapshot Restore: Restored a snapshot of app in bucket msalice--src",
		"Bucket Snapshot Restore: Restored a snapshot of app in bucket msalice--src",
		"Bucket Snapshot Delete: Deleted a snapshot of app in bucket msalice--src",
		"Bucket Snapshot Schedule: Set daily snapshots of app in bucket msalice--src, keeping 7",
		"Bucket Snapshot Schedule: Ended scheduled snapshots of app in bucket msalice--src",
	}
	if !slices.Equal(events, want) {
		t.Errorf("audited %q", events)
	}
	for i := range filestore.MaxSchedules {
		call(alice, "PUT", "snapshot-schedules/src", `{"path":"p`+string(rune('a'+i))+`"}`, 200, nil)
	}
	call(alice, "PUT", "snapshot-schedules/src", `{"path":"more"}`, 409, nil)
}

// The library's snapshot functions, against the real routes.
func TestKnotFilesSnapshotsLibrary(t *testing.T) {
	run, _ := filesEnv(t)
	r := run(`
import knot.files as files

result = {}
files.create_bucket("snaps")
files.write_file("snaps", "app/a b.txt", "one")
s = files.take_snapshot("snaps", "app")
result["snap"] = s
files.write_file("snaps", "app/a b.txt", "two!")
files.write_file("snaps", "app/new", "new")
result["same"] = files.list_snapshots("snaps", "app") == [s]
result["none"] = files.list_snapshots("snaps", "other") == []
res = files.restore_snapshot("snaps", s["id"])
result["restore"] = res
result["text"] = files.read_text("snaps", "app/a b.txt")
result["again"] = files.restore_snapshot("snaps", s["id"])["before"] is None
result["before"] = files.read_text("snaps", res["before"]["folder"] + "a b.txt")
result["whole"] = files.take_snapshot("snaps")["path"] == ""
result["count"] = len(files.list_snapshots("snaps"))
result["deleted"] = files.delete_snapshot("snaps", s["id"])
result["left"] = len(files.list_snapshots("snaps"))

sch = files.set_snapshot_schedule("snaps", "app", every="hourly", keep=3)
result["schedule"] = sch
result["schedules"] = files.list_snapshot_schedules("snaps") == [sch]
files.set_snapshot_schedule("snaps")
result["paths"] = [x["path"] for x in files.list_snapshot_schedules("snaps")]
result["removed"] = files.remove_snapshot_schedule("snaps", "app")
files.remove_snapshot_schedule("snaps")
result["ended"] = files.list_snapshot_schedules("snaps") == []

def fails(f):
    try:
        f()
    except Exception as e:
        return str(e)
    return ""

result["errors"] = [
    fails(lambda: files.take_snapshot("snaps", "gone")),
    fails(lambda: files.restore_snapshot("snaps", s["id"])),
    fails(lambda: files.delete_snapshot("snaps", s["id"])),
    fails(lambda: files.remove_snapshot_schedule("snaps", "app")),
    fails(lambda: files.set_snapshot_schedule("snaps", every="yearly")),
    fails(lambda: files.set_snapshot_schedule("snaps", keep=0)),
    fails(lambda: files.write_file("snaps", ".snapshots/x", "x")),
    fails(lambda: files.list_snapshots("nobucket")),
]
`)
	for _, k := range []string{"same", "none", "again", "whole", "deleted", "schedules", "removed", "ended"} {
		if r[k] != true {
			t.Errorf("%s = %v", k, r[k])
		}
	}
	snap := r["snap"].(map[string]interface{})
	if snap["path"] != "app" || snap["files"] != int64(1) || snap["bytes"] != int64(3) || snap["kind"] != "user" || snap["taken_by"] != "scriptalice" || snap["complete"] != true {
		t.Errorf("snapshot %v", snap)
	}
	res := r["restore"].(map[string]interface{})
	if res["written"] != int64(1) || res["removed"] != int64(1) || res["kept"] != int64(0) || res["before"].(map[string]interface{})["kind"] != "restore" {
		t.Errorf("restore %v", res)
	}
	if r["text"] != "one" || r["before"] != "two!" || r["count"] != int64(3) || r["left"] != int64(2) {
		t.Errorf("text %v, before %v, count %v, left %v", r["text"], r["before"], r["count"], r["left"])
	}
	sch := r["schedule"].(map[string]interface{})
	if sch["path"] != "app" || sch["every"] != "hourly" || sch["keep"] != int64(3) || sch["set_by"] != "scriptalice" || sch["next_run"] == nil || sch["last_run"] != nil || sch["last_result"] != "" {
		t.Errorf("schedule %v", sch)
	}
	if p := r["paths"].([]interface{}); len(p) != 2 || p[0] != "" || p[1] != "app" {
		t.Errorf("schedule paths %v", p)
	}
	for i, e := range r["errors"].([]interface{}) {
		if e == "" {
			t.Errorf("call %d did not raise", i)
		}
	}
}
