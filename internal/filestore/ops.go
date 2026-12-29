package filestore

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database/model"
)

// BucketInfo is a bucket with its usage.
type BucketInfo struct {
	Bucket
	Size   int64
	Count  int
	Access int // effective access, owner for a file administrator
	// Granted and Via are the access the principal holds in their own right
	// and how (ViaOwner, ViaUser, ViaGroup, ViaAll), ignoring a file
	// administrator's blanket access; Via is empty when that is all they have.
	Granted int
	Via     string
}

// ---------------------------------------------------------------------------
// Buckets
// ---------------------------------------------------------------------------

// CreateBucket creates a bucket owned by the principal.
func (s *Store) CreateBucket(p *Principal, name string) (*Bucket, error) {
	if p.Limit != nil {
		return nil, ErrAccessDenied
	}
	if !p.mayOwn() {
		return nil, ErrCannotOwn
	}
	if !ValidBucketName(name) {
		return nil, ErrInvalidName
	}
	limit, err := s.bucketLimitFor(p.UserId)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.byName[name] != "" {
		s.mu.Unlock()
		return nil, ErrBucketExists
	}
	if limit > 0 && len(s.owned[p.UserId]) >= limit {
		s.mu.Unlock()
		return nil, ErrBucketLimit
	}
	b := &Bucket{
		Id:        NewBucketId(),
		Name:      name,
		OwnerId:   p.UserId,
		Grants:    []Grant{},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: hlc.Now(),
	}
	if _, _, err := s.applyBucketLocked(b); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.mu.Unlock()

	s.commit([]*Bucket{b}, nil)
	return b.clone(), nil
}

// DeleteBucket deletes a bucket; with force its objects go with it,
// otherwise it must be empty.
func (s *Store) DeleteBucket(p *Principal, name string, force bool) error {
	s.mu.Lock()
	b, err := s.bucketForLocked(p, name, AccessOwner)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if !force {
		if st := s.statsIfAny(b.Id); st != nil {
			if _, count := st.usage(); count > 0 {
				s.mu.Unlock()
				return ErrBucketNotEmpty
			}
		}
	}
	nb := b.clone()
	nb.IsDeleted = true
	if _, _, err := s.changeBucketLocked(b, nb); err != nil {
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()

	s.commit([]*Bucket{nb}, nil)
	return nil
}

// GetBucket returns a bucket the principal can see.
func (s *Store) GetBucket(p *Principal, name string) (*BucketInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	b, err := s.bucketForLocked(p, name, AccessRead)
	if err != nil {
		return nil, err
	}
	return s.infoLocked(b, p), nil
}

func (s *Store) infoLocked(b *Bucket, p *Principal) *BucketInfo {
	info := &BucketInfo{Bucket: *b.clone(), Access: b.AccessFor(p)}
	info.Granted, info.Via, _ = b.AccessVia(p)
	if st := s.statsIfAny(b.Id); st != nil {
		info.Size, info.Count = st.usage()
	}
	return info
}

// Describe returns a bucket as p would see it without checking p may see
// it, for reporting the result of an action p was allowed to take, such as
// a transfer that leaves them without access.
func (s *Store) Describe(p *Principal, name string) (*BucketInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	b := s.bucketByNameLocked(name)
	if !live(b) {
		return nil, ErrNoSuchBucket
	}
	return s.infoLocked(b, p), nil
}

// ListBuckets lists the buckets the principal owns or that are shared with
// them. With all set, a file administrator sees every bucket.
func (s *Store) ListBuckets(p *Principal, all bool) []*BucketInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []*BucketInfo
	for _, b := range s.buckets {
		if !live(b) {
			continue
		}
		info := s.infoLocked(b, p)
		if info.Granted == AccessNone && !(all && p.isAdmin()) {
			continue
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// derivedRoom is how many stamps after a version of a bucket are kept for the
// changes servers derive from it by themselves, in DeleteUser and when names
// clash: a microsecond's worth.
const derivedRoom = 1 << hlc.CounterBits

// changeBucketLocked stores nb, a change someone makes to b, as
// applyBucketLocked does. It is stamped now, or if b was stamped by a clock
// ahead of this one, after b and all derived from it, and unlike the change
// another server makes to b meanwhile: see model.StampAfter.
func (s *Store) changeBucketLocked(b, nb *Bucket) (*Bucket, []*Bucket, error) {
	at, err := model.StampAfter(s.nodeId, b.UpdatedAt+derivedRoom-1)
	if err != nil {
		return nil, nil, err
	}
	if !at.After(b.UpdatedAt) { // the room is past the end of time
		return nil, nil, model.ErrStampLimit
	}
	nb.UpdatedAt = at
	return s.applyBucketLocked(nb)
}

func (s *Store) updateBucket(p *Principal, name string, need int, fn func(b *Bucket) error) (*Bucket, error) {
	s.mu.Lock()
	b, err := s.bucketForLocked(p, name, need)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	nb := b.clone()
	if err := fn(nb); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if _, _, err := s.changeBucketLocked(b, nb); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.mu.Unlock()

	s.commit([]*Bucket{nb}, nil)
	return nb.clone(), nil
}

// SetGrant shares a bucket, replacing any existing grant to the same principal.
func (s *Store) SetGrant(p *Principal, name string, g Grant) (*Bucket, error) {
	if g.Access != GrantRead && g.Access != GrantWrite {
		return nil, ErrInvalidGrant
	}
	if g.Type == GrantAll {
		g.Id = ""
	}
	return s.updateBucket(p, name, AccessOwner, func(b *Bucket) error {
		// Checked after access so others' buckets stay invisible.
		if !p.mayShare() {
			return ErrCannotShare
		}
		// Update an existing grant in place so the list keeps its order.
		for i, eg := range b.Grants {
			if eg.Type == g.Type && eg.Id == g.Id {
				b.Grants[i] = g
				return nil
			}
		}
		if len(b.Grants) >= MaxGrants {
			return ErrTooManyGrants
		}
		b.Grants = append(b.Grants, g)
		return nil
	})
}

// RemoveGrant stops sharing a bucket with a principal.
func (s *Store) RemoveGrant(p *Principal, name, grantType, id string) (*Bucket, error) {
	if grantType == GrantAll {
		id = ""
	}
	return s.updateBucket(p, name, AccessOwner, func(b *Bucket) error {
		// Checked after access so others' buckets stay invisible.
		if !p.mayShare() {
			return ErrCannotShare
		}
		b.Grants = withoutGrant(b.Grants, grantType, id)
		return nil
	})
}

// TransferBucket gives a bucket to a new owner. The owner may transfer their
// own bucket with the transfer permission; a file administrator may transfer
// any. The bucket moves into the new owner's namespace, so its name changes
// from "<old>--<short>" to "<new>--<short>"; its id, and so its files, stay
// where they are. With checkLimits set the new owner must be under their
// bucket limit and have room for the content.
func (s *Store) TransferBucket(p *Principal, name, newOwnerId, newOwnerUsername string, checkLimits bool) (*Bucket, error) {
	newName, err := FullName(newOwnerUsername, ShortName(name))
	if err != nil {
		return nil, err
	}
	var quota int64
	var maxBuckets int
	if checkLimits {
		if quota, err = s.quotaLimit(newOwnerId); err != nil {
			return nil, err
		}
		if maxBuckets, err = s.bucketLimitFor(newOwnerId); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	b, err := s.bucketForLocked(p, name, AccessOwner)
	if err == nil && !p.mayTransfer() {
		err = ErrCannotTransfer
	}
	if err == nil && b.OwnerId == newOwnerId {
		s.mu.Unlock()
		return b.clone(), nil
	}
	if err == nil && s.byName[newName] != "" {
		err = ErrTransferNameTaken
	}
	if err == nil && maxBuckets > 0 && len(s.owned[newOwnerId]) >= maxBuckets {
		err = ErrBucketLimit
	}
	if err == nil {
		var size int64
		if st := s.statsIfAny(b.Id); st != nil {
			size, _ = st.usage()
		}
		err = s.roomLocked(newOwnerId, quota, size)
	}
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}

	// The new owner holds full access, so a grant to them is redundant.
	nb := b.clone()
	nb.Name = newName
	nb.OwnerId = newOwnerId
	nb.Grants = withoutGrant(nb.Grants, GrantUser, newOwnerId)
	if _, _, err := s.changeBucketLocked(b, nb); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.mu.Unlock()

	s.commit([]*Bucket{nb}, nil)
	return nb.clone(), nil
}

// BucketRename is a bucket whose name changed with its owner's username.
type BucketRename struct {
	Id      string
	OldName string
	NewName string
}

// RenameOwnerBuckets renames the buckets a user owns to follow a change of
// their username, "<new username>--<name>". A name already taken gets a
// suffix. It returns what it renamed, for the caller to log.
func (s *Store) RenameOwnerBuckets(userId, username string) ([]BucketRename, error) {
	s.mu.Lock()
	ids := make([]string, 0, len(s.owned[userId]))
	for id := range s.owned[userId] {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var out []BucketRename
	var changed []*Bucket
	var firstErr error
	for _, id := range ids {
		b := s.buckets[id]
		want, err := FullName(username, ShortName(b.Name))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if want == b.Name {
			continue
		}
		if holder := s.byName[want]; holder != "" && holder != id {
			want = s.freeNameLocked(want)
		}
		nb := b.clone()
		nb.Name = want
		stored, _, err := s.changeBucketLocked(b, nb)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if stored != nil {
			out = append(out, BucketRename{Id: id, OldName: b.Name, NewName: stored.Name})
			changed = append(changed, stored)
		}
	}
	s.mu.Unlock()

	s.commit(changed, nil)
	return out, firstErr
}

// DeleteUser removes a deleted user from file storage: the buckets they own
// are deleted with their content and their grants on other buckets dropped.
// It returns the number of buckets deleted.
//
// Every server does this as it learns of the deletion, each to the version of
// a bucket it holds, which may be out of date: the bucket may since have been
// given to another user, or its grants changed. So the change is stamped just
// after the version it was made from, not now: it replaces that version and
// loses to any later one, whose holder makes the change to that in turn.
// Servers holding the same version make the same record.
func (s *Store) DeleteUser(userId string) int {
	var changed []*Bucket
	deleted := 0

	s.mu.Lock()
	for _, b := range s.buckets {
		if !live(b) {
			continue
		}
		nb := b.clone()
		if b.OwnerId == userId {
			nb.IsDeleted = true
			deleted++
		} else {
			nb.Grants = withoutGrant(nb.Grants, GrantUser, userId)
			if len(nb.Grants) == len(b.Grants) {
				continue
			}
		}
		nb.UpdatedAt = b.UpdatedAt + 1
		if _, _, err := s.applyBucketLocked(nb); err != nil {
			s.fail("failed to update bucket", err)
			continue
		}
		changed = append(changed, nb)
	}
	s.mu.Unlock()

	s.commit(changed, nil)
	return deleted
}

// BucketAccess is one bucket a principal reaches and how.
type BucketAccess struct {
	Name    string
	OwnerId string
	Access  int
	Via     string // ViaOwner, ViaUser, ViaGroup or ViaAll
	GroupId string // the group, for ViaGroup
	Size    int64
	Count   int
}

// AccessibleBuckets lists the buckets p reaches as owner or through grants,
// by name. A file administrator's blanket access to every bucket is not
// listed; callers report that separately.
func (s *Store) AccessibleBuckets(p *Principal) []BucketAccess {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []BucketAccess
	for _, b := range s.buckets {
		if !live(b) {
			continue
		}
		level, via, gid := b.AccessVia(p)
		if level == AccessNone {
			continue
		}
		ba := BucketAccess{Name: b.Name, OwnerId: b.OwnerId, Access: level, Via: via, GroupId: gid}
		if st := s.statsIfAny(b.Id); st != nil {
			ba.Size, ba.Count = st.usage()
		}
		out = append(out, ba)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// HasAccessibleBucket reports whether p holds access to any bucket in their
// own right: as its owner or through a share.
func (s *Store) HasAccessibleBucket(p *Principal) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.owned[p.UserId]) > 0 && p.CanOwn && p.Limit == nil {
		return true
	}
	for _, b := range s.buckets {
		if live(b) {
			if level, _, _ := b.AccessVia(p); level != AccessNone {
				return true
			}
		}
	}
	return false
}

// commit gossips local changes, then removes content they
// left unreferenced.
func (s *Store) commit(buckets []*Bucket, objects []*Object) {
	s.broadcast(buckets, objects)
	s.flushUnlinks()
}

// ---------------------------------------------------------------------------
// Objects
// ---------------------------------------------------------------------------

// PutOptions describes an object being written.
type PutOptions struct {
	ContentType string
	Meta        map[string]string
	ModifiedBy  string
	ModifiedAt  time.Time
	Size        int64  // expected size, -1 when unknown
	SHA256      string // expected sha256 hex, optional
	MD5         []byte // expected md5, optional
	IfMatch     string // only replace the object if its ETag is this (see IsTagged)
	IfNoneMatch bool   // only write if the object does not exist
}

// fileAttrMeta are the metadata keys holding a file's POSIX attributes, as
// rclone --metadata, s3fs and the NFS server keep them.
var fileAttrMeta = []string{"mode", "uid", "gid"}

// The modes a file and a folder marker are given when written with none, as
// a umask of 022 gives, in the form apiclient.FileModeMeta describes.
const (
	defaultFileMode   = "100644"
	defaultFolderMode = "40755"
)

// FillFileAttrs gives a write the POSIX attributes it does not set: those of
// the file it replaces, so replacing a file's content, from the web
// interface, a script or an S3 client that knows nothing of modes, keeps its
// mode, as replacing a file's content on a file system does; and a mode for
// a file that has none, so every file shows the same mode however it is
// reached.
func (s *Store) FillFileAttrs(p *Principal, bucket, key string, opts *PutOptions) {
	set := func(k, v string) {
		if opts.Meta == nil {
			opts.Meta = map[string]string{}
		}
		opts.Meta[k] = v
	}
	var old *Object
	looked := false
	for _, k := range fileAttrMeta {
		if _, ok := opts.Meta[k]; ok {
			continue
		}
		if !looked {
			old, _ = s.HeadObject(p, bucket, key)
			looked = true
		}
		if old == nil {
			break
		}
		if v, ok := old.Meta[k]; ok {
			set(k, v)
		}
	}
	if _, ok := opts.Meta["mode"]; !ok {
		if strings.HasSuffix(key, "/") {
			set("mode", defaultFolderMode)
		} else {
			set("mode", defaultFileMode)
		}
	}
}

// HeadObject returns an object's record.
func (s *Store) HeadObject(p *Principal, bucket, key string) (*Object, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	b, err := s.bucketForLocked(p, bucket, AccessRead)
	if err != nil {
		return nil, err
	}
	o := s.liveObjectLocked(b.Id, key)
	if o == nil {
		return nil, ErrNoSuchKey
	}
	return o.clone(), nil
}

// OpenObject returns an object's record and its content, fetching the
// content from another server first if this one does not hold it yet.
//
// Content another server wrote can be gone from it by the time it is asked
// for, the file having been written again there: the newer record is then
// on its way here, and is waited for a little and read instead, or the
// file's removal, which is reported as such.
func (s *Store) OpenObject(ctx context.Context, p *Principal, bucket, key string) (*Object, Content, error) {
	o, err := s.HeadObject(p, bucket, key)
	if err != nil {
		return nil, nil, err
	}
	wait := 50 * time.Millisecond
	deadline := time.Now().Add(replacedWait)
	for {
		f, err := s.openBlob(ctx, o)
		if err == nil {
			return o, f, nil
		}
		var kept *zoneError
		if !errors.Is(err, ErrUnavailable) || (errors.As(err, &kept) && kept.gone) {
			return nil, nil, err
		}
		// Wait for a newer record, if one comes.
		for {
			if time.Now().After(deadline) {
				return nil, nil, err
			}
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(wait):
			}
			wait = min(wait*2, 500*time.Millisecond)
			cur, herr := s.HeadObject(p, bucket, key)
			if herr != nil {
				return nil, nil, herr
			}
			if cur.SHA256 != o.SHA256 {
				o = cur
				break
			}
		}
	}
}

// replacedWait is how long a read waits for the newer version of a file
// whose content its writer no longer holds.
var replacedWait = 5 * time.Second

func (s *Store) openBlob(ctx context.Context, o *Object) (Content, error) {
	if f, err := s.openContent(o.SHA256); err == nil {
		return f, nil
	}
	zone := "" // the one that keeps it, if it isn't here on purpose
	s.mu.RLock()
	if !s.wantsLocked(o) {
		zone = o.Zone
	}
	s.mu.RUnlock()
	if err := s.fetcher.wait(ctx, o.SHA256, o.Size, o.SourceNode, zone); err != nil {
		if zone == "" || ctx.Err() != nil {
			return nil, err
		}
		others := slices.Collect(maps.Values(s.otherServers()))
		return nil, &zoneError{zone: zone, gone: !slices.Contains(others, zone)}
	}
	f, err := s.openContent(o.SHA256)
	if err != nil {
		return nil, ErrUnavailable
	}
	return f, nil
}

// CheckPut reports whether p could store size bytes as key, as PutObject
// first checks: its access to the bucket, the key and the owner's quota.
// It lets a caller refuse a write before reading what is to be written.
func (s *Store) CheckPut(p *Principal, bucket, key string, size int64) error {
	if !ValidKey(key) {
		return ErrInvalidKey
	}
	if inSnapshots(key) {
		return ErrSnapshotReadOnly
	}
	owner, limit, err := s.quotaFor(p, bucket, AccessWrite)
	if err != nil {
		return err
	}
	s.mu.RLock()
	var existing int64
	if b := s.bucketByNameLocked(bucket); b != nil {
		existing = s.existingSizeLocked(b.Id, key)
	}
	remaining := s.remainingLocked(owner, limit, existing)
	s.mu.RUnlock()
	if remaining >= 0 && size > remaining {
		return ErrQuotaExceeded
	}
	return nil
}

// PutObject stores an object from r.
func (s *Store) PutObject(p *Principal, bucket, key string, r io.Reader, opts PutOptions) (*Object, error) {
	if inSnapshots(key) {
		return nil, ErrSnapshotReadOnly
	}
	return s.putObject(p, bucket, key, r, opts)
}

// putObject is PutObject for the store's own files too: a snapshot's manifest.
func (s *Store) putObject(p *Principal, bucket, key string, r io.Reader, opts PutOptions) (*Object, error) {
	if !ValidKey(key) {
		return nil, ErrInvalidKey
	}
	if err := checkMeta(opts.ContentType, opts.Meta); err != nil {
		return nil, err
	}
	owner, limit, err := s.quotaFor(p, bucket, AccessWrite)
	if err != nil {
		return nil, err
	}

	// Fail early when the declared size cannot fit, and stop a body of
	// unknown size once it passes what the owner has left.
	s.mu.RLock()
	var existing int64
	if b := s.bucketByNameLocked(bucket); b != nil {
		existing = s.existingSizeLocked(b.Id, key)
	}
	remaining := s.remainingLocked(owner, limit, existing)
	s.mu.RUnlock()
	if remaining >= 0 && opts.Size > remaining {
		return nil, ErrQuotaExceeded
	}

	st, err := s.blobs.stage(r, opts.Size, remaining, opts.SHA256, opts.MD5)
	if err != nil {
		return nil, err
	}
	return s.commitContent(p, bucket, key, st, hex.EncodeToString(st.md5), limit, opts)
}

func (s *Store) existingSizeLocked(bucketId, key string) int64 {
	if o := s.liveObjectLocked(bucketId, key); o != nil {
		return o.Size
	}
	return 0
}

// commitContent stores staged content and records the object. limit is the
// bucket owner's storage limit, looked up by the caller.
func (s *Store) commitContent(p *Principal, bucket, key string, st *staged, etag string, limit int64, opts PutOptions) (*Object, error) {
	sha := st.sha
	kind := contentInline
	var data []byte
	if st.size <= inlineMax {
		var err error
		if data, err = st.bytes(); err != nil {
			return nil, err
		}
	} else {
		kind = contentFile
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	b, err := s.bucketForLocked(p, bucket, AccessWrite)
	var release func()
	if err == nil {
		release, err = s.reserveLocked(b.OwnerId, limit, st.size-s.existingSizeLocked(b.Id, key))
	}
	if err != nil {
		st.discard()
		return nil, err
	}
	defer release()

	o := s.newObjectLocked(b, key, sha, etag, st.size, opts)
	o.Writer = p.Writer

	// A content file is installed and referenced under the lock that stops
	// content whose last reference went from being removed in between. That
	// lock is let go before the change is committed: committing removes the
	// content changes left unreferenced, which takes it to write.
	installed := false
	_, err = func() ([]*Object, error) {
		if kind == contentFile {
			s.blobMu.RLock()
			defer s.blobMu.RUnlock()
			replace, err := s.replaces(sha)
			if err == nil {
				err = s.blobs.install(st.tw.Path(), sha, replace)
			}
			if err != nil {
				st.discard()
				return nil, err
			}
			installed = true
		}
		return s.applyObjects([]objectOp{{
			obj: o,
			pre: func(txn *badger.Txn, cur *Object) error {
				if !s.liveLocked(cur) {
					cur = nil
				}
				return checkPreconditions(cur, opts)
			},
			content: kind,
			data:    data,
		}})
	}()
	if err != nil && installed {
		// The write was refused (a precondition failed): the content file
		// installed for it goes unless something else holds the content.
		s.unlinkMu.Lock()
		s.unlink = append(s.unlink, sha)
		s.unlinkMu.Unlock()
		s.flushUnlinks()
		s.settleMissing(sha) // or it was waited for, and is kept
	}
	if err != nil {
		return nil, err
	}

	s.commit(nil, []*Object{o})
	return o.clone(), nil
}

// checkPreconditions applies conditional-write options against the current
// object, nil when there is none.
func checkPreconditions(cur *Object, opts PutOptions) error {
	if opts.IfNoneMatch && cur != nil {
		return ErrPrecondition
	}
	if opts.IfMatch != "" && (cur == nil || !cur.IsTagged(strings.Trim(opts.IfMatch, `"`))) {
		return ErrPrecondition
	}
	return nil
}

// VersionTag names this version of the file: its ETag and its version, as
// apiclient's VersionTag has them.
func (o *Object) VersionTag() string {
	return o.ETag + "@" + strconv.FormatUint(uint64(o.UpdatedAt), 10)
}

// IsTagged reports whether tag, from an If-Match, is the file's ETag or its
// VersionTag.
func (o *Object) IsTagged(tag string) bool {
	return tag == o.ETag || tag == o.VersionTag()
}

func (s *Store) newObjectLocked(b *Bucket, key, sha, etag string, size int64, opts PutOptions) *Object {
	modified := opts.ModifiedAt
	if modified.IsZero() {
		modified = time.Now()
	}
	contentType := opts.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	return &Object{
		BucketId:    b.Id,
		Key:         key,
		Size:        size,
		SHA256:      sha,
		ETag:        etag,
		ContentType: contentType,
		Meta:        normalizeMeta(opts.Meta),
		ModifiedAt:  modified.UTC(),
		ModifiedBy:  opts.ModifiedBy,
		SourceNode:  s.nodeId,
		Zone:        s.zoneFor(b),
	}
}

// CopyObject copies an object. Content is shared, so only metadata is
// written, and the copy belongs to the zone the source does. With opts nil the
// source metadata is kept.
func (s *Store) CopyObject(p *Principal, srcBucket, srcKey, dstBucket, dstKey string, opts *PutOptions) (*Object, error) {
	return s.CopyObjectIf(p, srcBucket, srcKey, dstBucket, dstKey, opts, PutOptions{})
}

// CopyObjectIf is CopyObject made only if the destination meets the
// conditions of cond: IfMatch, the ETag the file there must have, or
// IfNoneMatch, that there is no file there. Otherwise it fails with
// ErrPrecondition.
func (s *Store) CopyObjectIf(p *Principal, srcBucket, srcKey, dstBucket, dstKey string, opts *PutOptions, cond PutOptions) (*Object, error) {
	if !ValidKey(dstKey) {
		return nil, ErrInvalidKey
	}
	if inSnapshots(dstKey) {
		return nil, ErrSnapshotReadOnly
	}
	if opts != nil {
		if err := checkMeta(opts.ContentType, opts.Meta); err != nil {
			return nil, err
		}
	}
	_, limit, err := s.quotaFor(p, dstBucket, AccessWrite)
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	sb, err := s.bucketForLocked(p, srcBucket, AccessRead)
	if err != nil {
		return nil, err
	}
	src := s.liveObjectLocked(sb.Id, srcKey)
	if src == nil {
		return nil, ErrNoSuchKey
	}
	b, err := s.bucketForLocked(p, dstBucket, AccessWrite)
	var release func()
	if err == nil {
		release, err = s.reserveLocked(b.OwnerId, limit, src.Size-s.existingSizeLocked(b.Id, dstKey))
	}
	if err != nil {
		return nil, err
	}
	defer release()

	o := src.clone()
	o.Writer = p.Writer
	o.BucketId = b.Id
	o.Key = dstKey
	if !s.isMissing(src.SHA256) && !s.elsewhereLocked(src) {
		o.SourceNode = s.nodeId
	}
	if opts != nil {
		o.Meta = normalizeMeta(opts.Meta)
		if opts.ContentType != "" {
			o.ContentType = opts.ContentType
		}
		o.ModifiedBy = opts.ModifiedBy
		o.ModifiedAt = time.Now().UTC()
	}
	_, err = s.applyObjects([]objectOp{{
		obj: o,
		// The source must still be the file that was read, or its content
		// may have been removed with it.
		pre: func(txn *badger.Txn, cur *Object) error {
			now, err := getObject(txn, sb.Id, srcKey)
			if err != nil {
				return err
			}
			if now == nil || now.IsDeleted || now.SHA256 != src.SHA256 {
				return ErrNoSuchKey
			}
			if !s.liveLocked(cur) {
				cur = nil
			}
			return checkPreconditions(cur, cond)
		},
	}})
	if err != nil {
		return nil, err
	}

	s.commit(nil, []*Object{o})
	return o.clone(), nil
}

// movePasses is how many times a move looks for files added to the folder
// while it ran. Past it, or once a look finds none, what is added is a new
// file in a folder of the old name, as one added just after the move is.
const movePasses = 10

// movePair is one file to move.
type movePair struct{ from, to string }

// MoveObjects renames a file, or a folder and everything under it, within a
// bucket, on the server and without moving any content: it returns how many
// files were moved. Each file goes from its old name to its new one in one
// step, as it is at that moment, so it is never in both places nor in
// neither, and a change to it is either moved with it or, made after, a new
// file at the old name. Without overwrite, a destination that already holds a
// file refuses the move. A move that fails part way is taken back.
func (s *Store) MoveObjects(p *Principal, bucket, from, to string, overwrite bool) (int, error) {
	from, to = strings.TrimRight(from, "/"), strings.TrimRight(to, "/")
	if from == "" || !ValidKey(to) {
		return 0, ErrInvalidKey
	}
	if inSnapshots(from) || inSnapshots(to) {
		return 0, ErrSnapshotReadOnly
	}
	if to == from || strings.HasPrefix(to, from+"/") {
		// A folder cannot be moved into itself.
		return 0, ErrInvalidKey
	}

	pairs, err := s.filesToMove(p, bucket, from, to, nil)
	if err != nil {
		return 0, err
	}
	if len(pairs) == 0 {
		return 0, ErrNoSuchKey
	}
	var taken error // what a file at the destination does
	if !overwrite {
		// Looked for before anything is moved, so that a refusal is quick,
		// and again as each file is.
		taken = ErrDestinationExists
		for _, m := range pairs {
			if _, err := s.HeadObject(p, bucket, m.to); err == nil {
				return 0, ErrDestinationExists
			} else if !errors.Is(err, ErrNoSuchKey) {
				return 0, err
			}
		}
	}
	passes := movePasses
	if strings.HasPrefix(from, to+"/") {
		// a/b moved to a: a/b/b/x goes to a/b/x, which can itself be a file
		// to move, so the shorter name goes first; and what is in the folder
		// afterwards has been moved already.
		sort.SliceStable(pairs, func(i, j int) bool { return len(pairs[i].from) < len(pairs[j].from) })
		passes = 1
	}

	var moved []movePair
	seen := make(map[string]bool, len(pairs))
	for pass := 1; ; pass++ {
		done, err := s.movePairs(p, bucket, pairs, taken)
		moved = append(moved, done...)
		if err == nil && pass < passes {
			// Files added meanwhile. One written again at the old name after
			// it was moved is a new file, and stays.
			for _, m := range pairs {
				seen[m.from] = true
			}
			pairs, err = s.filesToMove(p, bucket, from, to, seen)
			if !overwrite {
				taken = errSkipOp
			}
		}
		if err != nil {
			return 0, s.moveBack(p, bucket, to, moved, err)
		}
		if len(pairs) == 0 || pass >= passes {
			break
		}
	}
	if len(moved) == 0 {
		return 0, ErrNoSuchKey // all gone meanwhile
	}
	return len(moved), nil
}

// filesToMove lists the file named from and, for a folder, those below it,
// but for those in seen, with where each goes.
func (s *Store) filesToMove(p *Principal, bucket, from, to string, seen map[string]bool) ([]movePair, error) {
	var keys []string
	if _, err := s.HeadObject(p, bucket, from); err == nil {
		keys = append(keys, from)
	} else if !errors.Is(err, ErrNoSuchKey) {
		return nil, err
	}
	after := ""
	for {
		res, err := s.ListObjects(p, bucket, from+"/", "", after, 1000)
		if err != nil {
			return nil, err
		}
		for _, o := range res.Objects {
			keys = append(keys, o.Key)
		}
		if !res.IsTruncated {
			break
		}
		after = res.Next
	}
	var pairs []movePair
	for _, k := range keys {
		if seen[k] {
			continue
		}
		m := movePair{from: k, to: to + k[len(from):]}
		if !ValidKey(m.to) {
			return nil, ErrInvalidKey
		}
		pairs = append(pairs, m)
	}
	return pairs, nil
}

// moveBack takes back what a move that failed with err had moved, so the
// folder is as it was and the move can be made again (files it replaced can't
// be brought back). A file whose old name has been used since stays where it
// is. It returns err, saying so when some files stay.
func (s *Store) moveBack(p *Principal, bucket, to string, moved []movePair, err error) error {
	if len(moved) == 0 {
		return err
	}
	back := make([]movePair, 0, len(moved))
	for i := len(moved) - 1; i >= 0; i-- {
		back = append(back, movePair{from: moved[i].to, to: moved[i].from})
	}
	done, berr := s.movePairs(p, bucket, back, errSkipOp)
	if berr != nil {
		s.logger.Error("file storage: taking back a failed move", "error", berr)
	}
	if n := len(moved) - len(done); n > 0 {
		return fmt.Errorf("%w: %d of the files had been moved to %s and were not moved back", err, n, to)
	}
	return err
}

// movePairs moves files, many to a transaction, returning those it moved: one
// gone meanwhile is passed over. taken is what a file at the destination
// does: nil replaces it, errSkipOp leaves both as they are, and any other
// error stops the move.
func (s *Store) movePairs(p *Principal, bucket string, pairs []movePair, taken error) ([]movePair, error) {
	var moved []movePair
	for len(pairs) > 0 {
		n := min(len(pairs), writeChunk/2) // each file is two changes, never split
		done, err := s.moveChunk(p, bucket, pairs[:n], taken, false)
		if errors.Is(err, errBusyFiles) {
			done, err = s.moveChunk(p, bucket, pairs[:n], taken, true)
		}
		if err != nil {
			return moved, err
		}
		moved = append(moved, done...)
		pairs = pairs[n:]
	}
	return moved, nil
}

// errBusyFiles is a transaction of many files given up because others keep
// writing them.
var errBusyFiles = errors.New("the files are being written")

// moveTries is how often a transaction of many files is tried beside others'
// writes. Any one write of any of the files has it start again, so it could
// go on losing to them for as long as they are written.
const moveTries = 3

// moveChunk is movePairs for the files of one transaction: all or none. With
// alone, every other change waits for the moment it takes; without, it fails
// with errBusyFiles if it can't get its turn.
func (s *Store) moveChunk(p *Principal, bucket string, pairs []movePair, taken error, alone bool) ([]movePair, error) {
	moved, changed, err := func() ([]movePair, []*Object, error) {
		if alone {
			s.mu.Lock()
			defer s.mu.Unlock()
		} else {
			s.mu.RLock()
			defer s.mu.RUnlock()
		}
		return s.moveChunkLocked(p, bucket, pairs, taken, alone)
	}()
	if len(changed) > 0 {
		s.commit(nil, changed)
	}
	return moved, err
}

func (s *Store) moveChunkLocked(p *Principal, bucket string, pairs []movePair, taken error, alone bool) ([]movePair, []*Object, error) {
	b, err := s.bucketForLocked(p, bucket, AccessWrite)
	if err != nil {
		return nil, nil, err
	}

	// The owner's quota is not looked at: a move stores nothing more.
	tries := 0
	moving := make([]bool, len(pairs))
	ops := make([]objectOp, 0, 2*len(pairs))
	for i, m := range pairs {
		o := &Object{BucketId: b.Id, Key: m.to}
		ops = append(ops, objectOp{
			obj: o,
			// The new record is made here, from the old one as it is now.
			pre: func(txn *badger.Txn, cur *Object) error {
				moving[i] = false
				if i == 0 {
					if tries++; tries > moveTries && !alone {
						return errBusyFiles
					}
				}
				src, err := getObject(txn, b.Id, m.from)
				if err != nil {
					return err
				}
				if !s.liveLocked(src) {
					return errSkipOp
				}
				if taken != nil && s.liveLocked(cur) {
					return taken
				}
				missing, err := hasKey(txn, shaKey('m', src.SHA256))
				if err != nil {
					return err
				}
				if !missing && !s.elsewhereLocked(src) {
					src.SourceNode = s.nodeId
				}
				src.Key = m.to
				src.Writer = p.Writer
				*o = *src
				moving[i] = true
				return nil
			},
		}, s.deleteOp(b.Id, m.from, p.Writer, func(*Object) bool { return moving[i] }))
	}
	changed, err := s.applyObjects(ops)
	if err != nil {
		return nil, nil, err
	}
	var moved []movePair
	for i, m := range pairs {
		if moving[i] {
			moved = append(moved, m)
		}
	}
	return moved, changed, nil
}

// DeleteObject deletes an object.
func (s *Store) DeleteObject(p *Principal, bucket, key string) error {
	return s.DeleteObjectIf(p, bucket, key, "")
}

// DeleteObjectIf is DeleteObject made only if the file still has the ETag
// ifMatch, when given: otherwise it fails with ErrPrecondition, so a file
// changed since it was looked at is not deleted unseen.
func (s *Store) DeleteObjectIf(p *Principal, bucket, key, ifMatch string) error {
	// Only snapshots knot manages: other files in their folder, from before
	// it was set aside, can still be removed.
	if id, _ := splitSnapshotKey(key); id != "" {
		return ErrSnapshotReadOnly
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, err := s.bucketForLocked(p, bucket, AccessWrite)
	if err != nil {
		return err
	}
	o := &Object{
		BucketId:   b.Id,
		Key:        key,
		ModifiedAt: time.Now().UTC(),
		SourceNode: s.nodeId,
		IsDeleted:  true,
		Writer:     p.Writer,
	}
	_, err = s.applyObjects([]objectOp{{
		obj: o,
		pre: func(txn *badger.Txn, cur *Object) error {
			if !s.liveLocked(cur) {
				return ErrNoSuchKey
			}
			return checkPreconditions(cur, PutOptions{IfMatch: ifMatch})
		},
	}})
	if err != nil {
		return err
	}

	s.commit(nil, []*Object{o})
	return nil
}

// ListResult is one page of a listing.
type ListResult struct {
	Objects     []*Object
	Prefixes    []string
	IsTruncated bool
	Next        string // pass as after to continue
}

// prefixEnd returns the smallest string greater than every string starting
// with prefix, "" when there is none.
func prefixEnd(prefix string) string {
	for i := len(prefix) - 1; i >= 0; i-- {
		if prefix[i] < 0xff {
			return prefix[:i] + string(prefix[i]+1)
		}
	}
	return ""
}

// ListObjects lists a bucket in key order. With a delimiter, keys sharing a
// prefix up to the delimiter are rolled up into Prefixes. Keys are stored in
// order, so a folder is a scan of the keys with its prefix, and each
// rolled-up prefix is skipped in one seek.
func (s *Store) ListObjects(p *Principal, bucket, prefix, delimiter, after string, max int) (*ListResult, error) {
	if max <= 0 || max > 1000 {
		max = 1000
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	b, err := s.bucketForLocked(p, bucket, AccessRead)
	if err != nil {
		return nil, err
	}
	res := &ListResult{}

	// Start after the continuation point; a rolled-up prefix is skipped whole.
	start := prefix
	if after > start {
		start = after
		if delimiter != "" && strings.HasSuffix(after, delimiter) {
			if end := prefixEnd(after); end != "" {
				start = end
			}
		}
	}

	base := objectPrefix(b.Id)
	at := func(k string) []byte { return append(append([]byte(nil), base...), k...) }
	err = s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{PrefetchValues: true, PrefetchSize: 100, Prefix: at(prefix)})
		defer it.Close()
		it.Seek(at(start))
		for it.Valid() {
			item := it.Item()
			k := string(item.Key()[len(base):])
			if k == after {
				it.Next()
				continue
			}
			var o *Object
			if err := item.Value(func(v []byte) (err error) { o, err = decodeObject(v); return }); err != nil {
				return err
			}
			if !s.liveLocked(o) {
				it.Next()
				continue
			}

			if delimiter != "" {
				if d := strings.Index(k[len(prefix):], delimiter); d >= 0 {
					entry := k[:len(prefix)+d+len(delimiter)]
					if len(res.Objects)+len(res.Prefixes) == max {
						res.IsTruncated = true
						return nil
					}
					res.Prefixes = append(res.Prefixes, entry)
					res.Next = entry
					end := prefixEnd(entry)
					if end == "" {
						return nil
					}
					it.Seek(at(end))
					continue
				}
			}

			if len(res.Objects)+len(res.Prefixes) == max {
				res.IsTruncated = true
				return nil
			}
			res.Objects = append(res.Objects, o)
			res.Next = k
			it.Next()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !res.IsTruncated {
		res.Next = ""
	}
	return res, nil
}

// BucketName returns the current name of a bucket by id, false when there
// is no such bucket.
func (s *Store) BucketName(id string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b := s.buckets[id]
	if !live(b) {
		return "", false
	}
	return b.Name, true
}
