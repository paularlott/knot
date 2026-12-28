package filestore

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database/model"
)

// ahead gives a file the stamp of a server whose clock is that much ahead.
func ahead(t *testing.T, s *Store, bucket, key, content string, by time.Duration) hlc.Timestamp {
	t.Helper()
	o := put(t, s, alice, bucket, key, content)
	o.UpdatedAt = hlc.FromTime(time.Now().Add(by))
	s.Merge(nil, []*Object{o})
	if head, err := s.HeadObject(alice, bucket, key); err != nil || head.UpdatedAt != o.UpdatedAt {
		t.Fatalf("%s is not stamped ahead: %+v %v", key, head, err)
	}
	return o.UpdatedAt
}

// Every way of changing a file from a clock ahead of this server's changes it,
// and the other server, told of it, has the same.
func TestEveryChangeIsLaterThanWhatItChanges(t *testing.T) {
	withGrace(t, time.Hour)
	for _, by := range []time.Duration{3 * time.Second, 50 * 365 * 24 * time.Hour} {
		t.Run(by.String(), func(t *testing.T) {
			_, s, other := openPair(t)
			mustCreate(t, s, alice, "clocks")
			get := func(st *Store, key string) string {
				if _, err := st.HeadObject(alice, "clocks", key); err != nil {
					return "gone"
				}
				return read(t, st, alice, "clocks", key)
			}
			must := func(_ any, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			has := func(what, key, want string) {
				t.Helper()
				for i, st := range []*Store{s, other} {
					if got := get(st, key); got != want {
						t.Errorf("%s: server %d has %q, want %q", what, i, got, want)
					}
				}
			}
			put(t, s, alice, "clocks", "source", "source")

			ahead(t, s, "clocks", "put", "one", by)
			for i := range 5 {
				put(t, s, alice, "clocks", "put", fmt.Sprint(i))
				has("a save", "put", fmt.Sprint(i))
			}

			ahead(t, s, "clocks", "copy", "one", by)
			must(s.CopyObject(alice, "clocks", "source", "clocks", "copy", nil))
			has("a copy", "copy", "source")

			ahead(t, s, "clocks", "delete", "one", by)
			must(nil, s.DeleteObject(alice, "clocks", "delete"))
			has("a delete", "delete", "gone")
			put(t, s, alice, "clocks", "delete", "again")
			has("a save after it", "delete", "again")

			ahead(t, s, "clocks", "from", "one", by)
			ahead(t, s, "clocks", "to", "two", by)
			must(s.MoveObjects(alice, "clocks", "from", "to", true))
			has("a move", "from", "gone")
			has("a move", "to", "one")
			put(t, s, alice, "clocks", "from", "again")
			has("a save after it", "from", "again")

			ahead(t, s, "clocks", "reuse", "one", by)
			put(t, s, alice, "clocks", "reuse", "two")
			must(s.ReuseObject(alice, "clocks", "reuse", contentSHA("one"), PutOptions{Size: 3}))
			has("a reuse", "reuse", "one")

			ahead(t, s, "clocks", "parts", "one", by)
			id, err := s.CreateMultipart(alice, "clocks", "parts", PutOptions{})
			must(nil, err)
			etag, err := s.UploadPart(alice, "clocks", "parts", id, 1, strings.NewReader("two"), 3, "", nil)
			must(nil, err)
			must(s.CompleteMultipart(alice, "clocks", "parts", id, []CompletedPart{{Number: 1, ETag: etag}}, "alice"))
			has("an upload in parts", "parts", "two")

			// A snapshot where files were deleted.
			ahead(t, s, "clocks", "snap/f", "one", by)
			must(nil, s.DeleteObject(alice, "clocks", "snap/f"))
			put(t, s, alice, "clocks", "dir/f", "two")
			must(s.SnapshotFolder(alice, "clocks", "dir", "clocks", "snap"))
			has("a snapshot", "snap/f", "two")

			// A mode in the old decimal form, repaired.
			o := put(t, s, alice, "clocks", "mode", "one")
			o.Meta = map[string]string{"mode": "33188"}
			o.UpdatedAt = hlc.FromTime(time.Now().Add(by))
			s.Merge(nil, []*Object{o})
			fsck(t, s, FsckOptions{Repair: true})
			if head, _ := s.HeadObject(alice, "clocks", "mode"); head == nil || head.Meta["mode"] != "100644" {
				t.Errorf("a repaired mode: %+v", head)
			}
			clean(t, s, "after the changes")
			clean(t, other, "after the changes, the other server")
			if n := antiEntropy(s, other); n != 0 {
				t.Errorf("%d records differ", n)
			}
		})
	}
}

// The stamp returned is the one stored and the one the other server is sent,
// also when others keep the transaction from its turn.
func TestOneStampForAChange(t *testing.T) {
	_, a, b := openPair(t)
	mustCreate(t, a, alice, "clocks")
	ahead(t, a, "clocks", "k", "one", time.Hour)
	done := make(chan struct{})
	for w := range 4 {
		go func() {
			defer func() { done <- struct{}{} }()
			for i := range 50 {
				o, err := a.PutObject(alice, "clocks", fmt.Sprintf("w%d", w), strings.NewReader("same"), PutOptions{Size: 4})
				if err != nil {
					t.Error(err)
					continue
				}
				for n, s := range []*Store{a, b} {
					if head, err := s.HeadObject(alice, "clocks", o.Key); err != nil || head.UpdatedAt != o.UpdatedAt {
						t.Errorf("write %d: server %d has %+v, %v, returned %v", i, n, head, err, o.UpdatedAt)
					}
				}
			}
		}()
	}
	for range 4 {
		<-done
	}
	o := put(t, a, alice, "clocks", "k", "two")
	for n, s := range []*Store{a, b} {
		if head, err := s.HeadObject(alice, "clocks", "k"); err != nil || head.UpdatedAt != o.UpdatedAt {
			t.Errorf("server %d has %+v, %v, returned %v", n, head, err, o.UpdatedAt)
		}
	}
}

// Two servers, one's clock 3 seconds ahead, write a file in turn, each having
// heard of the other's last write: each write is what both have.
func TestServersOnDifferentClocksTakeTurns(t *testing.T) {
	_, slow, fast := openPair(t)
	mustCreate(t, slow, alice, "clocks")
	slow.SetReplicator(nil)
	fast.SetReplicator(nil)
	for i := range 20 {
		val := fmt.Sprintf("write %d", i)
		if i%2 == 0 {
			ahead(t, fast, "clocks", "k", val, 3*time.Second+time.Duration(i)*time.Millisecond)
		} else {
			put(t, slow, alice, "clocks", "k", val)
		}
		antiEntropy(slow, fast)
		for n, s := range []*Store{slow, fast} {
			if head, err := s.HeadObject(alice, "clocks", "k"); err != nil || head.SHA256 != contentSHA(val) {
				t.Fatalf("write %d: server %d has another: %+v %v", i, n, head, err)
			}
		}
	}
}

// Two servers cut off from each other change one record from a clock ahead of
// both: they agree once they have heard of each other's change. With one stamp
// for both changes their digests would match, and neither would ask.
func TestChangesApartToRecordFromAheadConverge(t *testing.T) {
	_, a, b := openPair(t)
	mustCreate(t, a, alice, "clocks")
	const files = 50
	for i := range files {
		ahead(t, a, "clocks", fmt.Sprint(i), "one", time.Hour)
	}
	antiEntropy(a, b)
	a.SetReplicator(nil)
	b.SetReplicator(nil)
	for i := range files {
		put(t, a, alice, "clocks", fmt.Sprint(i), "from a")
		put(t, b, alice, "clocks", fmt.Sprint(i), "from b")
	}
	antiEntropy(a, b)
	for i := range files {
		x, _ := a.HeadObject(alice, "clocks", fmt.Sprint(i))
		y, _ := b.HeadObject(alice, "clocks", fmt.Sprint(i))
		if x == nil || y == nil || x.SHA256 != y.SHA256 {
			t.Errorf("file %d differs: %+v and %+v", i, x, y)
		}
	}
}

// A record at the end of time can't be followed: that is said, rather than the
// change dropped.
func TestChangeAtTheEndOfTimeIsRefused(t *testing.T) {
	s := openFast(t, nil)
	mustCreate(t, s, alice, "clocks")
	o := put(t, s, alice, "clocks", "k", "one")
	o.UpdatedAt = math.MaxUint64
	s.Merge(nil, []*Object{o})
	if _, err := s.PutObject(alice, "clocks", "k", strings.NewReader("two"), PutOptions{Size: 3}); !errors.Is(err, model.ErrStampLimit) {
		t.Errorf("write: %v", err)
	}
	if err := s.DeleteObject(alice, "clocks", "k"); !errors.Is(err, model.ErrStampLimit) {
		t.Errorf("delete: %v", err)
	}
	clean(t, s, "after them")
}

// aheadBucket stores a bucket of alice's from a clock ahead on the stores.
func aheadBucket(name string, by time.Duration, stores ...*Store) *Bucket {
	b := &Bucket{Id: NewBucketId(), Name: name, OwnerId: "alice", UpdatedAt: hlc.FromTime(time.Now().Add(by))}
	for _, s := range stores {
		s.Merge([]*Bucket{b}, nil)
	}
	return b
}

func bucketNow(s *Store, id string) *Bucket {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.buckets[id].clone()
}

// Every way of changing a bucket from a clock ahead of this server's changes
// it: the old version, arriving again, doesn't undo it.
func TestEveryBucketChangeIsLater(t *testing.T) {
	for what, change := range map[string]func(s *Store, name string) error{
		"share": func(s *Store, name string) error {
			_, err := s.SetGrant(alice, name, Grant{Type: GrantUser, Id: "bob", Access: GrantRead})
			return err
		},
		"transfer": func(s *Store, name string) error {
			_, err := s.TransferBucket(alice, name, "bob", "bob", false)
			return err
		},
		"rename": func(s *Store, name string) error {
			_, err := s.RenameOwnerBuckets("alice", "alicia")
			return err
		},
		"delete": func(s *Store, name string) error { return s.DeleteBucket(alice, name, false) },
		"owner deleted": func(s *Store, name string) error {
			s.DeleteUser("alice")
			return nil
		},
	} {
		for _, by := range []time.Duration{3 * time.Second, 50 * 365 * 24 * time.Hour} {
			s := openFast(t, nil)
			old := aheadBucket("alice--bucket", by, s)
			if err := change(s, "alice--bucket"); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			changed := bucketNow(s, old.Id)
			s.Merge([]*Bucket{old}, nil)
			if got := bucketNow(s, old.Id); !changed.UpdatedAt.After(old.UpdatedAt) || got.UpdatedAt != changed.UpdatedAt {
				t.Errorf("%s, %v ahead: stamped %v, then %v, over %v", what, by, changed.UpdatedAt, got.UpdatedAt, old.UpdatedAt)
			}
		}
	}
}

// Two servers cut off from each other share buckets from a clock ahead of
// both, each with someone else: they agree once they have heard of each other.
func TestBucketChangesApartConverge(t *testing.T) {
	_, a, b := openPair(t)
	a.SetReplicator(nil)
	b.SetReplicator(nil)
	var ids []string
	for i := range 50 {
		name := fmt.Sprintf("alice--b%02d", i)
		ids = append(ids, aheadBucket(name, time.Hour, a, b).Id)
		for s, with := range map[*Store]string{a: "bob", b: "carol"} {
			if _, err := s.SetGrant(alice, name, Grant{Type: GrantUser, Id: with, Access: GrantRead}); err != nil {
				t.Fatal(err)
			}
		}
	}
	antiEntropy(a, b)
	antiEntropy(b, a)
	for i, id := range ids {
		if x, y := bucketNow(a, id), bucketNow(b, id); x.UpdatedAt != y.UpdatedAt || x.Grants[0] != y.Grants[0] {
			t.Errorf("bucket %d differs: %+v and %+v", i, x, y)
		}
	}
}

// Nor can a bucket at the end of time be followed.
func TestBucketChangeAtTheEndOfTimeIsRefused(t *testing.T) {
	for _, left := range []hlc.Timestamp{0, 1, derivedRoom} {
		s := openFast(t, nil)
		b := &Bucket{Id: NewBucketId(), Name: "alice--bucket", OwnerId: "alice", UpdatedAt: math.MaxUint64 - left}
		s.Merge([]*Bucket{b}, nil)
		if err := s.DeleteBucket(alice, "alice--bucket", false); !errors.Is(err, model.ErrStampLimit) || bucketNow(s, b.Id).IsDeleted {
			t.Errorf("%d stamps left: %v", left, err)
		}
	}
}
