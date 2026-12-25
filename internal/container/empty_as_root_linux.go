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
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// emptyWithRuntime has emptyAsRoot empty folder, other than of keep and of what
// is mounted in it. It isn't for folders that knot couldn't have made: a template
// can name any, and only knot's lack of rights keeps the system's safe.
func emptyWithRuntime(folder string, emptyAsRoot EmptyAsRoot, keep []string) error {
	info, err := os.Lstat(folder)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("not a folder")
	}
	real, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return err
	}
	if err := validateManagedPathDelete(real); err != nil {
		return err
	}
	if err := unix.Access(filepath.Dir(real), unix.W_OK|unix.X_OK); err != nil {
		return fmt.Errorf("the folder it is in: %w", err)
	}
	mounts, err := MountPoints()
	if err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}

	args := []string{emptyFolderArg, folderId(info)}
	for _, kept := range keep {
		if PathInside(folder, kept) {
			args = append(args, kept[len(folder)+1:])
		}
		if at, err := filepath.EvalSymlinks(kept); err == nil {
			mounts = append(mounts, at)
		}
	}
	for _, mount := range mounts {
		if inside, ok := strings.CutPrefix(mount, real+"/"); ok {
			args = append(args, inside)
		}
	}
	if slices.ContainsFunc(append(args, real), func(s string) bool { return !utf8.ValidString(s) }) {
		return errors.New("a name isn't valid UTF-8")
	}
	return emptyAsRoot(real, binary, args)
}

// folderId tells a folder from any other on the machine.
func folderId(info fs.FileInfo) string {
	stat := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
}

// ServeIfEmptyingFolder empties the folder and ends the program, if it was
// started for that by an EmptyAsRoot.
func ServeIfEmptyingFolder() {
	if len(os.Args) < 3 || os.Args[1] != emptyFolderArg {
		return
	}
	time.AfterFunc(EmptyLimit, func() { os.Exit(1) }) // in case knot is no longer there to stop it
	if err := emptyFolder(EmptyFolderMount, os.Args[2], os.Args[3:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// emptyFolder deletes all that is in folder, if its folderId is id, except for
// what is at the paths keep, or mounted, and the folders leading to them.
func emptyFolder(folder, id string, keep []string) error {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil {
		return err
	}
	if folderId(info) != id {
		return errors.New("not the folder that was to be emptied")
	}
	mounts, err := MountPoints()
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		if inside, ok := strings.CutPrefix(mount, folder+"/"); ok {
			keep = append(keep, inside)
		}
	}

	// By identity, as the case of a name may not matter.
	var kept, leading []fs.FileInfo
	for _, path := range keep {
		names := strings.Split(path, "/")
		for i := range names {
			info, err := root.Lstat(strings.Join(names[:i+1], "/"))
			if errors.Is(err, fs.ErrNotExist) {
				break
			}
			if err != nil {
				return err
			}
			if i == len(names)-1 || !info.IsDir() { // a link on the way stays too
				kept = append(kept, info)
				break
			}
			leading = append(leading, info)
		}
	}
	return emptyExcept(root, kept, leading)
}

// emptyExcept follows no link, even one put in a folder's place meanwhile.
func emptyExcept(root *os.Root, kept, leading []fs.FileInfo) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	errs := []error{err}
	for _, name := range names {
		info, err := root.Lstat(name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		same := func(other fs.FileInfo) bool { return os.SameFile(info, other) }
		switch {
		case slices.ContainsFunc(kept, same):
		case slices.ContainsFunc(leading, same):
			errs = append(errs, emptySub(root, name, info, kept, leading))
		default:
			errs = append(errs, root.RemoveAll(name))
		}
	}
	return errors.Join(errs...)
}

func emptySub(root *os.Root, name string, info fs.FileInfo, kept, leading []fs.FileInfo) error {
	sub, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer sub.Close()
	if opened, err := sub.Stat("."); err != nil || !os.SameFile(info, opened) {
		return errors.Join(err, fmt.Errorf("%s changed", name))
	}
	return emptyExcept(sub, kept, leading)
}
