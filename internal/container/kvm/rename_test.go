package kvm

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A renamed space keeps its machine, and a space that takes the old name gets
// its own rather than booting that one's disk.
func TestSpaceDomainAfterRename(t *testing.T) {
	images := t.TempDir()
	dbDir, err := os.MkdirTemp("", "knot-kvm-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dbDir) })
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: dbDir},
		KVM:      config.KVMConfig{ImagesPath: images},
	})
	db := database.GetInstance()
	create := func(name, node, domain string) *model.Space {
		space := model.NewSpace(name, "", "user", "tmpl", "bash", &[]model.AltNameEntry{}, "", "", nil)
		space.NodeId, space.ContainerId = node, domain
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(space) })
		return space
	}
	want := func(space *model.Space, domain, wanted string) {
		t.Helper()
		if got, err := spaceDomain(space, domain); err != nil || got != wanted {
			t.Errorf("spaceDomain(%s, %s) = %s, %v, want %s", space.Name, domain, got, err, wanted)
		}
	}

	first := create("new", "n1", "admin-old")
	os.Mkdir(filepath.Join(images, "admin-old"), 0755)
	if err := os.WriteFile(filepath.Join(images, "admin-old", "disk.qcow2"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	want(first, "admin-new", "admin-old")
	want(first, "admin-old", "admin-old")
	want(first, "renamed-new", "admin-old") // its owner's username changed

	second := create("old", "n1", "")
	want(second, "admin-old", "admin-old-"+second.Id)
	want(create("old2", "n2", ""), "admin-old", "admin-old")
	want(create("fresh", "n1", ""), "admin-fresh", "admin-fresh")
	// What it ran as has no machine here, as after a move.
	want(create("moved", "n1", "admin-gone"), "admin-moved", "admin-moved")

	first.IsDeleted, first.Name = true, first.Id
	if err := db.SaveSpace(first, nil); err != nil {
		t.Fatal(err)
	}
	want(second, "admin-old", "admin-old")
}
