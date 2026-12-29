package helper

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// sentSpaces has the newest record of the space sent to the other servers, which
// is the one they keep.
type sentSpaces struct {
	service.Transport
	mu     sync.Mutex
	newest model.Space
}

func (s *sentSpaces) GossipSpace(space *model.Space) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if space.UpdatedAt.After(s.newest.UpdatedAt) {
		s.newest = *space
	}
}

func (s *sentSpaces) BroadcastEvent(*service.EventEnvelope) {}
func (s *sentSpaces) IsLeader() bool                        { return false }

// The owner of a space may be deleted while Nomad has yet to run its job, on
// this server or on one that isn't the one starting it: the job must go too.
func TestDeleteWhileJobStarts(t *testing.T) {
	for _, elsewhere := range []bool{false, true} {
		t.Run(fmt.Sprintf("elsewhere %v", elsewhere), func(t *testing.T) {
			e := newExitedTest(t)
			var made, stopped atomic.Bool
			var job atomic.Value
			parsing, release := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/v1/jobs/parse":
					close(parsing)
					<-release
					fmt.Fprint(w, `{"ID":"job","Namespace":"default","TaskGroups":[{"Tasks":[{"Name":"t"}]}]}`)
				case r.Method == http.MethodPost:
					var body struct{ Job map[string]any }
					json.NewDecoder(r.Body).Decode(&body)
					groups, _ := json.Marshal(body.Job["TaskGroups"]) // with the agent's key
					job.Store(string(groups))
					made.Store(true)
					fmt.Fprint(w, `{}`)
				case r.Method == http.MethodDelete:
					stopped.Store(made.Load())
					fmt.Fprint(w, `{}`)
				case !made.Load():
					w.WriteHeader(404)
				case stopped.Load():
					fmt.Fprint(w, `{"Status":"dead","Stop":true}`)
				default:
					fmt.Fprintf(w, `{"Status":"pending","Stop":false,"TaskGroups":%s}`, job.Load())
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
				s.TemplateId, s.NodeId, s.IsDeployed, s.ContainerId = template.Id, "", false, ""
			})
			sent := &sentSpaces{}
			prev := service.GetTransport()
			service.SetTransport(sent)
			defer service.SetTransport(prev)

			h := NewContainerHelper()
			space, err := db.GetSpace(id)
			if err != nil {
				t.Fatal(err)
			}
			begun := make(chan error, 1)
			go func() { begun <- h.StartSpace(space, template, user) }()
			<-parsing
			remove := func() { // as DeleteUser does
				deleted, err := db.GetSpace(id)
				if err != nil {
					t.Fatal(err)
				}
				if !elsewhere {
					h.DeleteSpace(deleted)
				}
				gone := *deleted
				gone.IsDeleted, gone.UpdatedAt = true, hlc.Now()
				if err := db.SaveSpace(&gone, []string{"IsDeleted", "UpdatedAt"}); err != nil {
					t.Fatal(err)
				}
				sent.GossipSpace(&gone)
			}
			if elsewhere { // before the job is made
				remove()
			}
			close(release)
			if err := <-begun; err != nil {
				t.Fatal(err)
			}
			if !elsewhere {
				remove()
			}
			for range 2000 {
				if stopped.Load() {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if !stopped.Load() {
				t.Error("the job is left to run")
			}
			time.Sleep(1200 * time.Millisecond) // more than two looks at the job
			if now, err := db.GetSpace(id); err != nil || !now.IsDeleted || now.IsDeployed {
				t.Errorf("deleted %v, deployed %v, %v", now.IsDeleted, now.IsDeployed, err)
			}
			sent.mu.Lock()
			defer sent.mu.Unlock()
			if !sent.newest.IsDeleted {
				t.Errorf("the other servers have it again: pending %v, deployed %v", sent.newest.IsPending, sent.newest.IsDeployed)
			}
		})
	}
}
