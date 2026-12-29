package helper

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A server that restarts goes on watching the Nomad jobs of spaces that were
// starting or stopping, and stops none that came up meanwhile.
func TestPendingJobsAfterRestart(t *testing.T) {
	for name, tt := range map[string]struct {
		status   string
		stopped  bool
		stopping bool
		noJob    bool
		deployed bool
		fails    bool
	}{
		"came up":                      {status: "running", deployed: true},
		"ended by itself":              {status: "dead", fails: true},
		"stopped as it started":        {status: "dead", stopped: true},
		"stopped, as it was to be":     {status: "dead", stopped: true, stopping: true},
		"went down before the job was": {noJob: true, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newExitedTest(t)
			var deletions atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				job := fmt.Sprintf(`{"ID":"job","Status":%q,"Stop":%v}`, tt.status, tt.stopped)
				switch {
				case r.Method == http.MethodDelete:
					deletions.Add(1)
					fmt.Fprint(w, `{}`)
				case strings.HasPrefix(r.URL.Path, "/v1/jobs"):
					fmt.Fprint(w, "["+job+"]")
				default:
					fmt.Fprint(w, job)
				}
			}))
			defer srv.Close()
			config.GetServerConfig().Nomad.Host = srv.URL

			id := e.space(func(s *model.Space) {
				s.TemplateId, s.NodeId, s.ContainerId = e.template[model.PlatformNomad].Id, "", "job"
				s.IsPending, s.IsDeployed = true, tt.stopping
				if tt.noJob {
					s.ContainerId = ""
				}
			})
			h := NewContainerHelper()
			h.CleanupOnBoot()
			h.WatchPendingJobs()
			ended(t, id)
			now, err := database.GetInstance().GetSpace(id)
			if err != nil || now.IsDeployed != tt.deployed || now.StartFailed != tt.fails || deletions.Load() != 0 {
				t.Errorf("deployed %v, start failed %v, %d jobs stopped, %v", now.IsDeployed, now.StartFailed, deletions.Load(), err)
			}
		})
	}
}

// A server that boots while another is making a space's job leaves it to that:
// it says nothing of the start for a while, and if it does then, the start that
// is under way still has the last word.
func TestPendingJobsLiveStartWins(t *testing.T) {
	for _, tt := range []struct {
		name, lastJob string
		waits         bool
	}{
		{"new space", "", true},
		{"started before", "job", true},
		{"takes too long", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prev := jobMadeWithin
			defer func() { jobMadeWithin = prev }()
			if !tt.waits {
				jobMadeWithin = 0
			}
			e := newExitedTest(t)
			parsing, release := make(chan struct{}), make(chan struct{})
			var made atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/v1/jobs/parse":
					close(parsing)
					<-release
					fmt.Fprint(w, `{"ID":"job","Namespace":"default"}`)
				case r.Method == http.MethodPost:
					made.Store(true)
					fmt.Fprint(w, `{}`)
				case made.Load():
					fmt.Fprint(w, `{"ID":"job","Status":"running","Stop":false}`)
				default:
					fmt.Fprint(w, `{"ID":"job","Status":"dead","Stop":true}`)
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
			user, err := db.GetUser("u")
			if err != nil {
				t.Fatal(err)
			}
			id := e.space(func(s *model.Space) {
				s.TemplateId, s.NodeId, s.IsDeployed, s.ContainerId = template.Id, "", false, tt.lastJob
			})
			space, err := db.GetSpace(id)
			if err != nil {
				t.Fatal(err)
			}
			h := NewContainerHelper()
			result := make(chan error, 1)
			go func() { result <- h.StartSpace(space, template, user) }()
			<-parsing
			h.WatchPendingJobs()
			time.Sleep(700 * time.Millisecond)
			if now, _ := db.GetSpace(id); now.IsPending != tt.waits || now.StartFailed == tt.waits {
				t.Errorf("before the job is made: pending %v, start failed %v", now.IsPending, now.StartFailed)
			}
			close(release)
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if now, _ := db.GetSpace(id); now.StartFailed {
				t.Error("still failed once the job is made")
			}
			ended(t, id)
			time.Sleep(700 * time.Millisecond)
			if now, _ := db.GetSpace(id); !now.IsDeployed || now.IsPending || now.StartFailed {
				t.Errorf("deployed %v, pending %v, start failed %v", now.IsDeployed, now.IsPending, now.StartFailed)
			}
		})
	}
}
