package helper

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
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
)

// ownedJobs is Nomad with jobs of spaces, by job ID, of which it stops those it
// isn't told to refuse.
type ownedJobs struct {
	mu      sync.Mutex
	owner   map[string]string // by job, "" if the job doesn't tell
	stopped map[string]bool
	asked   map[string]hlc.Timestamp // what each was made for, if it tells
	silent  bool                     // it answers nothing
	refuse  bool
	reads   int
}

func newOwnedJobs(t *testing.T) *ownedJobs {
	n := &ownedJobs{owner: map[string]string{}, stopped: map[string]bool{}, asked: map[string]hlc.Timestamp{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		job := func(id string) map[string]any {
			env := map[string]string{}
			if n.owner[id] != "" {
				name, value, _ := strings.Cut(container.AgentRegistrationEnv(config.GetServerConfig(), n.owner[id])[0], "=")
				env[name] = value
			}
			status := "running"
			if n.stopped[id] {
				status = "dead"
			}
			meta := map[string]string{}
			if n.asked[id] != 0 {
				meta["knot_asked_at"] = strconv.FormatUint(uint64(n.asked[id]), 10)
			}
			return map[string]any{"ID": id, "Meta": meta, "Status": status, "Stop": n.stopped[id], "TaskGroups": []any{map[string]any{"Tasks": []any{map[string]any{"Env": env}}}}}
		}
		id := strings.TrimPrefix(r.URL.Path, "/v1/job/")
		_, exists := n.owner[id]
		switch {
		case n.silent:
			w.WriteHeader(500)
		case r.URL.Path == "/v1/jobs":
			jobs := []any{}
			for id := range n.owner {
				stub := job(id)
				delete(stub, "TaskGroups")
				jobs = append(jobs, stub)
			}
			json.NewEncoder(w).Encode(jobs)
		case !exists:
			w.WriteHeader(404)
		case r.Method == http.MethodDelete && n.refuse:
			w.WriteHeader(500)
			fmt.Fprint(w, `{}`)
		case r.Method == http.MethodDelete:
			n.stopped[id] = true
			fmt.Fprint(w, `{}`)
		default:
			n.reads++
			json.NewEncoder(w).Encode(job(id))
		}
	}))
	t.Cleanup(srv.Close)
	config.GetServerConfig().Nomad.Host = srv.URL
	return n
}

// boot does what a server does with the jobs of its spaces as it starts.
func boot(t *testing.T) {
	h := NewContainerHelper()
	h.CleanupOnBoot()
	h.WatchPendingJobs()
	if h, ok := any(h).(interface{ CheckNomadJobs(context.Context) }); ok {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go h.CheckNomadJobs(ctx)
	}
	time.Sleep(time.Second)
}

// The job of a deleted space that Nomad refused to stop is stopped by a server
// that starts since, this one or another, unless it is another space's by now.
func TestJobLeftOfDeletedSpace(t *testing.T) {
	for name, tt := range map[string]struct {
		owner   string // of the job
		live    bool   // there is a live space whose job has the same ID
		pending bool   // the space was still starting
		stopped bool
	}{
		"was running":                     {owner: "deleted", stopped: true},
		"was starting":                    {owner: "deleted", pending: true, stopped: true},
		"a live space has the job's name": {owner: "deleted", live: true, stopped: true},
		"it is a live space's":            {owner: "live", live: true},
		"it is an unknown space's":        {owner: "unknown"},
		"doesn't tell":                    {},
	} {
		t.Run(name, func(t *testing.T) {
			e := newExitedTest(t)
			n := newOwnedJobs(t)
			job := "u-app-" + uuid.NewString()[:8]
			ids := map[string]string{"unknown": uuid.NewString()}
			long := hlc.FromTime(time.Now().Add(-time.Hour))
			save := func(which string, edit func(*model.Space)) {
				id := uuid.NewString()
				space := &model.Space{Id: id, Name: id, UserId: "u", TemplateId: e.template[model.PlatformNomad].Id, Zone: config.GetServerConfig().Zone,
					NomadNamespace: "default", ContainerId: job, UpdatedAt: long}
				edit(space)
				if err := database.GetInstance().SaveSpace(space, nil); err != nil {
					t.Fatal(err)
				}
				ids[which] = id
			}
			for range 3 { // some were deleted before, with the job's name
				save("deleted", func(s *model.Space) { s.IsDeleted, s.IsPending, s.IsDeployed = true, tt.pending, !tt.pending })
			}
			if tt.live {
				save("live", func(s *model.Space) { s.IsDeployed = true })
			}
			n.owner[job] = ids[tt.owner]
			boot(t)
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.stopped[job] != tt.stopped {
				t.Errorf("job stopped %v, want %v", n.stopped[job], tt.stopped)
			}
			if n.reads > 1 {
				t.Errorf("the job was read %d times", n.reads)
			}
		})
	}
}

// Nomad isn't asked about each deleted space, and not about one just deleted,
// whose shutdown script may still run.
func TestDeletedSpacesAskedAboutOnce(t *testing.T) {
	e := newExitedTest(t)
	n := newOwnedJobs(t)
	var just string
	for i := range 50 {
		e.space(func(s *model.Space) {
			s.TemplateId, s.NodeId, s.NomadNamespace, s.IsDeleted = e.template[model.PlatformNomad].Id, "", "default", true
			s.UpdatedAt = hlc.FromTime(time.Now().Add(-time.Hour))
			if i == 0 {
				just, s.UpdatedAt = s.Id, hlc.Now()
				n.owner[s.Id] = s.Id
			}
		})
	}
	boot(t)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.reads != 0 || n.stopped[just] {
		t.Errorf("%d jobs were read, that of the space just deleted was stopped %v", n.reads, n.stopped[just])
	}
}

// A space that is starting is deleted, and Nomad refuses to stop its job. By the
// time it would, a new space has the job's name: its job is left alone.
func TestDeletedSpacesMonitorLeavesNewSpacesJob(t *testing.T) {
	for _, owner := range []string{"deleted", "live"} {
		t.Run(owner, func(t *testing.T) {
			e := newExitedTest(t)
			n := newOwnedJobs(t)
			job := "u-app-" + uuid.NewString()[:8]
			deleted := e.space(func(s *model.Space) {
				s.TemplateId, s.NodeId, s.NomadNamespace, s.ContainerId = e.template[model.PlatformNomad].Id, "", "default", job
				s.IsPending, s.IsDeployed, s.IsDeleted = true, false, true
			})
			live := e.space(func(s *model.Space) {
				s.TemplateId, s.NodeId, s.NomadNamespace, s.ContainerId = e.template[model.PlatformNomad].Id, "", "default", job
			})
			n.owner[job] = map[string]string{"deleted": deleted, "live": live}[owner]
			space, err := database.GetInstance().GetSpace(deleted)
			if err != nil {
				t.Fatal(err)
			}
			client, err := NewContainerHelper().createClientFor(e.template[model.PlatformNomad])
			if err != nil {
				t.Fatal(err)
			}
			client.(nomadJobs).MonitorJobState(space, nil)
			time.Sleep(500 * time.Millisecond)
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.stopped[job] != (owner == "deleted") {
				t.Errorf("job stopped %v", n.stopped[job])
			}
		})
	}
}

// What a server that was down has as stopped may have been started since by
// another, or have a job's name that is another space's by now.
func TestBootLeavesJobsOfOthers(t *testing.T) {
	for _, owner := range []string{"own", "other"} {
		t.Run(owner, func(t *testing.T) {
			e := newExitedTest(t)
			n := newOwnedJobs(t)
			job := "u-app-" + uuid.NewString()[:8]
			id := e.space(func(s *model.Space) {
				s.TemplateId, s.NodeId, s.NomadNamespace, s.ContainerId, s.IsDeployed = e.template[model.PlatformNomad].Id, "", "default", job, false
			})
			n.owner[job] = map[string]string{"own": id, "other": uuid.NewString()}[owner]
			boot(t)
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.stopped[job] != (owner == "own") {
				t.Errorf("job stopped %v", n.stopped[job])
			}
		})
	}
}
