package helper

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// startFailedDocker answers as Docker does, with an image that can be had or not
// and that takes until pull is closed to be told.
type startFailedDocker struct {
	noImage atomic.Bool
	pulls   atomic.Int32
	pull    chan struct{}
	creates atomic.Int32
	create  chan struct{} // the same for the container's making
	removes atomic.Int32
	stops   atomic.Int32
	stop    chan struct{} // the same for the container's stop
	noStop  atomic.Bool   // it can't be stopped
}

func newStartFailedDocker(t *testing.T) *startFailedDocker {
	t.Helper()
	d := &startFailedDocker{}
	dir, err := os.MkdirTemp("/tmp", "knot-start")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", dir+"/d.sock")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/images/create"):
			d.pulls.Add(1)
			if d.pull != nil {
				<-d.pull
			}
			if d.noImage.Load() {
				w.Write([]byte(`{"error":"no such image"}`))
			}
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			d.creates.Add(1)
			if d.create != nil {
				<-d.create
			}
			w.WriteHeader(201)
			w.Write([]byte(`{"Id":"made"}`))
		case strings.HasSuffix(r.URL.Path, "/stop") && d.stop != nil:
			d.stops.Add(1)
			<-d.stop
			w.WriteHeader(204)
		case strings.HasSuffix(r.URL.Path, "/stop") && d.noStop.Load():
			w.WriteHeader(500)
		case strings.HasSuffix(r.URL.Path, "/start"), strings.HasSuffix(r.URL.Path, "/stop"), r.Method == http.MethodDelete:
			if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/made") {
				d.removes.Add(1)
			}
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
			w.Write([]byte(`{}`))
		}
	}))
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	config.GetServerConfig().Docker.Host = "unix://" + dir + "/d.sock"
	return d
}

// ended waits for a start or stop to end, and returns the first record that says so.
func ended(t *testing.T, id string) *model.Space {
	t.Helper()
	for range 5000 {
		space, err := database.GetInstance().GetSpace(id)
		if err != nil {
			t.Fatal(err)
		}
		if !space.IsPending {
			return space
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("still pending")
	return nil
}

func TestStartFailedIsRecorded(t *testing.T) {
	e := newExitedTest(t)
	d := newStartFailedDocker(t)
	db := database.GetInstance()
	template := e.template[model.PlatformDocker]
	template.Job = "image: none:latest"
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	user, err := db.GetUser("u")
	if err != nil {
		t.Fatal(err)
	}
	id := e.space(func(s *model.Space) { s.TemplateId, s.IsDeployed, s.ContainerId = template.Id, false, "" })
	h := NewContainerHelper()
	start := func() error {
		t.Helper()
		space, err := db.GetSpace(id)
		if err != nil {
			t.Fatal(err)
		}
		return h.StartSpace(space, template, user)
	}
	want := func(when string, deployed, failed bool) {
		t.Helper()
		if space := ended(t, id); space.IsDeployed != deployed || space.StartFailed != failed {
			t.Fatalf("%s: deployed %v, start failed %v, want %v, %v", when, space.IsDeployed, space.StartFailed, deployed, failed)
		}
	}

	d.noImage.Store(true)
	if err := start(); err != nil {
		t.Fatal(err)
	}
	want("no image", false, true)

	// Refused before it begins: what is said of the one before stays
	user.Active = false
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	if err := start(); err == nil {
		t.Fatal("started for a disabled user")
	}
	want("refused", false, true)
	user.Active = true
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}

	// Stopped while it starts, which then fails
	d.pull = make(chan struct{})
	if err := start(); err != nil {
		t.Fatal(err)
	}
	starting, err := db.GetSpace(id)
	if err != nil || !starting.IsPending || starting.StartFailed {
		t.Fatalf("while it starts: %+v, %v", starting, err)
	}
	for pulls := d.pulls.Load(); pulls < 2; pulls = d.pulls.Load() {
		time.Sleep(time.Millisecond)
	}
	if err := h.StopSpace(starting); err != nil {
		t.Fatal(err)
	}
	want("stopped", false, false)
	close(d.pull)
	time.Sleep(100 * time.Millisecond)
	want("stopped, and the start then failed", false, false)
	d.pull = nil

	// Fails before anything is left to the background
	template.Job = "image: [not a spec"
	if err := start(); err == nil {
		t.Fatal("started without a spec")
	}
	want("no spec", false, true)
	template.Job = "image: none:latest"

	d.noImage.Store(false)
	if err := start(); err != nil {
		t.Fatal(err)
	}
	want("started", true, false)

	space, _ := db.GetSpace(id)
	if err := h.StopSpace(space); err != nil {
		t.Fatal(err)
	}
	want("stopped once it ran", false, false)
}

// A start that a server was making when it went down has failed, unless the
// space was moved since; what it left running is stopped.
func TestFinishPendingStart(t *testing.T) {
	for _, tc := range []struct {
		running bool
		fail    int
	}{{true, 0}, {false, 0}, {true, 1}} {
		e := newExitedTest(t)
		f := &stoppingRuntime{fakeRuntime: e.fake, fail: tc.fail}
		id := e.space(func(s *model.Space) { s.IsDeployed, s.IsPending, s.UpdatedAt = false, true, hlc.Now() })
		moved := hlc.Now()
		space, _ := database.GetInstance().GetSpace(id)
		err := finishPendingStart(f, space, tc.running)
		after, _ := database.GetInstance().GetSpace(id)
		failed := tc.fail > 0
		if (err != nil) != failed || after.IsPending != failed || after.StartFailed == failed || !moved.After(after.UpdatedAt) {
			t.Errorf("%+v: %v, pending %v, start failed %v, updated %v, moved %v", tc, err, after.IsPending, after.StartFailed, after.UpdatedAt, moved)
		}
		if (len(f.stopped) == 1) != (tc.running && !failed) {
			t.Errorf("%+v: stopped %v", tc, f.stopped)
		}
	}
}
