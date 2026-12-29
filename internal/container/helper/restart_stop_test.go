package helper

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// Of the requests made while a space is being stopped, for a restart or not,
// the last one wins.
func TestLastRequestDuringStopWins(t *testing.T) {
	db := database.GetInstance
	for _, tt := range []struct {
		requests string
		runs     bool
	}{
		{"restart stop", false},
		{"restart restart", true},
		{"restart stop restart", true},
		{"restart stop restart stop", false},
		{"stop stop", false},
		{"stop restart", true},
		{"stop restart stop", false},
		{"restart delete", false},
		{"stop delete", false},
		{"stop restart delete", false},
	} {
		t.Run(tt.requests, func(t *testing.T) {
			e := newExitedTest(t)
			d := newStartFailedDocker(t)
			d.stop = make(chan struct{})
			sent := &sentSpaces{}
			prev := service.GetTransport()
			service.SetTransport(sent)
			defer service.SetTransport(prev)
			template := e.template[model.PlatformDocker]
			template.Job = "image: some:latest"
			if err := db().SaveTemplate(template, nil); err != nil {
				t.Fatal(err)
			}
			h := NewContainerHelper()
			id := e.space(func(s *model.Space) { s.TemplateId = template.Id })
			get := func() *model.Space {
				t.Helper()
				space, err := db().GetSpace(id)
				if err != nil {
					t.Fatal(err)
				}
				return space
			}
			deleted := false
			for i, request := range strings.Fields(tt.requests) {
				var err error
				switch request {
				case "stop":
					err = h.StopSpace(get())
				case "restart":
					err = h.RestartSpace(get())
				case "delete": // as DeleteUser does
					deleted = true
					h.DeleteSpace(get())
					gone := *get()
					gone.IsDeleted, gone.UpdatedAt = true, hlc.Now()
					if err = db().SaveSpace(&gone, []string{"IsDeleted", "UpdatedAt"}); err == nil {
						sent.GossipSpace(&gone)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				for i == 0 && d.stops.Load() == 0 {
					time.Sleep(time.Millisecond)
				}
				if now := get(); !now.IsPending || !now.IsDeployed {
					t.Fatalf("after %s: pending %v, deployed %v", request, now.IsPending, now.IsDeployed)
				}
			}
			time.Sleep(20 * time.Millisecond)
			close(d.stop)
			time.Sleep(700 * time.Millisecond)
			want := int32(0)
			if tt.runs {
				want = 1
			}
			now := get()
			if !deleted {
				now = ended(t, id)
			}
			if now.IsDeployed != tt.runs || now.IsDeleted != deleted || now.StartFailed || d.creates.Load() != want {
				t.Errorf("deployed %v, deleted %v, start failed %v, %d containers made; want deployed %v", now.IsDeployed, now.IsDeleted, now.StartFailed, d.creates.Load(), tt.runs)
			}
			sent.mu.Lock()
			defer sent.mu.Unlock()
			if sent.newest.IsDeleted != deleted || sent.newest.IsDeployed != tt.runs && !deleted {
				t.Errorf("the other servers have it as deleted %v, deployed %v", sent.newest.IsDeleted, sent.newest.IsDeployed)
			}
		})
	}
}

// A stop that failed leaves nothing that a later stop is taken for.
func TestStopAfterFailedStop(t *testing.T) {
	e := newExitedTest(t)
	d := newStartFailedDocker(t)
	template := e.template[model.PlatformDocker]
	template.Job = "image: some:latest"
	if err := database.GetInstance().SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	h := NewContainerHelper()
	id := e.space(func(s *model.Space) { s.TemplateId = template.Id })
	for _, request := range []func(*model.Space) error{h.RestartSpace, h.StopSpace} {
		space, err := database.GetInstance().GetSpace(id)
		if err != nil {
			t.Fatal(err)
		}
		d.noStop.Store(!d.noStop.Load()) // the restart's fails
		if err := request(space); err != nil {
			t.Fatal(err)
		}
		if now := ended(t, id); now.IsDeployed != d.noStop.Load() {
			t.Fatalf("deployed %v, the stop failed %v", now.IsDeployed, d.noStop.Load())
		}
	}
	time.Sleep(200 * time.Millisecond)
	if now := ended(t, id); now.IsDeployed || d.creates.Load() != 0 {
		t.Errorf("deployed %v, %d containers made", now.IsDeployed, d.creates.Load())
	}
}

// The moments that a held stop of the container doesn't cover: before it, as the
// shutdown script runs, and after it, with the space recorded as stopped but not
// started again yet. A space that another server deleted isn't started.
func TestStopAroundRestartsStop(t *testing.T) {
	for _, moment := range []string{"before", "after", "deleted elsewhere", "none"} {
		t.Run(moment, func(t *testing.T) {
			e := newExitedTest(t)
			d := newStartFailedDocker(t)
			db := database.GetInstance()
			template := e.template[model.PlatformDocker]
			template.Job = "image: some:latest"
			if err := db.SaveTemplate(template, nil); err != nil {
				t.Fatal(err)
			}
			user, err := db.GetUser("u")
			if err != nil {
				t.Fatal(err)
			}
			h := NewContainerHelper()
			id := e.space(func(s *model.Space) { s.TemplateId = template.Id })
			space, err := db.GetSpace(id)
			if err != nil {
				t.Fatal(err)
			}
			stop, err := h.beginStop(space, container.NewTicket(), &startFor{template, user})
			if err != nil || stop == nil {
				t.Fatal(stop, err)
			}
			request := func() {
				now, err := db.GetSpace(id)
				if err == nil {
					err = h.StopSpace(now)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if moment == "before" {
				request()
			}
			space.IsPending, space.IsDeployed, space.UpdatedAt = false, false, hlc.Now()
			space.IsDeleted = moment == "deleted elsewhere"
			if err := db.SaveSpace(space, []string{"IsPending", "IsDeployed", "IsDeleted", "UpdatedAt"}); err != nil {
				t.Fatal(err)
			}
			if moment == "after" {
				request()
			}
			h.stopEnded(space, stop)
			time.Sleep(200 * time.Millisecond)
			now, err := db.GetSpace(id)
			if err != nil {
				t.Fatal(err)
			}
			if runs := moment == "none"; now.IsPending || now.IsDeployed != runs || (d.creates.Load() == 1) != runs {
				t.Errorf("pending %v, deployed %v, %d containers made", now.IsPending, now.IsDeployed, d.creates.Load())
			}
		})
	}
}

// Nomad's jobs are stopped in the same way.
func TestStopDuringNomadRestart(t *testing.T) {
	for _, stops := range []bool{true, false} {
		t.Run(fmt.Sprintf("stop %v", stops), func(t *testing.T) {
			e := newExitedTest(t)
			var made, dead atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/v1/jobs/parse":
					fmt.Fprint(w, `{"ID":"job","Namespace":"default"}`)
				case r.Method == http.MethodPost:
					made.Store(true)
					fmt.Fprint(w, `{}`)
				case r.Method == http.MethodDelete:
					fmt.Fprint(w, `{}`)
				case dead.Load() && !made.Load():
					fmt.Fprint(w, `{"Status":"dead","Stop":true}`)
				default:
					fmt.Fprint(w, `{"Status":"running","Stop":false}`)
				}
			}))
			defer srv.Close()
			config.GetServerConfig().Nomad.Host = srv.URL
			db := database.GetInstance()
			template := e.template[model.PlatformNomad]
			template.Job = `job "job" {}`
			if err := db.SaveTemplate(template, nil); err != nil {
				t.Fatal(err)
			}
			h := NewContainerHelper()
			id := e.space(func(s *model.Space) { s.TemplateId, s.NodeId, s.ContainerId = template.Id, "", "job" })
			requests := []func(*model.Space) error{h.RestartSpace}
			if stops {
				requests = append(requests, h.StopSpace)
			}
			for _, request := range requests {
				space, err := db.GetSpace(id)
				if err == nil {
					err = request(space)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			dead.Store(true)
			time.Sleep(2500 * time.Millisecond)
			now, err := db.GetSpace(id)
			if err != nil {
				t.Fatal(err)
			}
			if now.IsPending || now.IsDeployed == stops || made.Load() == stops {
				t.Errorf("pending %v, deployed %v, job made again %v", now.IsPending, now.IsDeployed, made.Load())
			}
		})
	}
}
