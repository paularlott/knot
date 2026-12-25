package container

import (
	"errors"
	"io/fs"
	"time"

	"github.com/paularlott/knot/internal/log"
)

// A space's container makes files as its own root, and knot, run as another user,
// can't delete what is in root's folders. The runtime can. So what is left is
// deleted by knot's own program in a container that has the space's folder and
// nothing else: a link there leads nowhere, and as no part of the container's
// image is run, any will do.

const (
	// EmptyFolderMount and EmptyBinaryMount are where that container has the
	// folder and knot's program.
	EmptyFolderMount = "/.knot-empty/folder"
	EmptyBinaryMount = "/.knot-empty/knot"
	// EmptyLimit is how long it may take.
	EmptyLimit = 10 * time.Minute

	emptyFolderArg = "__empty-folder"
)

// EmptyAsRoot runs binary, mounted at EmptyBinaryMount, with args as root in a
// container that has folder at EmptyFolderMount, and waits for it to end.
type EmptyAsRoot func(folder, binary string, args []string) error

// ErrNoRuntime is EmptyAsRoot's error when the runtime doesn't answer.
var ErrNoRuntime = errors.New("the container runtime doesn't answer")

// DeletePermitted calls remove to delete path, and again once emptyAsRoot, if
// there is one, has emptied it, other than of keep, when knot hasn't the right.
// If it still hasn't, trying again won't help: a warning names the folder and
// it's taken as done, so that the space isn't stuck. Other errors are returned.
func DeletePermitted(path string, emptyAsRoot EmptyAsRoot, keep []string, remove func() error) error {
	err := remove()
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	var asRoot error
	if emptyAsRoot != nil {
		if asRoot = emptyWithRuntime(path, emptyAsRoot, keep); errors.Is(asRoot, ErrNoRuntime) {
			return asRoot
		}
		if err = remove(); !errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	log.Warn("folder of a space left, as knot has no right to delete all that is in it: remove it by hand", "path", path, "error", err, "as_root", asRoot)
	return nil
}
