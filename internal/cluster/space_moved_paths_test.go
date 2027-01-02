package cluster

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// pathZone is a movedZone whose template has a folder named for the space on
// storage all servers have, and one on each server's own disk. In the test those
// are one folder too, which a server finds as the other left it.
type pathZone struct {
	*movedZone
	shared, own string // the folders they are in
	third       string
}

func newPathZone(t *testing.T) *pathZone {
	root := t.TempDir()
	z := &pathZone{movedZone: newMovedZone(t, model.PlatformDocker), shared: filepath.Join(root, "shared"), own: filepath.Join(root, "own")}
	local := container.LocalDisk
	t.Cleanup(func() { container.LocalDisk = local })
	container.LocalDisk = func(path string) (bool, error) {
		_, err := os.Stat(path)
		return err == nil && !strings.HasPrefix(path, z.shared), err
	}
	z.template.Job = "image: debian:13\n"
	z.template.Volumes = "paths:\n  - " + z.shared + "/${{ .space.name }}\n  - " + z.own + "/${{ .space.name }}\n"
	z.template.AllowNodeMigration = true
	z.save(z.template)
	return z
}

// at has the process be the server with the ID node.
func (z *pathZone) at(node string) {
	z.t.Helper()
	if node == z.asgardId {
		z.become(z.asgard)
	} else {
		z.become(z.sakura)
		if err := database.GetInstance().SaveCfgValue(&model.CfgValue{Name: "node_id", Value: node}); err != nil {
			z.t.Fatal(err)
		}
	}
}

// started returns a space that has been started at asgard and stopped, with a
// file in each of its folders.
func (z *pathZone) started() *model.Space {
	z.t.Helper()
	z.at(z.asgardId)
	space := z.run(z.space())
	for _, dir := range []string{z.shared, z.own} {
		z.write(filepath.Join(dir, space.Name))
	}
	return space
}

// run starts and stops a space on the server the process is.
func (z *pathZone) run(space *model.Space) *model.Space {
	z.t.Helper()
	if err := z.atAsgard.StartSpace(space, z.template, z.user); err != nil {
		z.t.Fatal(err)
	}
	z.wait("the space to run", func() bool { now := z.stored(space.Id); return now.IsDeployed && !now.IsPending })
	space = z.stored(space.Id)
	space.IsDeployed = false
	z.save(space)
	return space
}

// moveOff moves a space from asgard to the third server, and returns it. The
// server asked is asgard itself, or another with asgard alive or offline.
func (z *pathZone) moveOff(space *model.Space, how string) *model.Space {
	z.t.Helper()
	z.at("sakura")
	state := "alive"
	if how == "offline" {
		state = how
	}
	z.third = z.lose(state, "docker")
	if how == "itself" {
		z.at(z.asgardId)
	}
	if code, body := z.move(z.stored(space.Id), z.third); code != http.StatusOK {
		z.t.Fatalf("move: %d %s", code, body)
	}
	z.at(z.third)
	return z.stored(space.Id)
}

func (z *pathZone) write(dir string) {
	z.t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		z.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o644); err != nil {
		z.t.Fatal(err)
	}
}

func (z *pathZone) there(what, path string, want bool) {
	z.t.Helper()
	if _, err := os.Stat(path); (err == nil) != want {
		z.t.Errorf("%s: %s is there: %v, want %v", what, path, err == nil, want)
	}
}

func (z *pathZone) rename(space *model.Space, name string) *model.Space {
	z.t.Helper()
	space.Name = name
	if err := service.GetSpaceService().UpdateSpace(space, z.user); err != nil {
		z.t.Fatal(err)
	}
	return z.stored(space.Id)
}

func (z *pathZone) delete(space *model.Space) {
	z.t.Helper()
	if code, body := z.ask(api.HandleDeleteSpace, z.user, "space_id", space.Id, nil); code != http.StatusOK {
		z.t.Fatalf("delete: %d %s", code, body)
	}
	z.wait("the space to go", func() bool { return z.stored(space.Id).IsDeleted })
}

// uses checks the folder the space's template calls by its name in dir.
func (z *pathZone) uses(space *model.Space, dir, want string) {
	z.t.Helper()
	if got := z.stored(space.Id).VolumeData[filepath.Join(dir, space.Name)].Id; got != filepath.Join(dir, want) {
		z.t.Errorf("uses %q in %s, want %q", got, dir, want)
	}
}

// What a space has on storage its servers share stays its own when it moves,
// whatever happens before it starts again. What was on the old server's disk
// doesn't come along, and what the new one has there isn't the space's.
func TestMovedSpaceKeepsSharedPaths(t *testing.T) {
	for _, how := range []string{"itself", "another", "offline"} {
		t.Run(how+"/deleted before it starts", func(t *testing.T) {
			z := newPathZone(t)
			space := z.moveOff(z.started(), how)
			z.delete(space)
			z.there("deleted", filepath.Join(z.shared, space.Name), false)
			z.there("deleted", filepath.Join(z.own, space.Name, "file"), true)
		})
		t.Run(how+"/renamed before it starts", func(t *testing.T) {
			z := newPathZone(t)
			space := z.moveOff(z.started(), how)
			old := space.Name
			space = z.run(z.rename(space, old+"-new"))
			z.uses(space, z.shared, old)
			z.uses(space, z.own, space.Name)
			z.there("started", filepath.Join(z.shared, old, "file"), true)
			z.there("started", filepath.Join(z.shared, space.Name), false)
			z.delete(space)
			z.there("deleted", filepath.Join(z.shared, old), false)
			z.there("deleted", filepath.Join(z.own, space.Name), false)
			z.there("deleted", filepath.Join(z.own, old, "file"), true)
		})
		t.Run(how+"/renamed before the move", func(t *testing.T) {
			z := newPathZone(t)
			space := z.started()
			old := space.Name
			space = z.run(z.moveOff(z.rename(space, old+"-new"), how))
			z.uses(space, z.shared, old)
			z.uses(space, z.own, space.Name)
		})
		t.Run(how+"/owner renamed before it starts", func(t *testing.T) {
			z := newPathZone(t)
			z.template.Volumes = "paths:\n  - " + z.shared + "/${{ .user.username }}\n"
			z.save(z.template)
			z.at(z.asgardId)
			space := z.moveOff(z.run(z.space()), how)
			old, user := *z.user, *z.user
			user.Username += "-new"
			if err := service.SaveRenamedUser(&old, &user, func() error { z.save(&user); return nil }); err != nil {
				t.Fatal(err)
			}
			z.user = &user
			z.run(z.stored(space.Id))
			if got := z.stored(space.Id).VolumeData[filepath.Join(z.shared, user.Username)].Id; got != filepath.Join(z.shared, old.Username) {
				t.Errorf("uses %q", got)
			}
		})
	}

	// The new server has another disk where the old one had the shared storage
	t.Run("storage the new server lacks", func(t *testing.T) {
		z := newPathZone(t)
		first, second := z.started(), z.started()
		for _, space := range []*model.Space{first, second} {
			z.moveOff(space, "another")
		}
		container.LocalDisk = func(path string) (bool, error) { _, err := os.Stat(path); return err == nil, err }
		z.delete(z.stored(first.Id))
		z.there("deleted", filepath.Join(z.shared, first.Name, "file"), true)

		old := second.Name
		second = z.run(z.rename(z.stored(second.Id), old+"-new"))
		z.uses(second, z.shared, second.Name)
		z.delete(second)
		z.there("deleted", filepath.Join(z.shared, second.Name), false)
		z.there("deleted", filepath.Join(z.shared, old, "file"), true)
	})

	// Its first start failed once it had folders
	t.Run("never started", func(t *testing.T) {
		z := newPathZone(t)
		space := z.started()
		space.TemplateHash, space.ContainerId = "", ""
		z.save(space)
		space = z.moveOff(space, "itself")
		z.delete(space)
		z.there("deleted", filepath.Join(z.shared, space.Name), false)
		z.there("deleted", filepath.Join(z.own, space.Name, "file"), true)
	})

	// Started by an earlier version, and moved by the server that has it
	t.Run("from an earlier version", func(t *testing.T) {
		z := newPathZone(t)
		space := z.started()
		for key, data := range space.VolumeData {
			space.VolumeData[key] = model.SpaceVolume{Id: data.Id, Namespace: data.Namespace, Type: data.Type}
		}
		z.save(space)
		space = z.moveOff(space, "itself")
		z.delete(space)
		z.there("deleted", filepath.Join(z.shared, space.Name), false)
		z.there("deleted", filepath.Join(z.own, space.Name, "file"), true)
	})
}

// The old server hears of the move, or of that and the move back, and removes
// only what was on its own disk.
func TestMovedSharedPathsCleanUp(t *testing.T) {
	ready := func(t *testing.T) (z *pathZone, old, moved *model.Space) {
		z = newPathZone(t)
		old = z.started()
		moved = z.moveOff(old, "another")
		z.at(z.asgardId)
		z.save(old)
		return z, old, moved
	}

	t.Run("moved", func(t *testing.T) {
		z, old, moved := ready(t)
		go z.c.runSpaceCleanupQueue()
		z.merge(*moved, nil)
		z.settled()
		z.there("cleaned up", filepath.Join(z.shared, old.Name, "file"), true)
		z.there("cleaned up", filepath.Join(z.own, old.Name), false)
		z.comesTo("cleaned up", 0)
	})
	t.Run("back before the clean-up", func(t *testing.T) {
		z, old, moved := ready(t)
		moved = z.merge(*moved, nil)
		z.merge(*moved, func(s *model.Space) { s.NodeId = z.asgardId })
		go z.c.runSpaceCleanupQueue()
		z.settled()
		z.there("cleaned up", filepath.Join(z.shared, old.Name, "file"), true)
		z.there("cleaned up", filepath.Join(z.own, old.Name), false)
		z.comesTo("cleaned up", 0)
		z.uses(old, z.shared, old.Name)
	})
	t.Run("back at once, renamed", func(t *testing.T) {
		z, old, moved := ready(t)
		go z.c.runSpaceCleanupQueue()
		name := old.Name + "-new"
		z.merge(*moved, func(s *model.Space) {
			data := s.VolumeData[filepath.Join(z.shared, old.Name)]
			s.NodeId, s.Name = z.asgardId, name
			s.VolumeData = model.VolumeDataMap{filepath.Join(z.shared, name): data}
		})
		now := z.stored(old.Id)
		if now.ContainerId != old.ContainerId || len(now.VolumeData) != 2 {
			t.Errorf("has %q and %v, had %q and %v", now.ContainerId, now.VolumeData, old.ContainerId, old.VolumeData)
		}
		now = z.run(now)
		z.uses(now, z.shared, old.Name)
		z.uses(now, z.own, old.Name)
		z.delete(now)
		z.there("deleted", filepath.Join(z.shared, old.Name), false)
		z.there("deleted", filepath.Join(z.own, old.Name), false)
	})
}
