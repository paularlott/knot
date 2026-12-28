package filestore

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
)

// openFast opens a store that does not sync to disk.
func openFast(t *testing.T, quota QuotaFunc) *Store {
	t.Helper()
	s, err := Open(Config{Dir: t.TempDir(), NodeId: "node0", NoSync: true, Quota: quota})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// fill writes n small files below prefix, many to a transaction.
func fill(t *testing.T, s *Store, bucket, prefix string, n int) {
	t.Helper()
	s.mu.RLock()
	defer s.mu.RUnlock()
	b := s.bucketByNameLocked(bucket)
	ops := make([]objectOp, 0, n)
	for i := range n {
		data := fmt.Sprintf("content of %s%d", prefix, i)
		o := s.newObjectLocked(b, fmt.Sprintf("%s%06d", prefix, i), contentSHA(data), "etag", int64(len(data)), PutOptions{})
		o.UpdatedAt = hlc.Now()
		ops = append(ops, objectOp{obj: o, content: contentInline, data: []byte(data)})
	}
	changed, err := s.applyObjects(ops)
	if err != nil {
		t.Fatal(err)
	}
	s.commit(nil, changed)
}

// onceApplied runs fn after the next change reaches the database.
func onceApplied(t *testing.T, fn func()) {
	var done atomic.Bool
	afterApply = func() {
		if !done.Swap(true) {
			fn() // which can make changes of its own
		}
	}
	t.Cleanup(func() { afterApply = nil })
}

func count(t *testing.T, s *Store, prefix string) int {
	t.Helper()
	n := 0
	for after := ""; ; {
		res, err := s.ListObjects(alice, "moves", prefix, "", after, 1000)
		if err != nil {
			t.Fatal(err)
		}
		n += len(res.Objects)
		if !res.IsTruncated {
			return n
		}
		after = res.Next
	}
}

// Files are written, and their metadata changed, as fast as they can be by
// their old names while their folder is moved: the last change made to each
// is at the old name or the new one.
func TestMoveKeepsConcurrentChanges(t *testing.T) {
	const files, writers = 24, 6
	s := openFast(t, nil)
	mustCreate(t, s, alice, "moves")
	for round := range 40 {
		from, to := fmt.Sprintf("old%d", round), fmt.Sprintf("new%d", round)
		var last [files]string
		for i := range files {
			last[i] = fmt.Sprintf("%d/%d first", round, i)
			put(t, s, alice, "moves", fmt.Sprintf("%s/%d", from, i), last[i])
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for w := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for v := 0; ; v++ {
					select {
					case <-stop:
						return
					default:
					}
					i := w + writers*rand.N(files/writers)
					key, val := fmt.Sprintf("%s/%d", from, i), fmt.Sprintf("%d/%d change %d", round, i, v)
					if i%2 == 0 {
						// A change of metadata alone, as a chmod over NFS.
						_, err := s.CopyObject(alice, "moves", key, "moves", key, &PutOptions{Meta: map[string]string{"v": val}})
						if err == nil {
							last[i] = val
						} else if !errors.Is(err, ErrNoSuchKey) {
							t.Errorf("change: %v", err)
						}
						continue
					}
					if _, err := s.PutObject(alice, "moves", key, strings.NewReader(val), PutOptions{Size: int64(len(val))}); err != nil {
						t.Errorf("write: %v", err)
						continue
					}
					last[i] = val
				}
			}()
		}
		time.Sleep(rand.N(2 * time.Millisecond))
		if _, err := s.MoveObjects(alice, "moves", from, to, round%2 == 0); err != nil {
			t.Errorf("move: %v", err)
		}
		time.Sleep(rand.N(time.Millisecond))
		close(stop)
		wg.Wait()

		for i := range files {
			var at []string
			for _, dir := range []string{from, to} {
				key := fmt.Sprintf("%s/%d", dir, i)
				o, err := s.HeadObject(alice, "moves", key)
				if err != nil {
					continue
				}
				if v := o.Meta["v"]; v != "" {
					at = append(at, v)
				} else {
					at = append(at, read(t, s, alice, "moves", key))
				}
			}
			found := false
			for _, v := range at {
				found = found || v == last[i]
			}
			if !found {
				t.Fatalf("round %d file %d: lost %q, there is %q", round, i, last[i], at)
			}
		}
	}
	clean(t, s, "after the move")
}

// A write of the old name that began before the file was moved, and is
// recorded after it, is a new file there: it is not dropped as older than the
// old name's removal.
func TestWriteWaitingOutAMoveIsKept(t *testing.T) {
	s := openFast(t, nil)
	mustCreate(t, s, alice, "moves")
	put(t, s, alice, "moves", "old", "one")
	big := strings.Repeat("2", inlineMax+1)

	s.blobMu.Lock() // the write gets as far as installing its content
	wrote := make(chan error)
	go func() {
		_, err := s.PutObject(alice, "moves", "old", strings.NewReader(big), PutOptions{Size: int64(len(big))})
		wrote <- err
	}()
	time.Sleep(50 * time.Millisecond)
	_, merr := s.MoveObjects(alice, "moves", "old", "new", false)
	s.blobMu.Unlock()
	if err := <-wrote; err != nil || merr != nil {
		t.Fatalf("write %v, move %v", err, merr)
	}
	if got := read(t, s, alice, "moves", "new"); got != "one" {
		t.Errorf("new reads %q", got)
	}
	if o, err := s.HeadObject(alice, "moves", "old"); err != nil || o.SHA256 != contentSHA(big) {
		t.Errorf("the write is lost: %v", err)
	}
	clean(t, s, "after the move")
}

// Someone makes a file at the destination as a move that must not overwrite
// runs: whichever comes first, both contents are kept.
func TestMoveWithoutOverwriteRace(t *testing.T) {
	s := openFast(t, nil)
	mustCreate(t, s, alice, "moves")
	refused := 0
	for round := range 300 {
		from, to := fmt.Sprintf("a%d", round), fmt.Sprintf("b%d", round)
		put(t, s, alice, "moves", from, "moved")
		made := make(chan error)
		go func() {
			time.Sleep(rand.N(200 * time.Microsecond))
			_, err := s.PutObject(alice, "moves", to, strings.NewReader("made"), PutOptions{Size: 4, IfNoneMatch: true})
			made <- err
		}()
		time.Sleep(rand.N(200 * time.Microsecond))
		_, merr := s.MoveObjects(alice, "moves", from, to, false)
		perr := <-made
		switch {
		case merr == nil && errors.Is(perr, ErrPrecondition):
			if got := read(t, s, alice, "moves", to); got != "moved" {
				t.Fatalf("round %d: moved file reads %q", round, got)
			}
		case errors.Is(merr, ErrDestinationExists) && perr == nil:
			refused++
			if a, b := read(t, s, alice, "moves", from), read(t, s, alice, "moves", to); a != "moved" || b != "made" {
				t.Fatalf("round %d: %q and %q", round, a, b)
			}
		default:
			t.Fatalf("round %d: move %v, write %v", round, merr, perr)
		}
	}
	t.Logf("%d of 300 refused", refused)
	clean(t, s, "after the move")
}

// A move that fails part way is taken back, and works when made again.
func TestMoveFailingPartWay(t *testing.T) {
	const n = writeChunk + 20
	s := openFast(t, nil)
	mustCreate(t, s, alice, "moves")
	fill(t, s, "moves", "old/", n)
	inWay := fmt.Sprintf("new/%06d", n-1)
	onceApplied(t, func() {
		put(t, s, alice, "moves", inWay, "in the way")
		put(t, s, alice, "moves", "new/000001", "edited where it went")
	})
	if _, err := s.MoveObjects(alice, "moves", "old", "new", false); !errors.Is(err, ErrDestinationExists) || err.Error() != ErrDestinationExists.Error() {
		t.Fatalf("move: %v", err)
	}
	if a, b := count(t, s, "old/"), count(t, s, "new/"); a != n || b != 1 {
		t.Fatalf("%d files at the old name, %d at the new", a, b)
	}
	if got := read(t, s, alice, "moves", inWay); got != "in the way" {
		t.Errorf("the file in the way reads %q", got)
	}
	if got := read(t, s, alice, "moves", "old/000001"); got != "edited where it went" {
		t.Errorf("a change made part way reads %q", got)
	}
	s.DeleteObject(alice, "moves", inWay)
	if got, err := s.MoveObjects(alice, "moves", "old", "new", false); err != nil || got != n {
		t.Fatalf("again: %d, %v", got, err)
	}
	clean(t, s, "after the move")
}

// One that can't be taken back either says so, leaves each file in one place,
// and is finished by making it again.
func TestMoveThatCannotBeTakenBack(t *testing.T) {
	const n = writeChunk + 20
	s := openFast(t, nil)
	mustCreate(t, s, alice, "moves")
	fill(t, s, "moves", "old/", n)
	if _, err := s.SetGrant(alice, "moves", Grant{Type: GrantUser, Id: "bob", Access: GrantWrite}); err != nil {
		t.Fatal(err)
	}
	revoked := make(chan struct{})
	onceApplied(t, func() {
		go func() {
			s.RemoveGrant(alice, "moves", GrantUser, "bob")
			close(revoked)
		}()
		time.Sleep(50 * time.Millisecond) // it waits for the change under way, and goes before the next
	})
	_, err := s.MoveObjects(bob, "moves", "old", "new", false)
	<-revoked
	if !errors.Is(err, ErrNoSuchBucket) || !strings.Contains(err.Error(), "250 of the files had been moved to new") {
		t.Fatalf("move: %v", err)
	}
	if a, b := count(t, s, "old/"), count(t, s, "new/"); a != n-250 || b != 250 {
		t.Fatalf("%d files at the old name, %d at the new", a, b)
	}
	if got, err := s.MoveObjects(alice, "moves", "old", "new", false); err != nil || got != n-250 {
		t.Fatalf("again: %d, %v", got, err)
	}
	if a, b := count(t, s, "old/"), count(t, s, "new/"); a != 0 || b != n {
		t.Fatalf("then %d files at the old name, %d at the new", a, b)
	}
	clean(t, s, "after the move")
}

// Files added as the folder is moved go too; one written again at its old
// name after it was moved stays there.
func TestMoveTakesFilesAddedMeanwhile(t *testing.T) {
	s := openFast(t, nil)
	mustCreate(t, s, alice, "moves")
	fill(t, s, "moves", "old/", 10)
	onceApplied(t, func() {
		put(t, s, alice, "moves", "old/added", "added")
		put(t, s, alice, "moves", "old/000003", "again")
	})
	if n, err := s.MoveObjects(alice, "moves", "old", "new", false); err != nil || n != 11 {
		t.Fatalf("move: %d, %v", n, err)
	}
	if got := read(t, s, alice, "moves", "new/added"); got != "added" {
		t.Errorf("the file added reads %q", got)
	}
	if a, b := read(t, s, alice, "moves", "old/000003"), read(t, s, alice, "moves", "new/000003"); a != "again" || b != "content of old/3" {
		t.Errorf("the file written again: old %q, new %q", a, b)
	}
	if n := count(t, s, "old/"); n != 1 {
		t.Errorf("%d files at the old name", n)
	}
}

// Two moves of one folder at once share its files out: each is in one place.
func TestOverlappingMoves(t *testing.T) {
	const n = 600
	s := openFast(t, nil)
	mustCreate(t, s, alice, "moves")
	for round := range 5 {
		dir := fmt.Sprintf("r%d/", round)
		fill(t, s, "moves", dir+"old/", n)
		var wg sync.WaitGroup
		var moved [2]int
		for i, to := range []string{"x", "y"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var err error
				if moved[i], err = s.MoveObjects(alice, "moves", dir+"old", dir+to, false); err != nil && !errors.Is(err, ErrNoSuchKey) {
					t.Errorf("move to %s: %v", to, err)
				}
			}()
		}
		wg.Wait()
		x, y := count(t, s, dir+"x/"), count(t, s, dir+"y/")
		if x+y != n || count(t, s, dir+"old/") != 0 || x != moved[0] || y != moved[1] {
			t.Fatalf("%d and %d files of %d, moves said %v", x, y, n, moved)
		}
	}
	clean(t, s, "after the move")
}

// A folder moved onto the one it is in, holding one of its own name: every
// file goes up one, and none replaces another still to be moved.
func TestMoveFolderUp(t *testing.T) {
	s := openFast(t, nil)
	mustCreate(t, s, alice, "moves")
	put(t, s, alice, "moves", "a/b/b/y", "deep")
	put(t, s, alice, "moves", "a/b/y", "shallow")
	put(t, s, alice, "moves", "a/b/b/b/y", "deepest")
	if n, err := s.MoveObjects(alice, "moves", "a/b", "a", true); err != nil || n != 3 {
		t.Fatalf("move: %d, %v", n, err)
	}
	for key, want := range map[string]string{"a/y": "shallow", "a/b/y": "deep", "a/b/b/y": "deepest"} {
		if got := read(t, s, alice, "moves", key); got != want {
			t.Errorf("%s reads %q, want %q", key, got, want)
		}
	}
	if n := count(t, s, ""); n != 3 {
		t.Errorf("%d files", n)
	}
	clean(t, s, "after the move")
}

// A move keeps all a file has, needs no room in the owner's quota, and shows
// in the change feed as the file gone from one name and there at the other.
func TestMoveKeepsTheFileQuotaAndFeed(t *testing.T) {
	s := openFast(t, func(string) (int64, error) { return 1000, nil })
	mustCreate(t, s, alice, "moves")
	body := strings.Repeat("x", 1000)
	at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	was, err := s.PutObject(alice, "moves", "old", strings.NewReader(body), PutOptions{Size: 1000, ContentType: "text/x", Meta: map[string]string{"mode": "100600"}, ModifiedBy: "carol", ModifiedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	now := listChanges(t, s, alice, "moves", "", CursorNow, 0)
	if _, err := s.MoveObjects(alice, "moves", "old", "new", false); err != nil {
		t.Fatalf("move with the quota full: %v", err)
	}
	o, err := s.HeadObject(alice, "moves", "new")
	if err != nil {
		t.Fatal(err)
	}
	if o.ETag != was.ETag || o.ContentType != "text/x" || o.Meta["mode"] != "100600" || o.ModifiedBy != "carol" || !o.ModifiedAt.Equal(at) {
		t.Errorf("moved %+v", o)
	}
	if got := strings.Join(changeKeys(listChanges(t, s, alice, "moves", "", now.Cursor, 0)), ","); got != "-old,new" {
		t.Errorf("feed %q", got)
	}
	if u := s.Usage("alice"); u.UsedBytes != 1000 || u.Objects != 1 {
		t.Errorf("usage %+v", u)
	}
	clean(t, s, "after the move")
}

// A source and a destination stamped ahead of this server's clock, by another
// server, do not have the file dropped from both names.
func TestMoveOfRecordsFromAheadOfTheClock(t *testing.T) {
	s := openFast(t, nil)
	mustCreate(t, s, alice, "moves")
	for _, key := range []string{"old", "new"} {
		o := put(t, s, alice, "moves", key, key)
		o.UpdatedAt = hlc.FromTime(time.Now().Add(time.Hour))
		s.Merge(nil, []*Object{o})
	}
	if n, err := s.MoveObjects(alice, "moves", "old", "new", true); err != nil || n != 1 {
		t.Fatalf("move: %d, %v", n, err)
	}
	if got := read(t, s, alice, "moves", "new"); got != "old" {
		t.Errorf("new reads %q", got)
	}
	if n := count(t, s, ""); n != 1 {
		t.Errorf("%d files", n)
	}
}

// A file whose content has yet to come from another server is moved, and its
// content comes once it can.
func TestMoveOfMissingContent(t *testing.T) {
	c, a, b := openPair(t)
	mustCreate(t, a, alice, "moves")
	big := strings.Repeat("m", inlineMax+1)
	a.SetReplicator(nil)
	o := put(t, a, alice, "moves", "old/f", big)
	b.Merge(nil, nil)
	db, _ := a.Digests("", 0)
	c.setDown("node0", true)
	b.Merge(digestBuckets(db), []*Object{o})
	if b.holds(o.SHA256) {
		t.Fatal("the content is here")
	}
	if n, err := b.MoveObjects(alice, "moves", "old", "new", false); err != nil || n != 1 {
		t.Fatalf("move: %d, %v", n, err)
	}
	if got, err := b.HeadObject(alice, "moves", "new/f"); err != nil || got.SourceNode != o.SourceNode {
		t.Errorf("moved %+v, %v: the content is said to be here", got, err)
	}
	c.setDown("node0", false)
	quiesce(t, b)
	if got := read(t, b, alice, "moves", "new/f"); got != big {
		t.Errorf("moved file reads %d bytes", len(got))
	}
	clean(t, b, "after the move")
}

// Other servers follow a move without fetching anything, whichever half of a
// file's pair of changes reaches them first.
func TestMoveReplicates(t *testing.T) {
	withGrace(t, time.Hour)
	c, a, b := openPair(t)
	mustCreate(t, a, alice, "moves")
	big := strings.Repeat("r", inlineMax+1)
	put(t, a, alice, "moves", "old/big", big)
	fill(t, a, "moves", "old/", 700)
	quiesce(t, b)
	fetched := func() int { c.mu.Lock(); defer c.mu.Unlock(); return c.opens + c.batches }
	before := fetched()
	if n, err := a.MoveObjects(alice, "moves", "old", "new", false); err != nil || n != 701 {
		t.Fatalf("move: %d, %v", n, err)
	}
	if x, y := count(t, b, "old/"), count(t, b, "new/"); x != 0 || y != 701 {
		t.Errorf("the other server has %d files at the old name, %d at the new", x, y)
	}

	// The removal first, and the file at its new name later.
	a.SetReplicator(nil)
	cur := listChanges(t, a, alice, "moves", "", CursorNow, 0)
	if _, err := a.MoveObjects(alice, "moves", "new/big", "big", false); err != nil {
		t.Fatal(err)
	}
	half := map[bool]*Object{}
	for _, o := range listChanges(t, a, alice, "moves", "", cur.Cursor, 0).Changes {
		half[o.IsDeleted] = o
	}
	b.Merge(nil, []*Object{half[true]})
	if !b.holds(contentSHA(big)) {
		t.Error("the content went with the old name")
	}
	b.Merge(nil, []*Object{half[false]})
	if got := read(t, b, alice, "moves", "big"); got != big {
		t.Errorf("moved file reads %d bytes", len(got))
	}
	if n := fetched() - before; n != 0 {
		t.Errorf("content was fetched %d times", n)
	}
	a.flushBroadcasts()
	if n := antiEntropy(a, b); n != 0 {
		t.Errorf("%d records still differ", n)
	}
	clean(t, a, "after the move")
	clean(t, b, "after the move")
}

// Moving 100,000 files takes hundreds of transactions, not hundreds of
// thousands.
func TestMoveManyFiles(t *testing.T) {
	n := 100_000
	if testing.Short() {
		n = 5_000
	}
	withGrace(t, time.Hour)
	s := openFast(t, nil)
	mustCreate(t, s, alice, "moves")
	fill(t, s, "moves", "old/", n)
	seq, start := s.writeSeq.Load(), time.Now()
	if got, err := s.MoveObjects(alice, "moves", "old", "new", false); err != nil || got != n {
		t.Fatalf("move: %d, %v", got, err)
	}
	took, txns := time.Since(start), s.writeSeq.Load()-seq
	t.Logf("%d files in %v, %d transactions", n, took.Round(time.Millisecond), txns)
	if want := uint64(n/(writeChunk/2)) + 1; txns > want {
		t.Errorf("%d transactions, want %d at most", txns, want)
	}
	if u := s.Usage("alice"); u.Objects != n {
		t.Errorf("%d files", u.Objects)
	}
	clean(t, s, "after the move")
}
