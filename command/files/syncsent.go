package command_files

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/knot/internal/util/rest"
)

// A change sent to the bucket may be made there and its answer lost: the
// server is killed, the connection drops, a proxy gives up, or the sync itself
// is killed. The bucket then holds a version the state knows nothing of, and
// if the file has changed again here it would look changed on both sides.
//
// So, two ways, each change is noted before it is sent, and until it is known
// what became of it. A version found in the bucket that is one of those noted
// is this sync's own, and becomes what both sides last agreed on, as it would
// have had the answer come: from there on the file is planned as any other.
//
// Only a version with the name, the content, the modification time and the
// mode sent is taken for it, so the same content saved by someone else is
// not. A note is dropped once both sides agree on a look at the bucket made
// after the change was sent, as anything found later may be someone putting
// that version back; one put back before that look, its time and mode kept, is
// taken for the one sent. In doubt a version is someone else's, which costs a
// copy.
//
// The notes are kept beside the state, in a file of their own, so an earlier
// knot reads the state as ever. Each says what the state held as the change
// was sent, and is ignored when that is no longer so. The name is that of a
// temporary file of the state's, which every knot leaves out of a sync and
// removes from the sync folder in time.

const (
	sentMagic   = "KNSU"
	sentVersion = 1
	sentSuffix  = ".tmp-sent"
	// sentMax is how many versions of a file are noted. Of more, as when the
	// server is down for long, the first and the last are kept: only one of
	// those sent over the same version is stored, most likely the first to
	// reach the server, before it went or once it is back. One stored from the
	// middle can have been dropped: it is then taken for someone else's, which
	// costs a copy.
	sentMax = 16
)

// sentChange is a file as it is in the bucket once a change sent is made.
type sentChange struct {
	key     string
	sha     string // "" for a deletion
	mtime   int64  // unix nanoseconds
	mode    uint32 // permission bits, 0 when none were sent
	deleted bool
	from    string // the key it was sent as a copy of in the bucket, "" for none
}

// isSent reports whether the bucket's file, nil when there is none, is as the
// change left it.
func (s *syncer) isSent(c sentChange, r *remoteFile) bool {
	if c.deleted || r == nil {
		return c.deleted && r == nil
	}
	if r.key != c.key || !sameTime(c.mtime, r) || c.mode != 0 && uint32(r.mode) != c.mode {
		return false
	}
	if r.sha == c.sha {
		return true
	}
	// A copy takes what its source holds as it is made, which may be newer
	// than what was meant. It is known by the source holding it still, so
	// nothing is lost by sending the file's own content over it.
	src := s.remote[s.identity(strings.TrimPrefix(c.from, s.opt.prefix))]
	return c.from != "" && src != nil && src.key == c.from && src.sha == r.sha
}

// sameTime reports whether the bucket's file has the modification time given,
// in unix nanoseconds. The server keeps it as a decimal fraction of a second
// worked out in floating point, so it comes back some hundreds of them off.
func sameTime(mtime int64, r *remoteFile) bool {
	return time.Unix(0, mtime).Sub(r.modified).Abs() < time.Microsecond
}

// sentChanges are the changes to a file sent and not known to be made, oldest
// first. One noted is never changed but for look: another takes its place.
type sentChanges struct {
	on      string // the content both sides last held as they were sent, "" for none
	changes []sentChange
	look    int // syncer.looks when the last was sent
}

var sentCodec = recordCodec[*sentChanges]{
	put: func(b []byte, _ string, e *sentChanges) []byte {
		str := func(s string) {
			b = binary.AppendUvarint(b, uint64(len(s)))
			b = append(b, s...)
		}
		str(e.on)
		b = binary.AppendUvarint(b, uint64(len(e.changes)))
		for _, c := range e.changes {
			str(c.key)
			str(c.sha)
			b = binary.AppendVarint(b, c.mtime)
			b = binary.AppendUvarint(b, uint64(c.mode))
			str(c.from)
		}
		return b
	},
	get: func(r *recReader, _ string) *sentChanges {
		e := &sentChanges{on: r.str()}
		n := r.uvarint()
		if n > sentMax {
			r.bad = true
		}
		for ; n > 0 && !r.bad; n-- {
			c := sentChange{key: r.str(), sha: r.str(), mtime: r.varint(), mode: uint32(r.uvarint()), from: r.str()}
			c.deleted = c.sha == ""
			e.changes = append(e.changes, c)
		}
		return e
	},
}

// loadSent reads the notes an earlier run left, after the state. Without them
// a change it sent is taken for someone else's, so nothing here is an error.
func (s *syncer) loadSent(bucketName string) {
	f := newRecordFile(s.opt.statePath+sentSuffix, sentMagic, sentVersion, stateIdentity(bucketName, s.opt.prefix, s.opt.dir), sentCodec)
	held, err := f.load()
	if err != nil {
		s.log.WithError(err).Debug("cannot read what an earlier sync was sending")
		return
	}
	s.sentFile = f
	for id, e := range held {
		if len(e.changes) > 0 && s.identity(strings.TrimPrefix(e.changes[0].key, s.opt.prefix)) == id && s.baseSHA(id) == e.on {
			s.sent[id] = e
		}
	}
}

// baseSHA is the content the state has for a file, "" when it has none.
func (s *syncer) baseSHA(id string) string {
	if b := s.base[id]; b != nil {
		return b.SHA
	}
	return ""
}

// sending notes a change about to be sent, on disk too.
func (s *syncer) sending(id string, c sentChange) {
	if s.opt.mode != modeTwoWay || s.opt.dryRun {
		return
	}
	s.mu.Lock()
	e := &sentChanges{on: s.baseSHA(id), look: s.looks}
	if have := s.sent[id]; have != nil {
		if slices.Contains(have.changes, c) {
			have.look = s.looks
			s.mu.Unlock()
			return
		}
		e.changes = slices.Clone(have.changes)
		if len(e.changes) == sentMax {
			e.changes = slices.Delete(e.changes, sentMax/2, sentMax/2+1)
		}
	}
	e.changes = append(e.changes, c)
	s.sent[id] = e
	s.mu.Unlock()
	if s.sentFile != nil {
		s.sentFile.set(id, e)
		s.sentSaved(s.sentFile.save())
	}
}

// seenSince reports whether the bucket was looked at after the changes noted
// for a file were sent, true when there are none.
func (s *syncer) seenSince(id string) bool {
	e := s.sent[id]
	return e == nil || s.looks > e.look
}

// settleSent finds, of the files a pass looks at, those the bucket holds as
// this sync sent them, and makes that what both sides last agreed on.
func (s *syncer) settleSent(ids []string) {
	// What a directory that starts empty or in the place of another lacks may
	// not have been deleted, nor what is missing while files are held back:
	// nothing in the bucket is then taken for this sync's own, now or later.
	if len(s.holding)+len(s.there.holding) > 0 || !s.begun && (len(s.local) == 0 || s.opt.replaced) {
		clear(s.sent)
	}
	if len(s.sent) == 0 {
		return
	}
	for _, id := range ids {
		e, r := s.sent[id], s.remote[id]
		if e == nil {
			continue
		}
		i := slices.IndexFunc(e.changes, func(c sentChange) bool { return s.isSent(c, r) })
		if i < 0 {
			continue
		}
		s.log.Debug("in the bucket as this sync sent it, though no answer came", "file", strings.TrimPrefix(e.changes[i].key, s.opt.prefix))
		delete(s.sent, id)
		s.baseDirt = true
		if r == nil {
			delete(s.base, id)
			continue
		}
		nb := &baseEntry{}
		if b := s.base[id]; b != nil {
			*nb = *b
		}
		// The local file as it was sent is not known to be as it is now: it
		// is compared by content.
		nb.Key, nb.SHA, nb.Version, nb.Mode = r.key, r.sha, r.version, e.changes[i].mode
		nb.LocalSize, nb.LocalMtime, nb.LocalIno, nb.LocalCtime = -1, 0, 0, 0
		s.base[id] = nb
	}
}

// saveSent drops the notes no longer needed from disk. It follows the state's
// being written: before, a sync killed in between would know neither.
func (s *syncer) saveSent() {
	if s.sentFile == nil {
		return
	}
	s.mu.Lock()
	changed := s.sentFile.update(func(yield func(string, *sentChanges) bool) {
		for id, e := range s.sent {
			if !yield(id, e) {
				return
			}
		}
	}, func(id string) (*sentChanges, bool) {
		e, ok := s.sent[id]
		return e, ok
	})
	s.mu.Unlock()
	if changed {
		s.sentSaved(s.sentFile.save())
	}
}

// sentSaved reports notes that could not be written. The sync goes on: they
// matter only if it is killed.
func (s *syncer) sentSaved(err error) {
	if err != nil {
		s.log.WithError(err).Debug("cannot note what is being sent")
	}
}

// unanswered reports whether a request that failed may have been carried out
// all the same: no answer came, or one from a server or proxy in trouble.
func unanswered(err error) bool {
	status := rest.StatusOf(err)
	return status == 0 || status >= 500
}

// sentSum takes the checksum of content as it is sent: the first size bytes
// read, as a file that has grown is sent only so far. The request can go on
// reading for a moment after it has failed.
type sentSum struct {
	mu   sync.Mutex
	h    hash.Hash
	left int64
}

func (c *sentSum) reader(r io.Reader, size int64) io.Reader {
	c.h, c.left = sha256.New(), size
	return io.TeeReader(r, c)
}

func (c *sentSum) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := min(int64(len(p)), c.left)
	c.left -= n
	c.h.Write(p[:n])
	return len(p), nil
}

// all returns the checksum of what was sent, "" when that was not all of it.
func (c *sentSum) all() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.h == nil || c.left > 0 {
		return ""
	}
	return hex.EncodeToString(c.h.Sum(nil))
}

// sentMode is the mode a local file is sent with, as a sentChange has it.
func sentMode(mode os.FileMode) uint32 { return uint32(mode.Perm()) }
