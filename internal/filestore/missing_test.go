package filestore

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
)

// openPair opens two stores of a cluster that do not sync to disk, so many
// changes can be made quickly.
func openPair(t *testing.T) (*memCluster, *Store, *Store) {
	t.Helper()
	c := &memCluster{stores: map[string]*Store{}, down: map[string]bool{}}
	for i := range 2 {
		id := fmt.Sprintf("node%d", i)
		s, err := Open(Config{Dir: t.TempDir(), NodeId: id, NoSync: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		c.stores[id] = s
		s.bcNow = true
		s.SetReplicator(&memReplicator{c: c, self: id})
	}
	return c, c.stores["node0"], c.stores["node1"]
}

// quiesce waits for the fetches under way, then does what the store does
// every few seconds until nothing is left to fetch.
func quiesce(t *testing.T, s *Store) {
	t.Helper()
	idle := func() bool {
		s.fetcher.mu.Lock()
		defer s.fetcher.mu.Unlock()
		return len(s.fetcher.inflight) == 0
	}
	waitFor(t, "fetches to finish", idle)
	for range 3 {
		s.queueMissing(true)
		waitFor(t, "fetches to finish", idle)
	}
}

// A few contents come and go, on a server, as fast as they can: written here,
// arriving as records from another server and fetched from it, overwritten and
// deleted, all at once. Once quiet, nothing is marked as missing that is held
// or unwanted, nothing is missing, and memory agrees with the database.
func TestMissingMarksUnderLoad(t *testing.T) {
	for _, size := range []int{100, inlineMax + 100} {
		t.Run(fmt.Sprintf("size %d", size), func(t *testing.T) {
			_, a, b := openPair(t)
			// The other server holds every content throughout.
			mustCreate(t, b, alice, "source")
			mustCreate(t, a, alice, "load")
			id := bid(a, "load")
			var contents []string
			var records []*Object
			for i := range 4 {
				content := fmt.Sprintf("content %d ", i)
				content += strings.Repeat("x", size-len(content))
				contents = append(contents, content)
				b.SetReplicator(nil) // a hears of them only as below
				records = append(records, put(t, b, alice, "source", fmt.Sprint(i), content))
			}

			// Memory follows the database at any time after it, as it can on a
			// busy server.
			afterApply = func() { time.Sleep(rand.N(300 * time.Microsecond)) }
			t.Cleanup(func() { afterApply = nil })
			for round := range 20 {
				var wg sync.WaitGroup
				for w := range 16 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for range 40 {
							n := rand.N(len(contents))
							key := fmt.Sprintf("f%d", rand.N(8))
							switch rand.N(5) {
							case 0:
								a.DeleteObject(alice, "load", key)
							case 1:
								if _, err := a.PutObject(alice, "load", key, strings.NewReader(contents[n]), PutOptions{Size: int64(size)}); err != nil {
									t.Errorf("writer %d: %v", w, err)
								}
							default:
								o := records[n].clone()
								o.BucketId, o.Key, o.UpdatedAt = id, key, hlc.Now()
								a.Merge(nil, []*Object{o})
							}
						}
					}()
				}
				wg.Wait()
				quiesce(t, a)
				if r := fsck(t, a, FsckOptions{}); len(r.Found) != 0 {
					t.Errorf("round %d, once quiet: %v, %d missing in memory", round, r.Issues, len(a.missing))
					fsck(t, a, FsckOptions{Repair: true})
				}
			}
		})
	}
}

// The same content arrives as another server's record and is written here at
// the same moment: the write commits before memory has followed the record,
// and memory follows the record first. The content written is kept, and is no
// longer marked as missing.
func TestWriteOfContentJustMarkedMissing(t *testing.T) {
	for _, size := range []int{100, inlineMax + 100} {
		t.Run(fmt.Sprintf("size %d", size), func(t *testing.T) {
			s := newStore(t)
			mustCreate(t, s, alice, "race")
			content := strings.Repeat("x", size)
			sha := contentSHA(content)

			var calls atomic.Int32
			written, merged := make(chan struct{}), make(chan struct{})
			result := make(chan error, 1)
			afterApply = func() {
				switch calls.Add(1) {
				case 1: // the record is in the database
					go func() {
						_, err := s.PutObject(alice, "race", "mine", strings.NewReader(content), PutOptions{Size: int64(size)})
						result <- err
					}()
					<-written
				case 2: // and so is the write
					close(written)
					<-merged
				}
			}
			defer func() { afterApply = nil }()
			s.Merge(nil, []*Object{{BucketId: bid(s, "race"), Key: "theirs", Size: int64(size), SHA256: sha, ETag: "e", UpdatedAt: hlc.Now()}})
			close(merged)
			if err := <-result; err != nil {
				t.Fatal(err)
			}

			if !s.holds(sha) {
				t.Error("the content written was not kept")
			}
			if s.isMissing(sha) {
				t.Error("noted in memory as missing")
			}
			clean(t, s, "after the write")
		})
	}
}

// The last file of some content goes, and before memory has followed, another
// server's record needs that content again: it is still noted as missing, or
// a fetch that failed would not be tried again until the next start.
func TestContentWantedAgainAsItGoes(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "race")
	id, sha := bid(s, "race"), contentSHA("again")
	record := func(key string) *Object {
		return &Object{BucketId: id, Key: key, Size: 5, SHA256: sha, ETag: "e", UpdatedAt: hlc.Now()}
	}
	s.Merge(nil, []*Object{record("first")})

	calls := 0
	afterApply = func() {
		if calls++; calls == 1 {
			// As Merge does, once it has the lock the delete also holds.
			if _, err := s.applyObjects([]objectOp{{obj: record("second")}}); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { afterApply = nil }()
	if err := s.DeleteObject(alice, "race", "first"); err != nil {
		t.Fatal(err)
	}
	if !s.isMissing(sha) {
		t.Error("content that is wanted and not held is not noted as missing")
	}
}

// A check made while content arrives from another server finds no fault with
// the marks: what the scan read of content is out of date by the time the
// content is looked for.
func TestFsckWhileFetching(t *testing.T) {
	_, a, b := openPair(t)
	mustCreate(t, a, alice, "busy")
	waitFor(t, "the bucket on both", func() bool { _, err := b.GetBucket(alice, "busy"); return err == nil })
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 400 {
			content := fmt.Sprintf("%d ", i) + strings.Repeat("x", inlineMax)
			if _, err := a.PutObject(alice, "busy", fmt.Sprintf("f%d", i), strings.NewReader(content), PutOptions{Size: int64(len(content))}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		r := fsck(t, b, FsckOptions{})
		if r.Found[FsckStaleMarker]+r.Found[FsckMissingMarker] != 0 {
			<-done
			t.Fatalf("found %v", r.Issues)
		}
	}
	quiesce(t, b)
	clean(t, b, "once quiet")
}
