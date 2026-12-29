package nomad

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// setOwner gives a job the registration key of a space's agent.
func setOwner(job map[string]any, spaceId string) {
	name, key, _ := strings.Cut(container.AgentRegistrationEnv(config.GetServerConfig(), spaceId)[0], "=")
	job["TaskGroups"] = []any{map[string]any{"Tasks": []any{map[string]any{"Env": map[string]any{name: key}}}}}
}

// Which jobs nobody else is going to stop, by what was asked and when.
func TestJobToStop(t *testing.T) {
	at := hlc.Now()
	long := hlc.FromTime(time.Now().Add(-2 * jobStopWait))
	for name, tt := range map[string]struct {
		made   hlc.Timestamp // the request the job was made for
		status string
		stop   bool
		now    model.Space
		want   bool
	}{
		"stop asked as it starts":                {made: at - 1, status: "pending", now: model.Space{AskedAt: at, IsPending: true}, want: true},
		"stop asked, runs already":               {made: at - 1, status: "running", now: model.Space{AskedAt: at}, want: true},
		"stop asked, is being stopped":           {made: at - 1, status: "running", stop: true, now: model.Space{AskedAt: at}},
		"stop asked, is dead":                    {made: at - 1, status: "dead", now: model.Space{AskedAt: at}},
		"starts as asked":                        {made: at, status: "pending", now: model.Space{AskedAt: at, AskedToRun: true, IsPending: true}},
		"started again since, not heard of yet":  {made: at + 1, status: "running", now: model.Space{AskedAt: at, IsPending: true}},
		"shutdown script runs":                   {made: at - 1, status: "running", now: model.Space{AskedAt: at, IsPending: true, IsDeployed: true, UpdatedAt: hlc.Now()}},
		"its server never stopped it":            {made: at - 1, status: "running", now: model.Space{AskedAt: at, IsPending: true, IsDeployed: true, UpdatedAt: long}, want: true},
		"never stopped for a restart":            {made: at - 1, status: "running", now: model.Space{AskedAt: at, AskedToRun: true, IsPending: true, IsDeployed: true, UpdatedAt: long}, want: true},
		"from before requests were recorded":     {status: "running", now: model.Space{IsPending: true, IsDeployed: true, UpdatedAt: long}, want: true},
		"the same, its shutdown script runs":     {status: "running", now: model.Space{IsPending: true, IsDeployed: true, UpdatedAt: hlc.Now()}},
		"the same, starting":                     {status: "pending", now: model.Space{IsPending: true, UpdatedAt: long}},
		"stopped, then started by an old server": {status: "pending", now: model.Space{AskedAt: at, IsPending: true, UpdatedAt: long}},
		"an old server never stopped it":         {made: at, status: "running", now: model.Space{AskedAt: at, AskedToRun: true, IsPending: true, IsDeployed: true, UpdatedAt: long}, want: true},
	} {
		job := map[string]any{"Status": tt.status, "Stop": tt.stop}
		if tt.made != 0 {
			setJobAsked(job, tt.made)
		}
		// as Nomad gives it back
		data, _ := json.Marshal(job)
		job = map[string]any{}
		if err := json.Unmarshal(data, &job); err != nil {
			t.Fatal(err)
		}
		if got := jobToStop(job, &tt.now); got != tt.want {
			t.Errorf("%s: %v, want %v", name, got, tt.want)
		}
	}
}

// A job that its server never got to stop is stopped by whoever watches it, and
// one started for a later request than the server knows of is left.
func TestJobsSeenByAnotherServer(t *testing.T) {
	var deletions atomic.Int32
	id := uuid.NewString()
	at := hlc.FromTime(time.Now().Add(-time.Hour))
	made := at - 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			deletions.Add(1)
		}
		job := map[string]any{"Status": "running"}
		if deletions.Load() > 0 {
			job = map[string]any{"Status": "dead", "Stop": true}
		}
		if made != 0 {
			setJobAsked(job, made)
		}
		setOwner(job, id)
		json.NewEncoder(w).Encode(job)
	}))
	defer srv.Close()
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}, Nomad: config.NomadConfig{Host: srv.URL}})
	defer config.SetServerConfig(prev)
	client, err := NewClient()
	if err != nil {
		t.Fatal(err)
	}

	space := &model.Space{Id: id, Name: id, UserId: "u", ContainerId: "job-" + id, NomadNamespace: "default", IsPending: true, IsDeployed: true, AskedAt: at, UpdatedAt: at}
	if err := database.GetInstance().SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	client.MonitorJobState(space, func() { close(done) })
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("still stopping")
	}
	if now, err := database.GetInstance().GetSpace(id); err != nil || now.IsPending || now.IsDeployed || deletions.Load() != 1 {
		t.Errorf("pending %v, deployed %v, %d deletions, %v", now.IsPending, now.IsDeployed, deletions.Load(), err)
	}

	deletions.Store(0)
	stopped := &model.Space{Id: id, ContainerId: space.ContainerId, NomadNamespace: "default", AskedAt: at}
	made = at + 1
	if err := client.StopSpaceRuntime(stopped); err != nil || deletions.Load() != 0 {
		t.Errorf("started since: %d deletions, %v", deletions.Load(), err)
	}
	made = at - 1
	if err := client.StopSpaceRuntime(stopped); err != nil || deletions.Load() != 1 {
		t.Errorf("left running: %d deletions, %v", deletions.Load(), err)
	}
}

// A space that a server from before requests were recorded was stopping, when it
// was replaced as the shutdown script ran, is stopped after all.
func TestStopLeftByOldServer(t *testing.T) {
	var stopped atomic.Bool
	id := uuid.NewString()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			stopped.Store(true)
		}
		job := map[string]any{"Status": "running"}
		if stopped.Load() {
			job = map[string]any{"Status": "dead", "Stop": true}
		}
		setOwner(job, id)
		json.NewEncoder(w).Encode(job)
	}))
	defer srv.Close()
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}, Nomad: config.NomadConfig{Host: srv.URL}})
	defer config.SetServerConfig(prev)
	client, err := NewClient()
	if err != nil {
		t.Fatal(err)
	}
	space := &model.Space{Id: id, Name: id, UserId: "u", ContainerId: "job-" + id, NomadNamespace: "default", IsPending: true, IsDeployed: true, UpdatedAt: hlc.FromTime(time.Now().Add(-time.Hour))}
	if err := database.GetInstance().SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	client.MonitorJobState(space, nil)
	time.Sleep(1500 * time.Millisecond)
	if now, err := database.GetInstance().GetSpace(id); err != nil || now.IsPending || now.IsDeployed || !stopped.Load() {
		t.Errorf("pending %v, deployed %v, job stopped %v, %v", now.IsPending, now.IsDeployed, stopped.Load(), err)
	}
}
