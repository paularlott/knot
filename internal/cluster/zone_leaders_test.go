package cluster

import (
	"maps"
	"net"
	"net/http"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// otherZoneServer is zoneServer for a server that a zone but "here" has. The
// configuration is left as that server's.
func otherZoneServer(t *testing.T, zone string) (*Cluster, string) {
	t.Helper()
	localVarCluster(t)
	config.GetServerConfig().Zone = zone
	config.GetServerConfig().Cluster.MinClusterSize = 1
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	if err := database.GetInstance().SaveCfgValue(&model.CfgValue{Name: "node_id", Value: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	return NewCluster("0123456789abcdef0123456789abcdef", addr, addr, http.NewServeMux(), false, false, true), addr
}

func serverId(c *Cluster) string { return c.gossipCluster.LocalNode().ID.String() }

func waitLeaders(t *testing.T, what string, c *Cluster, want map[string]string) {
	t.Helper()
	waitFor(t, what, func() bool { return maps.Equal(c.ZoneLeaders(), want) })
}

func TestZoneLeadersNotClustered(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	c, _ := zoneServer(t, 1, false)
	if got := c.ZoneLeaders(); len(got) != 0 {
		t.Errorf("not clustered, and leads %v", got)
	}
}

// A server shows its own zone's leader, and none once it is without the servers
// a leader needs.
func TestZoneLeadersOwnZone(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	leads, follows, _ := twoServers(t, 2)
	want := map[string]string{"here": serverId(leads)}
	for _, c := range []*Cluster{leads, follows} {
		if got := c.ZoneLeaders(); !maps.Equal(got, want) {
			t.Errorf("leaders %v, want %v", got, want)
		}
	}
	leads.Stop()
	waitLeaders(t, "the one left to show no leader", follows, map[string]string{})
}

// Two zones of one server each show each other's leader, by what it says: it
// says nothing before it leads, and takes it back when it steps down.
func TestZoneLeadersOtherZone(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	there, addr := otherZoneServer(t, "there")
	here, _ := zoneServer(t, 1, true)
	for _, c := range []*Cluster{here, there} {
		if got := c.gossipCluster.LocalMetadata().GetString(leaderTermKey); got != "0" {
			t.Errorf("says %q of its leadership before it starts, want 0", got)
		}
	}
	startServer(t, there)
	startServer(t, here, addr)
	both := map[string]string{"here": serverId(here), "there": serverId(there)}
	waitLeaders(t, "this zone to show both leaders", here, both)
	waitLeaders(t, "the other zone to show both leaders", there, both)

	there.election.Stop() // while the server stays
	if got := there.gossipCluster.LocalMetadata().GetString(leaderTermKey); got != "0" {
		t.Errorf("says %q of its leadership after it stepped down, want 0", got)
	}
	waitLeaders(t, "the other zone to show no leader", here, map[string]string{"here": serverId(here)})
	if n := here.gossipCluster.NumAliveNodes(); n != 2 {
		t.Errorf("%d servers alive, want 2: the leader went by its server and not by what it says", n)
	}
}

func TestClaimedLeaders(t *testing.T) {
	node := func(id byte, zone string, term uint64) *gossip.Node {
		metadata := map[string]string{"zone": zone}
		if term != 0 {
			metadata[leaderTermKey] = strconv.FormatUint(term, 10)
		}
		return gossip.NewTestNode(gossip.NodeID{id}, "", metadata)
	}
	dead := func(n *gossip.Node) *gossip.Node { return &gossip.Node{ID: n.ID, Metadata: n.Metadata} } // whose state isn't alive
	id := func(id byte) string { return gossip.NodeID{id}.String() }

	for _, tt := range []struct {
		name  string
		nodes []*gossip.Node
		want  map[string]string
	}{
		{"none", []*gossip.Node{node(1, "a", 0), node(2, "b", 0)}, map[string]string{}},
		{"one in each zone", []*gossip.Node{node(1, "a", 7), node(2, "a", 0), node(3, "b", 5)}, map[string]string{"a": id(1), "b": id(3)}},
		{"two in a zone", []*gossip.Node{node(1, "a", 7), node(2, "a", 9), node(3, "a", 8)}, map[string]string{"a": id(2)}},
		{"two at one term", []*gossip.Node{node(1, "a", 7), node(2, "a", 7)}, map[string]string{"a": id(2)}},
		{"two at one term, the other way round", []*gossip.Node{node(2, "a", 7), node(1, "a", 7)}, map[string]string{"a": id(2)}},
		{"a dead one", []*gossip.Node{dead(node(1, "a", 7))}, map[string]string{}},
		{"a dead one at a higher term", []*gossip.Node{dead(node(1, "a", 9)), node(2, "a", 7)}, map[string]string{"a": id(2)}},
		{"this server's own zone", []*gossip.Node{node(1, "here", 9), node(2, "a", 7)}, map[string]string{"a": id(2)}},
	} {
		if got := claimedLeaders(tt.nodes, "here"); !maps.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}
