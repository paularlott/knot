package container

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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

// movedPathWait is how long DeleteMovedPath gives the file system of a path to
// answer. One whose server has gone may never do so.
const movedPathWait = 10 * time.Second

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
