package agent_server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/health"
	"github.com/paularlott/knot/internal/service"
)

// serverJustStarted has the agents of running spaces expected for the length
// of a test.
func serverJustStarted(t *testing.T) {
	service.ExpectAgents(time.Minute)
	t.Cleanup(func() { service.ExpectAgents(0) })
}

type waited struct {
	session  *agent_server.Session
	expected bool
}

func waitForSession(ctx context.Context, space *model.Space) chan waited {
	done := make(chan waited, 1)
	go func() {
		session, expected := agent_server.WaitForSession(ctx, space)
		done <- waited{session, expected}
	}()
	return done
}

func stillWaiting[T any](t *testing.T, done chan T, when string) {
	t.Helper()
	select {
	case got := <-done:
		t.Fatalf("%s: didn't wait: %v", when, got)
	case <-time.After(30 * time.Millisecond):
	}
}

func finished[T any](t *testing.T, done chan T) T {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("still waiting")
		panic("unreachable")
	}
}

func TestWaitForSession(t *testing.T) {
	f := newKeysFixture(t)
	f.space.IsDeployed = true

	t.Run("agent returns", func(t *testing.T) {
		agent_server.SetSessionWait(t, time.Minute)
		serverJustStarted(t)
		done := waitForSession(t.Context(), f.space)
		stillWaiting(t, done, "no agent")
		agent := newKeysAgent(t, f.space)
		stillWaiting(t, done, "the agent hasn't reported its ports")
		agent.report(22)
		if got := finished(t, done); got.session != agent.server || got.session.SSHPort != 22 {
			t.Errorf("got %v, want the agent's session with its ports", got)
		}
	})

	t.Run("agent never returns", func(t *testing.T) {
		agent_server.SetSessionWait(t, 50*time.Millisecond)
		serverJustStarted(t)
		done := waitForSession(t.Context(), f.space)
		stillWaiting(t, done, "no agent")
		if got := finished(t, done); got.session != nil || !got.expected {
			t.Errorf("got %v, want no session but one expected", got)
		}
	})

	t.Run("agent connects but hasn't reported its ports", func(t *testing.T) {
		agent_server.SetSessionWait(t, 50*time.Millisecond)
		serverJustStarted(t)
		newKeysAgent(t, f.space)
		if got := finished(t, waitForSession(t.Context(), f.space)); got.session != nil || !got.expected {
			t.Errorf("got %v, want no session but one expected", got)
		}
		agent_server.RemoveSession(f.space.Id)
	})

	t.Run("client gone", func(t *testing.T) {
		agent_server.SetSessionWait(t, time.Minute)
		serverJustStarted(t)
		ctx, cancel := context.WithCancel(t.Context())
		done := waitForSession(ctx, f.space)
		stillWaiting(t, done, "no agent")
		cancel()
		if got := finished(t, done); got.session != nil {
			t.Errorf("got %v, want no session", got)
		}
	})

	config.GetServerConfig().Zone = "here"
	for name, c := range map[string]struct {
		started time.Duration
		change  func(*model.Space)
	}{
		"server started a while ago": {-time.Second, func(*model.Space) {}},
		"space stopped":              {time.Minute, func(s *model.Space) { s.IsDeployed = false }},
		"space stopping":             {time.Minute, func(s *model.Space) { s.IsPending = true }},
		"space being deleted":        {time.Minute, func(s *model.Space) { s.IsDeleting = true }},
		"space in another zone":      {time.Minute, func(s *model.Space) { s.Zone = "there" }},
	} {
		t.Run(name, func(t *testing.T) {
			agent_server.SetSessionWait(t, time.Minute)
			serverJustStarted(t)
			service.ExpectAgents(c.started)
			space := *f.space
			c.change(&space)
			if got := finished(t, waitForSession(t.Context(), &space)); got.session != nil || got.expected {
				t.Errorf("got %v, want no session and none expected", got)
			}
		})
	}
}

// spaceRequests are requests that need a space's agent, with the answers when
// it is there and when it should be but isn't.
var spaceRequests = map[string]struct {
	path, host  string
	ok, missing int
}{
	"web port":     {"/", "owner--web--8080.apps.test", 200, 503},
	"pool port":    {"/", "owner--farm--8080.apps.test", 200, 503},
	"web VNC":      {"/websockify", "owner--web--vnc.apps.test", 101, 503},
	"code-server":  {"/ws", codeHost, 101, 503},
	"terminal":     {"/proxy/spaces/ID/terminal/bash", "", 101, 503},
	"ssh":          {"/proxy/spaces/web/ssh/", "", 101, 503},
	"port forward": {"/proxy/spaces/web/port/8080", "", 101, 503},
	"pool forward": {"/proxy/spaces/farm/port/8080", "", 101, 503},
	"port tunnel":  {"/tunnel/spaces/web/8080", "", 101, 404},
}

// newReturnFixture is a server that has just started, with a running space
// that is also a pool's member, whose agent isn't back.
func newReturnFixture(t *testing.T) *connFixture {
	t.Helper()
	f := newConnFixture(t)
	db := database.GetInstance()
	pool := model.NewPoolDefinition("farm", f.space.TemplateId, "", 1, f.owner.Id)
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeletePoolDefinition(pool) })
	f.space.PoolId = pool.Id
	f.saveSpace(t)

	service.SetPoolSessionProvider(agent_server.GetPoolSessionState)
	t.Cleanup(func() { service.SetPoolSessionProvider(nil) })
	agent_server.RemoveSession(f.space.Id)
	health.Set(f.space.Id, false, 0) // as the server does when it starts
	t.Cleanup(func() { health.Delete(f.space.Id) })
	serverJustStarted(t)
	return f
}

// ask makes one of spaceRequests, and gives the answer's status and headers.
func (f *connFixture) ask(t *testing.T, user *model.User, name string) chan *http.Response {
	t.Helper()
	c := spaceRequests[name]
	path := strings.Replace(c.path, "ID", f.space.Id, 1)
	r := f.request(t, user, http.MethodGet, path, c.host, "")
	if c.ok == http.StatusSwitchingProtocols {
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	}
	done := make(chan *http.Response, 1)
	go func() {
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Error(err)
			res = &http.Response{}
		} else {
			res.Body.Close()
		}
		done <- res
	}()
	return done
}

// A request that comes while the space's agent is still to connect again to a
// server that has just started waits for it, whatever it is for.
func TestRequestsWaitForReturningAgent(t *testing.T) {
	for name, c := range spaceRequests {
		t.Run(name, func(t *testing.T) {
			f := newReturnFixture(t)
			agent_server.SetSessionWait(t, time.Minute)
			done := f.ask(t, f.owner, name)
			stillWaiting(t, done, "no agent")
			health.Set(f.space.Id, true, 0) // for a request that takes until now to get there
			f.connectAgent(t, f.space)
			agent_server.SetReported(f.space.Id)
			if res := finished(t, done); res.StatusCode != c.ok {
				t.Errorf("status %d once the agent is back, want %d", res.StatusCode, c.ok)
			}
		})
	}
}

// So do commands and scripts.
func TestCommandsWaitForReturningAgent(t *testing.T) {
	f := newReturnFixture(t)
	agent_server.SetSessionWait(t, time.Minute)
	id := f.space.Id
	calls := []*conn{
		f.hold(t, f.owner, "run request", http.MethodPost, "/run/"+id, "", runForever),
		f.hold(t, f.owner, "script request", http.MethodPost, "/script/"+id, "", `{"content":"x"}`),
	}
	wantOpen(t, calls...)
	f.connectAgent(t, f.space)
	agent_server.SetReported(id)
	wantOpen(t, calls...)
}

func TestRequestsWhenAgentDoesNotReturn(t *testing.T) {
	for name, c := range spaceRequests {
		t.Run(name, func(t *testing.T) {
			f := newReturnFixture(t)
			agent_server.SetSessionWait(t, 50*time.Millisecond)
			res := finished(t, f.ask(t, f.owner, name))
			if res.StatusCode != c.missing || (c.missing == http.StatusServiceUnavailable) != (res.Header.Get("Retry-After") != "") {
				t.Errorf("status %d, Retry-After %q, want %d", res.StatusCode, res.Header.Get("Retry-After"), c.missing)
			}

			// Later on it is as if the space weren't there, at once
			agent_server.SetSessionWait(t, time.Minute)
			service.ExpectAgents(0)
			want := http.StatusNotFound
			if name == "pool forward" {
				want = http.StatusServiceUnavailable // for a pool without members
			}
			if res := finished(t, f.ask(t, f.owner, name)); res.StatusCode != want {
				t.Errorf("a while after the start: status %d, want %d", res.StatusCode, want)
			}
		})
	}
}

// Someone who may not use the space is answered at once, as at any other time.
func TestRequestsWithoutAccessDoNotWait(t *testing.T) {
	for name := range spaceRequests {
		if name == "web port" || name == "pool port" {
			continue // open to anyone
		}
		t.Run(name, func(t *testing.T) {
			f := newReturnFixture(t)
			agent_server.SetSessionWait(t, time.Minute)
			f.space.Shares = []string{f.ben.Id}
			f.saveSpace(t)
			during := finished(t, f.ask(t, f.ann, name))
			service.ExpectAgents(0)
			after := finished(t, f.ask(t, f.ann, name))
			if during.StatusCode != after.StatusCode || during.Header.Get("Retry-After") != "" {
				t.Errorf("status %d just after the start, %d later", during.StatusCode, after.StatusCode)
			}
		})
	}
}

// A pool member whose agent is back and says it is unhealthy isn't given
// requests, even just after the server started.
func TestReturnedUnhealthyPoolMemberIsNotUsed(t *testing.T) {
	f := newReturnFixture(t)
	agent_server.SetSessionWait(t, time.Minute)
	f.connectAgent(t, f.space)
	agent_server.SetReported(f.space.Id)
	if res := finished(t, f.ask(t, f.owner, "pool port")); res.StatusCode != http.StatusNotFound {
		t.Errorf("status %d, want 404", res.StatusCode)
	}
}
