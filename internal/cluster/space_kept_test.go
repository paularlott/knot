package cluster

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// keptZone is a zone whose server asgard is lost and comes back. From back on
// the process is asgard.
type keptZone struct {
	*zone
	c *Cluster
}

func newKeptZone(t *testing.T, platform string) *keptZone {
	z := newZone(t, platform)
	if platform == model.PlatformDocker { // named for the space, and one that all have
		z.template.Job = "image: debian:13\nvolumes:\n  - ${{ .space.name }}-home:/home\n  - common:/common\n"
		z.template.Volumes = "volumes:\n  ${{ .space.name }}-home:\n  common:\n"
		z.save(z.template)
	}
	c := service.GetContainerService().(*nodeSpaces).cluster
	c.spaceCleanupBusy, c.spaceCleanupQ = map[string]bool{}, make(chan *spaceCleanupTask, 4)
	go c.runSpaceCleanupQueue()
	return &keptZone{z, c}
}

func (z *keptZone) back() {
	z.mu.Lock()
	z.become(z.asgard)
	z.t.Cleanup(func() {
		time.Sleep(50 * time.Millisecond) // what goes on in the background ends
		z.wait("the clean-up to end", func() bool {
			z.c.spaceCleanupMux.Lock()
			defer z.c.spaceCleanupMux.Unlock()
			return len(z.c.spaceCleanupBusy) == 0
		})
		z.notes()
		z.become(z.sakura)
		z.mu.Unlock()
	})
}

// start starts a space on asgard, by asking it or as it.
func (z *keptZone) start(space *model.Space) *model.Space {
	z.t.Helper()
	at := service.GetContainerService()
	if node, _ := database.GetInstance().GetCfgValue("node_id"); node.Value == z.asgardId {
		at = z.atAsgard
	}
	if err := at.StartSpace(space, z.template, z.user); err != nil {
		z.t.Fatal(err)
	}
	z.wait("the space to run", func() bool { now := z.stored(space.Id); return now.IsDeployed && !now.IsPending })
	return z.stored(space.Id)
}

// moved returns the record of a space after the user has moved it off asgard,
// and puts the one asgard went down with back.
func (z *keptZone) moved(space *model.Space, to string) *model.Space {
	z.t.Helper()
	old := z.stored(space.Id)
	if code, body := z.move(old, to); code != http.StatusOK {
		z.t.Fatalf("move: %d %s", code, body)
	}
	moved := z.stored(space.Id)
	if !moved.VolumeData.KeptOn(z.asgardId) || len(moved.VolumeData) != 1 || moved.ContainerId != "" {
		z.t.Fatalf("moved with container %q and volumes %v", moved.ContainerId, moved.VolumeData)
	}
	z.save(old)
	return moved
}

func (z *keptZone) merge(space model.Space, change func(*model.Space)) *model.Space {
	z.t.Helper()
	space.VolumeData = maps.Clone(space.VolumeData)
	if change != nil {
		change(&space)
	}
	space.UpdatedAt = hlc.Now()
	if err := z.c.mergeSpaces([]*model.Space{&space}); err != nil {
		z.t.Fatal(err)
	}
	return &space
}

func (z *keptZone) comesTo(when string, running int, stored ...string) {
	z.t.Helper()
	stored = slices.Clone(stored)
	slices.Sort(stored)
	var r, s []string
	z.wait(when, func() bool {
		r, s = z.asgard.holds()
		for i, name := range s { // a VM's disk is known by its folder
			name = strings.TrimSuffix(name, "/disk.qcow2")
			s[i] = name[strings.LastIndex(name, "/")+1:]
		}
		slices.Sort(s)
		return len(r) == running && slices.Equal(s, stored)
	})
	if len(r) != running || !slices.Equal(s, stored) {
		z.t.Errorf("%s: asgard runs %v and stores %v, want %d and %v", when, r, s, running, stored)
	}
}

func (z *keptZone) notes() (ids []string) {
	z.t.Helper()
	kept, err := container.KeptSpaces()
	if err != nil {
		z.t.Fatal(err)
	}
	for _, space := range kept {
		ids = append(ids, space.Id)
	}
	return ids
}

func remove(space *model.Space) {
	space.IsDeleted, space.Name = true, space.Id
}

// A lost server that comes back stops what it has of a space that was moved
// off it, keeps its volumes or disk until the space is deleted, whenever and
// however it hears of either, and has the space use them if it moves back.
func TestKeptOnLostServer(t *testing.T) {
	for _, platform := range []string{model.PlatformDocker, model.PlatformKvm} {
		has := func(z *keptZone, space *model.Space) []string {
			if platform == model.PlatformKvm {
				return []string{z.user.Username + "-" + space.Name}
			}
			return []string{space.Name + "-home", "common"}
		}
		ready := func(t *testing.T) (*keptZone, *model.Space, *model.Space, []string) {
			z := newKeptZone(t, platform)
			space := z.start(z.space())
			moved := z.moved(space, z.lose("offline", "docker,kvm"))
			z.back()
			return z, space, moved, has(z, space)
		}

		t.Run(platform+"/deleted later", func(t *testing.T) {
			z, _, moved, stored := ready(t)
			z.merge(*moved, nil)
			z.comesTo("back", 0, stored...)
			moved = z.merge(*moved, func(s *model.Space) { s.IsDeployed = true; s.ContainerId = "elsewhere" })
			moved = z.merge(*moved, func(s *model.Space) { s.IsDeployed = false; s.Description = "changed" })
			z.atAsgard.CleanupOnBoot()
			z.comesTo("later", 0, stored...)
			z.merge(*moved, remove)
			z.comesTo("deleted", 0)
			z.wait("the note to go", func() bool { return len(z.notes()) == 0 })
		})
		t.Run(platform+"/deleted while down", func(t *testing.T) {
			z, _, moved, _ := ready(t)
			z.merge(*moved, remove)
			z.comesTo("back", 0)
		})
		t.Run(platform+"/deletion missed", func(t *testing.T) {
			z, _, moved, stored := ready(t)
			z.merge(*moved, nil)
			z.comesTo("back", 0, stored...)
			remove(moved)
			z.save(moved)
			z.atAsgard.CleanupOnBoot()
			z.comesTo("started again", 0)
		})
		t.Run(platform+"/moved on", func(t *testing.T) {
			z, _, moved, stored := ready(t)
			third := moved.NodeId
			moved = z.merge(*moved, func(s *model.Space) { s.VolumeData = s.VolumeData.Moved(third, true); s.NodeId = "fourth" })
			z.comesTo("back", 0, stored...)
			if !moved.VolumeData.KeptOn(third) || !moved.VolumeData.KeptOn(z.asgardId) {
				t.Errorf("kept on %v", moved.VolumeData)
			}
			moved = z.merge(*moved, func(s *model.Space) { s.VolumeData = s.VolumeData.Moved("fourth", false); s.NodeId = "fifth" })
			if len(moved.VolumeData) != 2 {
				t.Errorf("after a migration kept on %v", moved.VolumeData)
			}
			z.merge(*moved, remove)
			z.comesTo("deleted", 0)
		})
		for _, when := range []string{"while down", "later"} {
			t.Run(platform+"/moved back "+when, func(t *testing.T) {
				z, space, moved, stored := ready(t)
				if when == "later" {
					z.merge(*moved, nil)
					z.comesTo("back", 0, stored...)
				}
				back := z.merge(*moved, func(s *model.Space) { s.NodeId = z.asgardId })
				z.comesTo("moved back", 0, stored...)
				now := z.start(back)
				z.comesTo("started", 1, stored...)
				if now.VolumeData.KeptOn(z.asgardId) || len(z.notes()) != 0 {
					t.Errorf("still kept: %v, %v", now.VolumeData, z.notes())
				}
				if platform == model.PlatformKvm && now.ContainerId != space.ContainerId || !maps.Equal(now.VolumeData, space.VolumeData) {
					t.Errorf("has %q and %v, had %q and %v", now.ContainerId, now.VolumeData, space.ContainerId, space.VolumeData)
				}
				z.atAsgard.CleanupOnBoot()
				z.comesTo("in use", 1, stored...)
				z.atAsgard.DeleteSpace(now)
				z.comesTo("deleted", 0)
			})
		}
		t.Run(platform+"/moved back and deleted unstarted", func(t *testing.T) {
			z, _, moved, stored := ready(t)
			back := z.merge(*moved, func(s *model.Space) { s.NodeId = z.asgardId })
			z.comesTo("back", 0, stored...)
			z.atAsgard.DeleteSpace(back)
			z.comesTo("deleted", 0)
		})
		// Its name is free for another space, which gets nothing of it.
		t.Run(platform+"/renamed", func(t *testing.T) {
			z, space, moved, stored := ready(t)
			z.merge(*moved, nil)
			z.comesTo("back", 0, stored...)
			moved = z.merge(*moved, func(s *model.Space) { s.Name = "renamed" })

			other := z.space()
			other.Name = space.Name
			z.save(other)
			other = z.start(other)
			with := append(slices.Clone(stored), stored[0]+"-"+other.Id)
			z.comesTo("another by its name", 1, with...)

			now := z.start(z.merge(*moved, func(s *model.Space) { s.NodeId = z.asgardId }))
			z.comesTo("started", 2, with...)
			if platform == model.PlatformDocker && now.VolumeData["renamed-home"].Id != stored[0] || platform == model.PlatformKvm && now.ContainerId != stored[0] {
				t.Errorf("runs as %q with %v, want the %s it had", now.ContainerId, now.VolumeData, stored[0])
			}
			z.atAsgard.DeleteSpace(other)
			z.comesTo("the other deleted", 1, stored...)
			z.atAsgard.DeleteSpace(now)
			z.comesTo("deleted", 0)
		})
	}

	t.Run("runtime up later", func(t *testing.T) {
		z := newKeptZone(t, model.PlatformDocker)
		space := z.start(z.space())
		moved := z.moved(space, z.lose("gone", "docker"))
		z.back()
		z.asgard.fail(true)
		z.merge(*moved, nil)
		z.asgard.fail(false)
		z.comesTo("back", 0, space.Name+"-home", "common")
		z.asgard.fail(true)
		z.merge(*moved, remove)
		z.asgard.fail(false)
		z.comesTo("deleted", 0)
	})

	// Moved as its template allows, to a server chosen for it.
	t.Run("stopped", func(t *testing.T) {
		z := newKeptZone(t, model.PlatformDocker)
		z.template.AllowNodeMigration = true
		z.save(z.template)
		space := z.start(z.space())
		space.IsDeployed = false
		z.save(space)
		z.lose("offline", "docker")
		moved := z.moved(space, "")
		z.back()
		z.merge(*moved, nil)
		z.comesTo("back", 0, space.Name+"-home", "common")
	})

	// The last space to have a volume removes it, be it here or kept.
	t.Run("shared volume", func(t *testing.T) {
		z := newKeptZone(t, model.PlatformDocker)
		space, here := z.start(z.space()), z.start(z.space())
		moved := z.moved(space, z.lose("offline", "docker"))
		z.back()
		z.merge(*moved, nil)
		z.comesTo("back", 1, space.Name+"-home", here.Name+"-home", "common")
		z.atAsgard.DeleteSpace(here)
		z.comesTo("the one here deleted", 0, space.Name+"-home", "common")
		third := z.start(z.space())
		z.merge(*moved, remove)
		z.comesTo("the kept one deleted", 1, third.Name+"-home", "common")
		z.atAsgard.DeleteSpace(third)
		z.comesTo("all deleted", 0)
	})

	// What the template has come to name no more stays, for the user to find.
	t.Run("template changed", func(t *testing.T) {
		z := newKeptZone(t, model.PlatformDocker)
		space := z.start(z.space())
		moved := z.moved(space, z.lose("offline", "docker"))
		z.back()
		z.merge(*moved, nil)
		z.template.Job, z.template.Volumes = "image: debian:13\nvolumes:\n  - common:/common\n", "volumes:\n  common:\n"
		z.save(z.template)
		now := z.start(z.merge(*moved, func(s *model.Space) { s.NodeId = z.asgardId }))
		z.comesTo("started", 1, space.Name+"-home", "common")
		z.atAsgard.DeleteSpace(now)
		z.comesTo("deleted", 0)
	})
}
