//go:build integration

package suites

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
)

// TestLeafOfCluster has a leaf of a server whose zone needs two to have a leader.
// The leaf starts and stops its own space whatever the state of that zone: with
// both servers there, with one killed and no leader, when the origin starts
// nothing itself, and once the origin has restarted.
func TestLeafOfCluster(t *testing.T) {
	harness.Feature(t, "leaf-node")
	const onOrigin, onLeaf = "clusterorigin", "clusterleaf"
	t.Cleanup(func() { // after the servers have stopped
		harness.RemoveSpaceContainer(cfg, "admin-"+onOrigin)
		harness.RemoveSpaceContainer(cfg, "admin-"+onLeaf)
	})
	z := newLostZone(t)
	portA, portB := freePorts(t, 2)
	args := []string{"--min-cluster-size", "2", "--log-level", "debug"}
	A := z.boot("leafofclustera", portA, portB, append(args, "--allow-leaf-nodes")...)
	a, err := harness.ProvisionAdmin(A, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	B := z.boot("leafofclusterb", portB, portA, args...)
	idA := z.nodeId(a, portA)
	z.nodeId(a, portB)
	name := uniqueName("it_leafof")
	template, err := harness.CreateTemplate(A, a.Client, name, harness.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	originSpace := z.space(A, a, onOrigin, template, idA)
	if code, err := a.Client.StopSpace(z.ctx, originSpace); err != nil {
		t.Fatalf("stop the origin's space: %v (status %d)", err, code)
	}
	if err := z.waitState(a, originSpace, false); err != nil {
		t.Fatal(err)
	}

	token, _, err := a.Client.CreateToken(z.ctx, "leaf", nil)
	if err != nil {
		t.Fatal(err)
	}
	L, err := harness.StartServer(cfg, bins, "leafofcluster", "--origin-server", A.BaseURL, "--origin-token", token, "--log-level", "debug")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(L.Stop)
	l, err := harness.LoginLeafUser(L, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	// linked makes a template on the origin and waits for the leaf to have it.
	linked := func() error {
		name := uniqueName("it_linked")
		if _, err := harness.CreateTemplate(A, a.Client, name, harness.TemplateOptions{}); err != nil {
			return fmt.Errorf("create a template on the origin: %w", err)
		}
		if !waitForCond(60, func() bool { _, err := l.Client.GetTemplateByName(z.ctx, name); return err == nil }) {
			return errors.New("a template made on the origin never reached the leaf")
		}
		return nil
	}
	if err := linked(); err != nil {
		t.Fatal(err)
	}
	leafTemplate, err := l.Client.GetTemplateByName(z.ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	leafSpace, code, err := l.Client.CreateSpace(z.ctx, &apiclient.SpaceRequest{Name: onLeaf, TemplateId: leafTemplate.TemplateId, UserId: l.Id, Shell: "bash"})
	if err != nil {
		t.Fatalf("create the leaf's space: %v (status %d)", err, code)
	}
	if err := z.startStop(l, leafSpace, true); err != nil {
		t.Fatalf("on the leaf, with the origin's zone whole: %v", err)
	}

	// The origin alone has no leader.
	refused := func() error {
		code, err := a.Client.StartSpace(z.ctx, originSpace)
		if err == nil {
			return errors.New("the origin alone started a space")
		}
		if code != 500 || !strings.Contains(err.Error(), "Failed to lock space") {
			return fmt.Errorf("the origin refused a start with status %d, not for want of a lock: %w", code, err)
		}
		s, _, err := a.Client.GetSpace(z.ctx, originSpace)
		if err != nil {
			return err
		}
		if s.IsDeployed || s.IsPending {
			return fmt.Errorf("the origin refused a start, yet its space is running %v, pending %v", s.IsDeployed, s.IsPending)
		}
		return nil
	}
	fromA, fromB, fromL := len(serverLog(A, 0)), len(serverLog(B, 0)), len(serverLog(L, 0))
	var alone error
	if err := B.CrashWith(func() {
		alone = func() error {
			if err := refused(); err != nil {
				return err
			}
			log := serverLog(A, fromA)
			if !strings.Contains(log, "stepping down as leader") && !strings.Contains(log, "lost leader") && !strings.Contains(log, "Leader node is down") {
				return errors.New("the origin never logged that its zone lost its leader")
			}
			if err := linked(); err != nil {
				return err
			}
			if err := z.startStop(l, leafSpace, true); err != nil {
				return fmt.Errorf("on the leaf: %w", err)
			}
			if err := refused(); err != nil {
				return fmt.Errorf("after the leaf's start: %w", err)
			}
			if strings.Contains(serverLog(A, fromA), "became leader") {
				return errors.New("the origin led its zone alone")
			}
			if strings.Contains(serverLog(L, fromL), "registering with origin server") {
				return errors.New("the leaf had to connect to the origin again")
			}
			return nil
		}()
	}); err != nil {
		t.Fatal(err)
	}
	if alone != nil {
		t.Fatalf("with the origin's zone without a leader: %v", alone)
	}

	oneLeads := func(when string) {
		t.Helper()
		if !waitForCond(60, func() bool { return leads(serverLog(A, fromA)) != leads(serverLog(B, fromB)) }) {
			t.Fatalf("%s, the origin leads: %v, the other server: %v; want one of them", when, leads(serverLog(A, fromA)), leads(serverLog(B, fromB)))
		}
	}
	z.nodeId(a, portB)
	oneLeads("with the other server back")
	if err := z.startStop(a, originSpace, false); err != nil {
		t.Fatalf("on the origin, with the other server back: %v", err)
	}

	fromA, fromL = len(serverLog(A, 0)), len(serverLog(L, 0))
	if err := A.Restart(); err != nil {
		t.Fatal(err)
	}
	if !waitForCond(60, func() bool { return strings.Contains(serverLog(L, fromL), "leaf full sync complete") }) {
		t.Fatalf("the leaf never synced with the restarted origin\nleaf log tail:\n%s", L.LogTail(20))
	}
	if err := linked(); err != nil {
		t.Fatalf("after the origin's restart: %v", err)
	}
	if err := z.startStop(l, leafSpace, true); err != nil {
		t.Fatalf("on the leaf, after the origin's restart: %v", err)
	}
	z.nodeId(a, portB)
	oneLeads("after the origin's restart")
	if log := serverLog(L, 0); strings.Contains(log, "became leader") || strings.Contains(log, "enabling cluster mode") {
		t.Error("the leaf took part in an election")
	}
}
