package nomad

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A job that Nomad can't place is given up, and stopped, after a while; it is
// never recorded as such while Nomad may still run it.
func TestMonitorGivesUpOnStuckJob(t *testing.T) {
	prevTimeout, prevPoll := jobMonitorTimeout, jobSlowPoll
	jobMonitorTimeout, jobSlowPoll = 100*time.Millisecond, 10*time.Millisecond
	defer func() { jobMonitorTimeout, jobSlowPoll = prevTimeout, prevPoll }()

	for name, tt := range map[string]struct {
		refusals  int32 // how many times the job can't be stopped
		late      bool  // the job runs after all, as it can't be stopped
		stopping  bool  // of a space that is being stopped
		gone      bool  // the space was deleted since
		again     bool  // it was started again since
		started   time.Duration
		deployed  bool
		fails     bool
		deletions int32
	}{
		"stopped":                     {fails: true, deletions: 1},
		"stopped at the second try":   {refusals: 1, fails: true, deletions: 2},
		"runs after all":              {refusals: 1000, late: true, deployed: true, deletions: 1},
		"long begun, as seen at boot": {started: time.Hour, fails: true, deletions: 1},
		"a stop that takes long":      {stopping: true},
		"deleted since":               {gone: true, deletions: 1},
		"started again since":         {again: true},
	} {
		t.Run(name, func(t *testing.T) {
			var deletions, reads atomic.Int32
			var stopped atomic.Bool
			id := uuid.NewString()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodDelete {
					if deletions.Add(1) <= tt.refusals {
						w.WriteHeader(500)
					} else {
						stopped.Store(true)
					}
					fmt.Fprint(w, `{}`)
					return
				}
				n := reads.Add(1)
				job := func(status string, stop bool) {
					job := map[string]any{"Status": status, "Stop": stop}
					setOwner(job, id)
					json.NewEncoder(w).Encode(job)
				}
				switch {
				case stopped.Load() || tt.stopping && n > 3:
					job("dead", true)
				case tt.stopping:
					job("running", true)
				case tt.late && deletions.Load() > 0:
					job("running", false)
				default:
					job("pending", false)
				}
			}))
			defer srv.Close()
			prev := config.GetServerConfig()
			config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}, Nomad: config.NomadConfig{Host: srv.URL}})
			defer config.SetServerConfig(prev)

			space := &model.Space{Id: id, Name: id, UserId: "u", ContainerId: "job-" + id, IsPending: true, IsDeleted: tt.gone, StartedAt: time.Now().Add(-tt.started)}
			db := database.GetInstance()
			stored := *space
			stored.StartedAt = space.StartedAt.Round(time.Second) // as MySQL keeps it
			if tt.again {
				stored.StartedAt = stored.StartedAt.Add(time.Minute)
			}
			if err := db.SaveSpace(&stored, nil); err != nil {
				t.Fatal(err)
			}
			over := tt.gone || tt.again
			wait := 5 * time.Second
			if over {
				wait = time.Second
			}
			client, err := NewClient()
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			client.MonitorJobState(space, func() { close(done) })
			select {
			case <-done:
				if over {
					t.Fatal("recorded what is no longer its business")
				}
			case <-time.After(wait):
				if !over {
					t.Fatal("still starting")
				}
			}
			now, err := db.GetSpace(id)
			if err != nil {
				t.Fatal(err)
			}
			if now.IsPending != over || now.IsDeployed != tt.deployed || now.StartFailed != tt.fails || deletions.Load() != tt.deletions {
				t.Errorf("pending %v, deployed %v, start failed %v, %d deletions", now.IsPending, now.IsDeployed, now.StartFailed, deletions.Load())
			}
		})
	}
}
