package container

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

// fileSystems has the folders whose names hold "shared" be on storage that isn't
// this server's own, and those given be mounts.
func fileSystems(t *testing.T, mounts ...string) {
	local, points := LocalDisk, MountPoints
	t.Cleanup(func() { LocalDisk, MountPoints = local, points })
	LocalDisk = func(path string) (bool, error) {
		real, err := filepath.EvalSymlinks(path)
		return err == nil && !strings.Contains(real, "shared"), err
	}
	MountPoints = func() ([]string, error) { return append([]string{"/"}, mounts...), nil }
}

// tree makes files, and links written "link -> target", in a new folder.
func tree(t *testing.T, files ...string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(root, "root")
	for _, file := range files {
		name, target, link := strings.Cut(file, " -> ")
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if link {
			err = os.Symlink(filepath.Join(root, target), path)
		} else {
			err = os.WriteFile(path, nil, 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestDeleteMovedPath(t *testing.T) {
	for name, test := range map[string]struct {
		files       []string
		mounts      []string
		path        string
		stays, goes []string
	}{
		"local":                     {files: []string{"p/a/file", "other/file"}, path: "p", stays: []string{"other/file"}, goes: []string{"p"}},
		"shared":                    {files: []string{"shared/p/file"}, path: "shared/p", stays: []string{"shared/p/file"}},
		"in a link to shared":       {files: []string{"shared/p/file", "link -> shared"}, path: "link/p", stays: []string{"shared/p/file"}},
		"a link to shared":          {files: []string{"shared/file", "link -> shared"}, path: "link", stays: []string{"shared/file", "link"}},
		"a link to local":           {files: []string{"p/file", "link -> p"}, path: "link", stays: []string{"p/file"}, goes: []string{"link"}},
		"a link that leads nowhere": {files: []string{"file", "link -> gone"}, path: "link", stays: []string{"link"}},
		"links inside aren't followed": {
			files: []string{"p/file", "p/link -> shared", "shared/file"}, path: "p", stays: []string{"shared/file"}, goes: []string{"p"},
		},
		"mounts inside": {
			files:  []string{"p/a/mount/file", "p/a/file", "p/b/file", "p/mount/file"},
			mounts: []string{"p/a/mount", "p/mount"}, path: "p",
			stays: []string{"p/a/mount/file", "p/mount/file"}, goes: []string{"p/a/file", "p/b"},
		},
		"mounts inside, by a link": {
			files: []string{"p/mount/file", "p/file", "link -> ."}, mounts: []string{"p/mount"}, path: "link/p",
			stays: []string{"p/mount/file"}, goes: []string{"p/file"},
		},
		"a mount itself": {
			files: []string{"p/mount/file", "p/file"}, mounts: []string{"p", "p/mount"}, path: "p",
			stays: []string{"p/mount/file"}, goes: []string{"p/file"},
		},
		"missing": {files: []string{"file"}, path: "gone", stays: []string{"file"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := tree(t, test.files...)
			for i := range test.mounts {
				test.mounts[i] = filepath.Join(root, test.mounts[i])
			}
			fileSystems(t, test.mounts...)
			if err := DeleteMovedPath(filepath.Join(root, test.path), nil); err != nil {
				t.Fatal(err)
			}
			for _, path := range test.stays {
				if _, err := os.Lstat(filepath.Join(root, path)); err != nil {
					t.Errorf("%s: %v", path, err)
				}
			}
			for _, path := range test.goes {
				if _, err := os.Lstat(filepath.Join(root, path)); !os.IsNotExist(err) {
					t.Errorf("%s was left: %v", path, err)
				}
			}
		})
	}
}

// What can't be told is left.
func TestDeleteMovedPathUnknown(t *testing.T) {
	root := tree(t, "p/file")
	fileSystems(t)
	MountPoints = func() ([]string, error) { return nil, errors.New("no list") }
	if err := DeleteMovedPath(filepath.Join(root, "p"), nil); err != nil {
		t.Error(err)
	}
	fileSystems(t)
	LocalDisk = func(string) (bool, error) { return true, errors.New("no answer") }
	if err := DeleteMovedPath(filepath.Join(root, "p"), nil); err != nil {
		t.Error(err)
	}
	asked, never := make(chan struct{}, 1), make(chan struct{})
	defer close(never)
	LocalDisk = func(string) (bool, error) { asked <- struct{}{}; <-never; return true, nil }
	if err := DeleteMovedPath(filepath.Join(root, "p"), nil); err != nil {
		t.Error(err)
	}
	<-asked
	if _, err := os.Stat(filepath.Join(root, "p", "file")); err != nil {
		t.Error(err)
	}
	if err := DeleteMovedPath("/", nil); err == nil {
		t.Error("the root was not refused")
	}
}

// This system's own answers, for a folder every test needs to be local.
func TestLocalDiskHere(t *testing.T) {
	if _, err := LocalDisk(filepath.Join(t.TempDir(), "gone")); err == nil {
		t.Error("a folder that isn't there has a file system")
	}
	points, err := MountPoints()
	if err != nil {
		t.Skip(err)
	}
	for _, point := range points {
		if point == "/" {
			return
		}
	}
	t.Errorf("the root isn't among the mounts %q", points)
}

// A start records which of a space's paths may be on shared storage, and that
// they no longer are. Only those go with the space when it moves.
func TestEnsureManagedPathShared(t *testing.T) {
	root := tree(t, "shared/file", "link -> shared")
	fileSystems(t)
	space := &model.Space{Id: "s", ContainerId: "c", VolumeData: model.VolumeDataMap{}}
	shared, linked, own := filepath.Join(root, "shared/p"), filepath.Join(root, "link/q"), filepath.Join(root, "p")
	wanted := map[string]bool{shared: true, linked: true, own: true}
	for _, path := range []string{shared, linked} {
		space.VolumeData[path] = model.SpaceVolume{Id: path, Namespace: "_path", Type: ManagedPathType}
	}
	space.VolumeData[own] = model.SpaceVolume{Id: own, Namespace: "_path", Type: ManagedPathType, Shared: true}
	for path := range wanted {
		if err := EnsureManagedPath(space, path, wanted); err != nil {
			t.Fatal(err)
		}
	}
	if moved := space.VolumeData.Moved(); len(space.VolumeData) != 3 || len(moved) != 2 || !moved[shared].Shared || !moved[linked].Shared {
		t.Errorf("has %v, and keeps %v when it moves", space.VolumeData, moved)
	}
}
