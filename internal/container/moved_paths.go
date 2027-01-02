package container

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
)

var (
	// LocalDisk reports whether path, followed if it is a link, is on a file
	// system known to be this server's own. Variables, as is MountPoints, for
	// tests to replace.
	LocalDisk = localDisk
	// MountPoints returns the folders where file systems are mounted.
	MountPoints = mountPoints
)

// movedPathWait is how long DeleteMovedPath and OnLocalDisk give the file system
// of a path to answer. One whose server has gone may never do so.
const movedPathWait = 10 * time.Second

// OnLocalDisk returns those of paths that are known to be on this server's own
// disks, in time for movedPathWait.
func OnLocalDisk(paths ...string) map[string]bool {
	found := make(chan string, len(paths))
	go func() {
		defer close(found)
		for _, path := range paths {
			if local, err := LocalDisk(path); err == nil && local {
				found <- path
			}
		}
	}()

	local := map[string]bool{}
	timeout := time.After(movedPathWait)
	for {
		select {
		case path, ok := <-found:
			if !ok {
				return local
			}
			local[path] = true
		case <-timeout:
			return local
		}
	}
}

// MarkShared sets Shared on the paths in data that may be on storage servers
// share. It is for the server that has them, before the space is moved off it:
// versions before 0.49 didn't when they started a space.
func MarkShared(data model.VolumeDataMap) {
	var paths []string
	for key, path := range data {
		if path.Type == ManagedPathType {
			paths = append(paths, path.RealName(key))
		}
	}
	local := OnLocalDisk(paths...)
	for key, path := range data {
		if path.Type == ManagedPathType && !local[path.RealName(key)] {
			path.Shared = true
			data[key] = path
		}
	}
}

// NotHere reports whether the entry key of space is a path on shared storage
// that this server, which the space was moved to and hasn't run on, doesn't
// have: its own folder of that name is something else.
func NotHere(space *model.Space, key string) bool {
	path := space.VolumeData[key].RealName(key)
	return space.VolumeData[key].Shared && space.ContainerId == "" && OnLocalDisk(path)[path]
}

// DeleteMovedPath deletes the folder path of a space that has moved to another
// server, which may be using it if it is on storage they share. So it is left
// unless it is known to be on a local disk, and so is all that is mounted inside
// it, with the folders leading there. What knot has no right to delete goes with
// emptyAsRoot, if that isn't nil; see DeletePermitted.
func DeleteMovedPath(path string, emptyAsRoot EmptyAsRoot) error {
	path, err := ResolveManagedPath(path)
	if err != nil {
		return err
	}
	if err := validateManagedPathDelete(path); err != nil {
		return err
	}

	type look struct {
		real          string // without links, as mounts are listed
		missing, link bool
		err           error
	}
	looked := make(chan look, 1)
	go func() {
		info, err := os.Lstat(path)
		if err != nil {
			looked <- look{missing: isMissing(err), err: err}
			return
		}
		local, err := LocalDisk(path)
		if err == nil && !local {
			err = errors.New("the file system isn't known as a local one")
		}
		if err != nil {
			looked <- look{err: err}
			return
		}
		real, err := filepath.EvalSymlinks(path)
		looked <- look{real: real, link: info.Mode()&os.ModeSymlink != 0, err: err}
	}()
	var found look
	select {
	case found = <-looked:
	case <-time.After(movedPathWait):
		found.err = errors.New("the file system doesn't answer")
	}
	if found.missing {
		return nil
	}
	mounts, err := MountPoints()
	if found.err != nil {
		err = found.err
	}
	if err != nil {
		log.Info("path of a moved space left, as it may be shared", "path", path, "reason", err)
		return nil
	}

	if found.link {
		return DeletePermitted(path, nil, nil, func() error { return os.Remove(path) }) // the link alone, as when a space is deleted
	}
	if err := validateManagedPathDelete(found.real); err != nil {
		return err
	}
	return DeletePermitted(found.real, emptyAsRoot, nil, func() error { return removeAround(found.real, mounts) })
}

// removeAround deletes dir, except for mounts and the folders leading to them.
// It goes by their names alone, as one may not answer.
func removeAround(dir string, mounts []string) error {
	if !slices.ContainsFunc(mounts, func(mount string) bool { return mount == dir || strings.HasPrefix(mount, dir+"/") }) {
		return os.RemoveAll(dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var firstErr error
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if slices.Contains(mounts, path) {
			continue
		}
		if err := removeAround(path, mounts); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
