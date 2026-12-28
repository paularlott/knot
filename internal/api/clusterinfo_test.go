package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// A space with no node assignment (manual/Nomad platforms, or predating node
// pinning) must not be attributed to every node in the zone — each node
// counts only its own exact assignments.
func TestCountSpacesExactNodeAssignment(t *testing.T) {
	pinned := &model.Space{NodeId: "node-a", IsDeployed: true}
	unpinnedSameZone := &model.Space{NodeId: "", Zone: "zone1"}
	unpinnedRunning := &model.Space{NodeId: "", Zone: "zone1", IsDeployed: true}
	deleted := &model.Space{NodeId: "node-a", IsDeleted: true}
	other := &model.Space{NodeId: "node-b"}

	aAlloc, aRun := countSpaces([]*model.Space{pinned, unpinnedSameZone, unpinnedRunning, deleted, other}, "node-a")
	if aAlloc != 1 || aRun != 1 {
		t.Errorf("node-a: got %d/%d, want 1/1 (only its own pinned space)", aAlloc, aRun)
	}

	bAlloc, bRun := countSpaces([]*model.Space{pinned, unpinnedSameZone, unpinnedRunning, deleted, other}, "node-b")
	if bAlloc != 1 || bRun != 0 {
		t.Errorf("node-b: got %d/%d, want 1/0", bAlloc, bRun)
	}

	// A node with nothing pinned — including unpinned zone spaces — is 0/0.
	cAlloc, cRun := countSpaces([]*model.Space{pinned, unpinnedSameZone, unpinnedRunning, deleted, other}, "node-c")
	if cAlloc != 0 || cRun != 0 {
		t.Errorf("node-c: got %d/%d, want 0/0 — unpinned spaces count on no node", cAlloc, cRun)
	}
}

type leadersTransport struct {
	nodesTransport
	leaders map[string]string
}

func (l leadersTransport) ZoneLeaders() map[string]string  { return l.leaders }
func (leadersTransport) LostServers() []service.LostServer { return nil }

// A zone's leader is the one node of it with leader set, beside its state, and
// only while it is alive. A server that isn't clustered leads nothing.
func TestClusterInfoLeader(t *testing.T) {
	sharedSpacesFixture(t)
	sharedURLFixture(t, "")
	info := func(leaders map[string]string, nodes ...*gossip.Node) map[string]map[string]any {
		t.Helper()
		service.SetTransport(leadersTransport{nodesTransport{nodes: nodes}, leaders})
		rr := httptest.NewRecorder()
		HandleGetClusterInfo(rr, httptest.NewRequest(http.MethodGet, "/api/cluster-info", nil))
		var list []map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
			t.Fatalf("%v: %s", err, rr.Body)
		}
		byId := map[string]map[string]any{}
		for _, n := range list {
			byId[n["id"].(string)] = n
		}
		return byId
	}
	node := func(zone string) *gossip.Node {
		return gossip.NewTestNode(gossip.NodeID(uuid.New()), "", map[string]string{"zone": zone})
	}

	a, b, c := node("one"), node("one"), node("two")
	dead := &gossip.Node{ID: gossip.NodeID(uuid.New()), Metadata: gossip.NewMetadata().SetString("zone", "three")}
	got := info(map[string]string{"one": a.ID.String(), "three": dead.ID.String()}, a, b, c, dead)
	for n, want := range map[*gossip.Node]bool{a: true, b: false, c: false, dead: false} {
		if leader, ok := got[n.ID.String()]["leader"].(bool); !ok || leader != want {
			t.Errorf("in zone %s: %v, want leader %v", n.Metadata.GetString("zone"), got[n.ID.String()], want)
		}
	}
	if state := got[a.ID.String()]["state"]; state != "Alive" {
		t.Errorf("the leader's state is %v, want Alive", state)
	}

	alone := info(nil)
	if len(alone) != 1 {
		t.Fatalf("not clustered: %v", alone)
	}
	for _, n := range alone {
		if n["leader"] != false || n["state"] != "alive" {
			t.Errorf("not clustered: %v", n)
		}
	}
}

// Those that the zone still counts, though they have gone from the node list, are shown as
// dead, so that they can be forgotten.
func TestClusterInfoLostServers(t *testing.T) {
	sharedSpacesFixture(t)
	sharedURLFixture(t, "")
	named, nameless := uuid.NewString(), uuid.NewString()
	service.SetTransport(forgetTransport{lost: []service.LostServer{{Id: named, Hostname: "gone"}, {Id: nameless}}})
	rr := httptest.NewRecorder()
	HandleGetClusterInfo(rr, httptest.NewRequest(http.MethodGet, "/api/cluster-info", nil))
	var list []apiclient.ClusterNodeInfo
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatalf("%v: %s", err, rr.Body)
	}
	got := map[string]string{}
	for _, n := range list {
		if n.State == "Dead" && !n.Leader && n.Metadata["zone"] == config.GetServerConfig().Zone {
			got[n.Id] = n.Metadata["hostname"]
		}
	}
	if len(got) != 2 || got[named] != "gone" || got[nameless] != "unknown" {
		t.Errorf("lost servers %v in %s", got, rr.Body)
	}
}
