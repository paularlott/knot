package filestore

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
)

// settle syncs two stores both ways until neither has anything to send.
func settle(t *testing.T, a, b *Store) {
	t.Helper()
	for range 5 {
		antiEntropy(a, b)
		antiEntropy(b, a)
	}
	da, _ := a.Digests("", 0)
	db, _ := b.Digests("", 0)
	if len(da) != len(db) {
		t.Fatalf("%d buckets and %d", len(da), len(db))
	}
	for id, d := range da {
		x, y := d.Bucket, db[id].Bucket
		if y == nil || x.UpdatedAt != y.UpdatedAt || x.Name != y.Name || x.OwnerId != y.OwnerId || x.IsDeleted != y.IsDeleted || !slices.Equal(x.Grants, y.Grants) {
			t.Fatalf("the servers differ: %+v, %+v", x, y)
		}
	}
}

// A user is deleted while one server has not heard that their bucket now
// belongs to another user. The bucket stays with its new owner, contents
// included, on every server: whether the server behind learns of the
// deletion, notices it later, or is the one it was made on.
func TestDeleteUserKeepsTransferredBucket(t *testing.T) {
	for _, how := range []string{"learns", "notices", "makes"} {
		t.Run(how, func(t *testing.T) {
			cl, stores := newCluster(t, 2)
			a, b := stores[0], stores[1]
			mustCreate(t, a, alice, "alice--work")
			large := strings.Repeat("L", inlineMax+1)
			put(t, a, alice, "alice--work", "small", "small")
			o := put(t, a, alice, "alice--work", "large", large)
			waitFor(t, "content on b", func() bool { return b.holds(o.SHA256) })
			id := bid(a, "alice--work")

			cl.setDown("node1", true)
			if _, err := a.TransferBucket(alice, "alice--work", "bob", "bob", false); err != nil {
				t.Fatal(err)
			}
			switch how {
			case "learns":
				a.DeleteUser("alice")
				b.DeleteUser("alice")
			case "notices":
				a.DeleteUser("alice")
				b.ownerState = func(string) OwnerState { return OwnerDeleted }
				b.reconcileOwners()
				b.ownerState = nil
			case "makes":
				b.DeleteUser("alice")
				a.DeleteUser("alice")
			}
			waitFor(t, "b to clear its copy", func() bool { page, _, _ := b.ObjectPage(id, "", 10, nil); return len(page) == 0 })
			cl.setDown("node1", false)
			settle(t, a, b)

			for i, s := range stores {
				info, err := s.GetBucket(bob, "bob--work")
				if err != nil {
					t.Errorf("store %d: the new owner's bucket: %v", i, err)
					continue
				}
				if info.Count != 2 {
					t.Errorf("store %d: %d files", i, info.Count)
				}
				if read(t, s, bob, "bob--work", "small") != "small" || read(t, s, bob, "bob--work", "large") != large {
					t.Errorf("store %d: the files read back wrong", i)
				}
				quiesce(t, s)
				clean(t, s, fmt.Sprintf("store %d", i))
			}
		})
	}
}

// The server that has not heard of a bucket's transfer deletes its copy while
// it alone has some of the content: the new owner's server still gets it.
func TestDeleteUserKeepsContentHeldOnlyHere(t *testing.T) {
	withGrace(t, time.Hour)
	cl, stores := newCluster(t, 2)
	a, b := stores[0], stores[1]
	mustCreate(t, a, alice, "alice--work")
	id := bid(a, "alice--work")
	cl.setDown("node1", true)
	large := strings.Repeat("L", inlineMax+1)
	put(t, b, alice, "alice--work", "small", "small")
	put(t, b, alice, "alice--work", "large", large)
	page, _, _ := b.ObjectPage(id, "", 10, nil)
	a.Merge(nil, page) // the records arrive, the content does not
	if _, err := a.TransferBucket(alice, "alice--work", "bob", "bob", false); err != nil {
		t.Fatal(err)
	}
	a.DeleteUser("alice")
	b.DeleteUser("alice")
	waitFor(t, "b to clear its copy", func() bool { page, _, _ := b.ObjectPage(id, "", 10, nil); return len(page) == 0 })
	b.flushUnlinks()
	cl.setDown("node1", false)
	settle(t, a, b)
	quiesce(t, a)
	quiesce(t, b)
	for i, s := range stores {
		if read(t, s, bob, "bob--work", "small") != "small" || read(t, s, bob, "bob--work", "large") != large {
			t.Errorf("store %d: the files read back wrong", i)
		}
		clean(t, s, fmt.Sprintf("store %d", i))
	}
}

// A grant removed just before a user is deleted is not given back by a
// server that had not heard of it, and the deleted user's own grant goes.
func TestDeleteUserKeepsGrantChanges(t *testing.T) {
	cl, stores := newCluster(t, 2)
	a, b := stores[0], stores[1]
	mustCreate(t, a, bob, "bob--shared")
	for _, id := range []string{"alice", "carol"} {
		if _, err := a.SetGrant(bob, "bob--shared", Grant{Type: GrantUser, Id: id, Access: GrantWrite}); err != nil {
			t.Fatal(err)
		}
	}
	cl.setDown("node1", true)
	if _, err := a.RemoveGrant(bob, "bob--shared", GrantUser, "carol"); err != nil {
		t.Fatal(err)
	}
	a.DeleteUser("alice")
	b.DeleteUser("alice")
	cl.setDown("node1", false)
	settle(t, a, b)
	for i, s := range stores {
		if info, err := s.GetBucket(bob, "bob--shared"); err != nil || len(info.Grants) != 0 {
			t.Errorf("store %d: grants %+v %v", i, info, err)
		}
	}
}

// Servers out of touch that hear of several deletions in different orders
// end with the same records.
func TestDeleteUsersInAnyOrder(t *testing.T) {
	cl, stores := newCluster(t, 2)
	a, b := stores[0], stores[1]
	mustCreate(t, a, bob, "bob--shared")
	mustCreate(t, a, alice, "alice--own")
	for _, id := range []string{"alice", "carol", "dave"} {
		if _, err := a.SetGrant(bob, "bob--shared", Grant{Type: GrantUser, Id: id, Access: GrantWrite}); err != nil {
			t.Fatal(err)
		}
	}
	a.SetGrant(alice, "alice--own", Grant{Type: GrantUser, Id: "carol", Access: GrantRead})
	cl.setDown("node1", true)
	a.DeleteUser("alice")
	b.DeleteUser("carol")
	cl.setDown("node1", false)
	settleOnce := func() { antiEntropy(a, b) }
	settleOnce() // each has the other's record before the other's news
	a.DeleteUser("carol")
	b.DeleteUser("alice")
	settle(t, a, b)
	for i, s := range stores {
		if info, err := s.GetBucket(bob, "bob--shared"); err != nil || len(info.Grants) != 1 || info.Grants[0].Id != "dave" {
			t.Errorf("store %d: %+v %v", i, info, err)
		}
		if _, err := s.GetBucket(admin, "alice--own"); err == nil {
			t.Errorf("store %d: a deleted user's bucket remains", i)
		}
	}
}

// A deleted user's bucket that had not changed for a long time is remembered
// as deleted for as long as the user is, so a server returning from an outage
// does not bring it back, and is forgotten after.
func TestDeletedUsersOldBucketRemembered(t *testing.T) {
	s := newStore(t)
	state := OwnerDeleted
	s.ownerState = func(string) OwnerState { return state }
	old := &Bucket{Id: NewBucketId(), Name: "alice--old", OwnerId: "alice", UpdatedAt: hlc.FromTime(time.Now().Add(-10 * TombstoneTTL))}
	s.Merge([]*Bucket{old}, nil)
	if n := s.DeleteUser("alice"); n != 1 {
		t.Fatalf("deleted %d buckets", n)
	}
	s.dropExpired()
	s.Merge([]*Bucket{old}, nil) // from the server returning
	if _, err := s.GetBucket(admin, "alice--old"); err == nil {
		t.Error("the bucket came back")
	}
	state = OwnerMissing // the user's record has gone
	s.dropExpired()
	if d, _ := s.Digests("", 0); len(d) != 0 {
		t.Error("the bucket is remembered for ever")
	}
}

// A change made on a server whose clock is behind the bucket's last stamp
// still beats the deletion of a user made from the version before it.
func TestChangeBeatsDeletionFromBefore(t *testing.T) {
	_, stores := newCluster(t, 2)
	a, b := stores[0], stores[1]
	for _, s := range stores {
		s.SetReplicator(nil)
	}
	rec := &Bucket{Id: NewBucketId(), Name: "alice--work", OwnerId: "alice", UpdatedAt: hlc.FromTime(time.Now().Add(time.Minute))}
	a.Merge([]*Bucket{rec}, nil)
	b.Merge([]*Bucket{rec}, nil)
	if _, err := a.TransferBucket(alice, "alice--work", "bob", "bob", false); err != nil {
		t.Fatal(err)
	}
	b.DeleteUser("alice")
	settle(t, a, b)
	for i, s := range stores {
		if _, err := s.GetBucket(bob, "bob--work"); err != nil {
			t.Errorf("store %d: %v", i, err)
		}
	}
}
