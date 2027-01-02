package cluster

import (
	"maps"
	"net/http"
	"os"
	"path/filepath"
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

// movedZone is a zone whose server asgard is lost and comes back. From back on
// the process is asgard. Its clean-ups run once the queue does.
type movedZone struct {
	*zone
	c *Cluster
}

func newMovedZone(t *testing.T, platform string) *movedZone {
	z := newZone(t, platform)
	if platform == model.PlatformDocker { // named for the space, and one that all have
		z.template.Job = "image: debian:13\nvolumes:\n  - ${{ .space.name }}-home:/home\n  - common:/common\n"
		z.template.Volumes = "volumes:\n  ${{ .space.name }}-home:\n  common:\n"
		z.save(z.template)
	}
	c := service.GetContainerService().(*nodeSpaces).cluster
	c.spaceCleanupBusy, c.spaceCleanupQ = map[string]bool{}, make(chan *spaceCleanupTask, 4)
	return &movedZone{z, c}
}

func (z *movedZone) back() {
	z.mu.Lock()
	z.become(z.asgard)
	z.t.Cleanup(func() { z.become(z.sakura); z.mu.Unlock() })
}

// settled waits for the clean-ups to end.
func (z *movedZone) settled() {
	z.t.Helper()
	z.wait("the clean-up to end", func() bool {
		z.c.spaceCleanupMux.Lock()
		defer z.c.spaceCleanupMux.Unlock()
		return len(z.c.spaceCleanupBusy) == 0
	})
}

// start starts a space on asgard, by asking it or as it.
func (z *movedZone) start(space *model.Space) *model.Space {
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
func (z *movedZone) moved(space *model.Space, to string) *model.Space {
	z.t.Helper()
	old := z.stored(space.Id)
	if code, body := z.move(old, to); code != http.StatusOK {
		z.t.Fatalf("move: %d %s", code, body)
	}
	moved := z.stored(space.Id)
	if len(moved.VolumeData) != len(moved.VolumeData.Moved()) || moved.ContainerId != "" {
		z.t.Fatalf("moved with container %q and volumes %v", moved.ContainerId, moved.VolumeData)
	}
	z.save(old)
	return moved
}

func (z *movedZone) merge(space model.Space, change func(*model.Space)) *model.Space {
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

func (z *movedZone) comesTo(when string, running int, stored ...string) {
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

func remove(space *model.Space) {
	space.IsDeleted, space.Name = true, space.Id
}

// A lost server that comes back removes what it has of a space that was moved
// off it, unless the space is back and uses it, or another does.
func TestMovedOffLostServer(t *testing.T) {
	for _, platform := range []string{model.PlatformDocker, model.PlatformKvm} {
		ready := func(t *testing.T) (z *movedZone, space, moved *model.Space, stored []string) {
			z = newMovedZone(t, platform)
			space = z.start(z.space())
			moved = z.moved(space, z.lose("offline", "docker,kvm"))
			z.back()
			if platform == model.PlatformKvm {
				return z, space, moved, []string{z.user.Username + "-" + space.Name}
			}
			return z, space, moved, []string{space.Name + "-home", "common"}
		}

		t.Run(platform+"/back", func(t *testing.T) {
			z, _, moved, _ := ready(t)
			go z.c.runSpaceCleanupQueue()
			z.merge(*moved, nil)
			z.settled()
			z.comesTo("back", 0)
		})
		t.Run(platform+"/deleted while down", func(t *testing.T) {
			z, _, moved, _ := ready(t)
			go z.c.runSpaceCleanupQueue()
			z.merge(*moved, remove)
			z.settled()
			z.comesTo("back", 0)
		})
		t.Run(platform+"/moved back", func(t *testing.T) {
			z, _, moved, stored := ready(t)
			moved = z.merge(*moved, nil)
			back := z.merge(*moved, func(s *model.Space) { s.NodeId = z.asgardId })
			z.comesTo("not cleaned up yet", 1, stored...)
			go z.c.runSpaceCleanupQueue()
			z.settled()
			z.comesTo("cleaned up", 0)
			z.start(back)
			z.comesTo("started anew", 1, stored...)
		})
		t.Run(platform+"/moved back at once", func(t *testing.T) {
			z, space, moved, stored := ready(t)
			go z.c.runSpaceCleanupQueue()
			z.merge(*moved, func(s *model.Space) { s.NodeId = z.asgardId })
			now := z.stored(space.Id)
			if now.ContainerId != space.ContainerId || !maps.Equal(now.VolumeData, space.VolumeData) {
				t.Errorf("has %q and %v, had %q and %v", now.ContainerId, now.VolumeData, space.ContainerId, space.VolumeData)
			}
			z.comesTo("stopped", 0, stored...)
			z.start(now)
			z.comesTo("started", 1, stored...)
		})
		// The clean-up has begun when the space comes back and is started,
		// which waits for it: neither gets in the other's way.
		t.Run(platform+"/started during the clean-up", func(t *testing.T) {
			z, _, moved, stored := ready(t)
			if platform == model.PlatformKvm {
				t.Skip("its virsh doesn't wait")
			}
			z.asgard.mu.Lock() // its Docker doesn't answer
			moved = z.merge(*moved, nil)
			go z.c.runSpaceCleanupQueue()
			time.Sleep(200 * time.Millisecond)
			back := z.merge(*moved, func(s *model.Space) { s.NodeId = z.asgardId })
			started := make(chan error, 1)
			go func() { started <- z.atAsgard.StartSpace(back, z.template, z.user) }()
			time.Sleep(200 * time.Millisecond)
			if z.stored(back.Id).IsPending {
				t.Error("the start didn't wait")
			}
			z.asgard.mu.Unlock()
			if err := <-started; err != nil {
				t.Fatal(err)
			}
			z.wait("the space to run", func() bool { return z.stored(back.Id).IsDeployed })
			z.settled()
			z.comesTo("started", 1, stored...)
		})
		t.Run(platform+"/started before the clean-up", func(t *testing.T) {
			z, _, moved, stored := ready(t)
			moved = z.merge(*moved, nil)
			back := z.merge(*moved, func(s *model.Space) { s.NodeId = z.asgardId })
			if platform == model.PlatformDocker { // its old container has gone
				z.asgard.mu.Lock()
				clear(z.asgard.containers)
				z.asgard.mu.Unlock()
			} else if err := os.WriteFile(filepath.Join(z.asgard.virt, stored[0]+".state"), []byte("shut off\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			z.start(back)
			go z.c.runSpaceCleanupQueue()
			z.settled()
			z.comesTo("in use", 1, stored...)
		})
	}

	// The VM goes on elsewhere from the disk both servers reach.
	t.Run("kvm on shared storage", func(t *testing.T) {
		local := container.LocalDisk
		t.Cleanup(func() { container.LocalDisk = local })
		container.LocalDisk = func(string) (bool, error) { return false, nil }
		z := newMovedZone(t, model.PlatformKvm)
		space := z.start(z.space())
		moved := z.moved(space, z.lose("offline", "docker,kvm"))
		z.back()
		go z.c.runSpaceCleanupQueue()
		z.merge(*moved, nil)
		z.settled()
		z.comesTo("back", 0, space.ContainerId)
		if states, _ := filepath.Glob(filepath.Join(z.asgard.virt, "*.state")); len(states) != 0 {
			t.Errorf("still defined: %v", states)
		}
	})

	t.Run("a volume and VM of others", func(t *testing.T) {
		z := newMovedZone(t, model.PlatformDocker)
		space, here := z.start(z.space()), z.start(z.space())
		moved := z.moved(space, z.lose("offline", "docker"))
		z.back()
		go z.c.runSpaceCleanupQueue()
		z.merge(*moved, nil)
		z.comesTo("back", 1, here.Name+"-home", "common")

		kvm := newMovedZone(t, model.PlatformKvm)
		space, here = kvm.start(kvm.space()), kvm.space()
		here.ContainerId = space.ContainerId
		kvm.save(here)
		own, err := service.OwnVolumes(space)
		if err != nil || own.ContainerId != "" || space.ContainerId == "" {
			t.Errorf("has the VM of another space: %+v, %v", own, err)
		}
	})

	t.Run("a volume of another driver", func(t *testing.T) {
		z := newMovedZone(t, model.PlatformDocker)
		z.template.Job = "image: debian:13\nvolumes:\n  - mine:/mine\n  - its-other:/other\n"
		z.template.Volumes = "volumes:\n  mine:\n  its-other:\n    driver: other\n"
		z.save(z.template)
		moved := z.moved(z.start(z.space()), z.lose("offline", "docker"))
		z.back()
		go z.c.runSpaceCleanupQueue()
		z.merge(*moved, nil)
		z.settled()
		z.comesTo("back", 0, "its-other")
	})
}

// The version before marked spaces moved off a lost server: that is no volume.
func TestKeptNodeMarker(t *testing.T) {
	z := newMovedZone(t, model.PlatformDocker)
	z.back()
	var spaces []*model.Space
	for range 2 {
		space := z.space()
		space.VolumeData = model.VolumeDataMap{"kept:node:lost": {Id: "lost", Namespace: "_node", Type: "node"}}
		z.save(space)
		spaces = append(spaces, z.start(space))
	}
	z.comesTo("started", 2, spaces[0].Name+"-home", spaces[1].Name+"-home", "common")
	go z.c.runSpaceCleanupQueue()
	z.merge(*spaces[0], func(s *model.Space) { s.NodeId, s.ContainerId, s.VolumeData = "third", "", model.VolumeDataMap{} })
	z.comesTo("one moved", 1, spaces[1].Name+"-home", "common")
	z.atAsgard.DeleteSpace(spaces[1])
	z.comesTo("the other deleted", 0)
}
