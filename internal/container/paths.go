package container

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const ManagedPathType = "path"

func ResolveManagedPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("path must not be empty")
	}

	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			return filepath.Clean(home), nil
		}
		return filepath.Clean(filepath.Join(home, path[2:])), nil
	}

	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}

	return filepath.Abs(path)
}

func CreateManagedPath(path string) (string, error) {
	resolved, err := ResolveManagedPath(path)
	if err != nil {
		return "", err
	}

	if err = os.MkdirAll(resolved, 0755); err != nil {
		return "", err
	}

	return resolved, nil
}

// DeleteManagedPath deletes the folder path, except for those inside it that
// keep lists and the folders they are in. What knot has no right to delete goes
// with emptyAsRoot, if that isn't nil; see DeletePermitted.
func DeleteManagedPath(path string, emptyAsRoot EmptyAsRoot, keep ...string) error {
	resolved, err := ResolveManagedPath(path)
	if err != nil {
		return err
	}
	if err = validateManagedPathDelete(resolved); err != nil {
		return err
	}

	keep = slices.DeleteFunc(slices.Clone(keep), func(kept string) bool {
		_, err := os.Stat(kept)
		return isMissing(err) || !PathInside(resolved, kept)
	})
	return DeletePermitted(resolved, emptyAsRoot, keep, func() error { return removeAllExcept(resolved, keep) })
}

func removeAllExcept(dir string, keep []string) error {
	if !slices.ContainsFunc(keep, func(kept string) bool { return PathInside(dir, kept) }) {
		return os.RemoveAll(dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var firstErr error
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if slices.ContainsFunc(keep, func(kept string) bool { return SamePath(path, kept) }) {
			continue
		}
		// A space's user can make a link in place of a folder leading to one to
		// keep. What it leads to isn't the space's.
		if entry.Type()&fs.ModeSymlink != 0 && slices.ContainsFunc(keep, func(kept string) bool { return PathInside(path, kept) }) {
			continue
		}
		if err := removeAllExcept(path, keep); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// isMissing reports whether err, from os.Stat, says there is no such file. Any
// other error leaves open that there is.
func isMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// SamePath reports whether two clean paths are the same, which with different
// case depends on the file system. They are taken to be when that can't be read.
func SamePath(a, b string) bool {
	if a == b {
		return true
	}
	if !strings.EqualFold(a, b) {
		return false
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	if errA != nil || errB != nil {
		return !isMissing(errA) && !isMissing(errB)
	}
	return os.SameFile(infoA, infoB)
}

// PathInside reports whether path is inside dir, and not dir itself.
func PathInside(dir, path string) bool {
	return len(path) > len(dir) && pathCovers(dir, path) && SamePath(dir, path[:len(dir)])
}

func validateManagedPathDelete(path string) error {
	path = filepath.Clean(path)
	if path == string(filepath.Separator) {
		return fmt.Errorf("refusing to delete root path %q", path)
	}

	if home, err := os.UserHomeDir(); err == nil && path == filepath.Clean(home) {
		return fmt.Errorf("refusing to delete home directory %q", path)
	}

	if cwd, err := os.Getwd(); err == nil && path == filepath.Clean(cwd) {
		return fmt.Errorf("refusing to delete working directory %q", path)
	}

	return nil
}
