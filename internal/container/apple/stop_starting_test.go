package apple

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A start given up while its image is pulled ends at once and runs nothing;
// one that isn't goes on once the image is there.
func TestStartGivenUp(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
cd "` + dir + `"
pull() { : > pulling; while [ ! -e release ]; do sleep 0.02; done; : > pulled; }
case "$1 $2" in
"image inspect") [ -e pulled ] || exit 1; echo "[]" ;;
"image pull") pull ;;
"run -d") [ -e pulled ] || pull; : > ran; echo made ;;
*) echo "not found"; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "container"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	has := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	db := database.GetInstance()
	t.Cleanup(func() { os.WriteFile(filepath.Join(dir, "release"), nil, 0644) })
	user := &model.User{Id: "u", Username: "u"}
	template := &model.Template{Id: "t", Platform: model.PlatformApple, Job: "image: some:latest"}

	for _, giveUp := range []bool{true, false} {
		os.Remove(filepath.Join(dir, "pulling"))
		id := uuid.NewString()
		space := &model.Space{Id: id, Name: id, UserId: "u", TemplateId: "t"}
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		if err := NewClient().CreateSpaceJob(user, template, space, nil); err != nil {
			t.Fatal(err)
		}
		for !has("pulling") {
			time.Sleep(time.Millisecond)
		}
		if giveUp {
			if underWay, gaveUp := container.GiveUpStart(id); !underWay || !gaveUp || has("ran") {
				t.Fatalf("under way %v, given up %v, ran %v", underWay, gaveUp, has("ran"))
			}
			if now, err := db.GetSpace(id); err != nil || !now.IsPending || now.StartFailed {
				t.Fatalf("the start recorded its end: %+v, %v", now, err)
			}
			continue
		}
		os.WriteFile(filepath.Join(dir, "release"), nil, 0644)
		for range 5000 {
			if now, _ := db.GetSpace(id); now.IsDeployed {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if now, err := db.GetSpace(id); err != nil || !now.IsDeployed || now.IsPending || now.ContainerId != "made" {
			t.Fatalf("%+v, %v", now, err)
		}
	}
}
