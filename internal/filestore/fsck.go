package filestore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"sync"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/paularlott/gossip/hlc"
)

// What a check can find.
const (
	FsckMissingContent = "missing-content"      // a file's content is not held here
	FsckCorruptContent = "corrupt-content"      // held content that does not match its checksum, or can't be read
	FsckRefCount       = "reference-count"      // a content reference count that is wrong
	FsckOrphanRef      = "orphan-reference"     // a reference count with no file behind it
	FsckOrphanInline   = "orphan-content"       // inline content no file refers to
	FsckOrphanFile     = "orphan-content-file"  // a content file no file refers to
	FsckMissingMarker  = "missing-marker"       // content missing but not queued to be fetched
	FsckStaleMarker    = "stale-marker"         // content queued to be fetched that is held or unwanted
	FsckTombstone      = "tombstone-index"      // the index of deletion records out of step
	FsckStats          = "statistics"           // a bucket's size, count or digest that is wrong
	FsckDeadRecords    = "deleted-bucket-files" // records of a deleted bucket not yet removed
	FsckUnknownBucket  = "unknown-bucket-files" // records of a bucket this server has no record of
	FsckOwnerDeleted   = "owner-deleted"        // a bucket whose owner was deleted
	FsckOwnerMissing   = "owner-missing"        // a bucket whose owner is not in the user database
	FsckDecimalMode    = "decimal-mode"         // a file mode in the decimal form knot wrote before 0.42
)

// maxFsckIssues is how many individual findings a report lists; the counts
// are complete.
const maxFsckIssues = 200

// FsckOptions says what a check does beyond looking.
type FsckOptions struct {
	// Repair fixes what it can: content is fetched from the cluster, counts
	// and indexes are rebuilt, buckets of deleted users are removed, modes
	// are rewritten in octal. Corrupt content is kept until there is a good
	// copy to put in its place.
	Repair bool `json:"repair"`
	// Deep reads every stored content and checks its checksum.
	Deep bool `json:"deep"`
}

// FsckIssue is one finding.
type FsckIssue struct {
	Kind   string `json:"kind"`
	Bucket string `json:"bucket,omitempty"`
	Key    string `json:"key,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// FsckReport is what a check found and fixed.
type FsckReport struct {
	Buckets  int            `json:"buckets"`
	Files    int            `json:"files"`
	Found    map[string]int `json:"found"`
	Repaired map[string]int `json:"repaired"`
	Issues   []FsckIssue    `json:"issues"`
	Notes    []string       `json:"notes,omitempty"`
}

// Unresolved is how many findings remain after any repair.
func (r *FsckReport) Unresolved() int {
	n := 0
	for kind, found := range r.Found {
		n += found - r.Repaired[kind]
	}
	return n
}

func (r *FsckReport) add(kind, bucket, key, detail string) {
	r.Found[kind]++
	if len(r.Issues) < maxFsckIssues {
		r.Issues = append(r.Issues, FsckIssue{Kind: kind, Bucket: bucket, Key: key, Detail: detail})
	}
}

func (r *FsckReport) note(format string, args ...any) {
	r.Notes = append(r.Notes, fmt.Sprintf(format, args...))
}

// fsckRef is one file that uses some content.
type fsckRef struct {
	bucketId string
	key      string
	size     int64
	source   string
	files    int    // how many files use it
	wanted   bool   // whether this server is to hold it, for any of them
	away     string // a zone that keeps it and can't be reached now
}

// fsckScan is what a pass over the database finds. Content is keyed by its
// checksum as 32 raw bytes.
type fsckScan struct {
	stats     map[string]*bucketStats // by bucket id, recounted from the records
	refs      map[string]*fsckRef     // content the files use
	have      map[string]uint32       // reference counts held
	inline    map[string]bool         // inline content, and whether it is the size its file says
	markers   map[string]bool         // content queued to be fetched
	corrupt   map[string]bool         // and of it, what is held but corrupt
	tombs     map[string]bool         // deletion index entries expected
	haveTombs map[string]bool         // and found
	holds     map[string]uint32       // references taken by content held for reuse
	modes     []fsckMode              // files with a mode in the decimal form
}

// fsckMode is a file whose mode is in the decimal form, as the record read.
type fsckMode struct {
	bucketId, key string
	updated       hlc.Timestamp
	decimal       string
	octal         string
}

// decimalMode reports whether a mode is in the decimal form s3fs uses, which
// knot wrote before 0.42, and gives it in the octal form knot reads (see
// apiclient.FileModeMeta). An octal mode is never taken for one: read as
// decimal it is too large ("100755") or names no file type ("40755").
func decimalMode(v string) (string, bool) {
	if v == "" || v[0] == '0' {
		return "", false
	}
	d, err := strconv.ParseUint(v, 10, 32)
	if err != nil || d > 0o177777 {
		return "", false
	}
	switch d & 0o170000 {
	case 0o100000, 0o040000, 0o120000: // file, folder, link
		return strconv.FormatUint(d, 8), true
	}
	return "", false
}

// expect is the reference count content should have.
func (sc *fsckScan) expect(raw string) uint32 {
	n := sc.holds[raw]
	if ref := sc.refs[raw]; ref != nil {
		n += uint32(ref.files)
	}
	return n
}

// fsckScanLocked reads every record in one consistent snapshot. The caller
// holds s.mu, shared or exclusive, so the buckets do not change under it.
func (s *Store) fsckScanLocked() (*fsckScan, error) {
	sc := &fsckScan{
		stats:     make(map[string]*bucketStats),
		refs:      make(map[string]*fsckRef),
		have:      make(map[string]uint32),
		inline:    make(map[string]bool),
		markers:   make(map[string]bool),
		corrupt:   make(map[string]bool),
		tombs:     make(map[string]bool),
		haveTombs: make(map[string]bool),
		holds:     make(map[string]uint32),
	}
	inReach := s.zonesInReach()
	err := s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{PrefetchValues: true, PrefetchSize: 1000, Prefix: []byte{'o'}})
		for it.Rewind(); it.Valid(); it.Next() {
			var o *Object
			if err := it.Item().Value(func(v []byte) (err error) { o, err = decodeObject(v); return }); err != nil {
				it.Close()
				return err
			}
			st := sc.stats[o.BucketId]
			if st == nil {
				st = &bucketStats{}
				sc.stats[o.BucketId] = st
			}
			st.records++
			st.slotCounts[keySlot(o.Key)]++
			st.toggle(o)
			if o.IsDeleted {
				sc.tombs[string(tombKey(o.UpdatedAt, o.BucketId, o.Key))] = true
				continue
			}
			if s.liveLocked(o) {
				st.size += o.Size
				st.count++
			}
			if octal, ok := decimalMode(o.Meta["mode"]); ok {
				sc.modes = append(sc.modes, fsckMode{bucketId: o.BucketId, key: o.Key, updated: o.UpdatedAt, decimal: o.Meta["mode"], octal: octal})
			}
			raw := string(rawSha(o.SHA256))
			r := sc.refs[raw]
			if r == nil {
				r = &fsckRef{bucketId: o.BucketId, key: o.Key, size: o.Size, source: o.SourceNode}
				sc.refs[raw] = r
			}
			r.files++
			r.wanted = r.wanted || s.wantsLocked(o)
			if s.place != nil && o.Zone != "" && !inReach[o.Zone] {
				r.away = o.Zone
			}
		}
		it.Close()

		countHolds(txn, func(raw string) { sc.holds[raw]++ })

		for _, kind := range []byte{'r', 'c', 'm', 't'} {
			it = txn.NewIterator(badger.IteratorOptions{PrefetchValues: kind == 'r', Prefix: []byte{kind}})
			for it.Rewind(); it.Valid(); it.Next() {
				item := it.Item()
				switch kind {
				case 'r':
					var n uint32
					if err := item.Value(func(v []byte) error {
						if len(v) == 4 {
							n = uint32(v[0]) | uint32(v[1])<<8 | uint32(v[2])<<16 | uint32(v[3])<<24
						}
						return nil
					}); err != nil {
						it.Close()
						return err
					}
					sc.have[string(item.Key()[1:])] = n
				case 'c':
					raw := string(item.Key()[1:])
					ref := sc.refs[raw]
					sc.inline[raw] = ref != nil && valueIsSize(item, ref.size)
				case 'm':
					sc.markers[string(item.Key()[1:])] = true
					if item.UserMeta() == markCorrupt {
						sc.corrupt[string(item.Key()[1:])] = true
					}
				case 't':
					sc.haveTombs[string(item.KeyCopy(nil))] = true
				}
			}
			it.Close()
		}
		return nil
	})
	return sc, err
}

// valueIsSize reports whether a value is size bytes, without reading it. The
// size badger gives is exact for a value in the tree. For one in the value log
// it is worked out from the length of the log entry, taking the entry's header
// as 6 bytes, which it is only when the value's own length takes 2 bytes as a
// varint: a value of 16 KB or more is reported a byte too long. So what is
// reported is compared with what badger reports for a value of this size,
// which is different for every size, so no other can pass for it.
func valueIsSize(item *badger.Item, size int64) bool {
	reported := item.ValueSize()
	if item.EstimatedSize() == item.KeySize()+reported { // in the tree
		return reported == size
	}
	var v [binary.MaxVarintLen64]byte
	return reported == size+int64(binary.PutUvarint(v[:], uint64(size)))-2
}

// contentNow is how some content stands at this moment. The store is in use
// during a check, so what the scan found of content is looked at again
// before it is reported.
type contentNow struct {
	refs         uint32
	held, marked bool
	corrupt      bool // marked as held but corrupt
}

// goneSince reports whether the files that used the content at the scan have
// all gone since.
func (c contentNow) goneSince(sc *fsckScan, raw string) bool {
	return c.refs == 0 && sc.have[raw] != 0
}

// contentNow looks at content under lock, which is blobMu: shared, no content
// file is removed meanwhile; exclusive, none is part way through arriving
// either, installed with its mark as missing not yet removed.
func (s *Store) contentNow(sha string, lock sync.Locker) contentNow {
	lock.Lock()
	defer lock.Unlock()
	var now contentNow
	s.db.View(func(txn *badger.Txn) error {
		now.refs, _ = getRef(txn, sha)
		now.held, _ = hasKey(txn, shaKey('c', sha))
		now.marked, _ = hasKey(txn, shaKey('m', sha))
		now.corrupt, _ = corruptIn(txn, sha)
		return nil
	})
	now.held = now.held || s.blobs.has(sha)
	return now
}

func rawSha(sha string) []byte {
	raw, _ := hex.DecodeString(sha)
	return raw
}

// Fsck checks the store for damage: content that is missing or wrong, counts
// and indexes that disagree with the records, and buckets of users that are
// gone. With Repair it fixes what it can, fetching content from the other
// servers when there are any. It can run while the store is in use; fixing
// counts and indexes pauses writes for as long as a pass over the records
// takes.
func (s *Store) Fsck(ctx context.Context, opt FsckOptions) (*FsckReport, error) {
	rep := &FsckReport{Found: make(map[string]int), Repaired: make(map[string]int)}

	s.mu.RLock()
	buckets := make(map[string]*Bucket, len(s.buckets))
	for id, b := range s.buckets {
		buckets[id] = b
	}
	seq := s.writeSeq.Load()
	sc, err := s.fsckScanLocked()
	busy := s.writeSeq.Load() != seq
	// The statistics in memory, as they stood with the scan.
	memStats := make(map[string]persistedStats)
	for id := range buckets {
		if st := s.statsIfAny(id); st != nil {
			st.mu.Lock()
			memStats[id] = persistedStats{Size: st.size, Count: st.count, Records: st.records, Digest: st.digest}
			st.mu.Unlock()
		}
	}
	s.mu.RUnlock()
	if err != nil {
		return rep, err
	}

	for _, b := range buckets {
		if live(b) {
			rep.Buckets++
		}
	}
	for _, st := range sc.stats {
		rep.Files += st.count
	}

	name := func(id string) string {
		if b := buckets[id]; b != nil {
			return b.Name
		}
		return id
	}

	// Content.
	var missing, corrupt []string
	otherSize, elsewhere := 0, 0
	shas := make([]string, 0, len(sc.refs))
	for raw := range sc.refs {
		shas = append(shas, raw)
	}
	sort.Strings(shas)
	for _, raw := range shas {
		ref := sc.refs[raw]
		hexSha := hex.EncodeToString([]byte(raw))
		sizeOK, held := sc.inline[raw]
		if !held {
			if info, err := os.Stat(s.blobs.path(hexSha)); err == nil {
				held, sizeOK = true, info.Size() == ref.size
			}
		}
		where := fmt.Sprintf("content %s used by %d files", hexSha[:12], ref.files)
		if !held && !ref.wanted {
			elsewhere++
			continue
		}
		if !held {
			if now := s.contentNow(hexSha, s.blobMu.RLocker()); now.held || now.goneSince(sc, raw) {
				continue // it came, or its files went, during the check
			}
			missing = append(missing, raw)
			rep.add(FsckMissingContent, name(ref.bucketId), ref.key, where)
			continue
		}
		if sizeOK && !opt.Deep && !sc.corrupt[raw] {
			continue
		}
		// A size only says what to look at: content is corrupt when what is
		// read now does not match its checksum.
		size, ok, err := s.contentSumMatches(hexSha)
		if ok {
			if size != ref.size {
				otherSize++
			}
			continue
		}
		if now := s.contentNow(hexSha, s.blobMu.RLocker()); !now.held || now.goneSince(sc, raw) {
			continue // its files went during the check
		}
		corrupt = append(corrupt, raw)
		switch {
		case err != nil:
			where += " can't be read: " + err.Error()
		case size != ref.size:
			where += fmt.Sprintf(" is %d bytes, the file says %d", size, ref.size)
		default:
			where += " does not match its checksum"
		}
		rep.add(FsckCorruptContent, name(ref.bucketId), ref.key, where)
	}
	if otherSize > 0 {
		rep.note("%d contents match their checksum but are not the size their files' records say", otherSize)
	}

	if elsewhere > 0 {
		rep.note("%d contents are kept in other zones, and fetched when a file is opened", elsewhere)
	}

	// Reference counts, queued content and the deletion index.
	structural := 0
	for raw, ref := range sc.refs {
		if got := sc.have[raw]; got != sc.expect(raw) {
			structural++
			rep.add(FsckRefCount, name(ref.bucketId), ref.key, fmt.Sprintf("content %s has %d files, %d holds and a count of %d", hex.EncodeToString([]byte(raw))[:12], ref.files, sc.holds[raw], got))
		}
	}
	for raw, n := range sc.holds {
		if sc.refs[raw] == nil && sc.have[raw] != n {
			structural++
			rep.add(FsckRefCount, "", "", fmt.Sprintf("content %s has %d holds and a count of %d", hex.EncodeToString([]byte(raw))[:12], n, sc.have[raw]))
		}
	}
	for raw := range sc.have {
		if sc.expect(raw) == 0 {
			structural++
			rep.add(FsckOrphanRef, "", "", "count for content "+hex.EncodeToString([]byte(raw))[:12]+" that no file uses")
		}
	}
	for raw := range sc.inline {
		if sc.expect(raw) == 0 {
			structural++
			rep.add(FsckOrphanInline, "", "", "content "+hex.EncodeToString([]byte(raw))[:12]+" that no file uses")
		}
	}
	missingSet := make(map[string]bool, len(missing)+len(corrupt))
	for _, raw := range missing {
		missingSet[raw] = true
		if !sc.markers[raw] {
			if now := s.contentNow(hex.EncodeToString([]byte(raw)), s.blobMu.RLocker()); now.marked || now.held || now.goneSince(sc, raw) {
				continue
			}
			structural++
			rep.add(FsckMissingMarker, "", "", "content "+hex.EncodeToString([]byte(raw))[:12]+" is not queued to be fetched")
		}
	}
	for raw := range sc.markers {
		if !missingSet[raw] {
			// Content that arrived during the check was queued in the
			// records read and is held now.
			now := s.contentNow(hex.EncodeToString([]byte(raw)), &s.blobMu)
			unwanted := now.refs == 0 || (sc.expect(raw) == 0 && now.refs == sc.have[raw])
			if !now.marked || !((now.held && !now.corrupt) || unwanted) {
				continue
			}
			structural++
			rep.add(FsckStaleMarker, "", "", "content "+hex.EncodeToString([]byte(raw))[:12]+" is queued but held or unwanted")
		}
	}
	for k := range sc.tombs {
		if !sc.haveTombs[k] {
			structural++
			rep.add(FsckTombstone, "", "", "a deletion record is not in the expiry index")
		}
	}
	for k := range sc.haveTombs {
		if !sc.tombs[k] {
			structural++
			rep.add(FsckTombstone, "", "", "the expiry index lists a record that is gone")
		}
	}

	// Buckets: records of deleted or unknown ones, and statistics.
	var deadBuckets []string
	for id, st := range sc.stats {
		b := buckets[id]
		switch {
		case b == nil:
			rep.add(FsckUnknownBucket, id, "", fmt.Sprintf("%d records of a bucket this server has no record of; they are kept in case it arrives", st.records))
		case b.IsDeleted:
			deadBuckets = append(deadBuckets, id)
			rep.add(FsckDeadRecords, b.Name, "", fmt.Sprintf("%d records of a deleted bucket", st.records))
		}
	}
	if busy {
		rep.note("files were written during the check, so statistics were not compared")
	} else {
		for id, b := range buckets {
			want := sc.stats[id]
			if want == nil {
				want = &bucketStats{}
			}
			got := memStats[id]
			if got.Size != want.size || got.Count != want.count || got.Records != want.records || got.Digest != want.digest {
				structural++
				rep.add(FsckStats, b.Name, "", fmt.Sprintf("held as %d files, %d bytes; the records say %d files, %d bytes", got.Count, got.Size, want.count, want.size))
			}
		}
	}

	// Content files nothing uses.
	orphanFiles := 0
	s.blobs.walk(func(sha string) {
		if sc.expect(string(rawSha(sha))) == 0 {
			orphanFiles++
		}
	})
	if orphanFiles > 0 {
		rep.Found[FsckOrphanFile] += orphanFiles
		if len(rep.Issues) < maxFsckIssues {
			rep.Issues = append(rep.Issues, FsckIssue{Kind: FsckOrphanFile, Detail: fmt.Sprintf("%d content files that no file uses", orphanFiles)})
		}
	}

	// Owners.
	owners := s.checkOwners()
	for _, id := range owners.Deleted {
		rep.add(FsckOwnerDeleted, "", "", "buckets owned by deleted user "+id)
	}
	for _, id := range owners.Missing {
		rep.add(FsckOwnerMissing, "", "", "buckets owned by user "+id+", who is not in the user database")
	}
	if owners.Unknown > 0 {
		rep.note("the user database could not say whether %d bucket owners exist", owners.Unknown)
	}
	if s.ownerState == nil {
		rep.note("bucket owners were not checked: no user database is connected")
	}

	for _, m := range sc.modes {
		rep.add(FsckDecimalMode, name(m.bucketId), m.key, fmt.Sprintf("mode %s is decimal, %s in octal", m.decimal, m.octal))
	}

	if !opt.Repair {
		rep.noteAway(sc, missing)
		return rep, ctx.Err()
	}

	// Repairs, in an order that leaves the next one a true picture.
	if len(owners.Deleted) > 0 {
		s.reconcileOwners()
		rep.Repaired[FsckOwnerDeleted] += len(owners.Deleted)
	}
	for _, id := range deadBuckets {
		s.kickSweep(id)
		rep.Repaired[FsckDeadRecords]++
	}
	if structural > 0 {
		if err := s.fsckRepairStructure(rep); err != nil {
			return rep, err
		}
	}
	if orphanFiles > 0 {
		n := s.removeOrphanBlobs()
		rep.Repaired[FsckOrphanFile] += n
	}
	if len(sc.modes) > 0 {
		rep.Repaired[FsckDecimalMode] += s.fsckRepairModes(sc.modes)
	}

	// Content comes from the cluster. What is corrupt is only marked: it stays
	// until a good copy replaces it, now, later or from a backup.
	for _, raw := range corrupt {
		if err := s.queueCorrupt(hex.EncodeToString([]byte(raw)), sc.refs[raw]); err != nil {
			return rep, err
		}
	}
	todo := append(append([]string(nil), missing...), corrupt...)
	if len(todo) > 0 {
		cluster, lost := s.replicator() != nil, 0
		if cluster {
			fetched := s.fsckFetch(ctx, sc, todo)
			for raw := range fetched {
				if missingSet[raw] {
					rep.Repaired[FsckMissingContent]++
				} else {
					rep.Repaired[FsckCorruptContent]++
				}
			}
			missing = slices.DeleteFunc(missing, func(raw string) bool { return fetched[raw] })
			lost = len(missing) - rep.noteAway(sc, missing)
		} else {
			rep.note("content cannot be fetched: this server has no cluster to fetch from")
		}
		if lost > 0 {
			rep.note("%d contents could not be fetched from any other server; delete the files that use them, or restore the content from a backup", lost)
		}
		if kept := len(corrupt) - rep.Repaired[FsckCorruptContent]; kept > 0 {
			rep.note("%d corrupt contents were kept as they are, as there is no good copy to put in their place; restore them with --repair --from-backup, or write the files again", kept)
			if cluster {
				rep.note("corrupt content is replaced by itself once another server has a good copy")
			}
		}
	}
	return rep, ctx.Err()
}

// noteAway says of which missing contents the zone that keeps them can't be
// reached, and returns how many those are.
func (r *FsckReport) noteAway(sc *fsckScan, missing []string) int {
	total, away := 0, map[string]int{}
	for _, raw := range missing {
		if zone := sc.refs[raw].away; zone != "" {
			away[zone]++
			total++
		}
	}
	for _, zone := range slices.Sorted(maps.Keys(away)) {
		r.note("%d missing contents are kept in zone %s, which can't be reached now; they are fetched once it can", away[zone], zone)
	}
	return total
}

// errModeChanged skips a file changed since the check read it.
var errModeChanged = errors.New("changed since read")

// fsckRepairModes rewrites modes in the decimal form in octal, returning how
// many it rewrote. Only the record's metadata changes, as a new version that
// replicates to the other servers: not the content, its ETag or the file's
// modification time. A file changed since the check read it is left for the
// next check.
func (s *Store) fsckRepairModes(modes []fsckMode) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, m := range modes {
		cur := s.liveObjectLocked(m.bucketId, m.key)
		if cur == nil || cur.UpdatedAt != m.updated {
			continue
		}
		o := cur.clone()
		o.Meta["mode"] = m.octal
		changed, err := s.applyObjects([]objectOp{{
			obj: o,
			pre: func(txn *badger.Txn, cur *Object) error {
				if cur == nil || cur.IsDeleted || cur.UpdatedAt != m.updated {
					return errModeChanged
				}
				return nil
			},
		}})
		if err != nil || len(changed) == 0 {
			continue
		}
		s.commit(nil, []*Object{o})
		n++
	}
	return n
}

// fsckFetch fetches content from the other servers, a few at a time,
// returning what arrived.
func (s *Store) fsckFetch(ctx context.Context, sc *fsckScan, todo []string) map[string]bool {
	var mu sync.Mutex
	fetched := make(map[string]bool)
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, raw := range todo {
		select {
		case <-ctx.Done():
			wg.Wait()
			return fetched
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(raw string) {
			defer wg.Done()
			defer func() { <-sem }()
			ref := sc.refs[raw]
			sha := hex.EncodeToString([]byte(raw))
			if err := s.fetcher.wait(ctx, sha, ref.size, ref.source, ""); err == nil && s.holdsGood(sha) {
				mu.Lock()
				fetched[raw] = true
				mu.Unlock()
			}
		}(raw)
	}
	wg.Wait()
	return fetched
}

// queueCorrupt marks held content as corrupt, so it is fetched, now or later,
// and replaced. The content itself is not touched: it may be the only copy.
// The lock keeps the mark from coming between a good copy's file being put in
// place and its record being written, which clears the mark.
func (s *Store) queueCorrupt(sha string, ref *fsckRef) error {
	s.blobMu.Lock()
	defer s.blobMu.Unlock()
	err := s.update(func(txn *badger.Txn) error {
		if n, err := getRef(txn, sha); err != nil || n == 0 {
			return err // its files went during the check
		}
		o := &Object{BucketId: ref.bucketId, Key: ref.key, SHA256: sha, Size: ref.size, SourceNode: ref.source}
		return txn.SetEntry(badger.NewEntry(shaKey('m', sha), encodeRecord(o)).WithMeta(markCorrupt))
	})
	if err != nil {
		return err
	}
	s.syncMissing(sha)
	return nil
}

// contentSumMatches reads stored content, giving its size and whether it
// matches its checksum.
func (s *Store) contentSumMatches(sha string) (int64, bool, error) {
	c, err := s.openContent(sha)
	if err != nil {
		return 0, false, err
	}
	defer c.Close()
	h := sha256.New()
	n, err := io.Copy(h, c)
	if err != nil {
		return n, false, err
	}
	return n, hex.EncodeToString(h.Sum(nil)) == sha, nil
}

// fsckRepairStructure rebuilds the reference counts, the queue of content to
// fetch, the deletion index and the statistics from the records. It holds
// the store exclusively, so the records cannot change under it.
func (s *Store) fsckRepairStructure(rep *FsckReport) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	sc, err := s.fsckScanLocked()
	if err != nil {
		return err
	}

	var ops []func(txn *badger.Txn) error
	fixed := func(kind string) { rep.Repaired[kind]++ }
	rawKey := func(kind byte, raw string) []byte { return append([]byte{kind}, raw...) }

	counted := make(map[string]bool, len(sc.refs)+len(sc.holds))
	for raw := range sc.refs {
		counted[raw] = true
	}
	for raw := range sc.holds {
		counted[raw] = true
	}
	for raw := range counted {
		raw := raw
		if n := sc.expect(raw); sc.have[raw] != n {
			ops = append(ops, func(txn *badger.Txn) error {
				var v [4]byte
				v[0], v[1], v[2], v[3] = byte(n), byte(n>>8), byte(n>>16), byte(n>>24)
				return txn.Set(rawKey('r', raw), v[:])
			})
			fixed(FsckRefCount)
		}
	}
	for raw := range sc.have {
		raw := raw
		if sc.expect(raw) == 0 {
			ops = append(ops, func(txn *badger.Txn) error { return txn.Delete(rawKey('r', raw)) })
			fixed(FsckOrphanRef)
		}
	}
	for raw := range sc.inline {
		raw := raw
		if sc.expect(raw) == 0 {
			ops = append(ops, func(txn *badger.Txn) error { return txn.Delete(rawKey('c', raw)) })
			fixed(FsckOrphanInline)
		}
	}

	// Queue content that is missing, and forget what no longer needs it.
	// Corrupt content is held, and still needs it.
	wanted := make(map[string]bool)
	for raw, ref := range sc.refs {
		raw, ref := raw, ref
		_, inline := sc.inline[raw]
		if !sc.corrupt[raw] && (inline || s.blobs.has(hex.EncodeToString([]byte(raw)))) {
			continue
		}
		if !ref.wanted && !sc.markers[raw] {
			continue // kept in another zone
		}
		wanted[raw] = true
		if !sc.markers[raw] {
			ops = append(ops, func(txn *badger.Txn) error {
				o, err := getObject(txn, ref.bucketId, ref.key)
				if err != nil || o == nil {
					return err
				}
				return txn.Set(rawKey('m', raw), encodeRecord(o))
			})
			fixed(FsckMissingMarker)
		}
	}
	// So does corrupt content no file uses now but a hold keeps, or a file
	// written back could claim it as good.
	for raw := range sc.corrupt {
		if sc.expect(raw) > 0 {
			wanted[raw] = true
		}
	}
	for raw := range sc.markers {
		raw := raw
		if !wanted[raw] {
			ops = append(ops, func(txn *badger.Txn) error { return txn.Delete(rawKey('m', raw)) })
			fixed(FsckStaleMarker)
		}
	}

	for k := range sc.tombs {
		k := k
		if !sc.haveTombs[k] {
			ops = append(ops, func(txn *badger.Txn) error { return txn.Set([]byte(k), []byte{}) })
			fixed(FsckTombstone)
		}
	}
	for k := range sc.haveTombs {
		k := k
		if !sc.tombs[k] {
			ops = append(ops, func(txn *badger.Txn) error { return txn.Delete([]byte(k)) })
			fixed(FsckTombstone)
		}
	}

	for len(ops) > 0 {
		n := min(len(ops), writeChunk)
		chunk := ops[:n]
		if err := s.db.Update(func(txn *badger.Txn) error {
			for _, op := range chunk {
				if err := op(txn); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		ops = ops[n:]
	}

	// The queue in memory follows the database.
	s.missingMu.Lock()
	for raw := range s.missing {
		if !wanted[string(rawSha(raw))] {
			delete(s.missing, raw)
		}
	}
	s.missingMu.Unlock()
	if err := s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{PrefetchValues: true, Prefix: []byte{'m'}})
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			var o *Object
			if err := it.Item().Value(func(v []byte) (err error) { o, err = decodeObject(v); return }); err != nil {
				return err
			}
			s.missingMu.Lock()
			s.missing[o.SHA256] = o
			s.missingMu.Unlock()
		}
		return nil
	}); err != nil {
		return err
	}

	// Statistics.
	for id := range s.buckets {
		want := sc.stats[id]
		if want == nil {
			want = &bucketStats{}
		}
		st := s.statsFor(id)
		st.mu.Lock()
		if st.size != want.size || st.count != want.count || st.records != want.records || st.digest != want.digest || st.slots != want.slots || st.slotCounts != want.slotCounts {
			if st.size != want.size || st.count != want.count || st.records != want.records || st.digest != want.digest {
				fixed(FsckStats)
			}
			st.size, st.count, st.records = want.size, want.count, want.records
			st.digest, st.slots, st.slotCounts = want.digest, want.slots, want.slotCounts
		}
		st.mu.Unlock()
	}
	return nil
}
