//go:build integration

package suites

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
)

// heldRegistry is a registry that hangs up on whoever connects, at once or,
// while held, once released.
type heldRegistry struct {
	image string
	mu    sync.Mutex
	held  chan struct{}
}

func newHeldRegistry(t *testing.T) *heldRegistry {
	t.Helper()
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &heldRegistry{image: fmt.Sprintf("%s:%d/none:latest", harness.LanIP(), l.Addr().(*net.TCPAddr).Port)}
	t.Cleanup(func() { l.Close(); r.release() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			r.mu.Lock()
			held := r.held
			r.mu.Unlock()
			go func() {
				if held != nil {
					<-held
				}
				conn.Close()
			}()
		}
	}()
	return r
}

func (r *heldRegistry) hold() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held = make(chan struct{})
}

func (r *heldRegistry) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.held != nil {
		close(r.held)
		r.held = nil
	}
}

// TestClusterStartFailed has starts fail, be stopped, be cut short and work on
// one server of a zone, and both servers say which of them failed.
func TestClusterStartFailed(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	if cfg.Runtime == "apple" {
		t.Skip("pulls from a registry that fails as docker and podman see it")
	}
	z := newLostZone(t)
	a, b := startLogServers(t, z, "tcp")
	// The space's server is restarted, after which a zone may give no locks for
	// minutes if that was its leader: the other one is.
	if !waitForCond(60, func() bool {
		nodes, _, err := b.u.Client.GetClusterInfo(z.ctx)
		if err != nil {
			return false
		}
		for _, n := range *nodes {
			if n.Leader && n.Id == a.id {
				a, b = b, a
			}
			if n.Leader {
				return true
			}
		}
		return false
	}) {
		t.Fatal("the zone has no leader")
	}
	registry := newHeldRegistry(t)
	space, name := startLogSpace(t, z, a, b, registry.image, "")

	// want waits for a state on both servers, in the space and in the list. No
	// page may see the space as only stopped on the way to a failed start.
	want := func(when string, deployed, pending, failed bool) {
		t.Helper()
		for _, s := range []*startLogServer{a, b} {
			var got *apiclient.SpaceDefinition
			if !waitForCond(60, func() bool {
				now, _, err := s.u.Client.GetSpace(z.ctx, space)
				if err != nil {
					return false
				}
				got = now
				if s == a && failed && !now.IsPending && !now.IsDeployed && !now.StartFailed {
					t.Errorf("%s: seen as stopped, with no failed start", when)
				}
				return now.IsDeployed == deployed && now.IsPending == pending
			}) {
				t.Fatalf("%s: on %s the space is %+v", when, s.Name, got)
			}
			if got.StartFailed != failed {
				t.Fatalf("%s: on %s start_failed is %v, want %v", when, s.Name, got.StartFailed, failed)
			}
			list, _, err := s.u.Client.GetSpaces(z.ctx, s.u.Id, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, listed := range list.Spaces {
				if listed.Id == space && listed.StartFailed != failed {
					t.Errorf("%s: in the list of %s start_failed is %v, want %v", when, s.Name, listed.StartFailed, failed)
				}
			}
		}
	}
	start := func() {
		t.Helper()
		if err := z.startOnceLocked(a.u, space, locksRunOut); err != nil {
			t.Fatal(err)
		}
	}
	const gone = "the log of that start is no longer available"

	knot := func(want string, args ...string) {
		t.Helper()
		cmd := exec.Command(bins.Server, append(args, "--server", b.BaseURL, "--token", b.u.Token)...)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "HOME="+cmd.Dir)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), name) || !strings.Contains(string(out), want) {
			t.Errorf("knot %v: %v, want %q in\n%s", args, err, want, out)
		}
	}
	want("never started", false, false, false)
	knot("isn't running and has no log", "space", "logs", name)
	start()
	want("no image", false, false, true)
	if log := strings.Join(readUntil(t, startLog(t, z.ctx, b.u, space), "isn't running", 10*time.Second), ""); !strings.Contains(log, "Couldn't pull image") {
		t.Errorf("the start-up log doesn't say why:\n%s", log)
	}

	knot("Failed to start", "space", "list")

	if err := a.Restart(); err != nil {
		t.Fatal(err)
	}
	want("after a restart of its server", false, false, true)
	readUntil(t, startLog(t, z.ctx, a.u, space), gone, 10*time.Second)
	knot(gone, "space", "logs", name)

	// A new start, stopped by the user while the image is pulled
	registry.hold()
	start()
	want("starting again", false, true, false)
	if code, err := a.u.Client.StopSpace(z.ctx, space); err != nil {
		t.Fatalf("stop: %v (status %d)", err, code)
	}
	registry.release()
	readUntil(t, startLog(t, z.ctx, a.u, space), "This start was given up", time.Minute)
	time.Sleep(time.Second)
	want("stopped by the user as it started", false, false, false)

	// Its server is killed during a start
	registry.hold()
	start()
	want("starting before the crash", false, true, false)
	if err := a.Crash(); err != nil {
		t.Fatal(err)
	}
	registry.release()
	want("its server went down as it started", false, false, true)

	// A start that works, and a stop
	stored, _, err := a.u.Client.GetSpace(z.ctx, space)
	if err != nil {
		t.Fatal(err)
	}
	template, _, err := a.u.Client.GetTemplate(z.ctx, stored.TemplateId)
	if err != nil {
		t.Fatal(err)
	}
	var update apiclient.TemplateUpdateRequest
	if data, err := json.Marshal(template); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(data, &update); err != nil {
		t.Fatal(err)
	}
	update.Job = harness.TemplateJobYAML(cfg, harness.TemplateOptions{})
	if code, err := a.u.Client.UpdateTemplate(z.ctx, stored.TemplateId, &update); err != nil {
		t.Fatalf("update the template: %v (status %d)", err, code)
	}
	want("its template was changed", false, false, true)
	start()
	want("started", true, false, false)
	if code, err := a.u.Client.StopSpace(z.ctx, space); err != nil {
		t.Fatalf("stop: %v (status %d)", err, code)
	}
	want("stopped by the user", false, false, false)
}
