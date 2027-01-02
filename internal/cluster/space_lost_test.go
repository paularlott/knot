package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// lostTransport is the zone's with a third server, and asgard in a state.
type lostTransport struct {
	*nodesTransport
	third *gossip.Node
	gone  bool
}

func (l *lostTransport) Nodes() []*gossip.Node {
	if l.gone {
		return []*gossip.Node{l.third}
	}
	return []*gossip.Node{l.node, l.third}
}

func (l *lostTransport) GetNodeByIDString(id string) *gossip.Node {
	if id == l.third.ID.String() {
		return l.third
	}
	if l.gone {
		return nil
	}
	return l.nodesTransport.GetNodeByIDString(id)
}

func (*lostTransport) GossipVolume(*model.Volume)       {}
func (*lostTransport) EnqueueSpaceCleanup(*model.Space) {}

// lose puts asgard in a state, "alive", "offline" or "gone", and returns the
// id of a third server that is alive, with the runtimes given.
func (z *zone) lose(state, runtimes string) string {
	third := gossip.NewTestNode(gossip.NodeID(uuid.New()), "", map[string]string{"hostname": "third", "zone": "here", "runtimes": runtimes})
	if state != "alive" {
		z.transport.node = &gossip.Node{ID: z.transport.node.ID, Metadata: z.transport.node.Metadata}
	}
	service.SetTransport(&lostTransport{nodesTransport: z.transport, third: third, gone: state == "gone"})
	return third.ID.String()
}

func (z *zone) ask(handler http.HandlerFunc, user *model.User, key, value string, body any) (int, string) {
	z.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		z.t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue(key, value)
	w := httptest.NewRecorder()
	handler(w, r.WithContext(context.WithValue(r.Context(), "user", user)))
	return w.Code, w.Body.String()
}

func (z *zone) move(space *model.Space, to string) (int, string) {
	z.t.Helper()
	return z.ask(api.HandleUpdateSpace, z.user, "space_id", space.Id, &apiclient.SpaceRequest{
		Name: space.Name, TemplateId: space.TemplateId, UserId: space.UserId, Shell: "bash", SelectedNodeId: to, Stack: space.Stack,
	})
}

func (z *zone) save(value any) {
	z.t.Helper()
	db := database.GetInstance()
	var err error
	switch v := value.(type) {
	case *model.Space:
		err = db.SaveSpace(v, nil)
	case *model.Template:
		err = db.SaveTemplate(v, nil)
	case *model.User:
		err = db.SaveUser(v, nil)
	case *model.Volume:
		err = db.SaveVolume(v, nil)
	}
	if err != nil {
		z.t.Fatal(err)
	}
}

// A space may leave a server that is offline or gone whatever its template
// and record say, and one that is alive only as the template allows.
func TestMoveSpaceFromLostServer(t *testing.T) {
	records := map[string]func(*model.Space){
		"never started": func(s *model.Space) { s.TemplateHash = "" },
		"stopped":       func(*model.Space) {},
		"running":       func(s *model.Space) { s.IsDeployed = true },
		"starting":      func(s *model.Space) { s.IsPending = true },
		"stopping":      func(s *model.Space) { s.IsDeployed, s.IsPending = true, true },
	}
	for _, platform := range []string{model.PlatformDocker, model.PlatformKvm} {
		z := newZone(t, platform)
		for _, state := range []string{"alive", "offline", "gone"} {
			third := z.lose(state, "docker,kvm")
			for _, migration := range []bool{false, true} {
				z.template.AllowNodeMigration = migration
				z.save(z.template)
				for record, edit := range records {
					t.Run(strings.Join([]string{platform, state, map[bool]string{true: "migration", false: "no migration"}[migration], record}, "/"), func(t *testing.T) {
						space := z.space()
						space.TemplateHash, space.ContainerId = "hash", "old"
						space.VolumeData = model.VolumeDataMap{"home": {Id: "home"}}
						edit(space)
						z.save(space)

						want := state != "alive" || (platform == model.PlatformDocker && (record == "never started" || (migration && record == "stopped")))
						code, body := z.move(space, third)
						now := z.stored(space.Id)
						if !want {
							if platform == model.PlatformDocker && code != http.StatusLocked {
								t.Errorf("got %d %s, want 423", code, body)
							}
							if now.NodeId != z.asgardId || now.ContainerId != "old" || now.IsDeployed != space.IsDeployed || now.IsPending != space.IsPending {
								t.Errorf("the space changed: %+v", now)
							}
							return
						}
						if code != http.StatusOK || now.NodeId != third {
							t.Fatalf("got %d %s, the space is on %s", code, body, now.NodeId)
						}
						if now.IsDeployed || now.IsPending {
							t.Errorf("the moved space is deployed %v, pending %v", now.IsDeployed, now.IsPending)
						}
						if state != "alive" && (now.ContainerId != "" || len(now.VolumeData) != 0) {
							t.Errorf("the moved space keeps container %q and volumes %v", now.ContainerId, now.VolumeData)
						}
					})
				}
			}
			if state != "alive" {
				// Not on its own, to a server that can't run it, or while it
				// is being deleted.
				space := z.space()
				space.TemplateHash, space.IsDeployed = "hash", true
				z.save(space)
				z.move(space, "")
				if now := z.stored(space.Id); now.NodeId != z.asgardId || !now.IsDeployed {
					t.Errorf("%s, %s: moved though no server was named", platform, state)
				}
				if code, _ := z.move(space, z.lose(state, "podman")); code != http.StatusBadRequest {
					t.Errorf("%s, %s: got %d for a server without the runtime", platform, state, code)
				}
				third = z.lose(state, "docker,kvm")
				space.IsDeleting = true
				z.save(space)
				z.move(space, third)
				if now := z.stored(space.Id); now.NodeId != z.asgardId {
					t.Errorf("%s, %s: moved while being deleted", platform, state)
				}
			}
		}
	}
}

// Starting or restarting a space on a lost server says what to do, whichever
// way it is asked for, and only to those who may see the space.
func TestStartOnLostServer(t *testing.T) {
	const todo = ": wait for it to come back, or edit the space to choose another server, where it starts without what was on its volumes"
	z := newZone(t, model.PlatformDocker)
	other := &model.User{Id: uuid.NewString(), Username: "o" + uuid.NewString()[:8], Email: uuid.NewString() + "@example.com", Active: true}
	z.save(other)
	for state, where := range map[string]string{
		"offline": "the space is on server asgard, which is offline",
		"gone":    "the space is on server " + z.asgardId + ", which is no longer in the cluster",
	} {
		z.lose(state, "docker")
		for name, edit := range map[string]func(*model.Space){
			"stopped":  func(*model.Space) {},
			"starting": func(s *model.Space) { s.IsPending = true },
			"running":  func(s *model.Space) { s.IsDeployed = true },
		} {
			space := z.space()
			space.Stack = "st" + uuid.NewString()[:8]
			edit(space)
			z.save(space)
			asks := map[string]func() (int, string){
				"start":   func() (int, string) { return z.ask(api.HandleSpaceStart, z.user, "space_id", space.Id, nil) },
				"restart": func() (int, string) { return z.ask(api.HandleSpaceRestart, z.user, "space_id", space.Id, nil) },
			}
			if name != "running" { // a stack leaves what runs
				asks["stack start"] = func() (int, string) { return z.ask(api.HandleStackStart, z.user, "stack_name", space.Stack, nil) }
			}
			for what, ask := range asks {
				if code, body := ask(); code != http.StatusLocked || !strings.Contains(body, where+todo) {
					t.Errorf("%s, %s, %s: got %d %s", state, name, what, code, body)
				}
			}
			if code, body := z.ask(api.HandleSpaceStart, other, "space_id", space.Id, nil); code == http.StatusOK || code == http.StatusLocked || strings.Contains(body, "asgard") {
				t.Errorf("another user: got %d %s", code, body)
			}
		}
	}
}

// A delete that the lost server had begun may be asked for again, and nothing
// is removed here for it.
func TestDeleteLeftByLostServer(t *testing.T) {
	for _, platform := range []string{model.PlatformDocker, model.PlatformKvm} {
		z := newZone(t, platform)
		space := z.space()
		space.IsDeleting = true
		z.save(space)
		z.server.Close()
		z.lose("offline", "docker,kvm")
		if code, body := z.ask(api.HandleDeleteSpace, z.user, "space_id", space.Id, nil); code != http.StatusOK {
			t.Errorf("%s: got %d %s", platform, code, body)
		}
		z.wait("the space to go", func() bool { return z.stored(space.Id).IsDeleted })
		z.has(platform+" deleted", 0, 0)
	}
}

// A volume marked in use on a lost server can be freed, and is not touched here.
func TestVolumeOnLostServer(t *testing.T) {
	z := newZone(t, model.PlatformDocker)
	volume := model.NewVolume("v"+uuid.NewString()[:8], "volumes:\n  data:\n", z.user.Id, model.PlatformDocker)
	volume.NodeId, volume.Zone, volume.Active = z.asgardId, "here", true
	z.save(volume)
	z.lose("offline", "docker")
	if code, body := z.ask(api.HandleVolumeStop, z.user, "volume_id", volume.Id, nil); code != http.StatusOK {
		t.Fatalf("stop: got %d %s", code, body)
	}
	if now, err := database.GetInstance().GetVolume(volume.Id); err != nil || now.Active {
		t.Errorf("the volume is still active: %v", err)
	}
	code, body := z.ask(api.HandleVolumeStart, z.user, "volume_id", volume.Id, nil)
	if code != http.StatusLocked || !strings.Contains(body, "the volume is on server asgard, which is offline") {
		t.Errorf("start: got %d %s", code, body)
	}
	z.has("volume", 0, 0)
}

// A server removes its copy of a space that migrated from it, trying
// again until its runtime is up, but not of one moved back to it meanwhile.
func TestLostServerBack(t *testing.T) {
	wait := spaceCleanupRetry
	spaceCleanupRetry = 50 * time.Millisecond
	t.Cleanup(func() { spaceCleanupRetry = wait })
	for _, platform := range []string{model.PlatformDocker, model.PlatformKvm} {
		for _, late := range []string{"", "runtime up later", "moved back"} {
			if late != "" && platform == model.PlatformKvm {
				continue
			}
			t.Run(platform+" "+late, func(t *testing.T) {
				z := newZone(t, platform)
				c := service.GetContainerService().(*nodeSpaces).cluster
				c.spaceCleanupBusy, c.spaceCleanupQ = map[string]bool{}, make(chan *spaceCleanupTask, 4)
				go c.runSpaceCleanupQueue()
				space := z.space()
				if err := service.GetContainerService().StartSpace(space, z.template, z.user); err != nil {
					t.Fatal(err)
				}
				z.has("started", 1, 1)

				old := z.stored(space.Id)
				moved := *old
				moved.NodeId, moved.ContainerId, moved.VolumeData = z.lose("offline", "docker,kvm"), "", model.VolumeDataMap{}
				moved.IsDeployed, moved.IsPending, moved.UpdatedAt = false, false, hlc.Now()

				z.mu.Lock()
				defer z.mu.Unlock()
				z.become(z.asgard)
				defer z.become(z.sakura)
				if late != "" {
					z.asgard.fail(true)
				}
				if err := c.mergeSpaces([]*model.Space{&moved}); err != nil {
					t.Fatal(err)
				}
				if late != "" {
					time.Sleep(3 * spaceCleanupRetry)
					if late == "moved back" {
						z.save(old)
						time.Sleep(3 * spaceCleanupRetry) // past a try that hasn't seen it
					}
					z.asgard.fail(false)
				}
				z.wait("the clean-up to end", func() bool {
					c.spaceCleanupMux.Lock()
					defer c.spaceCleanupMux.Unlock()
					return len(c.spaceCleanupBusy) == 0
				})
				want := 0
				if late == "moved back" {
					want = 1
				}
				z.has("back", want, want)
			})
		}
	}
}

// A pool with a member that was starting on a lost server starts the others.
func TestPoolMemberStartingOnLostServer(t *testing.T) {
	z := newZone(t, model.PlatformDocker)
	own := &recorder{}
	service.GetContainerService().(*nodeSpaces).Container = own
	z.lose("offline", "docker")
	db := database.GetInstance()
	pool := &model.PoolDefinition{Id: uuid.NewString(), Name: "p" + uuid.NewString()[:8], TemplateId: z.template.Id, CreatedUserId: z.user.Id, DesiredCount: 2, Active: true, Zone: "here"}
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeletePoolDefinition(pool) })
	for i, node := range []string{z.asgardId, "sakura"} {
		member := z.space()
		member.PoolId, member.NodeId, member.IsPending = pool.Id, node, i == 0
		z.save(member)
		t.Cleanup(func() { db.DeleteSpace(member) })
	}
	if err := service.GetPoolService().SweepOnce(); err != nil {
		t.Fatal(err)
	}
	z.wait("the other member's start", func() bool { own.mu.Lock(); defer own.mu.Unlock(); return slices.Equal(own.calls, []string{"start"}) })
}
