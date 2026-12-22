package filestore

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
)

// A server that has not heard of a change to a bucket finds that its old name
// clashes with another bucket, and renames it: the change is not undone.
func TestNameClashKeepsLaterChanges(t *testing.T) {
	for _, loser := range []string{"held", "arriving"} {
		t.Run(loser, func(t *testing.T) {
			a, b := newStore(t), newStore(t)
			created := time.Now().Add(-time.Hour).UTC()
			// Both hold two of alice's buckets, whose names clash with two made
			// before them on a server they have been out of touch with.
			var clash []*Bucket
			for _, n := range []string{"given", "shared"} {
				old := &Bucket{Id: NewBucketId(), Name: "alice--" + n, OwnerId: "alice", CreatedAt: created, UpdatedAt: hlc.Now(),
					Grants: []Grant{{Type: GrantUser, Id: "carol", Access: GrantWrite}}}
				a.Merge([]*Bucket{old}, nil)
				first := &Bucket{Id: NewBucketId(), Name: old.Name, OwnerId: "alice", CreatedAt: created.Add(-time.Hour), UpdatedAt: hlc.Now()}
				if loser == "held" {
					clash = append(clash, old, first)
				} else {
					clash = append(clash, first, old)
				}
			}
			given, shared := bid(a, "alice--given"), bid(a, "alice--shared")
			if _, err := a.TransferBucket(alice, "alice--given", "bob", "bob", false); err != nil {
				t.Fatal(err)
			}
			if _, err := a.RemoveGrant(alice, "alice--shared", GrantUser, "carol"); err != nil {
				t.Fatal(err)
			}

			b.Merge(clash, nil)
			settle(t, a, b)
			for i, s := range []*Store{a, b} {
				if x := s.buckets[given]; x.OwnerId != "bob" || x.Name != "bob--given" {
					t.Errorf("store %d: the bucket given away: %+v", i, x)
				}
				if x := s.buckets[shared]; len(x.Grants) != 0 || x.Name != "alice--shared-2" {
					t.Errorf("store %d: the bucket no longer shared: %+v", i, x)
				}
			}
		})
	}
}

// Servers that find the same clashes at the same time, in any order and with
// other names taken, end with the same names, each held by one bucket.
func TestNameClashesConverge(t *testing.T) {
	names := []string{"alice--docs", "alice--docs-2", "alice--docs-3"}
	for round := range 40 {
		var stores []*Store
		for i := range 3 {
			s, err := Open(Config{Dir: t.TempDir(), NodeId: fmt.Sprint(i), NoSync: true})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			stores = append(stores, s)
		}
		var all []*Bucket
		for i := range 6 {
			all = append(all, &Bucket{Id: NewBucketId(), Name: names[rand.N(len(names))], OwnerId: "alice",
				CreatedAt: time.Now().Add(time.Duration(i) * time.Second).UTC(), UpdatedAt: hlc.Now(),
				Grants: []Grant{{Type: GrantUser, Id: "carol", Access: GrantRead}}})
		}
		for _, s := range stores {
			for _, i := range rand.Perm(len(all)) {
				if rand.N(4) > 0 {
					s.Merge([]*Bucket{all[i]}, nil)
				}
			}
		}
		// Between them they know of every bucket.
		for i, b := range all {
			stores[i%3].Merge([]*Bucket{b}, nil)
		}
		// Records cross: each is sent as it was before the other's arrive. A
		// user is deleted meanwhile, noticed at different times. Their grants
		// can be left behind, if a bucket is renamed several times by servers
		// that had noticed before they heard of it, but alike everywhere.
		for r := range 12 {
			if r < 3 {
				stores[r].DeleteUser("carol")
			}
			sent := make([][]*Bucket, len(stores))
			for i, s := range stores {
				d, _ := s.Digests("", 0)
				sent[i] = digestBuckets(d)
			}
			for i, s := range stores {
				for j := range stores {
					if i != j {
						s.Merge(sent[j], nil)
					}
				}
			}
		}
		for i := range stores {
			settle(t, stores[i], stores[(i+1)%3])
		}
		for i, s := range stores {
			if len(s.buckets) != len(all) || len(s.byName) != len(all) {
				t.Fatalf("round %d, store %d: %d buckets, %d names", round, i, len(s.buckets), len(s.byName))
			}
			for _, b := range s.buckets {
				if o := stores[0].buckets[b.Id]; b.Name != o.Name || b.UpdatedAt != o.UpdatedAt || !slices.Equal(b.Grants, o.Grants) {
					t.Fatalf("round %d: %+v on store %d, %+v on store 0", round, b, i, o)
				}
			}
		}
	}
}
