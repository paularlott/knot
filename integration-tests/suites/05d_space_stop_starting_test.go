//go:build integration

package suites

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/database/model"
)

// heldDocker passes calls on to the real Docker, having those whose path ends
// in what is held wait until released or given up.
type heldDocker struct {
	*httptest.Server
	mu      sync.Mutex
	path    string
	release chan struct{}
	waiting chan struct{}
	made    atomic.Int32 // the containers asked for
}

func newHeldDocker(t *testing.T, host string) *heldDocker {
	t.Helper()
	target, err := url.Parse(host)
	if err != nil {
		t.Fatal(err)
	}
	network, address := "tcp", target.Host
	if target.Scheme == "unix" {
		network, address = "unix", target.Path
	}
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "docker"})
	proxy.FlushInterval = -1
	proxy.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}
	d := &heldDocker{}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create") {
			d.made.Add(1)
		}
		release, waiting := d.release, d.waiting
		held := release != nil && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, d.path)
		d.mu.Unlock()
		if held {
			select {
			case waiting <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(d.Close)
	return d
}

// hold has calls to path wait, from now on, and returns what lets them go on.
func (d *heldDocker) hold(path string) (release func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := make(chan struct{})
	d.path, d.release, d.waiting = path, c, make(chan struct{}, 1)
	return sync.OnceFunc(func() {
		close(c)
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.release == c {
			d.release = nil
		}
	})
}

// reached waits for a call that is held.
func (d *heldDocker) reached(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	waiting := d.waiting
	d.mu.Unlock()
	select {
	case <-waiting:
	case <-time.After(time.Minute):
		t.Fatal("the call that is held wasn't made")
	}
}

// TestSpaceStopWhileStarting stops, restarts and deletes a space whose image is
// still being pulled or whose container is about to run. The start that was
// under way must leave nothing behind, nor undo what was asked for after it. The
// same goes for a running space that is being stopped, for a restart or not.
func TestSpaceStopWhileStarting(t *testing.T) {
	harness.Feature(t, "space-lifecycle")
	host := cfg.DockerHost
	switch cfg.Runtime {
	case "docker":
	case "podman": // is called as docker is
		if host = os.Getenv("KNOT_PODMAN_HOST"); host == "" {
			t.Skip("KNOT_PODMAN_HOST must name podman's socket")
		}
	default:
		t.Skip("holds up calls to docker or podman")
	}
	docker := newHeldDocker(t, host)
	held := *cfg
	if through := "tcp://" + docker.Listener.Addr().String(); cfg.Runtime == "podman" {
		t.Setenv("KNOT_PODMAN_HOST", through)
	} else {
		held.DockerHost = through
	}
	s, err := harness.StartServer(&held, bins, "stopstart")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	u, err := harness.ProvisionAdmin(s, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	template, err := harness.CreateTemplate(s, u.Client, uniqueName("it-stopstart"), harness.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := testCtx(900)
	defer cancel()

	containers := func(user, name string) string {
		out, err := exec.Command(cfg.Runtime, "ps", "-a", "--filter", "name=^/?"+user+"-"+name+"$", "--format", "{{.ID}} {{.State}}").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	do := func(what string, f func(context.Context, string) (int, error), id string) {
		t.Helper()
		if code, err := f(ctx, id); err != nil {
			t.Fatalf("%s: %v (status %d)", what, err, code)
		}
	}
	space := func(id string) *apiclient.SpaceDefinition {
		t.Helper()
		now, _, err := u.Client.GetSpace(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return now
	}
	settled := func(id string) {
		t.Helper()
		if !waitForCond(60, func() bool { return !space(id).IsPending }) {
			t.Fatalf("still pending: %+v", space(id))
		}
	}
	// stays checks for a while that the space is as wanted, with its units and
	// one container if it runs and nothing if not.
	stays := func(t *testing.T, id, name string, deployed bool) {
		t.Helper()
		for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			now := space(id)
			if now.IsPending || now.IsDeployed != deployed || now.StartFailed {
				t.Fatalf("pending %v, deployed %v, start failed %v; want deployed %v; containers %q", now.IsPending, now.IsDeployed, now.StartFailed, deployed, containers("admin", name))
			}
		}
		got := containers("admin", name)
		if deployed && (!strings.HasSuffix(got, " running") || strings.Contains(got, "\n")) || !deployed && got != "" {
			t.Fatalf("containers %q, deployed %v", got, deployed)
		}
		quota, err := u.Client.GetUserQuota(ctx, u.Id)
		if err != nil {
			t.Fatal(err)
		}
		if used := quota.UsedComputeUnits; (used == 2) != deployed || (used == 0) == deployed {
			t.Fatalf("%d compute units used, deployed %v", used, deployed)
		}
	}

	for _, at := range []struct{ name, path string }{{"pull", "/images/create"}, {"run", "/start"}} {
		for _, then := range []string{"stop", "stop and start", "restart", "stop and delete"} {
			t.Run(at.name+" "+then, func(t *testing.T) {
				name := uniqueName("it-stopstart")
				first := docker.hold(at.path)
				defer first()
				id := harness.CreateSpace(t, u.Client, name, template, u.Id)
				t.Cleanup(func() {
					if then != "stop and delete" {
						harness.DeleteSpaceAndWaitGone(t, u.Client, id)
					}
					harness.RemoveSpaceContainer(cfg, "admin-"+name)
				})
				docker.reached(t)
				if now := space(id); !now.IsPending || now.IsDeployed {
					t.Fatalf("while it starts: %+v", now)
				}
				if at.name == "run" { // what is asked for waits for the container to run
					time.AfterFunc(2*time.Second, first)
				}
				if then == "restart" {
					do("restart", u.Client.RestartSpace, id)
					time.Sleep(2 * time.Second)
					first()
					if !waitForCond(60, func() bool { now := space(id); return now.IsDeployed && !now.IsPending }) {
						t.Errorf("not started again: %+v", space(id))
					}
					stays(t, id, name, true)
					return
				}
				do("stop", u.Client.StopSpace, id)
				settled(id)
				switch then {
				case "stop":
					first()
					stays(t, id, name, false)
				case "stop and start":
					second := docker.hold(at.path)
					defer second()
					do("start again", u.Client.StartSpace, id)
					first()
					docker.reached(t)
					for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
						if now := space(id); !now.IsPending || now.IsDeployed {
							t.Errorf("the first start's end showed on the second: pending %v, deployed %v", now.IsPending, now.IsDeployed)
							break
						}
					}
					second()
					settled(id)
					stays(t, id, name, true)
				case "stop and delete":
					do("delete", u.Client.DeleteSpace, id)
					first()
					time.Sleep(8 * time.Second)
					if got := containers("admin", name); got != "" {
						t.Fatalf("left behind: %s", got)
					}
				}
			})
		}
	}

	for _, tt := range []struct {
		requests string
		runs     bool
	}{
		{"restart stop", false},
		{"restart stop restart", true},
		{"stop restart", true},
		{"stop restart stop", false},
	} {
		t.Run("running "+tt.requests, func(t *testing.T) {
			name := uniqueName("it-stopstart")
			id := harness.CreateSpace(t, u.Client, name, template, u.Id)
			t.Cleanup(func() {
				harness.DeleteSpaceAndWaitGone(t, u.Client, id)
				harness.RemoveSpaceContainer(cfg, "admin-"+name)
			})
			if !waitForCond(120, func() bool { now := space(id); return now.IsDeployed && !now.IsPending }) {
				t.Fatalf("not started: %+v", space(id))
			}
			made := docker.made.Load()
			release := docker.hold("/stop")
			defer release()
			for i, request := range strings.Fields(tt.requests) {
				if request == "stop" {
					do(request, u.Client.StopSpace, id)
				} else {
					do(request, u.Client.RestartSpace, id)
				}
				if i == 0 {
					docker.reached(t)
				}
				if now := space(id); !now.IsPending || !now.IsDeployed {
					t.Fatalf("after %s, while it stops: %+v", request, now)
				}
			}
			release()
			if !waitForCond(60, func() bool { now := space(id); return now.IsDeployed == tt.runs && !now.IsPending }) {
				t.Errorf("deployed isn't %v: %+v", tt.runs, space(id))
			}
			stays(t, id, name, tt.runs)
			// Nor is it started only to be stopped again
			if made = docker.made.Load() - made; (made == 1) != tt.runs || made > 1 {
				t.Errorf("%d containers made, runs %v", made, tt.runs)
			}
		})
	}

	t.Run("running restart owner deleted", func(t *testing.T) {
		owner, err := harness.CreateUser(s, u, "restartowner", []uint16{model.PermissionUseSpaces})
		if err != nil {
			t.Fatal(err)
		}
		name := uniqueName("it-stopstart")
		t.Cleanup(func() { harness.RemoveSpaceContainer(cfg, owner.Username+"-"+name) })
		id := harness.CreateSpace(t, owner.Client, name, template, owner.Id)
		if !waitForCond(120, func() bool { now := space(id); return now.IsDeployed && !now.IsPending }) {
			t.Fatalf("not started: %+v", space(id))
		}
		made := docker.made.Load()
		release := docker.hold("/stop")
		defer release()
		do("restart", owner.Client.RestartSpace, id)
		docker.reached(t)
		if err := u.Client.DeleteUser(ctx, owner.Id); err != nil {
			t.Fatal(err)
		}
		release()
		time.Sleep(8 * time.Second)
		if got := containers(owner.Username, name); got != "" {
			t.Fatalf("left behind: %s", got)
		}
		if made = docker.made.Load() - made; made != 0 {
			t.Errorf("%d containers made for the deleted space", made)
		}
	})

	t.Run("pull stop of a pool", func(t *testing.T) {
		release := docker.hold("/images/create")
		defer release()
		created, code, err := u.Client.CreatePool(ctx, &apiclient.PoolRequest{Name: uniqueName("it-stopstart"), TemplateId: template, DesiredCount: 1, Active: true})
		if err != nil {
			t.Fatalf("create pool: %v (status %d)", err, code)
		}
		docker.reached(t)
		pool, _, err := u.Client.GetPool(ctx, created.Id)
		if err != nil || len(pool.Members) != 1 {
			t.Fatalf("pool %+v, %v", pool, err)
		}
		id := pool.Members[0].Id
		name := space(id).Name
		t.Cleanup(func() {
			harness.RemoveSpaceContainer(cfg, "admin-"+name)
			u.Client.DeletePool(ctx, created.Id)
		})
		do("stop the pool", u.Client.StopPool, created.Id)
		settled(id)
		release()
		stays(t, id, name, false)
	})

	t.Run("pull owner deleted", func(t *testing.T) {
		owner, err := harness.CreateUser(s, u, "stopowner", []uint16{model.PermissionUseSpaces})
		if err != nil {
			t.Fatal(err)
		}
		release := docker.hold("/images/create")
		defer release()
		name := uniqueName("it-stopstart")
		t.Cleanup(func() { harness.RemoveSpaceContainer(cfg, owner.Username+"-"+name) })
		harness.CreateSpace(t, owner.Client, name, template, owner.Id)
		docker.reached(t)
		if err := u.Client.DeleteUser(ctx, owner.Id); err != nil {
			t.Fatal(err)
		}
		release()
		time.Sleep(8 * time.Second)
		if got := containers(owner.Username, name); got != "" {
			t.Fatalf("left behind: %s", got)
		}
	})
}
