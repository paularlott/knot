package nfs

import (
	"context"
	"io/fs"
	"net"
	"os"
	"time"

	billy "github.com/go-git/go-billy/v5"
)

// Handler represents the interface of the file system / vfs being exposed over NFS
type Handler interface {
	// Required methods

	Mount(context.Context, net.Conn, MountRequest) (MountStatus, billy.Filesystem, []AuthFlavor)

	// Change can return 'nil' if filesystem is read-only
	// Implement Linker to enable LINK, or UnixChange for MKNOD as well.
	Change(billy.Filesystem) billy.Change

	// Optional methods - generic helpers or trivial implementations can be sufficient depending on use case.

	// Fill in information about a file system's free space.
	FSStat(context.Context, billy.Filesystem, *FSStat) error

	// represent file objects as opaque references
	// Can be safely implemented via helpers/cachinghandler.
	ToHandle(fs billy.Filesystem, path []string) []byte
	FromHandle(fh []byte) (billy.Filesystem, []string, error)
	InvalidateHandle(billy.Filesystem, []byte) error

	// How many handles can be safely maintained by the handler.
	HandleLimit() int
}

// Linker is the optional hard link operation on the value returned by Change.
// Both names are in the exported filesystem. Link must not follow the last
// component of oldname or replace an existing newname.
type Linker interface {
	Link(oldname, newname string) error
}

// Committer is implemented by a filesystem that holds written data before
// making it stable. Writes the client sends UNSTABLE are then answered
// UNSTABLE, and Commit is called on COMMIT, or before answering a write sent
// FILE_SYNC or DATA_SYNC. Without it, every write is answered as stable.
//
// knot: added; upstream answers every write FILE_SYNC and COMMIT does nothing.
type Committer interface {
	Commit(path string) error
}

// ChangeInfo is implemented by an os.FileInfo whose file can change without
// its size or modification time changing (its content replaced by another
// with both the same). ChangeTime is reported as the file's ctime, and
// ChangeID as NFSv4's change attribute, so a client that holds the file
// cached sees that it changed.
//
// knot: added; upstream reports the modification time as ctime, and derives
// the change attribute from the size and modification time.
type ChangeInfo interface {
	ChangeTime() time.Time
	ChangeID() uint64
}

// VersionedReader is implemented by an open file whose content can be
// replaced between looking at it and reading it. ReadAtInfo reads as ReadAt
// does and returns the attributes of the version it read, nil when they are
// not known, so a READ answers with the size, end of file and attributes of
// the bytes it sends, not those of another version.
//
// knot: added; upstream takes the attributes before reading.
type VersionedReader interface {
	ReadAtInfo(p []byte, off int64) (int, os.FileInfo, error)
}

// UnixChange extends the billy `Change` interface with support for special files.
type UnixChange interface {
	billy.Change
	Mknod(path string, mode uint32, major uint32, minor uint32) error
	Mkfifo(path string, mode uint32) error
	Socket(path string) error
	Linker
}

// CachingHandler represents the optional caching work that a user may wish to over-ride with
// their own implementations, but which can be otherwise provided through defaults.
type CachingHandler interface {
	VerifierFor(path string, contents []fs.FileInfo) uint64

	// fs.FileInfo needs to be sorted by Name(), nil in case of a cache-miss
	DataForVerifier(path string, verifier uint64) []fs.FileInfo
}
