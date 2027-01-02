package apple

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// fakeContainer stands in for Apple's container command, keeping each volume as
// a file in the folder it returns.
func fakeContainer(t *testing.T) string {
	t.Helper()
	bin, volumes := t.TempDir(), t.TempDir()
	script := `#!/bin/sh
[ "$1" = volume ] || exit 1
for name; do :; done
case "$2" in
create) [ -e "` + volumes + `/$name" ] && exit 1; : > "` + volumes + `/$name" ;;
inspect) [ -e "` + volumes + `/$name" ] || { echo "volume not found"; exit 1; } ;;
rm) rm "` + volumes + `/$name" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "container"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	return volumes
}

func TestRenamedSpaceKeepsItsVolumes(t *testing.T) {
	volumes := fakeContainer(t)
	dbDir, err := os.MkdirTemp("", "knot-apple-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dbDir) })
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: dbDir}})
	model.SetRoleCache(nil)
	db := database.GetInstance()
	user := &model.User{Id: "user-admin", Username: "admin", Email: "a@example.com", Active: true, Roles: []string{model.RoleAdminUUID}}
	template := &model.Template{Id: "tmpl", Name: "t", Platform: model.PlatformApple, Active: true, Volumes: "volumes:\n  ${{ .space.name }}-configs:\n"}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	client := NewClient()
	create := func(name string) string {
		space := model.NewSpace(name, "", user.Id, template.Id, "bash", &[]model.AltNameEntry{}, "", "", nil)
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(space) })
		return space.Id
	}
	get := func(id string) *model.Space {
		space, err := db.GetSpace(id)
		if err != nil {
			t.Fatal(err)
		}
		return space
	}
	start := func(id string) {
		t.Helper()
		if err := client.CreateSpaceVolumes(user, template, get(id), nil); err != nil {
			t.Fatal(err)
		}
	}
	want := func(names ...string) {
		t.Helper()
		var got []string
		entries, _ := os.ReadDir(volumes)
		for _, entry := range entries {
			got = append(got, entry.Name())
		}
		if !slices.Equal(got, names) {
			t.Fatalf("volumes = %v, want %v", got, names)
		}
	}

	first := create("old")
	start(first)
	space := get(first)
	space.Name = "new"
	if err := service.GetSpaceService().UpdateSpace(space, user); err != nil {
		t.Fatal(err)
	}
	start(first)
	want("old-configs")

	second := create("old")
	start(second)
	want("old-configs", "old-configs-"+second)
	if err := client.DeleteSpaceVolumes(get(second)); err != nil {
		t.Fatal(err)
	}
	want("old-configs")

	// Dropped from the template, or the space cleaned up after a move.
	if err := client.CleanupSpaceArtifacts(get(first)); err != nil {
		t.Fatal(err)
	}
	want()

	// Renamed by a version that didn't match the volumes to the name.
	legacy := create("before")
	start(legacy)
	space = get(legacy)
	space.Name = "after"
	if err := db.SaveSpace(space, []string{"Name"}); err != nil {
		t.Fatal(err)
	}
	start(legacy)
	want("before-configs")
	if got := get(legacy).VolumeData["after-configs"].Id; got != "before-configs" {
		t.Errorf("volume data = %v", get(legacy).VolumeData)
	}

	// A volume another space has as well goes with the last of them.
	other := create("other")
	space = get(other)
	space.VolumeData = get(legacy).VolumeData
	if err := db.SaveSpace(space, []string{"VolumeData"}); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{legacy, other} {
		if err := client.DeleteSpaceVolumes(get(id)); err != nil {
			t.Fatal(err)
		}
		want([]string{"before-configs"}[i:]...)
	}

	// So does a folder on storage that servers share.
	local := container.LocalDisk
	t.Cleanup(func() { container.LocalDisk = local })
	container.LocalDisk = func(string) (bool, error) { return false, nil }
	folder := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for node, id := range map[string]string{"here": legacy, "there": other} {
		space = get(id)
		space.NodeId = node
		space.VolumeData = model.VolumeDataMap{folder: {Id: folder, Namespace: "_path", Type: "path"}}
		if err := db.SaveSpace(space, []string{"NodeId", "VolumeData"}); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{legacy, other} {
		if err := client.DeleteSpaceVolumes(get(id)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(folder); (err == nil) != (i == 0) {
			t.Errorf("after %d of the spaces that have the folder: %v", i+1, err)
		}
	}

	// A bind of a volume the template doesn't declare is its fault.
	template.Job = "image: test\nvolumes:\n  - data:/data\n"
	if err := client.CreateSpaceJob(user, template, get(first), nil); !service.IsStartRefused(err) {
		t.Errorf("err = %v", err)
	}
}
