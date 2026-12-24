package filestore

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/paularlott/gossip/hlc"
)

// Managed snapshots are kept in a folder of the bucket itself:
//
//	.snapshots/<path>/<name>/   a snapshot of the folder path
//	.snapshots/<name>/          one of the whole bucket
//
// The name is the time in UTC, to the second, with a letter for how it came
// to be taken and six random hex digits: 2026-12-24T020000Z-u3f9a1c. A folder
// with a name of that form somewhere in its path can't be snapshotted, so the
// first such name in a key always ends the path. path/name is a snapshot's id.
//
// Only what is in this file writes there: everything else that comes through
// the Store, whoever asks, finds the folder read-only. Records that arrive by
// replication, from a backup or by a repair are merged as anywhere else.
//
// A snapshot's manifest carries what it says in its metadata too, so listing
// reads one record of each snapshot and no content.

const (
	// SnapshotRoot is the folder managed snapshots are kept in.
	SnapshotRoot = ".snapshots/"

	// snapshotMetaKey is the metadata a manifest carries itself in.
	snapshotMetaKey = "knot-snapshot"

	snapshotTimeFormat = "2006-01-02T150405Z"

	// MaxSnapshotPage is the most snapshots listed at once.
	MaxSnapshotPage = 1000
)

// How a snapshot came to be taken.
const (
	SnapshotByUser    = "user"
	SnapshotScheduled = "scheduled"
	SnapshotByRestore = "restore" // of what a restore was about to replace
)

var snapshotNameRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{6}Z-([usr])[0-9a-f]{6}$`)

var snapshotKinds = map[string]string{"u": SnapshotByUser, "s": SnapshotScheduled, "r": SnapshotByRestore}

var (
	// ErrSnapshotReadOnly is an ErrAccessDenied, so whatever maps that to a
	// status maps this the same.
	ErrSnapshotReadOnly   = fmt.Errorf("%w: the .snapshots folder is read-only: copy files out of it, or restore or delete a whole snapshot", ErrAccessDenied)
	ErrSnapshotEmpty      = errors.New("nothing to snapshot: the folder is empty or does not exist")
	ErrSnapshotPath       = errors.New("this folder can't be snapshotted: give a folder outside .snapshots, with no . or .. in its path nor a name like a snapshot's")
	ErrNoSuchSnapshot     = errors.New("snapshot not found")
	ErrSnapshotIncomplete = errors.New("the snapshot is not whole: it is still being made or has not all reached this server, or it was only partly made or deleted")
)

// RestoreStopped is a restore that failed once it had begun to change files.
type RestoreStopped struct {
	Err    error
	Before string // the snapshot taken before it began, "" if there was nothing to take
}

func (e *RestoreStopped) Error() string {
	if e.Before == "" {
		return fmt.Sprintf("the restore stopped part way: %v: the folder was empty before it; restore again to finish", e.Err)
	}
	return fmt.Sprintf("the restore stopped part way: %v: restore again to finish, or restore snapshot %s for the folder as it was before", e.Err, e.Before)
}

func (e *RestoreStopped) Unwrap() error { return e.Err }

// beforeRestoreWrite, for tests, runs between a restore's snapshot of the
// folder and its changes to it.
var beforeRestoreWrite func()

// inSnapshots reports whether a key is in the folder managed snapshots are
// kept in, or names it.
func inSnapshots(key string) bool {
	return strings.HasPrefix(key, SnapshotRoot) || key == strings.TrimSuffix(SnapshotRoot, "/")
}

// splitSnapshotKey returns the id of the managed snapshot a key is in, and
// the path it is of; the id is "" for a key in none.
func splitSnapshotKey(key string) (id, path string) {
	rest, ok := strings.CutPrefix(key, SnapshotRoot)
	if !ok {
		return "", ""
	}
	for at := 0; ; {
		n := strings.IndexByte(rest[at:], '/')
		if n < 0 {
			return "", ""
		}
		if snapshotNameRe.MatchString(rest[at : at+n]) {
			return rest[:at+n], strings.TrimSuffix(rest[:at], "/")
		}
		at += n + 1
	}
}

// changeName is the key a changed file is reported under: a change within a
// managed snapshot is reported as one of the snapshot's folder, so making or
// deleting one is not thousands of changes.
func changeName(key string) string {
	if id, _ := splitSnapshotKey(key); id != "" {
		return SnapshotRoot + id + "/"
	}
	return key
}

// snapshotPath tidies a path to be snapshotted, "" for the whole bucket.
func snapshotPath(path string) (string, error) {
	path = strings.Trim(path, "/")
	if path == "" {
		return "", nil
	}
	if id, _ := splitSnapshotKey(SnapshotRoot + path + "/"); id != "" || !ValidKey(path) || inSnapshots(path) {
		return "", ErrSnapshotPath
	}
	return path, nil
}

// folderPrefix is what the keys below a folder start with.
func folderPrefix(path string) string {
	if path == "" {
		return ""
	}
	return path + "/"
}

// onlyMarker reports whether files are just the marker that keeps the folder.
func onlyMarker(files []*Object, prefix string) bool {
	return len(files) == 1 && files[0].Key == prefix
}

// snapshotMeta is the metadata a manifest is written with: where it was taken
// from is left to its key. An ordinary snapshot has none.
func snapshotMeta(snap *Snapshot) map[string]string {
	if snap.Kind == "" {
		return nil
	}
	m := *snap
	m.SourceBucket, m.SourcePath = "", ""
	data, _ := json.Marshal(m)
	return map[string]string{snapshotMetaKey: string(data)}
}

// SnapshotInfo is a managed snapshot.
type SnapshotInfo struct {
	Id   string // <path>/<name>, or <name> for one of the whole bucket
	Path string // the folder it is of, "" for the whole bucket
	// Of one that is not complete only Kind and TakenAt, to the second, are
	// known.
	Snapshot
	// Complete is false while it is being made or deleted, and for one that
	// failed to be.
	Complete bool
}

// Folder is the snapshot's folder in the bucket.
func (i *SnapshotInfo) Folder() string { return SnapshotRoot + i.Id + "/" }

// lockSnapshots has managed snapshots and restores of a bucket on this server
// take turns, so none is taken of a folder part way through being restored.
func (s *Store) lockSnapshots(bucketId string) func() {
	mu, _ := s.snapLocks.LoadOrStore(bucketId, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

// ---------------------------------------------------------------------------
// Taking
// ---------------------------------------------------------------------------

// TakeSnapshot takes a managed snapshot of a folder, "" for the whole bucket.
func (s *Store) TakeSnapshot(p *Principal, bucket, path string) (*SnapshotInfo, error) {
	id, err := s.checkBucketId(p, bucket, AccessWrite)
	if err != nil {
		return nil, err
	}
	defer s.lockSnapshots(id)()
	info, _, err := s.takeSnapshot(p, bucket, path, &Snapshot{Kind: SnapshotByUser, By: p.UserId})
	return info, err
}

// takeSnapshot takes a snapshot, returning it and the records it was made
// from. The caller holds the bucket's snapshot lock.
func (s *Store) takeSnapshot(p *Principal, bucket, path string, managed *Snapshot) (*SnapshotInfo, []*Object, error) {
	path, err := snapshotPath(path)
	if err != nil {
		return nil, nil, err
	}
	raw := make([]byte, 3)
	if _, err := rand.Read(raw); err != nil {
		return nil, nil, err
	}
	id := folderPrefix(path) + s.now().UTC().Format(snapshotTimeFormat) + "-" + managed.Kind[:1] + hex.EncodeToString(raw)
	snap, files, err := s.snapshotFolder(p, bucket, path, bucket, SnapshotRoot+id, managed)
	if errors.Is(err, ErrNoSuchKey) {
		err = ErrSnapshotEmpty
	}
	if err != nil {
		return nil, nil, err
	}
	return &SnapshotInfo{Id: id, Path: path, Snapshot: *snap, Complete: true}, files, nil
}

// ---------------------------------------------------------------------------
// Listing
// ---------------------------------------------------------------------------

// ListSnapshots lists the managed snapshots of a folder and those below it,
// "" for all in the bucket, newest first: at most limit of them, following on
// from the cursor after. It returns how many there are in all and the cursor
// to continue with, "" at the end.
func (s *Store) ListSnapshots(p *Principal, bucket, path, after string, limit int) (page []*SnapshotInfo, total int, next string, err error) {
	if path, err = snapshotPath(path); err != nil {
		return nil, 0, "", err
	}
	if limit <= 0 || limit > MaxSnapshotPage {
		limit = MaxSnapshotPage
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, err := s.bucketForLocked(p, bucket, AccessRead)
	if err != nil {
		return nil, 0, "", err
	}
	all, err := s.snapshotsLocked(b.Id, path, true)
	if err != nil {
		return nil, 0, "", err
	}

	// A cursor names the place of the last snapshot listed, which may have
	// gone since.
	place := func(i *SnapshotInfo) string { return i.TakenAt.UTC().Format("20060102150405.000000000") + "_" + i.Id }
	start := 0
	if after != "" {
		start = sort.Search(len(all), func(i int) bool { return place(all[i]) < after })
	}
	page = all[start:]
	if len(page) > limit {
		page = page[:limit]
		next = place(page[limit-1])
	}
	return page, len(all), next, nil
}

// snapshotsLocked finds the snapshots of path, with below those of the
// folders in it too, newest first. It steps from folder to folder, so it
// takes no longer for snapshots of many files. The caller holds s.mu.
func (s *Store) snapshotsLocked(bucketId, path string, below bool) ([]*SnapshotInfo, error) {
	var out []*SnapshotInfo
	base := objectPrefix(bucketId)
	prefix := SnapshotRoot + folderPrefix(path)
	err := s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{Prefix: objectKey(bucketId, prefix)})
		defer it.Close()
		for it.Rewind(); it.Valid(); {
			key := string(it.Item().Key()[len(base):])
			id, of := splitSnapshotKey(key)
			if id != "" && (below || of == path) {
				info, err := s.snapshotLocked(txn, bucketId, id)
				if err != nil {
					return err
				}
				if info != nil {
					out = append(out, info)
				}
				it.Seek(objectKey(bucketId, prefixEnd(SnapshotRoot+id+"/")))
				continue
			}
			if n := strings.IndexByte(key[len(prefix):], '/'); n >= 0 && !below {
				it.Seek(objectKey(bucketId, prefixEnd(key[:len(prefix)+n+1])))
				continue
			}
			it.Next()
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		if !out[i].TakenAt.Equal(out[j].TakenAt) {
			return out[i].TakenAt.After(out[j].TakenAt)
		}
		return out[i].Id > out[j].Id
	})
	return out, err
}

// snapshotLocked describes a snapshot, nil when there is none with that id.
// The caller holds s.mu.
func (s *Store) snapshotLocked(txn *badger.Txn, bucketId, id string) (*SnapshotInfo, error) {
	got, path := splitSnapshotKey(SnapshotRoot + id + "/")
	if id == "" || got != id {
		return nil, nil
	}
	info := &SnapshotInfo{Id: id, Path: path}
	name := id[len(folderPrefix(path)):]
	info.TakenAt, _ = time.Parse(snapshotTimeFormat, name[:len(snapshotTimeFormat)])
	info.Kind = snapshotKinds[name[len(snapshotTimeFormat)+1:][:1]]

	manifest, err := getObject(txn, bucketId, info.Folder()+SnapshotManifest)
	if err != nil {
		return nil, err
	}
	if manifest == nil {
		// Being made, or its making failed: one of its files says it is there.
		it := txn.NewIterator(badger.IteratorOptions{PrefetchValues: true, PrefetchSize: 1, Prefix: objectKey(bucketId, info.Folder())})
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			var o *Object
			if err := it.Item().Value(func(v []byte) (err error) { o, err = decodeObject(v); return }); err != nil {
				return nil, err
			}
			if s.liveLocked(o) {
				return info, nil
			}
		}
		return nil, nil
	}
	if !s.liveLocked(manifest) {
		return nil, nil // the last of it to be deleted
	}
	var snap Snapshot
	if json.Unmarshal([]byte(manifest.Meta[snapshotMetaKey]), &snap) == nil {
		info.Snapshot, info.Complete = snap, true
		info.SourceBucket, info.SourcePath = s.buckets[bucketId].Name, path
	}
	return info, nil
}

// getSnapshotLocked is snapshotLocked in a read of its own, failing when
// there is no such snapshot.
func (s *Store) getSnapshotLocked(bucketId, id string) (info *SnapshotInfo, err error) {
	err = s.db.View(func(txn *badger.Txn) (err error) {
		info, err = s.snapshotLocked(txn, bucketId, id)
		return
	})
	if err == nil && info == nil {
		err = ErrNoSuchSnapshot
	}
	return info, err
}

// ---------------------------------------------------------------------------
// Deleting
// ---------------------------------------------------------------------------

// DeleteSnapshot deletes a managed snapshot, complete or not. Only the
// bucket's owner or a file administrator may.
func (s *Store) DeleteSnapshot(p *Principal, bucket, id string) (*SnapshotInfo, error) {
	bucketId, err := s.checkBucketId(p, bucket, AccessOwner)
	if err != nil {
		return nil, err
	}
	defer s.lockSnapshots(bucketId)()
	return s.removeSnapshot(bucketId, strings.Trim(id, "/"), p.Writer)
}

// removeSnapshot deletes a snapshot: its manifest first says it is no longer
// whole, and goes last. The caller holds the bucket's snapshot lock.
func (s *Store) removeSnapshot(bucketId, id, writer string) (*SnapshotInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	info, err := s.getSnapshotLocked(bucketId, id)
	if err != nil {
		return nil, err
	}
	manifest := info.Folder() + SnapshotManifest
	var files []*Object
	if err := s.db.View(func(txn *badger.Txn) (err error) {
		files, err = s.readFolder(txn, bucketId, info.Folder())
		return
	}); err != nil {
		return nil, err
	}

	if m := s.liveObjectLocked(bucketId, manifest); m != nil {
		o := m.clone()
		delete(o.Meta, snapshotMetaKey)
		o.UpdatedAt, o.Writer = hlc.Now(), writer
		if err := s.applyAndCommit([]objectOp{{obj: o, basedOnCur: true, pre: func(txn *badger.Txn, cur *Object) error {
			if !s.liveLocked(cur) {
				return errSkipOp
			}
			return nil
		}}}); err != nil {
			return nil, err
		}
	}
	ops := make([]objectOp, 0, len(files)+1)
	for _, f := range files {
		ops = append(ops, s.deleteOp(bucketId, f.Key, writer, func(cur *Object) bool { return s.liveLocked(cur) }))
	}
	// Its deletion is recorded even if it had none, so listing has only that
	// to look at, not every file that was deleted.
	ops = append(ops, s.deleteOp(bucketId, manifest, writer, func(*Object) bool { return true }))
	return info, s.applyAndCommit(ops)
}

// deleteOp deletes a file if the record there now passes want.
func (s *Store) deleteOp(bucketId, key, writer string, want func(cur *Object) bool) objectOp {
	return objectOp{
		obj: &Object{
			BucketId:   bucketId,
			Key:        key,
			ModifiedAt: time.Now().UTC(),
			SourceNode: s.nodeId,
			UpdatedAt:  hlc.Now(),
			IsDeleted:  true,
			Writer:     writer,
		},
		basedOnCur: true,
		pre: func(txn *badger.Txn, cur *Object) error {
			if !want(cur) {
				return errSkipOp
			}
			return nil
		},
	}
}

// applyAndCommit applies changes and sends out those made, even when it
// fails part way. The caller holds s.mu.
func (s *Store) applyAndCommit(ops []objectOp) error {
	_, err := s.applyCounted(ops)
	return err
}

func (s *Store) applyCounted(ops []objectOp) (int, error) {
	changed, err := s.applyObjects(ops)
	if len(changed) > 0 {
		s.commit(nil, changed)
	}
	return len(changed), err
}

// ---------------------------------------------------------------------------
// Restoring
// ---------------------------------------------------------------------------

// RestoreResult is what a restore did.
type RestoreResult struct {
	Snapshot *SnapshotInfo // the one restored
	Before   *SnapshotInfo // the one taken first, nil if the folder was empty or already as the snapshot
	Written  int           // files written: those that differed or had gone
	Removed  int           // files removed: those added since
	Kept     int           // files others changed as it ran, left as they made them
}

// RestoreSnapshot makes the folder a snapshot is of what it was when the
// snapshot was taken, without copying any content: files that differ or have
// gone are written, then those added since are removed. A snapshot of the
// folder as it is now is taken first, so nothing is lost.
//
// It restores over exactly what that snapshot holds. A file changed or added
// by someone else after it, while the restore runs, is left alone, as it would
// be had it been written just after the restore. So a restore and other writes,
// or another restore, never lose a file that no snapshot has.
//
// It fails before changing anything if the bucket owner's quota has no room
// for the snapshot taken first and then the files restored. Changes are made
// in batches: a failure after they have begun is a RestoreStopped, and leaves
// some files restored and others not.
func (s *Store) RestoreSnapshot(p *Principal, bucket, id string) (*RestoreResult, error) {
	id = strings.Trim(id, "/")
	bucketId, err := s.checkBucketId(p, bucket, AccessWrite)
	if err != nil {
		return nil, err
	}
	defer s.lockSnapshots(bucketId)()
	owner, limit, err := s.quotaFor(p, bucket, AccessWrite)
	if err != nil {
		return nil, err
	}

	// The snapshot, whole, and the folder as it is.
	var from, base []*Object
	res := &RestoreResult{}
	err = func() error {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if res.Snapshot, err = s.getSnapshotLocked(bucketId, id); err != nil {
			return err
		}
		if !res.Snapshot.Complete {
			return ErrSnapshotIncomplete
		}
		if err := s.db.View(func(txn *badger.Txn) (err error) {
			if from, err = s.readFolder(txn, bucketId, res.Snapshot.Folder()); err != nil {
				return err
			}
			base, err = s.readFolder(txn, bucketId, folderPrefix(res.Snapshot.Path))
			return err
		}); err != nil {
			return err
		}
		// Its files can still be on their way here from the server that made
		// it: restoring without them would remove them from the folder.
		if len(from) != res.Snapshot.Files+res.Snapshot.Folders || totalSize(from) != res.Snapshot.Bytes {
			return ErrSnapshotIncomplete
		}
		// Room for the snapshot of what is there, and then for the files
		// restored in place of it.
		release, err := s.reserveLocked(owner, limit, max(totalSize(base), totalSize(from))+maxManifestSize)
		if err == nil {
			release()
		}
		return err
	}()
	if err != nil {
		return nil, err
	}
	prefix := folderPrefix(res.Snapshot.Path)
	if sameFiles(from, base, res.Snapshot.Folder(), prefix) {
		return res, nil
	}

	if len(base) > 0 && !onlyMarker(base, prefix) {
		before, files, err := s.takeSnapshot(p, bucket, res.Snapshot.Path, &Snapshot{Kind: SnapshotByRestore, By: p.UserId})
		if err != nil && !errors.Is(err, ErrSnapshotEmpty) {
			return nil, err
		}
		// What it holds is what may be replaced: nothing, if the folder was
		// emptied meanwhile.
		res.Before, base = before, files
	}
	if beforeRestoreWrite != nil {
		beforeRestoreWrite()
	}

	started, err := s.restoreFiles(p, bucketId, limit, from, base, res)
	if err == nil {
		return res, nil
	}
	if started {
		stopped := &RestoreStopped{Err: err}
		if res.Before != nil {
			stopped.Before = res.Before.Id
		}
		return nil, stopped
	}
	// Nothing was changed, so what was taken first is not needed.
	if res.Before != nil {
		if _, rerr := s.removeSnapshot(bucketId, res.Before.Id, p.Writer); rerr != nil {
			s.logger.Error("file storage: removing the snapshot of a restore that was refused", "error", rerr)
		}
	}
	return nil, err
}

// maxManifestSize is more than a manifest takes.
const maxManifestSize = 4 << 10

func totalSize(files []*Object) int64 {
	var n int64
	for _, o := range files {
		n += o.Size
	}
	return n
}

// restoreFiles writes the snapshot's files over base, the folder's as they
// were read, and removes the others. It reports whether it changed anything.
func (s *Store) restoreFiles(p *Principal, bucketId string, limit int64, from, base []*Object, res *RestoreResult) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b := s.buckets[bucketId]
	if !live(b) || b.AccessFor(p) < AccessWrite {
		return false, ErrAccessDenied
	}

	prefix, folder := folderPrefix(res.Snapshot.Path), res.Snapshot.Folder()
	was := make(map[string]*Object, len(base))
	for _, o := range base {
		was[o.Key] = o
	}
	// Whether the file there now is the one that was read.
	unchanged := func(cur, read *Object) bool {
		if read == nil {
			return !s.liveLocked(cur)
		}
		return s.liveLocked(cur) && cur.UpdatedAt == read.UpdatedAt
	}

	var writes, deletes []objectOp
	delta := totalSize(from) - totalSize(base)
	for _, src := range from {
		key := prefix + src.Key[len(folder):]
		read := was[key]
		delete(was, key)
		if read != nil && sameFile(src, read) {
			continue
		}
		o := src.clone()
		o.Key = key
		o.Writer = p.Writer
		o.UpdatedAt = hlc.Now()
		if !s.isMissing(src.SHA256) {
			o.SourceNode = s.nodeId
		}
		writes = append(writes, objectOp{
			obj:        o,
			basedOnCur: true,
			pre: func(txn *badger.Txn, cur *Object) error {
				if !unchanged(cur, read) {
					return errSkipOp
				}
				// Another server can have deleted the snapshot meanwhile.
				if refs, err := getRef(txn, o.SHA256); err != nil {
					return err
				} else if refs == 0 {
					return ErrSnapshotIncomplete
				}
				return nil
			},
		})
	}
	for _, read := range base {
		if was[read.Key] != nil {
			deletes = append(deletes, s.deleteOp(bucketId, read.Key, p.Writer, func(cur *Object) bool { return unchanged(cur, read) }))
		}
	}

	release, err := s.reserveLocked(b.OwnerId, limit, delta)
	if err != nil {
		return false, err
	}
	defer release()
	res.Written, err = s.applyCounted(writes)
	if err != nil {
		return res.Written > 0, err
	}
	res.Removed, err = s.applyCounted(deletes)
	res.Kept = len(writes) + len(deletes) - res.Written - res.Removed
	return res.Written+res.Removed > 0, err
}

// sameFile reports whether two records are of the same file, but for where
// they are.
func sameFile(a, b *Object) bool {
	return a.SHA256 == b.SHA256 && a.Size == b.Size && a.ETag == b.ETag && a.ContentType == b.ContentType &&
		a.ModifiedAt.Equal(b.ModifiedAt) && maps.Equal(a.Meta, b.Meta)
}

// sameFiles reports whether two folders, each read in key order, hold the
// same files.
func sameFiles(a, b []*Object, aPrefix, bPrefix string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key[len(aPrefix):] != b[i].Key[len(bPrefix):] || !sameFile(a[i], b[i]) {
			return false
		}
	}
	return true
}
