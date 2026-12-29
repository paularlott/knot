package helper

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// A space found running though a stop was asked for last is stopped, as is one
// left starting by a server that is gone, whose stop was asked for meanwhile.
func TestSpacesLeftByOtherServers(t *testing.T) {
	long := hlc.FromTime(time.Now().Add(-time.Hour))
	for name, tt := range map[string]struct {
		edit    func(*model.Space)
		waits   time.Duration
		stopped bool
	}{
		"runs though asked to stop":  {edit: func(s *model.Space) { s.IsDeployed, s.AskedAt = true, long }, stopped: true},
		"runs as asked":              {edit: func(s *model.Space) { s.IsDeployed, s.AskedAt, s.AskedToRun = true, long, true }},
		"left starting, then a stop": {edit: func(s *model.Space) { s.IsPending, s.AskedAt = true, long }, waits: 30 * time.Minute, stopped: true},
		"left stopping":              {edit: func(s *model.Space) { s.IsPending, s.IsDeployed, s.AskedAt = true, true, long }, waits: 30 * time.Minute, stopped: true},
		"another is stopping it":     {edit: func(s *model.Space) { s.IsPending, s.IsDeployed, s.AskedAt = true, true, long }, waits: 2 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			e := newExitedTest(t)
			n := newOwnedJobs(t)
			job := "u-app-" + uuid.NewString()[:8]
			id := e.space(func(s *model.Space) {
				s.TemplateId, s.NodeId, s.NomadNamespace, s.ContainerId = e.template[model.PlatformNomad].Id, "", "default", job
				s.IsDeployed, s.StartedAt, s.UpdatedAt = false, time.Now(), long
				tt.edit(s)
			})
			n.owner[job], n.asked[job] = id, long-1
			NewContainerHelper().watchPendingJobs(tt.waits)
			time.Sleep(1500 * time.Millisecond)
			now, err := database.GetInstance().GetSpace(id)
			if err != nil {
				t.Fatal(err)
			}
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.stopped[job] != tt.stopped || tt.stopped && (now.IsPending || now.IsDeployed || now.StartFailed) {
				t.Errorf("job stopped %v, pending %v, deployed %v, start failed %v", n.stopped[job], now.IsPending, now.IsDeployed, now.StartFailed)
			}
		})
	}
}

// A stop that Nomad refuses leaves the space running, as whoever asked is told,
// so that no other server stops it later.
func TestRefusedStopIsWithdrawn(t *testing.T) {
	e := newExitedTest(t)
	n := newOwnedJobs(t)
	n.refuse = true
	job := "u-app-" + uuid.NewString()[:8]
	id := e.space(func(s *model.Space) {
		s.TemplateId, s.NodeId, s.NomadNamespace, s.ContainerId = e.template[model.PlatformNomad].Id, "", "default", job
	})
	n.owner[job] = id
	sent := &sentSpaces{}
	prev := service.GetTransport()
	service.SetTransport(sent)
	defer service.SetTransport(prev)
	space, err := database.GetInstance().GetSpace(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := NewContainerHelper().StopSpace(space); err == nil {
		t.Fatal("no error")
	}
	now, err := database.GetInstance().GetSpace(id)
	if err != nil || !now.IsDeployed || now.IsPending || now.StopAsked() || now.AskedAt == 0 {
		t.Errorf("stored as %+v, %v", now, err)
	}
	if sent.newest.StopIgnored() || sent.newest.IsPending {
		t.Errorf("the others have pending %v, stop asked %v", sent.newest.IsPending, sent.newest.StopAsked())
	}
}

// A space that is recorded as running though it was asked to stop is only
// stopped if its job says so too. The record is put right if it is that which
// is wrong, once, and nothing is changed if Nomad doesn't answer.
func TestStopAsAskedGoesByTheJob(t *testing.T) {
	asked := hlc.FromTime(time.Now().Add(-time.Hour))
	for name, tt := range map[string]struct {
		made         hlc.Timestamp
		others       bool // the job is another space's
		gone, silent bool
		badClient    bool

		stopped, deployed, stopAsked bool // the job, and the space as recorded then
	}{
		"made before the stop":            {made: asked - 1, stopped: true, stopAsked: true},
		"made for a later request":        {made: asked + 1, deployed: true, stopAsked: true},
		"made by a server that tells not": {deployed: true},
		"another space's":                 {made: asked - 1, others: true, stopAsked: true},
		"gone":                            {gone: true, stopAsked: true},
		"no answer":                       {silent: true, deployed: true, stopAsked: true},
		"no client":                       {made: asked - 1, badClient: true, deployed: true, stopAsked: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newExitedTest(t)
			n := newOwnedJobs(t)
			job := "u-app-" + uuid.NewString()[:8]
			id := e.space(func(s *model.Space) {
				s.TemplateId, s.NodeId, s.NomadNamespace, s.ContainerId = e.template[model.PlatformNomad].Id, "", "default", job
				s.AskedAt, s.UpdatedAt = asked, asked
			})
			n.asked[job], n.silent = tt.made, tt.silent
			if !tt.gone {
				n.owner[job] = id
			}
			if tt.others {
				n.owner[job] = uuid.NewString()
			}
			if tt.badClient {
				config.GetServerConfig().Nomad.Host = "http://[bad"
			}
			db := database.GetInstance()
			var before, now *model.Space
			for range 2 { // as when two servers do it, or one twice
				before = now
				NewContainerHelper().StopAsAsked(id)
				time.Sleep(800 * time.Millisecond)
				var err error
				if now, err = db.GetSpace(id); err != nil {
					t.Fatal(err)
				}
			}
			if now.UpdatedAt != before.UpdatedAt {
				t.Error("changed again the second time")
			}
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.stopped[job] != tt.stopped || now.IsPending || now.IsDeployed != tt.deployed || now.StopAsked() != tt.stopAsked {
				t.Errorf("job stopped %v, pending %v, deployed %v, stop asked %v", n.stopped[job], now.IsPending, now.IsDeployed, now.StopAsked())
			}
		})
	}
}

// manyLocks is a transport whose locks are held by somebody, and that counts
// who wants one.
type manyLocks struct {
	sentSpaces
	count int
}

func (m *manyLocks) LockResource(string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.count++
	return "", service.ErrLockHeld
}
func (m *manyLocks) UnlockResource(string, string) {}

// However often a server finds that a space ignores a stop, it sees to it once.
func TestStopAsAskedOnce(t *testing.T) {
	e := newExitedTest(t)
	newOwnedJobs(t)
	locks := &manyLocks{}
	prev, prevRetry := service.GetTransport(), stopAsAskedRetry
	service.SetTransport(locks)
	stopAsAskedRetry = 300 * time.Millisecond
	id := e.space(func(s *model.Space) {
		s.TemplateId, s.NodeId, s.NomadNamespace, s.ContainerId = e.template[model.PlatformNomad].Id, "", "default", "job"
		s.AskedAt = hlc.Now()
	})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { NewContainerHelper().StopAsAsked(id) })
	}
	time.Sleep(100 * time.Millisecond)
	locks.mu.Lock()
	if locks.count != 1 {
		t.Errorf("%d at work on it", locks.count)
	}
	locks.mu.Unlock()
	space, err := database.GetInstance().GetSpace(id)
	if err != nil {
		t.Fatal(err)
	}
	space.IsDeployed, space.UpdatedAt = false, hlc.Now() // which ends it
	if err := database.GetInstance().SaveSpace(space, []string{"IsDeployed", "UpdatedAt"}); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	stopAsAskedRetry = prevRetry
	service.SetTransport(prev)
}

// A stop or restart asked for during a first start that then fails, before
// there is a job, doesn't wait for one.
func TestRequestDuringStartThatFails(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %v", restart), func(t *testing.T) {
			e := newExitedTest(t)
			parsing, release := make(chan struct{}, 10), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/jobs/parse" {
					parsing <- struct{}{}
					<-release
				}
				w.WriteHeader(500)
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
			asked, err := db.GetSpace(id)
			if err == nil && restart {
				err = h.RestartSpace(asked)
			} else if err == nil {
				err = h.StopSpace(asked)
			}
			if err != nil {
				t.Fatal(err)
			}
			close(release)
			if <-begun == nil {
				t.Fatal("the start didn't fail")
			}
			time.Sleep(700 * time.Millisecond)
			now, err := db.GetSpace(id)
			if err != nil || now.IsPending || now.IsDeployed || now.StartFailed != restart {
				t.Errorf("pending %v, deployed %v, start failed %v, %v", now.IsPending, now.IsDeployed, now.StartFailed, err)
			}
			if tries := 1 + len(parsing); restart && tries != 2 {
				t.Errorf("%d starts, want 2", tries)
			}
			sent.mu.Lock()
			defer sent.mu.Unlock()
			if sent.newest.IsPending {
				t.Error("the other servers have it as pending")
			}
		})
	}
}
