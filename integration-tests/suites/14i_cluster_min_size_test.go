//go:build integration

package suites

import (
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
)

// TestClusterMinSize starts one server of a zone that needs two to have a
// leader. By itself it doesn't start a space, as the other server might be
// doing so. It does once the other server is there.
func TestClusterMinSize(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	const name = "minsize"
	t.Cleanup(func() { harness.RemoveSpaceContainer(cfg, "admin-"+name) }) // after the servers have stopped
	z := newLostZone(t)
	portA, portB := freePorts(t, 2)
	A := z.boot("minsizea", portA, portB, "--min-cluster-size", "2")
	a, err := harness.ProvisionAdmin(A, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	idA := z.nodeId(a, portA)
	template, err := harness.CreateTemplate(A, a.Client, uniqueName("it_minsize"), harness.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	space, code, err := a.Client.CreateSpace(z.ctx, &apiclient.SpaceRequest{Name: name, TemplateId: template, UserId: a.Id, Shell: "bash", SelectedNodeId: idA})
	if err != nil {
		t.Fatalf("create: %v (status %d)", err, code)
	}

	if code, err := a.Client.StartSpace(z.ctx, space); !noLocks(code, err) {
		t.Fatalf("a start on a server alone: status %d, %v; want it refused as the zone has no leader", code, err)
	}
	s, _, err := a.Client.GetSpace(z.ctx, space)
	if err != nil {
		t.Fatal(err)
	}
	if s.IsDeployed || s.IsPending {
		t.Fatalf("refused a start, yet the space is running %v, pending %v", s.IsDeployed, s.IsPending)
	}
	if leaders, err := z.shownLeaders(a); err != nil || len(leaders) != 0 {
		t.Fatalf("a server alone shows the leaders %v (%v), want none", leaders, err)
	}

	B := z.boot("minsizeb", portB, portA, "--min-cluster-size", "2")
	idB := z.nodeId(a, portB)
	if code, err := a.Client.StartSpace(z.ctx, space); err != nil {
		t.Fatalf("start with both servers there: %v (status %d)", err, code)
	}
	harness.WaitForSpaceReady(t, A, a.Client, space)

	// Both show the server that leads by its log
	id := ""
	if !waitForCond(30, func() bool {
		switch leadsA, leadsB := leads(serverLog(A, 0)), leads(serverLog(B, 0)); {
		case leadsA && !leadsB:
			id = idA
		case leadsB && !leadsA:
			id = idB
		}
		return id != ""
	}) {
		t.Fatal("not one of the two servers leads")
	}
	for _, u := range []*harness.User{a, z.login(B)} {
		if err := z.waitLeaders(u, map[string]string{cfg.Zone: id}); err != nil {
			t.Error(err)
		}
	}
}
