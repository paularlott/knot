package filestore

import (
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/paularlott/gossip/codec/shamaton"
	"github.com/paularlott/gossip/hlc"
)

// The records as they were before a file could belong to a zone.
type oldBucket struct {
	Id        string             `msgpack:"id"`
	Name      string             `msgpack:"name"`
	OwnerId   string             `msgpack:"owner_id"`
	Grants    []Grant            `msgpack:"grants"`
	CreatedAt time.Time          `msgpack:"created_at"`
	UpdatedAt hlc.Timestamp      `msgpack:"updated_at"`
	IsDeleted bool               `msgpack:"is_deleted"`
	Schedules []SnapshotSchedule `msgpack:"schedules"`
}

type oldObject struct {
	BucketId    string            `msgpack:"bucket_id"`
	Key         string            `msgpack:"key"`
	Size        int64             `msgpack:"size"`
	SHA256      string            `msgpack:"sha256"`
	ETag        string            `msgpack:"etag"`
	ContentType string            `msgpack:"content_type"`
	Meta        map[string]string `msgpack:"meta"`
	ModifiedAt  time.Time         `msgpack:"modified_at"`
	ModifiedBy  string            `msgpack:"modified_by"`
	SourceNode  string            `msgpack:"source_node"`
	UpdatedAt   hlc.Timestamp     `msgpack:"updated_at"`
	IsDeleted   bool              `msgpack:"is_deleted"`
}

// Servers and databases from before zones read these records, and the other way
// round, on the wire as in the database, and the two agree that they are the
// same version.
func TestZoneFieldsAreCompatible(t *testing.T) {
	now := time.Now().UTC()
	b := &Bucket{Id: NewBucketId(), Name: "alice--docs", OwnerId: "alice", Grants: []Grant{{Type: GrantAll, Access: GrantRead}}, CreatedAt: now, UpdatedAt: hlc.Now(), AllServers: true}
	o := &Object{BucketId: b.Id, Key: "k", Size: 3, SHA256: contentSHA("one"), ETag: "e", ContentType: "text/plain", Meta: map[string]string{"mode": "100644"},
		ModifiedAt: now, ModifiedBy: "alice", SourceNode: "n", UpdatedAt: hlc.Now(), Zone: "london"}

	type update[B, O any] struct {
		Buckets []*B `msgpack:"buckets"`
		Objects []*O `msgpack:"objects"`
	}
	wire := shamaton.New()
	pass := func(from, to any) {
		t.Helper()
		data, err := wire.Marshal(from)
		if err == nil {
			err = wire.Unmarshal(data, to)
		}
		if err != nil {
			t.Fatal(err)
		}
	}

	var same update[Bucket, Object]
	pass(&update[Bucket, Object]{[]*Bucket{b}, []*Object{o}}, &same)
	if !same.Buckets[0].AllServers || same.Objects[0].Zone != "london" {
		t.Errorf("the new fields were lost: %+v %+v", same.Buckets[0], same.Objects[0])
	}
	var old update[oldBucket, oldObject]
	pass(&update[Bucket, Object]{[]*Bucket{b}, []*Object{o}}, &old)
	if g := old.Objects[0]; g.Key != "k" || g.UpdatedAt != o.UpdatedAt || g.Meta["mode"] != "100644" || g.SourceNode != "n" || !g.ModifiedAt.Equal(now) {
		t.Errorf("an old server read %+v", g)
	}
	if g := old.Buckets[0]; g.Name != b.Name || g.UpdatedAt != b.UpdatedAt || len(g.Grants) != 1 {
		t.Errorf("an old server read %+v", g)
	}
	var back update[Bucket, Object]
	pass(&old, &back)
	if g := back.Objects[0]; g.Zone != "" || g.SHA256 != o.SHA256 || recordHash(g) != recordHash(o) || objectNewer(g, o) || objectNewer(o, g) {
		t.Errorf("back from an old server: %+v", g)
	}
	if g := back.Buckets[0]; g.AllServers || bucketNewer(g, b) || bucketNewer(b, g) {
		t.Errorf("back from an old server: %+v", g)
	}

	var od oldObject
	pass(o, &od)
	if g, err := decodeObject(encodeRecord(&od)); err != nil || g.Zone != "" || g.Key != "k" {
		t.Errorf("a record of an old database: %+v, %v", g, err)
	}
	if g, err := decodeObject(encodeRecord(o)); err != nil || g.Zone != "london" {
		t.Errorf("a record of this database: %+v, %v", g, err)
	}
}

// Without a Placement a server holds every file, whatever zone it belongs to.
func TestFilesOfAZoneWithoutPlacement(t *testing.T) {
	z := newZones(t, "a0", "b0", "b1")
	mustCreate(t, z.stores["a0"], alice, "docs")
	for i, size := range []int{100, largeSize} {
		o := put(t, z.stores["a0"], alice, "docs", "f", sized(i, size))
		o.Key, o.Zone, o.UpdatedAt = "zoned", "a", hlc.Now()
		for _, s := range z.stores {
			s.Merge(nil, []*Object{o})
		}
		z.waitHeld(5*time.Second, o.SHA256, "a0", "b0", "b1")
		if got, _ := z.stores["b1"].HeadObject(alice, "docs", "zoned"); got.Zone != "a" {
			t.Errorf("the zone was not kept: %+v", got)
		}
		clean(t, z.stores["b1"], "b1")
	}
}

// A database that a server with a Placement used, which has content that is
// neither held nor marked, is completed by one without.
func TestDatabaseThatHadAPlacement(t *testing.T) {
	z := newZones(t, "a0")
	a := z.stores["a0"]
	mustCreate(t, a, alice, "docs")
	o := put(t, a, alice, "docs", "f", "kept elsewhere")
	o.Zone, o.UpdatedAt = "a", hlc.Now()
	a.Merge(nil, []*Object{o})

	dir := t.TempDir()
	open := func() *Store {
		s, err := Open(Config{Dir: dir, NodeId: "b0", NoSync: true})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	b := open()
	antiEntropy(b, a)
	if err := b.db.Update(func(txn *badger.Txn) error {
		if err := txn.Delete(shaKey('m', o.SHA256)); err != nil {
			return err
		}
		return txn.Set(placeKey, []byte("zone=b"))
	}); err != nil {
		t.Fatal(err)
	}
	b.Close()

	b = open()
	defer b.Close()
	b.SetReplicator(&zoneReplicator{memReplicator{c: z.memCluster, self: "b0"}, z})
	waitFor(t, "the content to be marked", func() bool { return b.isMissing(o.SHA256) || b.holds(o.SHA256) })
	b.queueMissing(false)
	waitFor(t, "the content", func() bool { return b.holds(o.SHA256) })
	waitFor(t, "the records to be done with", func() bool { return !b.sparse.Load() })
	clean(t, b, "b0")
}
