package helper

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// stoppingRuntime is a fakeRuntime whose containers may be stopped.
type stoppingRuntime struct {
	*fakeRuntime
	stopped []string
	fail    int
}

func (f *stoppingRuntime) StopSpaceRuntime(space *model.Space) error {
	if f.fail > 0 {
		f.fail--
		return errors.New("connection refused")
	}
	f.stopped = append(f.stopped, space.ContainerId)
	delete(f.states, space.ContainerId)
	return nil
}

func TestStopOrphaned(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*model.Space)
		set  func(*orphanStopper, *stoppingRuntime, string)
		want bool
	}{
		{"running", nil, nil, true},
		{"runtime answers later", nil, func(o *orphanStopper, f *stoppingRuntime, _ string) { f.fail = 3 }, true},
		{"long without a leader", nil, func(o *orphanStopper, _ *stoppingRuntime, _ string) {
			o.giveUp = 10 * time.Millisecond
			service.GetTransport().(*lockingTransport).refuse = 50
		}, true},
		{"not running", nil, func(o *orphanStopper, f *stoppingRuntime, id string) { f.states[id] = container.RuntimeStopped }, false},
		{"started again meanwhile", func(s *model.Space) { s.IsDeployed = true }, nil, false},
		{"start under way", func(s *model.Space) { s.IsPending = true }, nil, false},
		{"deleted meanwhile", func(s *model.Space) { s.IsDeleted = true }, nil, false},
		{"moved meanwhile", func(s *model.Space) { s.NodeId = uuid.NewString() }, nil, false},
		{"in another zone", func(s *model.Space) { s.Zone = "elsewhere" }, nil, false},
		{"on no one server", func(s *model.Space) { s.NodeId = "" }, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newExitedTest(t)
			f := &stoppingRuntime{fakeRuntime: e.fake}
			id := e.space(func(s *model.Space) {
				s.IsDeployed = false
				if tc.edit != nil {
					tc.edit(s)
				}
			})
			f.states[id] = container.RuntimeRunning
			prev := service.GetTransport()
			l := &lockingTransport{refuse: 2}
			service.SetTransport(l)
			t.Cleanup(func() { service.SetTransport(prev) })
			o := &orphanStopper{
				client: func(*model.Template) (container.ContainerManager, error) { return f, nil },
				running: func(_ *model.Template, space *model.Space) (bool, error) {
					return f.states[space.ContainerId] == container.RuntimeRunning, nil
				},
				retry:  time.Millisecond,
				giveUp: 100 * time.Millisecond,
			}
			if tc.set != nil {
				tc.set(o, f, id)
			}
			before, _ := database.GetInstance().GetSpace(id)
			o.run(id)
			if got := slices.Equal(f.stopped, []string{id}); got != tc.want || len(f.stopped) > 1 {
				t.Errorf("stopped %v, want %v", f.stopped, tc.want)
			}
			if after, _ := database.GetInstance().GetSpace(id); after.UpdatedAt != before.UpdatedAt || after.IsDeployed != before.IsDeployed {
				t.Error("the record was changed")
			}
			if l.held != 0 || l.refuse != 0 {
				t.Errorf("lock held %d, still to refuse %d", l.held, l.refuse)
			}
		})
	}
}

// A stop that a server hadn't finished when it went down is finished when it
// is back, without beating a move made since; one that fails is left.
func TestFinishPendingStop(t *testing.T) {
	for _, tc := range []struct {
		running bool
		fail    int
	}{{true, 0}, {false, 0}, {true, 1}} {
		e := newExitedTest(t)
		f := &stoppingRuntime{fakeRuntime: e.fake, fail: tc.fail}
		id := e.space(func(s *model.Space) { s.IsPending, s.UpdatedAt = true, hlc.Now() })
		moved := hlc.Now()
		before, _ := database.GetInstance().GetSpace(id)
		space := *before
		err := finishPendingStop(f, &space, tc.running)
		after, _ := database.GetInstance().GetSpace(id)
		if tc.fail > 0 {
			if err == nil || !after.IsDeployed || after.UpdatedAt != before.UpdatedAt {
				t.Errorf("failed stop: %v, deployed %v", err, after.IsDeployed)
			}
			continue
		}
		if err != nil || after.IsDeployed || after.IsPending || after.StartFailed || !after.UpdatedAt.After(before.UpdatedAt) || !moved.After(after.UpdatedAt) {
			t.Errorf("running %v: %v, deployed %v, pending %v, updated %v, before %v, moved %v", tc.running, err, after.IsDeployed, after.IsPending, after.UpdatedAt, before.UpdatedAt, moved)
		}
		if (len(f.stopped) == 1) != tc.running {
			t.Errorf("running %v: stopped %v", tc.running, f.stopped)
		}
	}
}

// A running space deleted by another server is stopped before its volumes
// are removed: a runtime refuses to remove a volume in use.
func TestDeleteRunningSpaceRemovesVolumes(t *testing.T) {
	e := newExitedTest(t)
	dir, err := os.MkdirTemp("/tmp", "knot-del")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", dir+"/d.sock")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	running, exists, volume := true, true, true
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/stop") {
			time.Sleep(20 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/stop"):
			running = false
			w.WriteHeader(204)
		case strings.HasSuffix(r.URL.Path, "/json") && exists:
			if running {
				w.Write([]byte(`{"State":{"Running":true,"Status":"running"}}`))
			} else {
				w.Write([]byte(`{"State":{"Running":false,"Status":"exited"}}`))
			}
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
			exists = false
			w.WriteHeader(204)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/volumes/"):
			if exists {
				w.WriteHeader(409)
				w.Write([]byte(`{"message":"volume is in use"}`))
				return
			}
			volume = false
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	config.GetServerConfig().Docker.Host = "unix://" + dir + "/d.sock"

	id := e.space(func(s *model.Space) {
		s.TemplateId = e.template[model.PlatformDocker].Id
		s.IsDeleted = true
		s.VolumeData = model.VolumeDataMap{"data": {Id: "data"}}
	})
	space, err := database.GetInstance().GetSpace(id)
	if err != nil {
		t.Fatal(err)
	}
	(&Helper{}).DeleteSpace(space)
	for range 200 {
		mu.Lock()
		gone := !volume && !exists
		mu.Unlock()
		if gone {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if volume || exists {
		t.Errorf("left behind: container %v, volume %v", exists, volume)
	}
}
