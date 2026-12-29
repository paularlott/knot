package helper

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/health"
	"github.com/paularlott/knot/internal/service"
)

// fakeRuntime holds the state of containers by id. Calls it doesn't expect
// (creating, stopping or removing anything) panic on the nil interface.
type fakeRuntime struct {
	container.ContainerManager

	mu        sync.Mutex
	states    map[string]container.RuntimeState
	started   []string
	inspected int
	busy, max int

	inspectErr func() error
	startErr   func(id string) error
	onInspect  func(id string)
	dies       bool // containers stop again once started
}

func (f *fakeRuntime) SpaceRuntimeState(_ context.Context, space *model.Space) (container.RuntimeState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inspected++
	if f.onInspect != nil {
		f.onInspect(space.ContainerId)
	}
	if f.inspectErr != nil {
		if err := f.inspectErr(); err != nil {
			return container.RuntimeRunning, err
		}
	}
	state, ok := f.states[space.ContainerId]
	if !ok {
		return container.RuntimeMissing, nil
	}
	return state, nil
}

func (f *fakeRuntime) StartSpaceRuntime(_ context.Context, space *model.Space, _ *model.Template) error {
	f.mu.Lock()
	f.busy++
	f.max = max(f.max, f.busy)
	f.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.busy--
	f.started = append(f.started, space.ContainerId)
	if f.startErr != nil {
		if err := f.startErr(space.ContainerId); err != nil {
			return err
		}
	}
	if !f.dies {
		f.states[space.ContainerId] = container.RuntimeRunning
	}
	return nil
}

type exitedTest struct {
	*exitedStarter
	t        *testing.T
	fake     *fakeRuntime
	node     string
	template map[string]*model.Template
}

func newExitedTest(t *testing.T) *exitedTest {
	t.Helper()
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
		Zone:     "zone-" + uuid.NewString(), // the database outlives the test
	})
	t.Cleanup(func() { config.SetServerConfig(prev) })

	e := &exitedTest{
		t:        t,
		fake:     &fakeRuntime{states: map[string]container.RuntimeState{}},
		node:     uuid.NewString(),
		template: map[string]*model.Template{},
	}
	db := database.GetInstance()
	if err := db.SaveUser(&model.User{Id: "u", Username: "u", Email: "u@test.local", Active: true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: e.node}); err != nil {
		t.Fatal(err)
	}
	for _, platform := range []string{model.PlatformPodman, model.PlatformDocker, model.PlatformKvm, model.PlatformContainer, model.PlatformApple, model.PlatformNomad, model.PlatformManual} {
		template := &model.Template{Id: uuid.NewString(), Name: platform, Platform: platform}
		if err := db.SaveTemplate(template, nil); err != nil {
			t.Fatal(err)
		}
		e.template[platform] = template
	}
	e.exitedStarter = &exitedStarter{
		client:       func(*model.Template) (container.ContainerManager, error) { return e.fake, nil },
		settle:       2 * time.Millisecond,
		verify:       time.Millisecond,
		retry:        time.Millisecond,
		maxRetry:     4 * time.Millisecond,
		giveUp:       5 * time.Second,
		otherRuntime: 0,
		maxStarts:    4,
		parallel:     3,
	}
	return e
}

// space stores a deployed space of this server whose container is stopped,
// changed by edit, and returns its id, which is its container's too.
func (e *exitedTest) space(edit func(*model.Space)) string {
	e.t.Helper()
	id := uuid.NewString()
	space := &model.Space{Id: id, Name: "s" + id[:8], UserId: "u", TemplateId: e.template[model.PlatformPodman].Id,
		Zone: config.GetServerConfig().Zone, NodeId: e.node, ContainerId: id, IsDeployed: true}
	if edit != nil {
		edit(space)
	}
	if err := database.GetInstance().SaveSpace(space, nil); err != nil {
		e.t.Fatal(err)
	}
	e.fake.states[id] = container.RuntimeStopped
	return id
}

func (e *exitedTest) deployed(id string) bool {
	e.t.Helper()
	space, err := database.GetInstance().GetSpace(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return space.IsDeployed
}

func (e *exitedTest) wantStarted(ids ...string) {
	e.t.Helper()
	got := slices.Clone(e.fake.started)
	slices.Sort(got)
	slices.Sort(ids)
	if !slices.Equal(got, ids) {
		e.t.Fatalf("started %v, want %v", got, ids)
	}
}

func TestStartExitedOnlyWhatRanHere(t *testing.T) {
	e := newExitedTest(t)
	on := func(platform string) func(*model.Space) {
		return func(s *model.Space) { s.TemplateId = e.template[platform].Id }
	}
	want := []string{
		e.space(nil), e.space(on(model.PlatformDocker)), e.space(on(model.PlatformKvm)), e.space(on(model.PlatformContainer)),
		e.space(func(s *model.Space) { s.NodeId = "" }),
	}
	for name, edit := range map[string]func(*model.Space){
		"stopped by the user": func(s *model.Space) { s.IsDeployed = false },
		"pending":             func(s *model.Space) { s.IsPending = true },
		"being deleted":       func(s *model.Space) { s.IsDeleting = true },
		"deleted":             func(s *model.Space) { s.IsDeleted = true },
		"another zone":        func(s *model.Space) { s.Zone = "elsewhere" },
		"another server":      func(s *model.Space) { s.NodeId = uuid.NewString() },
		"never created":       func(s *model.Space) { s.ContainerId = "" },
		"nomad":               on(model.PlatformNomad),
		"manual":              on(model.PlatformManual),
		"apple":               on(model.PlatformApple),
	} {
		_ = name
		e.space(edit)
	}
	e.run(context.Background())
	e.wantStarted(want...)
	for _, id := range want {
		if !e.deployed(id) {
			t.Errorf("space %s is no longer deployed", id)
		}
	}
}

// Knot restarting while the spaces run on, once or twice at a time, and
// containers that are paused or restarting: nothing is started.
func TestStartExitedLeavesRunning(t *testing.T) {
	e := newExitedTest(t)
	for i := range 6 {
		e.fake.states[e.space(nil)] = []container.RuntimeState{container.RuntimeRunning, container.RuntimeOther}[i%2]
	}
	var wg sync.WaitGroup
	for range 2 {
		server := *e.exitedStarter
		wg.Go(func() { server.run(context.Background()) })
	}
	wg.Wait()
	e.wantStarted()
}

// Docker starts its own containers after a restart of the host: one that it
// starts a moment later isn't started here too.
func TestStartExitedLeavesTimeToTheRuntime(t *testing.T) {
	e := newExitedTest(t)
	id := e.space(nil)
	looks := 0
	e.fake.onInspect = func(string) {
		if looks++; looks == 2 {
			e.fake.states[id] = container.RuntimeRunning
		}
	}
	e.run(context.Background())
	e.wantStarted()
}

func TestStartExitedStoppedOrDeletedMeanwhile(t *testing.T) {
	for name, edit := range map[string]func(*model.Space){
		"stopped": func(s *model.Space) { s.IsDeployed = false },
		"pending": func(s *model.Space) { s.IsPending = true },
		"deleted": func(s *model.Space) { s.IsDeleted = true },
		"moved":   func(s *model.Space) { s.NodeId = uuid.NewString() },
	} {
		t.Run(name, func(t *testing.T) {
			e := newExitedTest(t)
			id := e.space(nil)
			e.fake.onInspect = func(string) {
				db := database.GetInstance()
				space, err := db.GetSpace(id)
				if err != nil {
					t.Error(err)
					return
				}
				edit(space)
				db.SaveSpace(space, nil)
			}
			e.run(context.Background())
			e.wantStarted()
		})
	}
}

func TestStartExitedWaitsForRuntime(t *testing.T) {
	e := newExitedTest(t)
	id := e.space(nil)
	left := 6
	e.fake.inspectErr = func() error {
		if left--; left >= 0 {
			return errors.New("connection refused")
		}
		return nil
	}
	e.run(context.Background())
	e.wantStarted(id)
}

// A runtime that never answers is given up on. Its containers may be
// running, so the space isn't recorded as stopped, but as unhealthy.
func TestStartExitedGivesUpOnRuntime(t *testing.T) {
	e := newExitedTest(t)
	id := e.space(nil)
	e.giveUp = 20 * time.Millisecond
	e.fake.inspectErr = func() error { return errors.New("connection refused") }
	e.run(context.Background())
	e.wantStarted()
	if h := health.Get(id); !e.deployed(id) || h == nil || h.Healthy {
		t.Fatalf("deployed %v, health %+v, want deployed and unhealthy", e.deployed(id), h)
	}
}

func TestStartExitedRetriesTheStart(t *testing.T) {
	e := newExitedTest(t)
	id := e.space(nil)
	e.fake.startErr = func(string) error {
		if len(e.fake.started) < 3 {
			return errors.New("no such device")
		}
		return nil
	}
	e.run(context.Background())
	e.wantStarted(id, id, id)
	if !e.deployed(id) {
		t.Fatal("space recorded as stopped")
	}
}

func TestStartExitedMarksStoppedWhatCannotStart(t *testing.T) {
	for name, set := range map[string]func(*fakeRuntime){
		"refused":         func(f *fakeRuntime) { f.startErr = func(string) error { return errors.New("no such device") } },
		"doesn't stay up": func(f *fakeRuntime) { f.dies = true },
	} {
		t.Run(name, func(t *testing.T) {
			e := newExitedTest(t)
			id := e.space(nil)
			set(e.fake)
			e.run(context.Background())
			e.wantStarted(id, id, id, id)
			if e.deployed(id) {
				t.Fatal("space still recorded as running")
			}
			if space, _ := database.GetInstance().GetSpace(id); !space.StartFailed {
				t.Error("space not recorded as failed to start")
			}
		})
	}
}

// Docker keeps trying to start a container itself once a start has failed.
func TestStartExitedLeavesRetryingToTheRuntime(t *testing.T) {
	e := newExitedTest(t)
	id := e.space(nil)
	e.fake.startErr = func(string) error {
		e.fake.states[id] = container.RuntimeOther
		return errors.New("port is already allocated")
	}
	e.run(context.Background())
	e.wantStarted(id)
	if h := health.Get(id); !e.deployed(id) || h == nil || h.Healthy {
		t.Fatal("want the space left as it was, unhealthy")
	}
}

func TestStartExitedMissingContainer(t *testing.T) {
	e := newExitedTest(t)
	id := e.space(nil)
	delete(e.fake.states, id)
	e.run(context.Background())
	e.wantStarted()
	if h := health.Get(id); !e.deployed(id) || h == nil || h.Healthy {
		t.Fatal("want the space left as it was, unhealthy")
	}
}

// With the platform "container" the runtime found first may not be the one
// that has the container.
func TestStartExitedOtherRuntimeLater(t *testing.T) {
	e := newExitedTest(t)
	e.otherRuntime = time.Second
	id := e.space(func(s *model.Space) { s.TemplateId = e.template[model.PlatformContainer].Id })
	other := &fakeRuntime{states: map[string]container.RuntimeState{}}
	var mu sync.Mutex
	asked := 0
	e.client = func(*model.Template) (container.ContainerManager, error) {
		mu.Lock()
		defer mu.Unlock()
		if asked++; asked < 4 {
			return other, nil
		}
		return e.fake, nil
	}
	e.run(context.Background())
	e.wantStarted(id)
}

func TestStartExitedOrderAndLimit(t *testing.T) {
	e := newExitedTest(t)
	last := e.space(nil)
	middle := e.space(nil)
	first := e.space(nil)
	stopped := e.space(func(s *model.Space) { s.IsDeployed = false })
	for id, on := range map[string][]string{last: {middle, first}, middle: {first, stopped}} {
		space, err := database.GetInstance().GetSpace(id)
		if err != nil {
			t.Fatal(err)
		}
		space.DependsOn = on
		if err := database.GetInstance().SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
	}
	for range 12 {
		e.space(nil)
	}
	e.run(context.Background())
	if n := len(e.fake.started); n != 15 {
		t.Fatalf("%d started, want 15", n)
	}
	at := func(id string) int { return slices.Index(e.fake.started, id) }
	if at(first) > at(middle) || at(middle) > at(last) {
		t.Errorf("order: first %d, middle %d, last %d", at(first), at(middle), at(last))
	}
	if e.fake.max > e.parallel || e.fake.max < 2 {
		t.Errorf("%d started at once, want 2 to %d", e.fake.max, e.parallel)
	}
}

func TestStartExitedStopsWithServer(t *testing.T) {
	e := newExitedTest(t)
	id := e.space(nil)
	e.settle = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	e.run(ctx)
	e.wantStarted()
	if !e.deployed(id) {
		t.Fatal("space recorded as stopped")
	}
}

// lockingTransport refuses the lock a number of times.
type lockingTransport struct {
	service.Transport
	mu      sync.Mutex
	refuse  int
	held    int
	granted int
}

func (l *lockingTransport) LockResource(string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.refuse > 0 {
		l.refuse--
		return "", service.ErrLockHeld
	}
	l.held++
	l.granted++
	return "token", nil
}

func (l *lockingTransport) BroadcastEvent(*service.EventEnvelope) {}

func (l *lockingTransport) IsLeader() bool { return false }

func (l *lockingTransport) UnlockResource(string, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held--
}

func TestStartExitedTakesTheLock(t *testing.T) {
	e := newExitedTest(t)
	id := e.space(nil)
	prev := service.GetTransport()
	l := &lockingTransport{refuse: 2}
	service.SetTransport(l)
	t.Cleanup(func() { service.SetTransport(prev) })
	e.run(context.Background())
	e.wantStarted(id)
	if l.held != 0 || l.granted == 0 {
		t.Fatalf("lock held %d, granted %d", l.held, l.granted)
	}
}

// A zone may get its leader, and so its locks, long after this server started.
func TestStartExitedWaitsForTheLock(t *testing.T) {
	e := newExitedTest(t)
	e.giveUp = 20 * time.Millisecond
	id := e.space(nil)
	prev := service.GetTransport()
	l := &lockingTransport{refuse: 50}
	service.SetTransport(l)
	t.Cleanup(func() { service.SetTransport(prev) })
	e.run(context.Background())
	e.wantStarted(id)
}

// The record of a space that can't be started again may be old, with the
// cluster not reached: marking it stopped must not make it newer than what
// another server recorded since, or a space deleted there would come back.
func TestStartExitedMarksStoppedWithoutBeatingOthers(t *testing.T) {
	e := newExitedTest(t)
	elsewhere := hlc.Now() // deleted by another server while this one was down
	recorded := elsewhere - 1000
	id := e.space(func(s *model.Space) { s.UpdatedAt = recorded })
	kept := e.space(func(s *model.Space) { s.UpdatedAt = recorded })
	e.fake.startErr = func(container string) error {
		if container == id {
			return errors.New("no such device")
		}
		return nil
	}
	e.run(context.Background())
	space, err := database.GetInstance().GetSpace(id)
	if err != nil {
		t.Fatal(err)
	}
	if space.IsDeployed || !space.UpdatedAt.After(recorded) || !space.UpdatedAt.Before(elsewhere) {
		t.Errorf("deployed %v, updated %d, want stopped and between %d and %d", space.IsDeployed, space.UpdatedAt, recorded, elsewhere)
	}
	if space, err = database.GetInstance().GetSpace(kept); err != nil || space.UpdatedAt != recorded {
		t.Errorf("starting a space changed its record: %v, %v", space, err)
	}
}
