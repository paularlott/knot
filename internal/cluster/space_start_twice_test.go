package cluster

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// waitTransport has something happen while the first caller waits for a lock,
// keeps the locks, and has what the other servers were last told of a space.
type waitTransport struct {
	*nodesTransport
	meanwhile func()
	once      sync.Once
	lock      sync.Mutex
	told      sync.Map
}

func (w *waitTransport) LockResource(string) (string, error) {
	w.once.Do(func() {
		if w.meanwhile != nil {
			w.meanwhile()
		}
	})
	w.lock.Lock()
	return "lock", nil
}
func (w *waitTransport) UnlockResource(string, string)  { w.lock.Unlock() }
func (w *waitTransport) GossipSpace(space *model.Space) { w.told.Store(space.Id, *space) }

// newWaitZone gives a zone with a stopped space on sakura, the test's server.
func newWaitZone(t *testing.T) (*zone, *waitTransport, *model.Space) {
	z := newZone(t, model.PlatformDocker)
	w := &waitTransport{nodesTransport: z.transport}
	service.SetTransport(w)
	space := z.space()
	space.NodeId = "sakura"
	z.save(space)
	return z, w, space
}

func (z *zone) startAsked(space *model.Space) (int, string) {
	return z.ask(api.HandleSpaceStart, z.user, "space_id", space.Id, nil)
}

func (z *zone) change(space *model.Space, edit func(*model.Space)) {
	now := z.stored(space.Id)
	edit(now)
	now.UpdatedAt = hlc.Now()
	z.save(now)
}

// runs fails the test unless sakura runs so many containers and the space is
// recorded as running, here and with the other servers.
func (z *zone) runs(w *waitTransport, space *model.Space, containers int) {
	z.t.Helper()
	z.wait("the space to settle", func() bool { return !z.stored(space.Id).IsPending })
	if running, _ := z.sakura.holds(); len(running) != containers || z.sakura.made != containers {
		z.t.Errorf("sakura made %d and runs %v, want %d", z.sakura.made, running, containers)
	}
	if now := z.stored(space.Id); !now.IsDeployed {
		z.t.Error("the space runs but is recorded as stopped")
	}
	if told, ok := w.told.Load(space.Id); !ok || !told.(model.Space).IsDeployed {
		z.t.Error("the space runs but the other servers were told it is stopped")
	}
}

// A start that waited for the lock acts on the space as it is by then.
func TestStartAfterWait(t *testing.T) {
	t.Run("started", func(t *testing.T) {
		z, w, space := newWaitZone(t)
		w.meanwhile = func() {
			tmpl := *z.template
			if err := service.GetContainerService().StartSpace(z.stored(space.Id), &tmpl, z.user); err != nil {
				t.Error(err)
			}
			z.wait("the first start", func() bool { return z.transport.count("space.started", space.Id) == 1 })
		}
		if code, body := z.startAsked(space); code != http.StatusLocked {
			t.Errorf("got %d %s, want 423", code, body)
		}
		z.runs(w, space, 1)
	})
	for name, tt := range map[string]struct {
		edit func(*zone, *model.Space)
		code int
	}{
		"deleted":  {func(_ *zone, s *model.Space) { s.IsDeleted = true }, http.StatusNotFound},
		"deleting": {func(_ *zone, s *model.Space) { s.IsDeleting = true }, http.StatusLocked},
		"moved":    {func(z *zone, s *model.Space) { s.NodeId = z.asgardId }, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			z, w, space := newWaitZone(t)
			w.meanwhile = func() { z.change(space, func(s *model.Space) { tt.edit(z, s) }) }
			if code, body := z.startAsked(space); code != tt.code {
				t.Errorf("got %d %s, want %d", code, body, tt.code)
			}
			if now := z.stored(space.Id); now.IsPending || now.IsDeployed {
				t.Errorf("the space is pending %v, deployed %v", now.IsPending, now.IsDeployed)
			}
			z.wait("a start there should not be", func() bool { return !z.stored(space.Id).IsPending })
			if running, _ := z.sakura.holds(); len(running) != 0 {
				t.Errorf("sakura runs %v", running)
			}
		})
	}
}

// Of two starts at once one starts the space.
func TestTwoStartsAtOnce(t *testing.T) {
	z, w, space := newWaitZone(t)
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i], _ = z.startAsked(space) })
	}
	wg.Wait()
	slices.Sort(codes)
	if !slices.Equal(codes, []int{http.StatusOK, http.StatusLocked}) {
		t.Errorf("got %v, want one 200 and one 423", codes)
	}
	z.wait("the start", func() bool { return z.transport.count("space.started", space.Id) == 1 })
	z.runs(w, space, 1)
}

// A server asked to start a space it has started already, by one that hasn't
// heard of it, leaves it running.
func TestStartedOnItsServerAlready(t *testing.T) {
	z := newZone(t, model.PlatformDocker)
	space := z.space()
	old := z.stored(space.Id)
	if err := service.GetContainerService().StartSpace(space, z.template, z.user); err != nil {
		t.Fatal(err)
	}
	z.wait("the first start", func() bool { return z.stored(space.Id).IsDeployed })
	first := z.stored(space.Id)

	// asgard's runtime isn't at work after this answer, so isn't waited for
	z.transport.mu.Lock()
	z.transport.raised["again"] = "space.started " + space.Id
	z.transport.mu.Unlock()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				z.transport.NotifyEventDone("again")
				time.Sleep(time.Millisecond)
			}
		}
	}()
	if err := service.GetContainerService().StartSpace(old, z.template, z.user); err != nil {
		t.Fatal(err)
	}
	z.wait("the space to settle", func() bool { return !z.stored(space.Id).IsPending })
	if now := z.stored(space.Id); !now.IsDeployed || now.ContainerId != first.ContainerId || !old.IsDeployed {
		t.Errorf("recorded as deployed %v in %q, was in %q; the caller has deployed %v", now.IsDeployed, now.ContainerId, first.ContainerId, old.IsDeployed)
	}
	z.has("started twice", 1, 1)
}

// A stack's later spaces are started as they are once those before them run.
func TestStackChangedWhileStarting(t *testing.T) {
	for name, tt := range map[string]struct {
		edit   func(*zone, *model.Space)
		code   int
		asgard int
	}{
		"deleted": {func(_ *zone, s *model.Space) { s.IsDeleted = true }, http.StatusInternalServerError, 0},
		"moved":   {func(z *zone, s *model.Space) { s.NodeId = z.asgardId }, http.StatusAccepted, 1},
	} {
		t.Run(name, func(t *testing.T) {
			z, _, first := newWaitZone(t)
			second := z.space()
			for _, space := range []*model.Space{first, second} {
				space.Stack, space.NodeId = "st"+first.Id[:8], "sakura"
			}
			second.DependsOn = []string{first.Id}
			z.save(first)
			z.save(second)
			go func() {
				z.wait("the first space", func() bool { return z.transport.count("space.started", first.Id) == 1 })
				z.change(second, func(s *model.Space) { tt.edit(z, s) })
			}()
			code, body := z.ask(api.HandleStackStart, z.user, "stack_name", first.Stack, nil)
			if code != tt.code || (name == "deleted" && !strings.Contains(body, "has been deleted")) {
				t.Errorf("got %d %s, want %d", code, body, tt.code)
			}
			if running, _ := z.sakura.holds(); len(running) != 1 {
				t.Errorf("sakura runs %v, want only the first space", running)
			}
			if running, _ := z.asgard.holds(); len(running) != tt.asgard {
				t.Errorf("asgard runs %v, want %d", running, tt.asgard)
			}
		})
	}
}

// Of two starts of a stack at once one starts its spaces.
func TestTwoStackStartsAtOnce(t *testing.T) {
	z, w, space := newWaitZone(t)
	space.Stack = "st" + uuid.NewString()[:8]
	z.save(space)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if code, body := z.ask(api.HandleStackStart, z.user, "stack_name", space.Stack, nil); code != http.StatusAccepted {
				t.Errorf("got %d %s", code, body)
			}
		})
	}
	wg.Wait()
	z.runs(w, space, 1)
}
