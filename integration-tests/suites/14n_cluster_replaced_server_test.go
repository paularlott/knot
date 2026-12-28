//go:build integration

package suites

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/database/model"
)

// TestClusterReplacedServer loses one of the two servers of a zone of a fixed size, that
// needs both, and puts a blank one in its place. The zone starts spaces again soon after
// that has joined, not once the locks that the lost server may have known of are over, which
// takes five and a half minutes: gossip has to be told that the new server's node_id is new.
func TestClusterReplacedServer(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	const name = "replaced"
	t.Cleanup(func() { harness.RemoveSpaceContainer(cfg, "admin-"+name) }) // after the servers have stopped
	z := newLostZone(t)
	portA, portB := freePorts(t, 2)
	size := []string{"--min-cluster-size", "2", "--expected-cluster-size", "2"}
	A := z.boot("replaceda", portA, portB, size...)
	a, err := harness.ProvisionAdmin(A, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	B := z.boot("replacedb", portB, portA, size...)
	idA, idB := z.nodeId(a, portA), z.nodeId(a, portB)
	template, err := harness.CreateTemplate(A, a.Client, uniqueName("it_replaced"), harness.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	space := z.space(A, a, name, template, idA)
	if code, err := a.Client.StopSpace(z.ctx, space); err != nil {
		t.Fatalf("stop: %v (status %d)", err, code)
	}
	if !waitForCond(60, func() bool {
		s, _, err := a.Client.GetSpace(z.ctx, space)
		return err == nil && !s.IsDeployed && !s.IsPending
	}) {
		t.Fatal("the space never stopped")
	}

	B.Kill()
	z.boot("replacedc", portB, portA, size...)
	joined := time.Now()
	if !waitForCond(60, func() bool {
		nodes, _, err := a.Client.GetClusterInfo(z.ctx)
		if err != nil {
			return false
		}
		for _, n := range *nodes {
			if n.Id != idA && n.Id != idB && strings.EqualFold(n.State, "alive") {
				return true
			}
		}
		return false
	}) {
		t.Fatal("the new server never joined under an ID of its own")
	}
	if !waitForCond(90, func() bool { _, err = a.Client.StartSpace(z.ctx, space); return err == nil }) {
		t.Fatalf("no space starts with the new server there: %v", err)
	}
	t.Logf("a space started %v after the new server was up", time.Since(joined).Round(100*time.Millisecond))
	harness.WaitForSpaceReady(t, A, a.Client, space)

	// The lost server is counted until an admin has it forgotten; one that runs can't be.
	if code, err := a.Client.ForgetServer(z.ctx, z.nodeId(a, portB)); code != http.StatusConflict {
		t.Errorf("forget the new server, which runs: status %d, %v", code, err)
	}
	other, err := harness.CreateUser(A, a, "replacedviewer", []uint16{model.PermissionClusterInfo})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := other.Client.ForgetServer(z.ctx, idB); code != http.StatusForbidden {
		t.Errorf("a user who isn't an admin forgets a server: status %d", code)
	}
	if !waitForCond(60, func() bool { _, err = a.Client.ForgetServer(z.ctx, idB); return err == nil }) {
		t.Fatalf("forget the lost server: %v", err)
	}
	if !waitForCond(30, func() bool {
		nodes, _, err := a.Client.GetClusterInfo(z.ctx)
		return err == nil && !slices.ContainsFunc(*nodes, func(n apiclient.ClusterNodeInfo) bool { return n.Id == idB })
	}) {
		t.Error("the lost server is still listed")
	}
}
