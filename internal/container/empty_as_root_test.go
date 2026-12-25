package container

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

// What knot has no right to delete doesn't keep a space from being deleted or
// its old server from being done with it. Other errors do, as does a runtime
// that doesn't answer, as trying again may help.
func TestDeletePermitted(t *testing.T) {
	busy := &os.PathError{Op: "unlinkat", Path: "p", Err: syscall.EBUSY}
	denied := &os.PathError{Op: "unlinkat", Path: "p", Err: syscall.EACCES}
	for name, test := range map[string]struct {
		results []error
		runtime EmptyAsRoot
		want    error
		calls   int
	}{
		"deleted":        {results: []error{nil}, calls: 1},
		"in use":         {results: []error{busy}, want: busy, calls: 1},
		"denied":         {results: []error{denied}, calls: 1},
		"denied as root": {results: []error{denied, denied}, runtime: func(string, string, []string) error { return errors.New("no image to use") }, calls: 2},
	} {
		calls := 0
		err := DeletePermitted(t.TempDir(), test.runtime, nil, func() error { calls++; return test.results[calls-1] })
		if !errors.Is(err, test.want) || calls != test.calls {
			t.Errorf("%s: %v after %d tries, want %v after %d", name, err, calls, test.want, test.calls)
		}
	}

	if os.Getuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("any folder can be deleted")
	}
	root := tree(t, "p/sub/file", "p/mine")
	sub := filepath.Join(root, "p", "sub")
	if err := os.Chmod(sub, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(sub, 0o700) })
	fileSystems(t)
	if err := DeleteManagedPath(filepath.Join(root, "p"), nil); err != nil {
		t.Errorf("deleted space: %v", err)
	}
	if err := DeleteMovedPath(filepath.Join(root, "p"), nil); err != nil {
		t.Errorf("moved space: %v", err)
	}
}

// A link that a space's user puts in place of a folder leading to another
// space's isn't followed.
func TestDeleteManagedPathPlantedLink(t *testing.T) {
	root := tree(t, "p/file", "p/sub -> elsewhere", "elsewhere/kept/file", "elsewhere/precious")
	p := filepath.Join(root, "p")
	if err := DeleteManagedPath(p, nil, filepath.Join(p, "sub", "kept")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{"elsewhere/precious": true, "elsewhere/kept/file": true, "p/file": false} {
		if _, err := os.Lstat(filepath.Join(root, path)); (err == nil) != want {
			t.Errorf("%s: %v, want it there: %v", path, err, want)
		}
	}
}
