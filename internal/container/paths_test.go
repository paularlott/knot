package container

import (
	"os"
	"path/filepath"
	"testing"
)

// A path to keep stays even if it can't be read, and one that isn't there keeps
// nothing.
func TestDeleteManagedPathKeeps(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outer")
	kept := filepath.Join(dir, "sub", "kept")
	if err := os.MkdirAll(filepath.Join(dir, "other"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(kept), 0755); err != nil {
		t.Fatal(err)
	}
	// Reading a link to itself fails, but not as it would if it was missing.
	if err := os.Symlink(kept, kept); err != nil {
		t.Skip(err)
	}
	if err := DeleteManagedPath(dir, nil, kept); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(kept); err != nil {
		t.Errorf("deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "other")); !os.IsNotExist(err) {
		t.Errorf("other wasn't deleted: %v", err)
	}

	if err := os.Remove(kept); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := DeleteManagedPath(dir, nil, filepath.Join(dir, "gone"), filepath.Join(kept, "in a file")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("left: %v", err)
	}
}
