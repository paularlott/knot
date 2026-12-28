// Package nfsserver serves knot's file storage over NFSv4.0 and NFSv3, so buckets can be
// mounted by the operating system (the macOS Finder or mount_nfs) and by
// Docker and Podman as volumes with the local driver's nfs type, without
// FUSE. It is a client of a knot server's files API, acting as the user whose
// token it is given, so any number can run against one knot server.
//
// NFS itself carries no authentication, so the server only accepts
// connections from the addresses it is told to trust: loopback by default.
// Config.OnlyOwner also has it serve only the user whose files they show as,
// which takes the client's word for who that is (see owner.go).
package nfsserver

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	billy "github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/helper/chroot"
	"github.com/paularlott/knot/internal/log"
	nfs "github.com/willscott/go-nfs"
)

type Config struct {
	Listen      string        // address to listen on, e.g. 127.0.0.1:2049
	Allow       []string      // client addresses or CIDRs allowed to connect; loopback when empty
	FlushDelay  time.Duration // save a written file once writes stop for this long
	MaxDirtyAge time.Duration // and at the latest this long after it changed
	// StagingDir is where written files wait to be saved. What a server
	// killed or crashed left there is taken back and saved when one
	// starts again with it (see staging.recover). When empty: the cache's,
	// with a cache, else a temporary folder, removed at Close, and writes
	// not yet saved when the server dies are lost.
	StagingDir string
	Uid, Gid   uint32 // owner of files with none stored

	// ForceUid and ForceGid make Uid and Gid the owner of every file,
	// whatever owner is stored, so files look the mounting user's own
	// (a container's root, say). An owner set is still stored.
	ForceUid, ForceGid bool

	// OnlyOwner serves only requests made as Uid or root. All they ask for
	// is allowed, whatever a file's owner and mode.
	OnlyOwner bool
	// LowPortsOnly has OnlyOwner also refuse connections from port 1024 and
	// up, which on Linux any user can make: one not from the system's own
	// NFS client can claim any user id. Nothing without OnlyOwner.
	LowPortsOnly bool

	// CacheDir keeps files read and written on local disk, up to CacheSize
	// bytes, so they need not be fetched again; none when empty.
	CacheDir  string
	CacheSize int64

	// Writer is the name this server's backend gives the changes it makes
	// (apiclient.ApiClient.SetWriter), so it can pass over its own.
	Writer string
}

type Server struct {
	fs       *storeFS
	listener net.Listener
	nfs      *nfs.Server
	staging  *staging
	ownDir   string
	lock     *os.File // held on the staging folder while serving
	done     chan struct{}
}

// Start serves file storage from backend over NFS until Close.
func Start(backend Backend, cfg Config) (*Server, error) {
	allow, err := parseAllow(cfg.Allow)
	if err != nil {
		return nil, err
	}
	if cfg.FlushDelay <= 0 {
		cfg.FlushDelay = 2 * time.Second
	}
	if cfg.MaxDirtyAge <= 0 {
		cfg.MaxDirtyAge = 30 * time.Second
	}

	srv := &Server{done: make(chan struct{})}
	var cache *diskCache
	if cfg.CacheDir != "" {
		if cfg.CacheSize <= 0 {
			cfg.CacheSize = 1 << 30
		}
		if cache, err = openDiskCache(cfg.CacheDir, cfg.CacheSize); err != nil {
			return nil, fmt.Errorf("nfs cache: %w", err)
		}
		// Staged files go beside the cache, which takes them once saved.
		if cfg.StagingDir == "" {
			cfg.StagingDir = cache.stagingDir()
		}
	}
	dir := cfg.StagingDir
	if dir == "" {
		if dir, err = os.MkdirTemp("", "knot-nfs-"); err != nil {
			return nil, err
		}
		srv.ownDir = dir
	} else if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}

	fsys := newStoreFS(backend)
	fsys.uid, fsys.gid = cfg.Uid, cfg.Gid
	fsys.forceUid, fsys.forceGid = cfg.ForceUid, cfg.ForceGid
	fsys.cache = cache
	fsys.writer = cfg.Writer
	srv.fs = fsys
	fsys.staging = newStaging(fsys, dir, cfg.FlushDelay, cfg.MaxDirtyAge)
	srv.staging = fsys.staging
	if srv.ownDir == "" {
		if srv.lock, err = lockStaging(dir); err != nil {
			return nil, err
		}
		fsys.staging.durable = true
		fsys.staging.recover()
	}

	l, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		srv.cleanup()
		return nil, err
	}
	srv.listener = &allowListener{Listener: l, allow: allow, lowPortsOnly: cfg.OnlyOwner && cfg.LowPortsOnly}

	h := newHandler(fsys)
	srv.nfs = &nfs.Server{
		Handler: h,
		// Clients read ahead and write behind with many requests at once
		// on one connection; each is a round trip to the knot server, so
		// they are handled together.
		ConcurrentHandlers: 32,
		// NFSv3 and NFSv4.0, on the one port: macOS prefers NFSv4.
		EnabledNFSVersions: []uint32{3, 4},
	}
	if cfg.OnlyOwner {
		srv.nfs.Authorize = onlyOwner(cfg.Uid)
		h.flavor = nfs.AuthFlavorUnix
	}
	go func() {
		defer close(srv.done)
		err := srv.nfs.Serve(srv.listener)
		if err != nil && !errors.Is(err, nfs.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.WithGroup("nfs").Error("nfs server stopped", "error", err)
		}
	}()
	return srv, nil
}

// Live says whether the knot server is telling of file changes through
// Changed; while it is, what is known of files is kept for longer.
func (s *Server) Live(live bool) { s.fs.Live(live) }

// Changed tells of changes to the buckets with these ids, made through this
// server or anywhere else, naming the files where it can; no buckets means
// any bucket.
func (s *Server) Changed(bucketIds []string, files []FileChanged) { s.fs.Changed(bucketIds, files) }

// Addr is the address the server listens on.
func (s *Server) Addr() net.Addr { return s.listener.Addr() }

// shutdownWait bounds how long Close waits for the requests being handled
// to be answered, and then for their handlers to return.
const shutdownWait = 15 * time.Second

// Close stops accepting connections and requests, answers those already
// being handled, closes the connections and then saves every file still
// being written. Clients send again what was not answered, to the server
// that replaces this one.
func (s *Server) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()
	err := s.nfs.Shutdown(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		log.WithGroup("nfs").Warn("requests still being handled at shutdown were cut off")
		err = nil
	}
	select {
	case <-s.done:
	case <-time.After(shutdownWait):
		log.WithGroup("nfs").Warn("requests still being handled at shutdown; saving without them")
	}
	s.staging.close()
	s.cleanup()
	return err
}

func (s *Server) cleanup() {
	if s.ownDir != "" {
		os.RemoveAll(s.ownDir)
	}
	if s.lock != nil {
		s.lock.Close()
	}
}

// ---------------------------------------------------------------------------
// Connection filter
// ---------------------------------------------------------------------------

func parseAllow(list []string) ([]netip.Prefix, error) {
	if len(list) == 0 {
		list = []string{"127.0.0.0/8", "::1/128"}
	}
	// A command-line value isn't split on commas as the env var is, so
	// "--nfs-allow 10.0.0.0/8,192.168.1.0/24" arrives as one entry.
	var entries []string
	for _, s := range list {
		entries = append(entries, strings.Split(s, ",")...)
	}
	var out []netip.Prefix
	for _, s := range entries {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			a, err := netip.ParseAddr(s)
			if err != nil {
				return nil, fmt.Errorf("nfs allow %q: %w", s, err)
			}
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("nfs allow %q: %w", s, err)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// allowListener drops connections from addresses not allowed, and from high
// ports with lowPortsOnly. File handles name paths, so a client that can
// connect can reach every file the user can: refusing the connection is the
// only access control, unless Config.OnlyOwner is set.
type allowListener struct {
	net.Listener
	allow        []netip.Prefix
	lowPortsOnly bool
}

func (l *allowListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		switch {
		case !l.allowed(c.RemoteAddr()):
			log.WithGroup("nfs").Warn("refused connection", "remote", c.RemoteAddr().String())
		case l.lowPortsOnly && !lowPort(c.RemoteAddr()):
			log.WithGroup("nfs").Warn("refused connection from port 1024 or above, which any user can use; --allow-high-ports lets them in", "remote", c.RemoteAddr().String())
		default:
			return c, nil
		}
		c.Close()
	}
}

func (l *allowListener) allowed(a net.Addr) bool {
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return false
	}
	addr := ap.Addr().Unmap()
	for _, p := range l.allow {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// lowPort reports whether a connection comes from a port only root can use.
func lowPort(a net.Addr) bool {
	ap, err := netip.ParseAddrPort(a.String())
	return err == nil && ap.Port() < 1024
}

// ---------------------------------------------------------------------------
// NFS handler
// ---------------------------------------------------------------------------

// handler maps NFS file handles to paths. A handle is the path itself when
// it fits, so handles survive restarts and are never evicted; longer paths
// get a hash, remembered for the life of the process. A handle also carries
// the inode number of a file or folder that has one (see metaIno).
//
// A handle whose path no longer exists, or now holds a different file, is
// stale: after a rename the client then looks the name up again rather than
// reaching whatever is now at the old path.
type handler struct {
	fs     *storeFS
	flavor nfs.AuthFlavor // what MOUNT tells NFSv3 clients to use

	mu   sync.RWMutex
	long map[[16]byte]string
}

const (
	maxHandle    = 64 // NFSv3 limit
	handlePath   = 1  // kind, inode number (8 bytes), path
	handleHashed = 2  // kind, inode number, hash of the path (16 bytes)
	handleHeader = 9
)

func newHandler(fsys *storeFS) *handler {
	return &handler{fs: fsys, long: map[[16]byte]string{}}
}

var _ nfs.Handler = (*handler)(nil)

// Mount exports the whole of file storage at "/", or a bucket or a folder
// in one by its path.
func (h *handler) Mount(ctx context.Context, conn net.Conn, req nfs.MountRequest) (nfs.MountStatus, billy.Filesystem, []nfs.AuthFlavor) {
	dir := path.Clean("/" + string(req.Dirpath))
	logger := log.WithGroup("nfs")
	if dir == "/" {
		logger.Info("mount", "path", dir, "remote", conn.RemoteAddr().String())
		return nfs.MountStatusOk, h.fs, []nfs.AuthFlavor{h.flavor}
	}
	fi, err := h.fs.Stat(dir)
	if err != nil {
		logger.Warn("mount refused", "path", dir, "error", err)
		if errors.Is(err, os.ErrNotExist) {
			return nfs.MountStatusErrNoEnt, nil, nil
		}
		return nfs.MountStatusErrAcces, nil, nil
	}
	if !fi.IsDir() {
		return nfs.MountStatusErrNotDir, nil, nil
	}
	logger.Info("mount", "path", dir, "remote", conn.RemoteAddr().String())
	return nfs.MountStatusOk, chroot.New(h.fs, dir), []nfs.AuthFlavor{h.flavor}
}

func (h *handler) Change(billy.Filesystem) billy.Change { return h.fs }

func (h *handler) FSStat(ctx context.Context, f billy.Filesystem, s *nfs.FSStat) error {
	s.TotalSize = 1 << 50
	s.FreeSize = 1 << 49
	s.AvailableSize = 1 << 49
	s.TotalFiles = 1 << 32
	s.FreeFiles = 1 << 31
	s.AvailableFiles = 1 << 31
	return nil
}

func (h *handler) ToHandle(f billy.Filesystem, p []string) []byte {
	if c, ok := f.(*chroot.ChrootHelper); ok {
		root := strings.Trim(c.Root(), "/")
		if root != "" {
			p = append(strings.Split(root, "/"), p...)
		}
	}
	joined := strings.Join(p, "/")

	var ino uint64
	if fi, err := h.fs.Stat(joined); err == nil {
		if info, ok := fi.(*fileInfo); ok {
			ino = info.ino
		}
	}

	if handleHeader+len(joined) <= maxHandle {
		fh := binary.BigEndian.AppendUint64([]byte{handlePath}, ino)
		return append(fh, joined...)
	}
	sum := sha256.Sum256([]byte(joined))
	var id [16]byte
	copy(id[:], sum[:])
	h.mu.Lock()
	h.long[id] = joined
	h.mu.Unlock()
	fh := binary.BigEndian.AppendUint64([]byte{handleHashed}, ino)
	return append(fh, id[:]...)
}

func (h *handler) FromHandle(fh []byte) (billy.Filesystem, []string, error) {
	if len(fh) < handleHeader {
		return nil, nil, &nfs.NFSStatusError{NFSStatus: nfs.NFSStatusBadHandle}
	}
	ino := binary.BigEndian.Uint64(fh[1:handleHeader])
	var joined string
	switch fh[0] {
	case handlePath:
		joined = string(fh[handleHeader:])
	case handleHashed:
		if len(fh) < handleHeader+16 {
			return nil, nil, &nfs.NFSStatusError{NFSStatus: nfs.NFSStatusBadHandle}
		}
		var id [16]byte
		copy(id[:], fh[handleHeader:])
		h.mu.RLock()
		s, ok := h.long[id]
		h.mu.RUnlock()
		if !ok {
			return nil, nil, &nfs.NFSStatusError{NFSStatus: nfs.NFSStatusStale}
		}
		joined = s
	default:
		return nil, nil, &nfs.NFSStatusError{NFSStatus: nfs.NFSStatusBadHandle}
	}

	fi, err := h.fs.Stat(joined)
	// A file renamed here since the handle was made is found where it
	// went, by its number: the Mac's client goes on using the handle of a
	// file it renamed itself (see moves).
	gone := errors.Is(err, os.ErrNotExist)
	replaced := false
	if info, ok := fi.(*fileInfo); ok && err == nil && ino != 0 && info.ino != 0 && info.ino != ino && !info.IsDir() {
		replaced = true
	}
	// A file another server or client replaced at its path, rather than
	// one removed or renamed away here, is the same file changed (see
	// sawRecently).
	now := time.Now()
	if gone || replaced {
		to, found := h.fs.moved.find(joined, ino, now)
		switch {
		case found && to != "":
			if tfi, terr := h.fs.Stat(to); terr == nil {
				tinfo, _ := tfi.(*fileInfo)
				if ino == 0 || tinfo == nil || tinfo.ino == 0 || tinfo.ino == ino || tfi.IsDir() {
					joined, fi, err, replaced = to, tfi, nil, false
				}
			}
		case !found && replaced && h.fs.moved.sawRecently(joined, ino, now):
			replaced = false
		}
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, &nfs.NFSStatusError{NFSStatus: nfs.NFSStatusStale}
		}
		return nil, nil, err
	}
	// A handle made before its file or folder had an inode number cannot
	// tell it from another at the same path, so is taken as it is: a
	// folder gets one when its attributes are first set.
	// So is a file whose number is gone: written whole by another client
	// (the web UI, the CLI, S3), which keeps no metadata it is not given.
	// That is the same file changed, as a local overwrite keeps the inode.
	// A folder at a path is the same folder whatever its number: one made
	// before folders were numbered by their path, on two servers at once,
	// has a number that changes when one server's marker replaces the
	// other's.
	if replaced {
		return nil, nil, &nfs.NFSStatusError{NFSStatus: nfs.NFSStatusStale}
	}
	if info, ok := fi.(*fileInfo); ok && ino != 0 && info.ino == ino && !info.IsDir() {
		h.fs.moved.saw(joined, ino, now)
	}

	if joined == "" {
		return h.fs, []string{}, nil
	}
	return h.fs, strings.Split(joined, "/"), nil
}

func (h *handler) InvalidateHandle(billy.Filesystem, []byte) error { return nil }

func (h *handler) HandleLimit() int { return 1 << 30 }
