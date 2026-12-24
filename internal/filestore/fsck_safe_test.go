package filestore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"
)

// randomText is content that is nowhere else, so it can be looked for in the
// database's files.
func randomText(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.N(256))
	}
	return string(b)
}

// inValueLog reports whether content is in the database's value log, by
// looking for its bytes in the log's files.
func inValueLog(t *testing.T, s *Store, content string) bool {
	t.Helper()
	logs, err := filepath.Glob(filepath.Join(s.dir, "db", "*.vlog"))
	if err != nil || len(logs) == 0 {
		t.Fatalf("no value log: %v", err)
	}
	for _, name := range logs {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte(content)) {
			return true
		}
	}
	return false
}

// setInline replaces the bytes of content kept in the database.
func setInline(t *testing.T, s *Store, sha, content string) {
	t.Helper()
	if err := s.db.Update(func(txn *badger.Txn) error { return txn.Set(shaKey('c', sha), []byte(content)) }); err != nil {
		t.Fatal(err)
	}
}

// damage is a store's contents, damaged: a wrong byte in one kept in the
// database and one kept as a file, and a short copy of each, one of them
// short by the byte the database's own estimate of a size is out by.
type damage struct {
	want  map[string]string // by file name
	bytes map[string]string // what is held now
	shas  map[string]string
}

func wrongByte(s string) string {
	return s[:len(s)/2] + string([]byte{s[len(s)/2] ^ 1}) + s[len(s)/2+1:]
}

func makeDamage(t *testing.T, writer *Store, bucket string, hold func(sha string)) *damage {
	t.Helper()
	d := &damage{want: map[string]string{}, bytes: map[string]string{}, shas: map[string]string{}}
	for name, size := range map[string]int{"sound": 20 << 10, "byte": 20 << 10, "file-byte": inlineMax + 9, "short": 30 << 10, "short-one": 16385, "file-short": inlineMax + 99} {
		d.want[name] = randomText(size)
		d.shas[name] = put(t, writer, alice, bucket, name, d.want[name]).SHA256
		if hold != nil {
			hold(d.shas[name])
		}
	}
	return d
}

func (d *damage) apply(t *testing.T, s *Store) {
	t.Helper()
	for name, content := range d.want {
		switch name {
		case "sound":
		case "byte", "file-byte":
			content = wrongByte(content)
		case "short", "file-short":
			content = content[:len(content)-50]
		case "short-one":
			content = content[:len(content)-1]
		}
		d.bytes[name] = content
		if strings.HasPrefix(name, "file-") {
			if err := os.WriteFile(s.blobs.path(d.shas[name]), []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		} else if name != "sound" {
			setInline(t, s, d.shas[name], content)
		}
	}
}

// kept checks that every content is held still, as it was damaged.
func (d *damage) kept(t *testing.T, s *Store, what string) {
	t.Helper()
	for name, content := range d.bytes {
		if got := heldBytes(s, d.shas[name]); got != content {
			t.Errorf("%s: %s: %d bytes held, not the %d there were", what, name, len(got), len(content))
		}
	}
}

// whole checks that every file reads back as it was written.
func (d *damage) whole(t *testing.T, s *Store, bucket, what string) {
	t.Helper()
	for name, content := range d.want {
		if got := read(t, s, alice, bucket, name); got != content {
			t.Errorf("%s: %s reads back wrong", what, name)
		}
	}
	clean(t, s, what)
}

// heldBytes is content as it is held here, not fetched.
func heldBytes(s *Store, sha string) string {
	c, err := s.openContent(sha)
	if err != nil {
		return "not held"
	}
	defer c.Close()
	var b bytes.Buffer
	b.ReadFrom(c)
	return b.String()
}

// Sound content of any size is found sound by every check, and a repair
// leaves it alone. The database gives the size of a value in its value log,
// where inline content of 1 KB and up is, only roughly: from 16 KB on it is a
// byte too long.
func TestFsckSoundContentOfEverySize(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "sizes")
	want := map[string]string{}
	for _, size := range []int{1, 100, 127, 128, 1023, 1024, 16383, 16384, 16385, 20 << 10, inlineMax, inlineMax + 1} {
		name, content := fmt.Sprint(size), randomText(size)
		want[name] = content
		put(t, s, alice, "sizes", name, content)
		// A byte is found anywhere, so only the larger ones are looked for.
		if size >= 100 {
			if got, wanted := inValueLog(t, s, content), size >= 1024 && size <= inlineMax; got != wanted {
				t.Fatalf("content of %d bytes in the value log: %v", size, got)
			}
		}
	}

	for _, opt := range []FsckOptions{{}, {Deep: true}, {Repair: true}, {Repair: true, Deep: true}} {
		if r := fsck(t, s, opt); len(r.Found) != 0 {
			t.Errorf("%+v: found %v %v", opt, r.Found, r.Issues)
		}
	}
	for name, content := range want {
		if got := heldBytes(s, contentSHA(content)); got != content {
			t.Errorf("%s bytes: no longer held, or wrong", name)
		}
	}

	// The sizes are told without reading a value, and only the right one is.
	s.db.View(func(txn *badger.Txn) error {
		for name, content := range want {
			item, err := txn.Get(shaKey('c', contentSHA(content)))
			if err != nil {
				continue // the one kept as a file
			}
			for off := int64(-2); off <= 2; off++ {
				if got := valueIsSize(item, int64(len(content))+off); got != (off == 0) {
					t.Errorf("%s bytes: taken for %d: %v", name, int64(len(content))+off, got)
				}
			}
		}
		return nil
	})
}

// A deep check and repair of a store being written to finds no fault with
// content that goes, or is replaced, while it is being read.
func TestFsckDeepWhileWriting(t *testing.T) {
	s, err := Open(Config{Dir: t.TempDir(), NodeId: "busy", NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustCreate(t, s, alice, "busy")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 1500 {
			content := randomText([]int{100, 20 << 10, inlineMax + 1}[i%3])
			key := fmt.Sprint(i % 50)
			if _, err := s.PutObject(alice, "busy", key, strings.NewReader(content), PutOptions{Size: int64(len(content))}); err != nil {
				t.Error(err)
				return
			}
			if i%5 == 0 {
				s.DeleteObject(alice, "busy", key)
			}
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		r := fsck(t, s, FsckOptions{Deep: true, Repair: true})
		if r.Found[FsckCorruptContent]+r.Found[FsckMissingContent] != 0 {
			<-done
			t.Fatalf("found %v", r.Issues)
		}
	}
	clean(t, s, "once quiet")
}

// Real damage on a server with no other to fetch from: found, kept as it is
// by a repair, and put right by the content being restored or written again.
func TestFsckSingleServerKeepsCorruptContent(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "hurt")
	d := makeDamage(t, s, "hurt", nil)
	lost := put(t, s, alice, "hurt", "lost", strings.Repeat("L", inlineMax+3))
	d.apply(t, s)
	s.blobs.remove(lost.SHA256)

	// Without reading everything, what is the wrong size is found.
	if r := fsck(t, s, FsckOptions{}); r.Found[FsckCorruptContent] != 3 || r.Found[FsckMissingContent] != 1 {
		t.Errorf("plain check: %v %v", r.Found, r.Issues)
	}
	if r := fsck(t, s, FsckOptions{Deep: true}); r.Found[FsckCorruptContent] != 5 || r.Found[FsckMissingContent] != 1 {
		t.Errorf("deep check: %v %v", r.Found, r.Issues)
	}
	for range 2 { // a second repair finds what the first did
		r := fsck(t, s, FsckOptions{Deep: true, Repair: true})
		if r.Found[FsckCorruptContent] != 5 || r.Repaired[FsckCorruptContent] != 0 || r.Repaired[FsckMissingContent] != 0 {
			t.Errorf("repair: found %v repaired %v", r.Found, r.Repaired)
		}
		if !strings.Contains(strings.Join(r.Notes, "\n"), "5 corrupt contents were kept") {
			t.Errorf("notes %v", r.Notes)
		}
		d.kept(t, s, "after a repair")
	}
	s.queueMissing(true) // what the store does every few seconds
	s.cleanup()
	d.kept(t, s, "later")
	if r := fsck(t, s, FsckOptions{}); r.Found[FsckStaleMarker]+r.Found[FsckMissingMarker] != 0 || r.Found[FsckCorruptContent] != 5 {
		t.Errorf("a plain check after the repair: %v", r.Issues)
	}

	// A restore asks what the server lacks, and sends that.
	ask := []string{lost.SHA256}
	for _, sha := range d.shas {
		ask = append(ask, sha)
	}
	if lacks := s.MissingContent(ask); len(lacks) != 6 {
		t.Errorf("a restore would send %d contents, not 6", len(lacks))
	}
	// A copy in the backup that is itself wrong replaces nothing.
	if err := s.ImportContent(strings.NewReader("junk"), d.shas["byte"]); !errors.Is(err, ErrContentMismatch) {
		t.Errorf("a wrong copy: %v", err)
	}
	if err := s.ImportContent(&brokenReader{data: d.want["file-byte"][:inlineMax+2]}, d.shas["file-byte"]); err == nil {
		t.Error("half a copy was taken")
	}
	d.kept(t, s, "after a restore that failed")
	for _, name := range []string{"byte", "file-byte", "short-one"} {
		if err := s.ImportContent(strings.NewReader(d.want[name]), d.shas[name]); err != nil {
			t.Fatal(err)
		}
	}
	// So does writing the file again.
	for _, name := range []string{"short", "file-short"} {
		put(t, s, alice, "hurt", name, d.want[name])
	}
	if err := s.ImportContent(strings.NewReader(strings.Repeat("L", inlineMax+3)), lost.SHA256); err != nil {
		t.Fatal(err)
	}
	d.whole(t, s, "hurt", "after a restore")
}

// brokenReader breaks off after its data.
type brokenReader struct{ data string }

func (b *brokenReader) Read(p []byte) (int, error) {
	if b.data == "" {
		return 0, errors.New("connection lost")
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

// failingReplicator breaks every transfer off halfway, for good.
type failingReplicator struct{ *memReplicator }

type closeReader struct{ *brokenReader }

func (closeReader) Close() error { return nil }

func (f failingReplicator) OpenContent(ctx context.Context, node, sha string, offset int64) (io.ReadCloser, error) {
	c, err := f.c.stores[node].openContent(sha)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	var b bytes.Buffer
	b.ReadFrom(c)
	if offset > 0 {
		return nil, ErrUnavailable // only the first half ever comes
	}
	return closeReader{&brokenReader{data: b.String()[:b.Len()/2]}}, nil
}

func (f failingReplicator) OpenContentBatch(context.Context, string, []string) (io.ReadCloser, error) {
	return nil, ErrUnavailable
}

// In a cluster corrupt content is replaced from another server, and is kept
// when that can't be reached, breaks off halfway or has only a corrupt copy.
func TestFsckClusterKeepsUntilReplaced(t *testing.T) {
	cl, stores := newCluster(t, 2)
	a, b := stores[0], stores[1]
	mustCreate(t, a, alice, "hurt")
	d := makeDamage(t, a, "hurt", func(sha string) {
		waitFor(t, "b has it", func() bool { return b.holds(sha) })
	})
	d.apply(t, b)
	good := b.replicator()
	repair := func(what string) {
		t.Helper()
		r := fsck(t, b, FsckOptions{Deep: true, Repair: true})
		if r.Found[FsckCorruptContent] != 5 || r.Repaired[FsckCorruptContent] != 0 {
			t.Errorf("%s: found %v repaired %v", what, r.Found, r.Repaired)
		}
		if !strings.Contains(strings.Join(r.Notes, "\n"), "5 corrupt contents were kept") {
			t.Errorf("%s: notes %v", what, r.Notes)
		}
		d.kept(t, b, what)
	}

	b.SetReplicator(failingReplicator{good.(*memReplicator)})
	repair("transfers that break off")

	cl.setDown("node0", true)
	b.SetReplicator(good)
	repair("the other unreachable")

	// Both servers corrupt, and both repaired: neither loses its copy, and
	// neither takes the other's.
	cl.setDown("node0", false)
	d.apply(t, a)
	repair("the other corrupt too")
	if r := fsck(t, a, FsckOptions{Deep: true, Repair: true}); r.Repaired[FsckCorruptContent] != 0 {
		t.Errorf("repaired from a corrupt copy: %v", r.Repaired)
	}
	d.kept(t, a, "both repaired")
	d.kept(t, b, "both repaired")

	// One is put right, and the other follows without another repair.
	for name, content := range d.want {
		if err := a.ImportContent(strings.NewReader(content), d.shas[name]); err != nil {
			t.Fatal(err)
		}
	}
	d.whole(t, a, "hurt", "restored")
	quiesce(t, b)
	d.whole(t, b, "hurt", "once the other server is whole")

	// And at once, when the other has good copies.
	d.apply(t, b)
	r := fsck(t, b, FsckOptions{Deep: true, Repair: true})
	if r.Found[FsckCorruptContent] != 5 || r.Unresolved() != 0 {
		t.Errorf("repair: found %v repaired %v", r.Found, r.Repaired)
	}
	d.whole(t, b, "hurt", "after a repair")
}

// The mark of corrupt content outlasts a restart, and goes with its files.
func TestCorruptMarkKeptAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	mustCreate(t, s, alice, "again")
	content := randomText(20 << 10)
	sha := put(t, s, alice, "again", "f", content).SHA256
	setInline(t, s, sha, wrongByte(content))
	fsck(t, s, FsckOptions{Deep: true, Repair: true})
	s.Close()

	s = openStore(t, dir, nil)
	defer s.Close()
	s.queueMissing(true)
	if heldBytes(s, sha) != wrongByte(content) || len(s.MissingContent([]string{sha})) != 1 {
		t.Error("not known to be corrupt after a restart, or not kept")
	}
	s.DeleteObject(alice, "again", "f")
	if s.holds(sha) || s.isMissing(sha) {
		t.Error("held or queued after its file went")
	}
	clean(t, s, "after the delete")
}

// Content files are removed only when the database says nothing uses them,
// not when it can't say: a check can be running as the store closes.
func TestOrphanSweepKeepsContentWhenDatabaseFails(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	mustCreate(t, s, alice, "keep")
	o := put(t, s, alice, "keep", "big", strings.Repeat("K", inlineMax+1))
	s.Close()
	if n := s.removeOrphanBlobs(); n != 0 || !s.blobs.has(o.SHA256) {
		t.Errorf("removed %d content files with the database closed", n)
	}
	s.removeUnlinked([]string{o.SHA256})
	if !s.blobs.has(o.SHA256) {
		t.Error("a file in use was removed with the database closed")
	}
}

// markBad makes content wrong by a byte and has a check mark it corrupt.
func markBad(t *testing.T, s *Store, contents ...string) {
	t.Helper()
	for _, content := range contents {
		sha := contentSHA(content)
		if len(content) <= inlineMax {
			setInline(t, s, sha, wrongByte(content))
		} else if err := os.WriteFile(s.blobs.path(sha), []byte(wrongByte(content)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fsck(t, s, FsckOptions{Deep: true, Repair: true})
	for _, content := range contents {
		if sha := contentSHA(content); s.holdsGood(sha) || heldBytes(s, sha) != wrongByte(content) {
			t.Fatal("not marked as corrupt, or not kept")
		}
	}
}

// Corrupt content held after its file went is not claimed by a file written
// back: the client is told to send it, and what it sends replaces it. A
// repair of something else meanwhile does not forget it is corrupt.
func TestReuseRefusesCorruptContent(t *testing.T) {
	withGrace(t, time.Hour)
	for _, size := range []int{20 << 10, inlineMax + 7} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			s := newStore(t)
			mustCreate(t, s, alice, "back")
			content := randomText(size)
			sha := put(t, s, alice, "back", "f", content).SHA256
			markBad(t, s, content)
			s.DeleteObject(alice, "back", "f")
			if _, err := s.ReuseObject(alice, "back", "g", sha, PutOptions{}); !errors.Is(err, ErrContentNotHeld) {
				t.Errorf("corrupt content claimed: %v", err)
			}

			// A repair that rebuilds the queue, for a count that is wrong.
			if err := s.db.Update(func(txn *badger.Txn) error { return setRef(txn, contentSHA("nobody"), 1) }); err != nil {
				t.Fatal(err)
			}
			if r := fsck(t, s, FsckOptions{Repair: true}); r.Repaired[FsckOrphanRef] != 1 || r.Found[FsckStaleMarker] != 0 {
				t.Errorf("repair: %v %v", r.Found, r.Repaired)
			}
			if _, err := s.ReuseObject(alice, "back", "g", sha, PutOptions{}); !errors.Is(err, ErrContentNotHeld) {
				t.Errorf("corrupt content claimed after a repair: %v", err)
			}

			put(t, s, alice, "back", "g", content)
			if got := read(t, s, alice, "back", "g"); got != content || !s.holdsGood(sha) || s.isMissing(sha) {
				t.Error("the content sent did not replace the corrupt copy")
			}
			// Sound again, it can be claimed.
			s.DeleteObject(alice, "back", "g")
			if _, err := s.ReuseObject(alice, "back", "h", sha, PutOptions{}); err != nil {
				t.Errorf("sound content refused: %v", err)
			}
			clean(t, s, "after writing it back")
		})
	}
}

// Content marked as corrupt between a claim's first look and its write is
// refused by the write.
func TestReuseChecksCorruptAsItWrites(t *testing.T) {
	withGrace(t, time.Hour)
	content := randomText(20 << 10)
	s, err := Open(Config{Dir: t.TempDir(), NodeId: "n", Quota: func(string) (int64, error) { return 0, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustCreate(t, s, alice, "back")
	o := put(t, s, alice, "back", "f", content)
	s.DeleteObject(alice, "back", "f")
	beforeReuse = func() {
		if err := s.queueCorrupt(o.SHA256, &fsckRef{size: o.Size}); err != nil {
			t.Error(err)
		}
	}
	defer func() { beforeReuse = nil }()
	if _, err := s.ReuseObject(alice, "back", "g", o.SHA256, PutOptions{}); !errors.Is(err, ErrContentNotHeld) {
		t.Errorf("claimed: %v", err)
	}
}

// The mark goes with the content: when the hold on it runs out, or the last
// file is deleted and nothing holds it.
func TestCorruptContentGoesWithItsHold(t *testing.T) {
	withGrace(t, time.Hour)
	s := newStore(t)
	mustCreate(t, s, alice, "exp")
	contents := []string{randomText(20 << 10), randomText(inlineMax + 7)}
	for i, content := range contents {
		put(t, s, alice, "exp", fmt.Sprint(i), content)
	}
	markBad(t, s, contents...)
	for i, content := range contents {
		s.DeleteObject(alice, "exp", fmt.Sprint(i))
		if sha := contentSHA(content); !s.holds(sha) || !s.isCorruptNow(t, sha) {
			t.Error("the content held, or its mark, went before the hold did")
		}
	}
	contentGrace = -1
	s.db.DropPrefix([]byte{'e'})
	for _, content := range contents {
		s.db.Update(func(txn *badger.Txn) error {
			return setHold(txn, bid(s, "exp"), contentSHA(content), &hold{expiry: 1, size: 1})
		})
	}
	s.expireHolds()
	for _, content := range contents {
		if sha := contentSHA(content); s.holds(sha) || s.isMissing(sha) || s.isCorruptNow(t, sha) || s.refCount(sha) != 0 {
			t.Error("the content, its mark or its count outlived the hold")
		}
	}
	clean(t, s, "after the holds ran out")
}

// isCorruptNow is whether the database marks content as corrupt.
func (s *Store) isCorruptNow(t *testing.T, sha string) (corrupt bool) {
	t.Helper()
	if err := s.db.View(func(txn *badger.Txn) (err error) { corrupt, err = corruptIn(txn, sha); return }); err != nil {
		t.Fatal(err)
	}
	return
}

// Copies, snapshots and restores share corrupt content by reference, and its
// mark with it; one good copy, written to any bucket, puts all of them right.
func TestCorruptMarkSharedByCopies(t *testing.T) {
	for _, size := range []int{20 << 10, inlineMax + 7} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			s := newStore(t)
			mustCreate(t, s, alice, "one")
			mustCreate(t, s, alice, "two")
			content := randomText(size)
			sha := put(t, s, alice, "one", "dir/f", content).SHA256
			markBad(t, s, content)

			if _, err := s.CopyObject(alice, "one", "dir/f", "two", "copy", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SnapshotFolder(alice, "one", "dir", "two", "folder"); err != nil {
				t.Fatal(err)
			}
			snap, err := s.TakeSnapshot(alice, "one", "dir")
			if err != nil {
				t.Fatal(err)
			}
			s.DeleteObject(alice, "one", "dir/f")
			if _, err := s.RestoreSnapshot(alice, "one", snap.Id); err != nil {
				t.Fatal(err)
			}
			if !s.isCorruptNow(t, sha) || !s.isMissing(sha) {
				t.Error("the mark was lost")
			}
			if r := fsck(t, s, FsckOptions{}); r.Found[FsckCorruptContent] != 1 || !strings.Contains(r.Issues[0].Detail, "used by 4 files") {
				t.Errorf("found %v", r.Issues)
			}
			for _, f := range [][2]string{{"one", "dir/f"}, {"two", "copy"}, {"two", "folder/f"}} {
				if got := read(t, s, alice, f[0], f[1]); got != wrongByte(content) {
					t.Errorf("%v does not read as the content held", f)
				}
			}

			// The same content written to a bucket of its own.
			mustCreate(t, s, bob, "three")
			put(t, s, bob, "three", "mine", content)
			for _, f := range [][2]string{{"one", "dir/f"}, {"two", "copy"}, {"two", "folder/f"}} {
				if got := read(t, s, alice, f[0], f[1]); got != content {
					t.Errorf("%v is still wrong", f)
				}
			}
			clean(t, s, "after one good copy")
		})
	}
}

// A backup reads content known to be corrupt from a server with a good copy,
// and is given the corrupt one, which it refuses, only when there is none.
func TestReadContentPrefersGoodCopy(t *testing.T) {
	cl, stores := newCluster(t, 2)
	a, b := stores[0], stores[1]
	mustCreate(t, a, alice, "bkup")
	contents := []string{randomText(20 << 10), randomText(inlineMax + 7)}
	for i, content := range contents {
		sha := put(t, a, alice, "bkup", fmt.Sprint(i), content).SHA256
		waitFor(t, "b has it", func() bool { return b.holds(sha) })
	}
	cl.setDown("node0", true)
	markBad(t, b, contents...)
	readAll := func(content string) string {
		t.Helper()
		c, err := b.ReadContent(context.Background(), contentSHA(content))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		data, _ := io.ReadAll(c)
		return string(data)
	}
	for _, content := range contents {
		if readAll(content) != wrongByte(content) {
			t.Error("not the content held")
		}
	}
	cl.setDown("node0", false)
	for _, content := range contents {
		if readAll(content) != content {
			t.Error("a corrupt copy was given with a good one to be had")
		}
	}
}

// A good content file written as the database fails is not taken for already
// held, which would drop it and forget the copy there is corrupt.
func TestInstallNeedsToKnowOfCorruption(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	mustCreate(t, s, alice, "err")
	content := randomText(inlineMax + 7)
	sha := put(t, s, alice, "err", "f", content).SHA256
	markBad(t, s, content)
	s.Close()
	if s.holdsGood(sha) {
		t.Error("taken for good when the database can't say")
	}
	if _, err := s.openGood(sha); err == nil {
		t.Error("given to another server when the database can't say")
	}
	if _, err := s.replaces(sha); err == nil {
		t.Error("the database's failure was not reported")
	}
	if data, _ := os.ReadFile(s.blobs.path(sha)); string(data) != wrongByte(content) {
		t.Error("the copy held was touched")
	}
}

// A content file whose last reference went, not removed yet, is replaced by
// the same content written again: it may have been corrupt, and its mark went
// with the reference.
func TestInstallReplacesLetGoContent(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "gone")
	content := randomText(inlineMax + 7)
	sha := contentSHA(content)
	os.MkdirAll(filepath.Dir(s.blobs.path(sha)), 0700)
	if err := os.WriteFile(s.blobs.path(sha), []byte(wrongByte(content)), 0600); err != nil {
		t.Fatal(err)
	}
	put(t, s, alice, "gone", "f", content)
	if got := read(t, s, alice, "gone", "f"); got != content {
		t.Error("the file reads as what was left on disk")
	}
}
