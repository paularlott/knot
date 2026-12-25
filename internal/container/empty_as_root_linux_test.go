package container

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func left(t *testing.T, root string, want ...string) {
	t.Helper()
	var got []string
	filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			got = append(got, strings.TrimPrefix(path, root+"/"))
		}
		return nil
	})
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("left %v, want %v", got, want)
	}
}

// What is run as root deletes only what knot was to: not what another space
// uses, nor what is mounted, as the server or as the container sees it, nor what
// a link leads to.
func TestEmptyWithRuntime(t *testing.T) {
	root := tree(t, "p/a/b/file", "p/a/other/file", "p/m/server/file", "p/m/file", "p/n/container/file",
		"p/out -> outside", "p/a/out -> outside", "p/link -> outside", "outside/file", "outside/kept/file", "beside/file")
	p := filepath.Join(root, "p")
	fileSystems(t, filepath.Join(p, "m", "server"))
	server := MountPoints
	run := func(folder, binary string, args []string) error {
		if binary == "" || args[0] != emptyFolderArg {
			t.Errorf("run %q %q", binary, args)
		}
		MountPoints = func() ([]string, error) { return []string{"/", filepath.Join(p, "n", "container")}, nil }
		defer func() { MountPoints = server }()
		return emptyFolder(folder, args[1], args[2:])
	}
	keep := []string{filepath.Join(p, "a", "other"), filepath.Join(p, "link", "kept"), filepath.Join(p, "gone")}
	if err := emptyWithRuntime(p, run, keep); err != nil {
		t.Fatal(err)
	}
	left(t, root, "beside/file", "outside/file", "outside/kept/file", "p/a/other/file", "p/link", "p/m/server/file", "p/n/container/file")

	if err := emptyFolder(p, "1:2", nil); err == nil {
		t.Error("another folder in its place was emptied")
	}
	never := func(folder, _ string, args []string) error {
		t.Errorf("run for %s", folder)
		return nil
	}
	if err := emptyWithRuntime(filepath.Join(p, "link"), never, nil); err == nil {
		t.Error("a link was taken for a folder")
	}
	// A folder knot couldn't have made, as the system's are.
	if os.Getuid() != 0 {
		if err := os.Chmod(root, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(root, 0o700)
		if err := emptyWithRuntime(filepath.Join(root, "beside"), never, nil); !errors.Is(err, os.ErrPermission) {
			t.Errorf("in a folder knot can't write to: %v", err)
		}
	}
}

// A link put in place of a folder once it has been looked at isn't followed.
func TestEmptySubSwappedLink(t *testing.T) {
	root := tree(t, "p/sub/file", "p/inside/file", "outside/file")
	p := filepath.Join(root, "p")
	was, err := os.Lstat(filepath.Join(p, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(p, "sub"), filepath.Join(p, "moved")); err != nil {
		t.Fatal(err)
	}
	in, err := os.OpenRoot(p)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	for _, target := range []string{"../outside", "inside"} {
		if err := os.Symlink(target, filepath.Join(p, "sub")); err != nil {
			t.Fatal(err)
		}
		if err := emptySub(in, "sub", was, nil, nil); err == nil {
			t.Errorf("a link to %s was followed", target)
		}
		if err := os.Remove(filepath.Join(p, "sub")); err != nil {
			t.Fatal(err)
		}
	}
	left(t, root, "outside/file", "p/inside/file", "p/moved/file")
}
