package cluster

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	billy "github.com/go-git/go-billy/v5"
	"github.com/paularlott/knot/internal/database/model"
	nfs "github.com/willscott/go-nfs"
	"golang.org/x/sys/unix"
)

// TestMovedOffMounts has a server clean up after a space whose path is on, or
// has in it, file systems mounted for real. It needs root, so it is only run
// when asked for, best with mounts of its own that go when it ends:
//
//	CGO_ENABLED=0 GOOS=linux go test -c -o cluster.test ./internal/cluster
//	sudo unshare -m env KNOT_TEST_MOUNTS=1 ./cluster.test -test.v -test.run TestMovedOffMounts
func TestMovedOffMounts(t *testing.T) {
	if os.Getenv("KNOT_TEST_MOUNTS") == "" || os.Geteuid() != 0 {
		t.Skip("mounts file systems: set KNOT_TEST_MOUNTS=1 and run it as root")
	}

	// What a path that goes, and one that stays, is left with
	files := []string{"dir/", "dir/file", "file"}

	t.Run("local", func(t *testing.T) {
		t.Run("the disk here", func(t *testing.T) {
			path := filled(t, filepath.Join(t.TempDir(), "p"))
			cleanedUp(t, path)
			left(t, path)
		})
		t.Run("tmpfs", func(t *testing.T) {
			dir := t.TempDir()
			mounted(t, "tmpfs", dir, "tmpfs", 0, "")
			path := filled(t, filepath.Join(dir, "p"))
			cleanedUp(t, path)
			left(t, path)
		})
		for _, kind := range []string{"ext4", "xfs", "btrfs"} {
			t.Run(kind, func(t *testing.T) {
				dir := t.TempDir()
				loop(t, kind, dir)
				path := filled(t, filepath.Join(dir, "p"))
				cleanedUp(t, path)
				left(t, path)
			})
		}
		t.Run("a mount point", func(t *testing.T) {
			path := t.TempDir()
			mounted(t, "tmpfs", path, "tmpfs", 0, "")
			filled(t, path)
			cleanedUp(t, path)
			left(t, path, "./")
		})
	})

	t.Run("nfs", func(t *testing.T) {
		server := serveNFS(t)
		dir := t.TempDir()
		server.mount(t, dir)
		path := filled(t, filepath.Join(dir, "p"))
		cleanedUp(t, path)
		left(t, filepath.Join(server.dir, "p"), append(files, "./")...)

		// The mount can be written to: only the check kept them
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		left(t, filepath.Join(server.dir, "p"))
	})
	t.Run("nfs mount point", func(t *testing.T) {
		server, path := serveNFS(t), t.TempDir()
		server.mount(t, path)
		filled(t, path)
		cleanedUp(t, path)
		left(t, server.dir, append(files, "./")...)
	})
	t.Run("link to nfs", func(t *testing.T) {
		server, dir := serveNFS(t), t.TempDir()
		server.mount(t, dir)
		filled(t, filepath.Join(dir, "p"))
		path := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(filepath.Join(dir, "p"), path); err != nil {
			t.Fatal(err)
		}
		cleanedUp(t, path)
		left(t, filepath.Join(server.dir, "p"), append(files, "./")...)
		if _, err := os.Lstat(path); err != nil {
			t.Error(err)
		}
	})
	t.Run("fuse", func(t *testing.T) {
		dir, store := t.TempDir(), t.TempDir()
		run(t, "fuse-overlayfs", "-o", fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", t.TempDir(), store, t.TempDir()), dir)
		t.Cleanup(func() { unmount(t, dir) })
		path := filled(t, filepath.Join(dir, "p"))
		cleanedUp(t, path)
		left(t, filepath.Join(store, "p"), append(files, "./")...)
	})

	// A local path goes, but not what is mounted in it
	inside := func(t *testing.T, server *nfsServer, before func()) {
		path := filled(t, filepath.Join(t.TempDir(), "p"))
		bound := filled(t, filepath.Join(t.TempDir(), "bound"))
		for _, dir := range []string{"dir/bind", "deep/er/nfs"} {
			if err := os.MkdirAll(filepath.Join(path, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		mounted(t, bound, filepath.Join(path, "dir/bind"), "", unix.MS_BIND, "")
		server.mount(t, filepath.Join(path, "deep/er/nfs"))
		filled(t, filepath.Join(path, "deep/er/nfs"))
		filled(t, filepath.Join(path, "deep/other"))
		for link, to := range map[string]string{"to-nfs": "deep/er/nfs", "to-bind": bound} {
			if !filepath.IsAbs(to) {
				to = filepath.Join(path, to)
			}
			if err := os.Symlink(to, filepath.Join(path, link)); err != nil {
				t.Fatal(err)
			}
		}
		if before != nil {
			before()
		}
		cleanedUp(t, path)
		left(t, server.dir, append(files, "./")...)
		left(t, bound, append(files, "./")...)
		server.start(t)
		left(t, path, "./", "dir/", "dir/bind/", "dir/bind/dir/", "dir/bind/dir/file", "dir/bind/file",
			"deep/", "deep/er/", "deep/er/nfs/", "deep/er/nfs/dir/", "deep/er/nfs/dir/file", "deep/er/nfs/file")
	}
	t.Run("mounts inside", func(t *testing.T) { inside(t, serveNFS(t), nil) })

	// An NFS server that has gone never answers, so nothing may wait for it
	t.Run("nfs server gone, mount inside", func(t *testing.T) {
		server := serveNFS(t)
		inside(t, server, func() { server.stop(t) })
	})
	t.Run("nfs server gone", func(t *testing.T) {
		server, dir := serveNFS(t), t.TempDir()
		server.mount(t, dir)
		path := filled(t, filepath.Join(dir, "p"))
		cleanedUp(t, path, func() {
			server.stop(t)
			hung := make(chan struct{})
			go func() { os.Stat(filepath.Join(path, "file")); close(hung) }()
			select {
			case <-hung:
				t.Error("the mount answers without its server")
			case <-time.After(3 * time.Second):
			}
		})
		left(t, filepath.Join(server.dir, "p"), append(files, "./")...)
		server.start(t)
		time.Sleep(5 * time.Second) // what waited goes on
		left(t, path, append(files, "./")...)
	})

	t.Run("kvm disk on nfs", func(t *testing.T) {
		server := serveNFS(t)
		z := newMovedZone(t, model.PlatformKvm)
		images := filepath.Join(z.asgard.virt, "images")
		server.mount(t, images)
		if err := os.MkdirAll(filepath.Join(images, "cloud-images"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(images, "cloud-images", "debian.qcow2"), []byte("base"), 0o644); err != nil {
			t.Fatal(err)
		}
		space := z.start(z.space())
		moved := z.moved(space, z.lose("offline", "docker,kvm"))
		z.back()
		go z.c.runSpaceCleanupQueue()
		z.merge(*moved, nil)
		z.settled()
		z.comesTo("back", 0, space.ContainerId)
		if _, err := os.Stat(filepath.Join(server.dir, space.ContainerId, "disk.qcow2")); err != nil {
			t.Error(err)
		}
		if states, _ := filepath.Glob(filepath.Join(z.asgard.virt, "*.state")); len(states) != 0 {
			t.Errorf("still defined: %v", states)
		}
	})
}

// cleanedUp has a server come back that ran a space with path, which was moved
// off it, and clean up. Another space there can start meanwhile.
func cleanedUp(t *testing.T, path string, before ...func()) {
	t.Helper()
	z := newMovedZone(t, model.PlatformDocker)
	other := z.space()
	z.template.Job = "image: debian:13\nvolumes:\n  - " + path + ":/data\n"
	z.template.Volumes = "paths:\n  - " + path + "\n"
	z.save(z.template)
	space := z.start(z.space())
	if len(space.VolumeData) != 1 {
		t.Fatalf("started with %v, not the path", space.VolumeData)
	}
	moved := z.moved(space, z.lose("offline", "docker"))
	z.back()
	for _, f := range before {
		f()
	}

	go z.c.runSpaceCleanupQueue()
	z.merge(*moved, nil)
	z.template.Job, z.template.Volumes = "image: debian:13\n", ""
	z.save(z.template)
	began := time.Now()
	z.start(other)
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("another space took %v to start", took)
	}
	z.settled()
	if running, _ := z.asgard.holds(); len(running) != 1 {
		t.Errorf("runs %v, want the other space alone", running)
	}
}

func filled(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"file", "dir/file"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// left checks what there is in dir, itself being "./".
func left(t *testing.T, dir string, want ...string) {
	t.Helper()
	var got []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(entry.Name(), ".wh.") { // fuse-overlayfs' own
			return nil
		}
		name, _ := filepath.Rel(dir, path)
		if entry.IsDir() {
			name += "/"
		} else if data, err := os.ReadFile(path); err != nil || len(data) == 0 || !strings.HasSuffix(path, string(data)) {
			t.Errorf("%s has %q, %v", path, data, err)
		}
		got = append(got, name)
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Error(err)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("left in %s: %v, want %v", dir, got, want)
	}
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skip(err)
	}
	if out, err := exec.Command(path, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

func loop(t *testing.T, kind, dir string) {
	t.Helper()
	image := filepath.Join(t.TempDir(), "image")
	if err := os.WriteFile(image, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(image, 512<<20); err != nil {
		t.Fatal(err)
	}
	run(t, "mkfs."+kind, image)
	run(t, "mount", "-o", "loop", "-t", kind, image, dir)
	t.Cleanup(func() { unmount(t, dir) })
}

func mounted(t *testing.T, source, dir, kind string, flags uintptr, options string) {
	t.Helper()
	if err := unix.Mount(source, dir, kind, flags, options); err != nil {
		t.Fatalf("mount %s: %v", kind, err)
	}
	t.Cleanup(func() { unmount(t, dir) })
}

func unmount(t *testing.T, dir string) {
	if err := unix.Unmount(dir, 0); err != nil {
		if err := unix.Unmount(dir, unix.MNT_FORCE|unix.MNT_DETACH); err != nil {
			t.Errorf("unmount %s: %v", dir, err)
		}
	}
}

// nfsServer serves the folder dir, for anything to be done to it.
type nfsServer struct {
	osFolder
	addr string
	srv  *nfs.Server
}

func serveNFS(t *testing.T) *nfsServer {
	s := &nfsServer{osFolder: osFolder{t.TempDir()}, addr: "127.0.0.1:0"}
	s.start(t)
	t.Cleanup(func() { s.stop(t) })
	return s
}

// start starts it, if it isn't running, where it was.
func (s *nfsServer) start(t *testing.T) {
	t.Helper()
	if s.srv != nil {
		return
	}
	l, err := net.Listen("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	s.addr, s.srv = l.Addr().String(), &nfs.Server{Handler: s, EnabledNFSVersions: []uint32{4}}
	go s.srv.Serve(l)
}

func (s *nfsServer) stop(t *testing.T) {
	if s.srv != nil {
		s.srv.Close()
		s.srv = nil
	}
}

// mount mounts it as Docker's local driver would, to wait for ever.
func (s *nfsServer) mount(t *testing.T, dir string) {
	t.Helper()
	_, port, _ := net.SplitHostPort(s.addr)
	mounted(t, ":/", dir, "nfs4", 0, "vers=4.0,hard,addr=127.0.0.1,clientaddr=127.0.0.1,port="+port)
}

func (s *nfsServer) Mount(context.Context, net.Conn, nfs.MountRequest) (nfs.MountStatus, billy.Filesystem, []nfs.AuthFlavor) {
	return nfs.MountStatusOk, s.osFolder, []nfs.AuthFlavor{nfs.AuthFlavorNull}
}
func (s *nfsServer) Change(billy.Filesystem) billy.Change { return s.osFolder }
func (s *nfsServer) FSStat(_ context.Context, _ billy.Filesystem, stat *nfs.FSStat) error {
	stat.TotalSize, stat.FreeSize, stat.AvailableSize = 1<<40, 1<<40, 1<<40
	stat.TotalFiles, stat.FreeFiles, stat.AvailableFiles = 1<<20, 1<<20, 1<<20
	return nil
}
func (s *nfsServer) ToHandle(_ billy.Filesystem, path []string) []byte {
	return []byte("/" + filepath.Join(path...))
}
func (s *nfsServer) FromHandle(handle []byte) (billy.Filesystem, []string, error) {
	path := filepath.Clean(string(handle))
	if _, err := s.Lstat(path); err != nil {
		return nil, nil, &nfs.NFSStatusError{NFSStatus: nfs.NFSStatusStale}
	}
	if path == "/" {
		return s.osFolder, []string{}, nil
	}
	return s.osFolder, strings.Split(path[1:], "/"), nil
}
func (s *nfsServer) InvalidateHandle(billy.Filesystem, []byte) error { return nil }
func (s *nfsServer) HandleLimit() int                                { return 1 << 30 }

// osFolder is a folder on disk as the NFS server takes it.
type osFolder struct{ dir string }

type osFile struct{ *os.File }

func (osFile) Lock() error   { return nil }
func (osFile) Unlock() error { return nil }

func (o osFolder) at(name string) string { return filepath.Join(o.dir, filepath.Clean("/"+name)) }

func (o osFolder) Create(name string) (billy.File, error) {
	return o.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}
func (o osFolder) Open(name string) (billy.File, error) { return o.OpenFile(name, os.O_RDONLY, 0) }
func (o osFolder) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	f, err := os.OpenFile(o.at(name), flag, perm)
	if err != nil {
		return nil, err
	}
	return osFile{f}, nil
}
func (o osFolder) Stat(name string) (os.FileInfo, error)  { return os.Stat(o.at(name)) }
func (o osFolder) Lstat(name string) (os.FileInfo, error) { return os.Lstat(o.at(name)) }
func (o osFolder) Rename(from, to string) error           { return os.Rename(o.at(from), o.at(to)) }
func (o osFolder) Remove(name string) error               { return os.Remove(o.at(name)) }
func (o osFolder) Join(elem ...string) string             { return filepath.Join(elem...) }
func (o osFolder) TempFile(string, string) (billy.File, error) {
	return nil, billy.ErrNotSupported
}
func (o osFolder) ReadDir(name string) (infos []os.FileInfo, err error) {
	entries, err := os.ReadDir(o.at(name))
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil {
			infos = append(infos, info)
		}
	}
	return infos, err
}
func (o osFolder) MkdirAll(name string, perm os.FileMode) error { return os.MkdirAll(o.at(name), perm) }
func (o osFolder) Symlink(target, link string) error            { return os.Symlink(target, o.at(link)) }
func (o osFolder) Readlink(link string) (string, error)         { return os.Readlink(o.at(link)) }
func (o osFolder) Chroot(name string) (billy.Filesystem, error) { return osFolder{o.at(name)}, nil }
func (o osFolder) Root() string                                 { return "/" }
func (o osFolder) Chmod(name string, mode os.FileMode) error    { return os.Chmod(o.at(name), mode) }
func (o osFolder) Chown(name string, uid, gid int) error        { return os.Chown(o.at(name), uid, gid) }
func (o osFolder) Lchown(name string, uid, gid int) error       { return os.Lchown(o.at(name), uid, gid) }
func (o osFolder) Chtimes(name string, atime, mtime time.Time) error {
	return os.Chtimes(o.at(name), atime, mtime)
}
