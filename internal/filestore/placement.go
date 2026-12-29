package filestore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"slices"
	"time"

	badger "github.com/dgraph-io/badger/v4"
)

// Every server holds the record of every file, and without a Placement the
// content of every file too. With one, a file's record can name the zone it
// belongs to: the servers of other zones then hold its content only once it was
// opened there. The server that writes a file decides, once, and its record says.
//
// So content that a record refers to is one of: held here; wanted and not held,
// when it is marked as missing and being fetched; or neither, being elsewhere on
// purpose, of which nothing is noted. Content is wanted if any record that refers
// to it wants it, and whatever is held stays until no record refers to it.

// Placement decides which servers are to hold the content of files. A server
// without one holds everything.
type Placement interface {
	// Zone returns the zone of this server.
	Zone() string
	// ZoneFor returns the zone that a file written here to b belongs to, ""
	// for all servers. others is the zone of each other file server alive.
	ZoneFor(b *Bucket, others map[string]string) string
	// Wants reports whether this server is to hold the files in b that belong
	// to zone. b is nil if its record has not arrived. What is said of a zone
	// changes only in Review.
	Wants(b *Bucket, zone string) bool
	// Load is given, before anything else, what Review saved last, if anything.
	Load(saved []byte)
	// Review is told the servers that are alive at start-up and every
	// placeTick. It returns a text that differs whenever what Wants says may,
	// and is never empty. What it has to know after a restart it saves.
	Review(others map[string]string, save func([]byte) error) string
	// Reconciled is told of every exchange of all records with another server
	// that had no failure on either side, and when it began.
	Reconciled(node string, began time.Time)
	// ReleaseBefore returns the time up to which content that lost its last file
	// may be let go. A server out of touch since could have given it another
	// file, relying on this one to hold it.
	ReleaseBefore() time.Time
}

// placeKey holds the last text from Review that the records were gone through
// for. A database without it has everything that is not held marked as missing.
var placeKey = []byte("zplace")

// placeSavedKey holds what the Placement saved.
var placeSavedKey = []byte("zplacesaved")

// placeTick is how often the Placement is asked to look at the servers again. A
// variable for tests.
var placeTick = time.Minute

// zoneError is content that could not be had from the zone that keeps it.
type zoneError struct {
	zone string
	gone bool // no server of the zone is there
}

func (e *zoneError) Error() string {
	if e.gone {
		return fmt.Sprintf("the file is kept in zone %s, which can't be reached now", e.zone)
	}
	return fmt.Sprintf("the file is kept in zone %s, and no server there could send it", e.zone)
}

func (e *zoneError) Unwrap() error { return ErrUnavailable }

// otherServers returns the zone of each other file server that is alive.
func (s *Store) otherServers() map[string]string {
	others := map[string]string{}
	if repl := s.replicator(); repl != nil {
		for _, n := range repl.FileNodes() {
			others[n] = repl.ZoneOf(n)
		}
	}
	return others
}

// zoneFor is the zone a file written here to b belongs to.
func (s *Store) zoneFor(b *Bucket) string {
	if s.place == nil {
		return ""
	}
	return s.place.ZoneFor(b, s.otherServers())
}

// wantsLocked reports whether this server is to hold the content of o. The
// caller holds s.mu.
func (s *Store) wantsLocked(o *Object) bool {
	return s.place == nil || o.Zone == "" || s.place.Wants(s.buckets[o.BucketId], o.Zone)
}

// zonesInReach returns the zones that have a file server alive, this one's
// included.
func (s *Store) zonesInReach() map[string]bool {
	zones := map[string]bool{}
	if s.place != nil {
		zones[s.place.Zone()] = true
	}
	for _, zone := range s.otherServers() {
		zones[zone] = true
	}
	return zones
}

// elsewhereLocked reports whether the content of o is not here on purpose. The
// caller holds s.mu.
func (s *Store) elsewhereLocked(o *Object) bool {
	return !s.wantsLocked(o) && !s.holds(o.SHA256)
}

// placer goes through the records whenever what this server is to hold has
// changed.
func (s *Store) placer() {
	defer s.wg.Done()
	ticker := time.NewTicker(placeTick)
	defer ticker.Stop()
	started := false
	for {
		now := ""
		if s.place != nil {
			now = s.place.Review(s.otherServers(), func(data []byte) error {
				return s.update(func(txn *badger.Txn) error { return txn.Set(placeSavedKey, data) })
			})
		}
		if now != s.placed || now == "" {
			// While it runs the only change is in which zones are too weak: what
			// is still to come from one that is back need not come. After a
			// restart it may be the setting, and is fetched to be safe.
			if err := s.markWanted(now, started); err != nil {
				s.logger.Error("file storage: looking for the content this server is to hold", "error", err)
			} else if s.place == nil && s.placed == "" {
				return // everything is marked, for good
			}
		}
		started = started || s.placed == now
		select {
		case <-s.stop:
			return
		case <-s.placeKick:
			s.placed = placeAgain
		case <-ticker.C:
		}
	}
}

var errStopping = errors.New("the store is closing")

// markWanted marks as missing the content this server is to hold and doesn't,
// so that it is fetched, and notes that this was done for state. With drop,
// marks of content that is not wanted any more go.
func (s *Store) markWanted(state string, drop bool) error {
	// Changes under way were made by what Wants said before: with the lock they
	// are in the database, where the scan finds them.
	s.mu.Lock()
	gen := s.placeGen
	buckets := maps.Clone(s.buckets)
	s.mu.Unlock()

	marked := map[string]uint64{} // the versions of marks no record is found to want
	var todo []*Object
	err := s.db.View(func(txn *badger.Txn) error {
		if drop {
			it := txn.NewIterator(badger.IteratorOptions{Prefix: []byte{'m'}})
			for it.Rewind(); it.Valid(); it.Next() {
				if it.Item().UserMeta() != markCorrupt {
					marked[string(it.Item().Key()[1:])] = it.Item().Version()
				}
			}
			it.Close()
		}
		it := txn.NewIterator(badger.IteratorOptions{PrefetchValues: true, PrefetchSize: 1000, Prefix: []byte{'o'}})
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			select {
			case <-s.stop:
				return errStopping
			default:
			}
			var o *Object
			if err := it.Item().Value(func(v []byte) (err error) { o, err = decodeObject(v); return }); err != nil {
				return err
			}
			if o.IsDeleted || (s.place != nil && o.Zone != "" && !s.place.Wants(buckets[o.BucketId], o.Zone)) {
				continue
			}
			if drop {
				delete(marked, string(rawSha(o.SHA256)))
			}
			// Content for all servers was marked when its record came.
			if o.Zone == "" || s.holds(o.SHA256) {
				continue
			}
			if todo = append(todo, o); len(todo) == writeChunk {
				if err := s.markMissing(todo); err != nil {
					return err
				}
				todo = todo[:0]
			}
		}
		return nil
	})
	if err == nil {
		err = s.markMissing(todo)
	}
	if err == nil {
		err = s.dropMarks(marked)
	}
	if errors.Is(err, errStopping) {
		return nil // done at the next start
	}
	if err != nil {
		return err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.placeGen != gen {
		s.kickPlacer() // a bucket changed meanwhile
		s.placed = placeAgain
		return nil
	}
	err = s.update(func(txn *badger.Txn) error {
		if state == "" {
			if err := txn.Delete(placeSavedKey); err != nil {
				return err
			}
			return txn.Delete(placeKey)
		}
		return txn.Set(placeKey, []byte(state))
	})
	if err == nil {
		s.placed = state
		s.sparse.Store(state != "")
	}
	return err
}

// placeAgain is a state that no Review returns: the records are to be gone
// through whatever it says.
const placeAgain = "again"

// markMissing marks the content of recs as missing where the record is still
// there and the content still isn't.
func (s *Store) markMissing(recs []*Object) error {
	if len(recs) == 0 {
		return nil
	}
	shas := make([]string, len(recs))
	err := s.update(func(txn *badger.Txn) error {
		for i, o := range recs {
			shas[i] = o.SHA256
			cur, err := getObject(txn, o.BucketId, o.Key)
			if err != nil {
				return err
			}
			if cur == nil || cur.IsDeleted || cur.SHA256 != o.SHA256 {
				continue // what replaced it was marked if need be when it came
			}
			if _, err := s.markIfMissing(txn, cur); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.syncMissing(shas...)
	return nil
}

// markIfMissing marks the content of o, which is wanted, if it is not held.
func (s *Store) markIfMissing(txn *badger.Txn, o *Object) (marked bool, err error) {
	// Content that arrives meanwhile writes its count or itself: having read
	// both, this runs again.
	if _, err := getRef(txn, o.SHA256); err != nil {
		return false, err
	}
	held, err := hasKey(txn, shaKey('c', o.SHA256))
	if err != nil || held || s.blobs.has(o.SHA256) {
		return false, err
	}
	return true, txn.Set(shaKey('m', o.SHA256), encodeRecord(o))
}

// dropMarks removes the marks given, by checksum, that are still of that
// version: one a new record wants the content of was written again.
func (s *Store) dropMarks(marked map[string]uint64) error {
	raws := slices.Collect(maps.Keys(marked))
	for chunk := range slices.Chunk(raws, writeChunk) {
		var shas []string
		err := s.update(func(txn *badger.Txn) error {
			shas = shas[:0]
			for _, raw := range chunk {
				key := append([]byte{'m'}, raw...)
				item, err := txn.Get(key)
				if errors.Is(err, badger.ErrKeyNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if item.Version() != marked[raw] {
					continue
				}
				if err := txn.Delete(key); err != nil {
					return err
				}
				shas = append(shas, fmt.Sprintf("%x", raw))
			}
			return nil
		})
		if err != nil {
			return err
		}
		s.syncMissing(shas...)
	}
	return nil
}

func (s *Store) kickPlacer() {
	select {
	case s.placeKick <- struct{}{}:
	default:
	}
}

// passThrough opens content for a backup that this server is not to hold, from
// one that does, without keeping it.
func (s *Store) passThrough(ctx context.Context, sha string) (Content, error) {
	repl := s.replicator()
	if repl == nil {
		return nil, ErrUnavailable
	}
	v := s.fetcher.view(repl)
	for _, nodes := range [][]string{v.zone, v.away} {
		rand.Shuffle(len(nodes), func(a, b int) { nodes[a], nodes[b] = nodes[b], nodes[a] })
	}
	nodes := slices.Concat(v.zone, v.away)
	// Those that lately left this server waiting come last.
	slices.SortStableFunc(nodes, func(a, b string) int {
		sa, sb := s.fetcher.isSilent(a), s.fetcher.isSilent(b)
		if sa == sb {
			return 0
		} else if sa {
			return 1
		}
		return -1
	})
	for _, node := range nodes {
		c, err := s.passFrom(ctx, repl, node, sha)
		if c != nil {
			return c, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			s.logger.Debug("reading content for a backup from another server failed", "node", node, "error", err)
		}
	}
	return nil, ErrUnavailable
}

// passFrom is passThrough from one server, nil if it doesn't hold the content.
func (s *Store) passFrom(ctx context.Context, repl Replicator, node, sha string) (Content, error) {
	data, reply, err := func() ([]byte, int64, error) {
		ctx, cancel := context.WithTimeout(ctx, zoneDueWait)
		defer cancel()
		since := time.Now()
		r, err := repl.OpenContentBatch(ctx, node, []string{sha})
		if err == nil {
			defer r.Close()
			var data []byte
			var reply int64
			if data, reply, err = readBatchFrame(r, sha); err == nil {
				return data, reply, nil
			}
		}
		if time.Since(since) >= zoneQuiet {
			s.fetcher.setSilent(node, true)
		}
		return nil, 0, err
	}()
	if err != nil {
		return nil, err
	}
	if data != nil {
		return &memContent{Reader: bytes.NewReader(data)}, nil
	}
	if reply != replyLarge {
		return nil, nil
	}

	tw, err := s.blobs.newTemp()
	if err != nil {
		return nil, err
	}
	tw.noSync = true
	if err := s.fetcher.fetchFrom(ctx, repl, node, &fetchJob{sha: sha}, tw, false); err != nil {
		tw.discard()
		return nil, err
	}
	if tw.SHA256() != sha {
		tw.discard()
		return nil, ErrContentMismatch
	}
	if err := tw.finish(); err != nil {
		tw.discard()
		return nil, err
	}
	f, err := os.Open(tw.Path())
	if err != nil {
		tw.discard()
		return nil, err
	}
	return passedFile{f}, nil
}

// passedFile is content passed through, whose file goes when it is closed.
type passedFile struct{ *os.File }

func (f passedFile) Close() error {
	err := f.File.Close()
	os.Remove(f.Name())
	return err
}
