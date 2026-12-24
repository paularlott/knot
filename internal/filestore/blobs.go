package filestore

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Content is an open object's content, a file or held in memory.
type Content interface {
	io.ReadSeekCloser
}

// memContent is content read from the database.
type memContent struct{ *bytes.Reader }

func (memContent) Close() error { return nil }

// blobStore keeps content too large to store in the database addressed by
// sha256 under dir/ab/cd/<sha>.
type blobStore struct {
	dir    string
	tmpDir string
	noSync bool // do not fsync uploaded content, see Config.NoSync

	// dirs keeps installs, which make a fan-out folder and rename into it,
	// apart from the sweep removing empty ones: on macOS a mkdir or rename
	// into a folder being removed fails with EINVAL, not ENOENT, so it
	// can't simply be retried. Installs share it; the sweep holds it alone.
	dirs sync.RWMutex
}

func newBlobStore(dir, tmpDir string, noSync bool) (*blobStore, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &blobStore{dir: dir, tmpDir: tmpDir, noSync: noSync}, nil
}

// ValidSHA reports whether sha is a content checksum: 64 lowercase hex digits.
func ValidSHA(sha string) bool { return validSHA(sha) }

// shaPattern is checked with a regexp rather than a byte loop so static
// analysis sees blob paths built from a sha as sanitized.
var shaPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validSHA(sha string) bool { return shaPattern.MatchString(sha) }

func (bs *blobStore) path(sha string) string {
	return filepath.Join(bs.dir, sha[0:2], sha[2:4], sha)
}

func (bs *blobStore) has(sha string) bool {
	if !validSHA(sha) {
		return false
	}
	_, err := os.Stat(bs.path(sha))
	return err == nil
}

func (bs *blobStore) open(sha string) (*os.File, error) {
	if !validSHA(sha) {
		return nil, os.ErrNotExist
	}
	return os.Open(bs.path(sha))
}

func (bs *blobStore) remove(sha string) {
	if validSHA(sha) {
		os.Remove(bs.path(sha))
	}
}

// install moves a fully written temporary file into place as sha. A file
// already there is kept, unless replace is set (see Store.replaces).
func (bs *blobStore) install(tmpPath, sha string, replace bool) error {
	dst := bs.path(sha)
	if _, err := os.Stat(dst); err == nil && !replace {
		// Identical content is already stored.
		os.Remove(tmpPath)
		return nil
	}
	bs.dirs.RLock()
	defer bs.dirs.RUnlock()
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}

func (bs *blobStore) walk(fn func(sha string)) {
	filepath.WalkDir(bs.dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && validSHA(d.Name()) {
			fn(d.Name())
		}
		return nil
	})
}

// removeEmptyDirs removes the fan-out directories left empty by deletes.
func (bs *blobStore) removeEmptyDirs() {
	top, err := os.ReadDir(bs.dir)
	if err != nil {
		return
	}
	for _, t := range top {
		if t.IsDir() {
			bs.removeEmptyUnder(filepath.Join(bs.dir, t.Name()))
		}
	}
}

// removeEmptyUnder removes the top-level fan-out folder first, and the
// folders in it, that are empty. It holds installs off one top-level
// folder at a time, so a long sweep holds them up only briefly.
func (bs *blobStore) removeEmptyUnder(first string) {
	bs.dirs.Lock()
	defer bs.dirs.Unlock()
	subs, _ := os.ReadDir(first)
	for _, sd := range subs {
		if sd.IsDir() {
			// Remove fails harmlessly when the directory isn't empty.
			os.Remove(filepath.Join(first, sd.Name()))
		}
	}
	os.Remove(first)
}

// tempWriter streams content into a temporary file while hashing it.
type tempWriter struct {
	f      *os.File
	sha    hash.Hash
	md5    hash.Hash
	size   int64
	closed bool
	noSync bool
}

func (bs *blobStore) newTemp() (*tempWriter, error) {
	f, err := os.CreateTemp(bs.tmpDir, "upload-*")
	if err != nil {
		return nil, err
	}
	return &tempWriter{f: f, sha: sha256.New(), md5: md5.New(), noSync: bs.noSync}, nil
}

func (t *tempWriter) Write(p []byte) (int, error) {
	n, err := t.f.Write(p)
	t.sha.Write(p[:n])
	t.md5.Write(p[:n])
	t.size += int64(n)
	return n, err
}

// ReadFrom copies r into the file, returning the bytes copied.
func (t *tempWriter) ReadFrom(r io.Reader) (int64, error) {
	buf := make([]byte, 256*1024)
	return io.CopyBuffer(struct{ io.Writer }{t}, r, buf)
}

func (t *tempWriter) SHA256() string { return hex.EncodeToString(t.sha.Sum(nil)) }
func (t *tempWriter) MD5() []byte    { return t.md5.Sum(nil) }
func (t *tempWriter) Path() string   { return t.f.Name() }
func (t *tempWriter) Size() int64    { return t.size }

// finish flushes and closes the file, leaving it in place.
func (t *tempWriter) finish() error {
	if t.closed {
		return nil
	}
	t.closed = true
	if t.noSync {
		return t.f.Close()
	}
	if err := t.f.Sync(); err != nil {
		t.f.Close()
		return err
	}
	return t.f.Close()
}

// writeTemp streams r into a finished temporary file, checking its size
// (when size >= 0) and any expected checksums. With max >= 0 a body larger
// than max is refused as soon as it passes it, so an upload of unknown size
// cannot fill the disk beyond the owner's quota. The caller installs or
// discards the file.
func (bs *blobStore) writeTemp(r io.Reader, size, max int64, sha string, md5sum []byte) (*tempWriter, error) {
	tw, err := bs.newTemp()
	if err != nil {
		return nil, err
	}
	if max >= 0 {
		r = io.LimitReader(r, max+1)
	}
	if _, err := tw.ReadFrom(r); err != nil {
		tw.discard()
		return nil, err
	}
	if max >= 0 && tw.size > max {
		tw.discard()
		return nil, ErrQuotaExceeded
	}
	if size >= 0 && size != tw.size {
		tw.discard()
		return nil, io.ErrUnexpectedEOF
	}
	if (sha != "" && !strings.EqualFold(sha, tw.SHA256())) || (len(md5sum) > 0 && !bytes.Equal(md5sum, tw.MD5())) {
		tw.discard()
		return nil, ErrContentMismatch
	}
	if err := tw.finish(); err != nil {
		tw.discard()
		return nil, err
	}
	return tw, nil
}

// discard closes and removes the file.
func (t *tempWriter) discard() {
	if !t.closed {
		t.closed = true
		t.f.Close()
	}
	os.Remove(t.f.Name())
}

// staged is content written by a client, held in memory when it is small
// enough to store in the database, else in a temporary file.
type staged struct {
	data []byte
	tw   *tempWriter
	size int64
	sha  string
	md5  []byte
}

func (st *staged) inline() bool { return st.tw == nil }

// discard releases the staged content.
func (st *staged) discard() {
	if st.tw != nil {
		st.tw.discard()
	}
}

// stage reads r like writeTemp, but keeps content of at most inlineMax bytes
// in memory, saving a file that is written, synced and removed again.
func (bs *blobStore) stage(r io.Reader, size, max int64, sha string, md5sum []byte) (*staged, error) {
	buf, err := io.ReadAll(io.LimitReader(r, inlineMax+1))
	if err != nil {
		return nil, err
	}
	if len(buf) > inlineMax {
		tw, err := bs.writeTemp(io.MultiReader(bytes.NewReader(buf), r), size, max, sha, md5sum)
		if err != nil {
			return nil, err
		}
		return &staged{tw: tw, size: tw.size, sha: tw.SHA256(), md5: tw.MD5()}, nil
	}

	if max >= 0 && int64(len(buf)) > max {
		return nil, ErrQuotaExceeded
	}
	if size >= 0 && size != int64(len(buf)) {
		return nil, io.ErrUnexpectedEOF
	}
	sum := sha256.Sum256(buf)
	mdsum := md5.Sum(buf)
	hexSum := hex.EncodeToString(sum[:])
	if (sha != "" && !strings.EqualFold(sha, hexSum)) || (len(md5sum) > 0 && !bytes.Equal(md5sum, mdsum[:])) {
		return nil, ErrContentMismatch
	}
	return &staged{data: buf, size: int64(len(buf)), sha: hexSum, md5: mdsum[:]}, nil
}

// stagedFile wraps a finished temporary file as staged content.
func stagedFile(tw *tempWriter) *staged {
	return &staged{tw: tw, size: tw.size, sha: tw.SHA256(), md5: tw.MD5()}
}

// bytes returns the content of a small staged file, removing the file.
func (st *staged) bytes() ([]byte, error) {
	if st.tw == nil {
		return st.data, nil
	}
	data, err := os.ReadFile(st.tw.Path())
	st.tw.discard()
	st.tw = nil
	return data, err
}
