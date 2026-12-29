package cluster

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceusage"
	"github.com/paularlott/knot/internal/sse"
)

// keysService records the shares each space's agent is sent the SSH keys of,
// after send, which may block as an agent that doesn't answer does.
type keysService struct {
	service.UserService
	send func(space *model.Space)

	mu   sync.Mutex
	sent map[string][]string
}

func (s *keysService) UpdateSpaceSSHKeys(space *model.Space, _ *model.User) {
	s.send(space)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent[space.Id] = append(s.sent[space.Id], space.SharedWithUserId)
}

func setKeysService(t *testing.T, send func(*model.Space)) *keysService {
	t.Helper()
	prev := service.GetUserService()
	s := &keysService{send: send, sent: map[string][]string{}}
	service.SetUserService(s)
	t.Cleanup(func() { service.SetUserService(prev) })
	return s
}

func newId() string { return model.NewResponse("", "", 0).Id }

// sharedSpace returns a copy of the space as last changed now, shared with a
// user.
func sharedSpace(id, nodeId, shareUserId string) *model.Space {
	space := &model.Space{Id: id, Name: "s" + id[len(id)-12:], UserId: "owner", TemplateId: "none", NodeId: nodeId, UpdatedAt: hlc.Now()}
	space.SetSingleShare(shareUserId)
	return space
}

// mergedSpaces stores spaces, and users to share them with.
func mergedSpaces(t *testing.T, c *Cluster, nodeId string, count int) (ids []string, users []string) {
	t.Helper()
	db := database.GetInstance()
	for _, id := range []string{"owner", newId(), newId()} {
		user := testUser(id, hlc.Now())
		if err := db.SaveUser(user, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteUser(user) })
		if id != "owner" {
			users = append(users, id)
		}
	}
	for range count {
		id := newId()
		if err := c.mergeSpaces([]*model.Space{sharedSpace(id, nodeId, "")}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(&model.Space{Id: id}) })
		ids = append(ids, id)
	}
	return ids, users
}

func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal(what)
	}
}

// An agent that doesn't answer holds up neither other merges nor the agents of
// the other spaces merged with its own, and ends with the newest of its space.
func TestMergeSpacesAgentNotAnswering(t *testing.T) {
	c := responsesCluster(t)
	ids, users := mergedSpaces(t, c, "", 3)
	stuck, together, later := ids[0], ids[1], ids[2]

	sending, answer := make(chan struct{}, 10), make(chan struct{})
	release := sync.OnceFunc(func() { close(answer) })
	togetherSent := make(chan struct{}, 10)
	keys := setKeysService(t, func(space *model.Space) {
		switch space.Id {
		case stuck:
			sending <- struct{}{}
			<-answer
		case together:
			togetherSent <- struct{}{}
		}
	})

	var wg sync.WaitGroup
	defer wg.Wait()
	defer release()
	merge := func(spaces ...*model.Space) {
		if err := c.mergeSpaces(spaces); err != nil {
			t.Error(err)
		}
	}
	wg.Go(func() { merge(sharedSpace(stuck, "", users[0]), sharedSpace(together, "", users[0])) })
	within(t, "the agent was not sent the keys", func() { <-sending })
	within(t, "an agent waits for that of another space", func() { <-togetherSent })
	within(t, "a merge waits for the agent of another space", func() { merge(sharedSpace(later, "", users[0])) })

	// Changed again while the agent isn't answering: stored at once.
	newest := sharedSpace(stuck, "", users[1])
	wg.Go(func() { merge(newest) })
	within(t, "a change to the space waits for its agent", func() {
		for {
			if space, err := database.GetInstance().GetSpace(stuck); err == nil && space.UpdatedAt == newest.UpdatedAt {
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	time.Sleep(50 * time.Millisecond)
	if len(sending) != 0 {
		t.Error("the agent is sent a second update before it has had the first")
	}
	release()
	wg.Wait()
	if sent := keys.sent[stuck]; !slices.Equal(sent, users) {
		t.Errorf("agent sent the keys of %v, want %v", sent, users)
	}
}

// Many merges of a space at once leave its agent with the newest.
func TestMergeSpacesAgentGetsNewest(t *testing.T) {
	c := responsesCluster(t)
	ids, users := mergedSpaces(t, c, "", 1)
	keys := setKeysService(t, func(*model.Space) { time.Sleep(rand.N(2 * time.Millisecond)) })
	for range 20 {
		var copies []*model.Space
		for i := range 8 {
			copies = append(copies, sharedSpace(ids[0], "", users[i%2]))
		}
		var wg sync.WaitGroup
		for _, space := range copies {
			wg.Go(func() {
				if err := c.mergeSpaces([]*model.Space{space}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		sent := keys.sent[ids[0]]
		if want := copies[7].SharedWithUserId; len(sent) == 0 || sent[len(sent)-1] != want {
			t.Fatalf("agent last sent the keys of %v, want %s", sent, want)
		}
	}
}

// A merged change to who owns a space, or to any of those it is shared with,
// has its agent sent the keys of those it now has.
func TestMergeSpacesSendsKeysOnAccessChange(t *testing.T) {
	for name, c := range map[string]struct {
		change func(space *model.Space, users []string)
		sent   bool
	}{
		"last share removed":   {func(s *model.Space, _ []string) { s.Shares = nil }, true},
		"second share added":   {func(s *model.Space, u []string) { s.Shares = []string{u[0], u[1]} }, true},
		"share swapped":        {func(s *model.Space, u []string) { s.Shares = []string{u[1]} }, true},
		"owner changed":        {func(s *model.Space, u []string) { s.UserId = u[1] }, true},
		"something else saved": {func(s *model.Space, _ []string) { s.Description = "new" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			cl := responsesCluster(t)
			ids, users := mergedSpaces(t, cl, "", 1)
			var got []*model.Space
			setKeysService(t, func(space *model.Space) { got = append(got, space) })
			if err := cl.mergeSpaces([]*model.Space{sharedSpace(ids[0], "", users[0])}); err != nil {
				t.Fatal(err)
			}
			got = nil

			space := sharedSpace(ids[0], "", users[0])
			c.change(space, users)
			space.SharedWithUserId = "" // isn't sent between servers
			wantOwner, wantShares := space.UserId, slices.Clone(space.Shares)
			if err := cl.mergeSpaces([]*model.Space{space}); err != nil {
				t.Fatal(err)
			}
			if !c.sent {
				if len(got) != 0 {
					t.Error("keys sent though nobody's access changed")
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("keys sent %d times, want once", len(got))
			}
			if got[0].UserId != wantOwner || !slices.Equal(got[0].SharedUserIds(), wantShares) {
				t.Errorf("sent the keys of owner %s and %v, want %s and %v", got[0].UserId, got[0].SharedUserIds(), wantOwner, wantShares)
			}
		})
	}
}

// A full clean-up queue holds up only the merge that adds to it.
func TestMergeSpacesCleanupQueueFull(t *testing.T) {
	c := responsesCluster(t)
	c.spaceCleanupBusy = map[string]bool{}
	c.spaceCleanupQ = make(chan *spaceCleanupTask)
	nodeId, err := c.GetLocalNodeId()
	if err != nil {
		t.Fatal(err)
	}
	ids, _ := mergedSpaces(t, c, nodeId, 2)

	var wg sync.WaitGroup
	wg.Go(func() { c.mergeSpaces([]*model.Space{sharedSpace(ids[0], "other-node", "")}) })
	within(t, "the space was not saved", func() {
		for {
			if space, err := database.GetInstance().GetSpace(ids[0]); err == nil && space.NodeId == "other-node" {
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	defer wg.Wait()
	defer func() {
		if task := <-c.spaceCleanupQ; task.space.Id != ids[0] || task.space.NodeId != nodeId {
			t.Errorf("queued the clean-up of %+v", task.space)
		}
	}()
	within(t, "a merge waits for the clean-up queue", func() {
		c.mergeSpaces([]*model.Space{sharedSpace(ids[1], nodeId, "")})
	})
}

// Of samples that arrive at once, by gossip and full sync, the newest is kept,
// and those of the same time are combined.
func TestMergeSpaceUsageTogether(t *testing.T) {
	c := responsesCluster(t)
	db := database.GetInstance()
	for name, sameTime := range map[string]bool{"older and newer": false, "same time": true} {
		t.Run(name, func(t *testing.T) {
			for round := range 50 {
				var samples []*model.SpaceUsageSample
				at := hlc.Now()
				bucket := time.Now().UTC()
				id := fmt.Sprintf("usage-%v-%d", sameTime, round)
				for i := range 8 {
					sample := model.NewSpaceUsageSample(id, "u", model.SpaceUsageBucketMinute, bucket)
					sample.UpdatedAt = at
					if !sameTime {
						sample.UpdatedAt = hlc.Now()
					}
					// The largest of each is in another sample
					sample.MemoryUsedBytes = uint64(i + 1)
					sample.DiskUsedBytes = uint64(8 - i)
					samples = append(samples, sample)
				}
				start := make(chan struct{})
				var wg sync.WaitGroup
				for _, sample := range samples {
					incoming := *sample
					wg.Go(func() {
						<-start
						if err := c.mergeSpaceUsageSamples([]*model.SpaceUsageSample{&incoming}); err != nil {
							t.Error(err)
						}
					})
				}
				close(start)
				wg.Wait()

				wantDisk := uint64(1)
				if sameTime {
					wantDisk = 8
				}
				stored, err := db.GetSpaceUsageSample(samples[0].Id)
				if err != nil {
					t.Fatal(err)
				}
				if stored.UpdatedAt != samples[7].UpdatedAt || stored.MemoryUsedBytes != 8 || stored.DiskUsedBytes != wantDisk {
					t.Fatalf("stored memory %d, disk %d, want 8 and %d of the newest", stored.MemoryUsedBytes, stored.DiskUsedBytes, wantDisk)
				}
			}
		})
	}
}

// A sample merged from another server while this one records its own for the
// same time isn't lost.
func TestMergeSpaceUsageWhileRecording(t *testing.T) {
	c := responsesCluster(t)
	for range 200 {
		id := newId()
		incoming := model.NewSpaceUsageSample(id, "u", model.SpaceUsageBucketMinute, time.Now().UTC())
		incoming.UpdatedAt = hlc.Now() + 1<<40 // newer than that recorded, so never skipped
		incoming.DiskUsedBytes = 10
		sampleId := incoming.Id
		var wg sync.WaitGroup
		wg.Go(func() {
			spaceusage.RecordFromAgentState(id, "u", &msg.AgentState{MemoryUsedBytes: 10, DiskUsedBytes: 1})
		})
		wg.Go(func() { c.mergeSpaceUsageSamples([]*model.SpaceUsageSample{incoming}) })
		wg.Wait()
		stored, err := database.GetInstance().GetSpaceUsageSample(sampleId)
		if err != nil {
			t.Fatal(err)
		}
		if stored.DiskUsedBytes != 10 {
			t.Fatalf("the merged sample's disk use was lost: stored %d, want 10", stored.DiskUsedBytes)
		}
	}
}

// A start that fails on another server, so fast that only its end is heard of,
// is told to the browsers.
func TestMergeStartFailedToldToBrowsers(t *testing.T) {
	c := responsesCluster(t)
	hub := sse.GetHub()
	hub.Start()
	t.Cleanup(hub.Shutdown)
	space := sharedSpace(newId(), "other-node", "")
	if err := c.mergeSpaces([]*model.Space{space}); err != nil {
		t.Fatal(err)
	}
	client := hub.NewClient("owner", "s")

	for _, failed := range []bool{true, true, false} {
		next := *space
		next.StartFailed, next.UpdatedAt = failed, hlc.Now()
		if err := c.mergeSpaces([]*model.Space{&next}); err != nil {
			t.Fatal(err)
		}
		if stored, err := database.GetInstance().GetSpace(space.Id); err != nil || stored.StartFailed != failed {
			t.Fatalf("stored %+v, %v, want start failed %v", stored, err, failed)
		}
	}
	hub.Broadcast(&sse.Event{Type: "end"})
	told := 0
	for msg := range client.Send() {
		if strings.Contains(string(msg), `"end"`) {
			break
		}
		if strings.Contains(string(msg), space.Id) {
			told++
		}
	}
	if told != 2 {
		t.Errorf("told %d times, want 2, once for each change", told)
	}
}

// What was asked last of a Nomad space is kept whichever version of its record
// has it, and so is its job's name. The version itself stays the later one.
func TestMergeKeepsLastAsked(t *testing.T) {
	c := responsesCluster(t)
	base := hlc.Now()
	for name, tt := range map[string]struct {
		here, other model.Space
		toRun       bool
		deleted     bool
		state       string // the description, of the version that is kept
	}{
		"older record, later stop":      {here: model.Space{UpdatedAt: base + 9, AskedAt: base + 1, AskedToRun: true}, other: model.Space{UpdatedAt: base + 5, AskedAt: base + 5}, state: "here"},
		"later record, earlier restart": {here: model.Space{UpdatedAt: base + 5, AskedAt: base + 5}, other: model.Space{UpdatedAt: base + 9, AskedAt: base + 1, AskedToRun: true}, state: "other"},
		"older record, earlier stop":    {here: model.Space{UpdatedAt: base + 9, AskedAt: base + 5, AskedToRun: true}, other: model.Space{UpdatedAt: base + 5, AskedAt: base + 1}, toRun: true, state: "here"},
		"later record, later restart":   {here: model.Space{UpdatedAt: base + 5, AskedAt: base + 1}, other: model.Space{UpdatedAt: base + 9, AskedAt: base + 9, AskedToRun: true}, toRun: true, state: "other"},
		"older record, deletion":        {here: model.Space{UpdatedAt: base + 9, AskedAt: base + 1, AskedToRun: true}, other: model.Space{UpdatedAt: base + 5, AskedAt: base + 5, IsDeleted: true}, deleted: true, state: "here"},
		"later record, not deleted":     {here: model.Space{UpdatedAt: base + 5, AskedAt: base + 5, IsDeleted: true}, other: model.Space{UpdatedAt: base + 9, AskedAt: base + 1, AskedToRun: true}, deleted: true, state: "other"},
	} {
		for _, jobHere := range []bool{false, true} {
			id := newId()
			here, other := tt.here, tt.other
			for s, state := range map[*model.Space]string{&here: "here", &other: "other"} {
				s.Id, s.Name, s.UserId, s.Description = id, id, "owner", state
				if (state == "here") == jobHere {
					s.NomadNamespace, s.ContainerId = "default", "job"
				}
			}
			for _, s := range []*model.Space{&here, &other, &other} {
				if err := c.mergeSpaces([]*model.Space{s}); err != nil {
					t.Fatal(err)
				}
			}
			now, err := database.GetInstance().GetSpace(id)
			if err != nil {
				t.Fatal(err)
			}
			if now.AskedToRun != tt.toRun || now.IsDeleted != tt.deleted || now.UpdatedAt != base+9 || now.ContainerId != "job" || now.Description != tt.state {
				t.Errorf("%s, job named here %v: %+v", name, jobHere, now)
			}
		}
	}
}
