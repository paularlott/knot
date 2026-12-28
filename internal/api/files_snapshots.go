package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/rest"
)

// Managed snapshots: those knot keeps in a bucket's .snapshots folder, taken
// by users or by a schedule, that can be listed, restored and deleted.

func snapshotResponse(i *filestore.SnapshotInfo, names *nameResolver) *apiclient.FileManagedSnapshot {
	if i == nil {
		return nil
	}
	out := &apiclient.FileManagedSnapshot{
		Id:       i.Id,
		Folder:   i.Folder(),
		Path:     i.Path,
		TakenAt:  i.TakenAt,
		Files:    i.Files,
		Folders:  i.Folders,
		Bytes:    i.Bytes,
		Kind:     i.Kind,
		Complete: i.Complete,
	}
	if i.By != "" {
		out.TakenById, out.TakenBy = i.By, names.user(i.By)
	}
	return out
}

// snapshotOf names what a snapshot or schedule is of, for the audit log.
func snapshotOf(bucket, path string) string {
	if path == "" {
		return "bucket " + bucket
	}
	return path + " in bucket " + bucket
}

// GET /api/files/snapshots/{bucket}: list snapshots, newest first.
func HandleListFileSnapshots(w http.ResponseWriter, r *http.Request) {
	store, _, p, ok := filesContext(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	page, total, next, err := store.ListSnapshots(p, filestore.ResolveName(p, r.PathValue("bucket")), q.Get("path"), q.Get("after"), limit)
	if err != nil {
		filesError(w, r, err)
		return
	}
	names := newNameResolver()
	list := apiclient.FileManagedSnapshotList{Snapshots: make([]apiclient.FileManagedSnapshot, 0, len(page)), Total: total, Next: next}
	for _, i := range page {
		list.Snapshots = append(list.Snapshots, *snapshotResponse(i, names))
	}
	rest.WriteResponse(http.StatusOK, w, r, list)
}

// POST /api/files/snapshots/{bucket}: take a snapshot of a folder or the
// whole bucket.
func HandleTakeFileSnapshot(w http.ResponseWriter, r *http.Request) {
	store, user, p, ok := filesContext(w, r)
	if !ok {
		return
	}
	var req apiclient.FileTakeSnapshotRequest
	if err := rest.DecodeRequestBody(w, r, &req); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	rest.NoDeadlines(w)
	bucket := filestore.ResolveName(p, r.PathValue("bucket"))
	i, err := store.TakeSnapshot(p, bucket, req.Path)
	if err != nil {
		filesError(w, r, err)
		return
	}
	auditBucket(r, user, model.AuditEventBucketSnapshot, "Took a snapshot of "+snapshotOf(bucket, i.Path), bucket, map[string]interface{}{
		"path": i.Path, "snapshot": i.Id,
	})
	rest.WriteResponse(http.StatusCreated, w, r, snapshotResponse(i, newNameResolver()))
}

// POST /api/files/snapshots/{bucket}/restore: make a folder what it was when
// a snapshot of it was taken.
func HandleRestoreFileSnapshot(w http.ResponseWriter, r *http.Request) {
	store, user, p, ok := filesContext(w, r)
	if !ok {
		return
	}
	var req apiclient.FileRestoreSnapshotRequest
	if err := rest.DecodeRequestBody(w, r, &req); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	rest.NoDeadlines(w)
	bucket := filestore.ResolveName(p, r.PathValue("bucket"))
	b, err := store.GetBucket(p, bucket)
	if err == nil && b.Access < filestore.AccessWrite {
		err = filestore.ErrAccessDenied
	}
	if err != nil {
		filesError(w, r, err)
		return
	}

	// Restores through one server take turns; the lock has those through the
	// zone's other servers wait too, where they could mix two snapshots.
	if transport := service.GetTransport(); transport != nil {
		lockId := "files-restore-" + b.Id
		token, err := transport.LockResource(lockId)
		if err != nil {
			writeLockError(w, r, err, "restore snapshots", http.StatusConflict, "another restore in this bucket is running: try again")
			return
		}
		defer transport.UnlockResource(lockId, token)
	}

	res, err := store.RestoreSnapshot(p, bucket, req.Id)
	var stopped *filestore.RestoreStopped
	if errors.As(err, &stopped) {
		auditBucket(r, user, model.AuditEventBucketSnapshotRestore, "Restore of a snapshot in bucket "+bucket+" stopped part way", bucket, map[string]interface{}{
			"snapshot": req.Id, "before": stopped.Before, "error": stopped.Err.Error(),
		})
		rest.WriteResponse(http.StatusInternalServerError, w, r, apiclient.FileRestoreStopped{Error: err.Error(), Before: stopped.Before})
		return
	}
	if err != nil {
		filesError(w, r, err)
		return
	}
	names := newNameResolver()
	out := apiclient.FileRestoreSnapshotResponse{
		Snapshot: *snapshotResponse(res.Snapshot, names),
		Before:   snapshotResponse(res.Before, names),
		Written:  res.Written,
		Removed:  res.Removed,
		Kept:     res.Kept,
	}
	props := map[string]interface{}{"path": res.Snapshot.Path, "snapshot": res.Snapshot.Id, "written": res.Written, "removed": res.Removed}
	if res.Before != nil {
		props["before"] = res.Before.Id
	}
	auditBucket(r, user, model.AuditEventBucketSnapshotRestore, "Restored a snapshot of "+snapshotOf(bucket, res.Snapshot.Path), bucket, props)
	rest.WriteResponse(http.StatusOK, w, r, out)
}

// DELETE /api/files/snapshots/{bucket}?id=: delete a snapshot.
func HandleDeleteFileSnapshot(w http.ResponseWriter, r *http.Request) {
	store, user, p, ok := filesContext(w, r)
	if !ok {
		return
	}
	rest.NoDeadlines(w)
	bucket := filestore.ResolveName(p, r.PathValue("bucket"))
	i, err := store.DeleteSnapshot(p, bucket, r.URL.Query().Get("id"))
	if err != nil {
		filesError(w, r, err)
		return
	}
	auditBucket(r, user, model.AuditEventBucketSnapshotDelete, "Deleted a snapshot of "+snapshotOf(bucket, i.Path), bucket, map[string]interface{}{
		"path": i.Path, "snapshot": i.Id,
	})
	rest.WriteResponse(http.StatusOK, w, r, struct {
		Status bool `json:"status" msgpack:"status"`
	}{true})
}

func scheduleResponse(c filestore.SnapshotSchedule, names *nameResolver) apiclient.FileSnapshotSchedule {
	out := apiclient.FileSnapshotSchedule{
		Path:         c.Path,
		Every:        c.Every,
		Keep:         c.Keep,
		SetAt:        c.SetAt,
		NextRun:      c.NextRun(time.Now()),
		LastResult:   c.LastResult,
		LastError:    c.LastError,
		LastSnapshot: c.LastSnapshot,
	}
	if c.SetBy != "" {
		out.SetBy = names.user(c.SetBy)
	}
	if !c.LastRun.IsZero() {
		out.LastRun = &c.LastRun
	}
	return out
}

// GET /api/files/snapshot-schedules/{bucket}: a bucket's snapshot schedules.
func HandleListFileSnapshotSchedules(w http.ResponseWriter, r *http.Request) {
	store, _, p, ok := filesContext(w, r)
	if !ok {
		return
	}
	schedules, err := store.SnapshotSchedules(p, filestore.ResolveName(p, r.PathValue("bucket")))
	if err != nil {
		filesError(w, r, err)
		return
	}
	names := newNameResolver()
	list := apiclient.FileSnapshotScheduleList{Schedules: make([]apiclient.FileSnapshotSchedule, 0, len(schedules))}
	for _, c := range schedules {
		list.Schedules = append(list.Schedules, scheduleResponse(c, names))
	}
	rest.WriteResponse(http.StatusOK, w, r, list)
}

// PUT /api/files/snapshot-schedules/{bucket}: set the schedule of a folder or
// the whole bucket.
func HandleSetFileSnapshotSchedule(w http.ResponseWriter, r *http.Request) {
	store, user, p, ok := filesContext(w, r)
	if !ok {
		return
	}
	var req apiclient.FileSnapshotScheduleRequest
	if err := rest.DecodeRequestBody(w, r, &req); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	bucket := filestore.ResolveName(p, r.PathValue("bucket"))
	c, err := store.SetSnapshotSchedule(p, bucket, req.Path, req.Every, req.Keep)
	if err != nil {
		filesError(w, r, err)
		return
	}
	auditBucket(r, user, model.AuditEventBucketSnapshotSchedule, fmt.Sprintf("Set %s snapshots of %s, keeping %d", c.Every, snapshotOf(bucket, c.Path), c.Keep), bucket, map[string]interface{}{
		"path": c.Path, "every": c.Every, "keep": c.Keep,
	})
	rest.WriteResponse(http.StatusOK, w, r, scheduleResponse(*c, newNameResolver()))
}

// DELETE /api/files/snapshot-schedules/{bucket}?path=: end a schedule.
func HandleDeleteFileSnapshotSchedule(w http.ResponseWriter, r *http.Request) {
	store, user, p, ok := filesContext(w, r)
	if !ok {
		return
	}
	bucket, path := filestore.ResolveName(p, r.PathValue("bucket")), r.URL.Query().Get("path")
	if err := store.RemoveSnapshotSchedule(p, bucket, path); err != nil {
		filesError(w, r, err)
		return
	}
	auditBucket(r, user, model.AuditEventBucketSnapshotSchedule, "Ended scheduled snapshots of "+snapshotOf(bucket, path), bucket, map[string]interface{}{"path": path})
	rest.WriteResponse(http.StatusOK, w, r, struct {
		Status bool `json:"status" msgpack:"status"`
	}{true})
}
