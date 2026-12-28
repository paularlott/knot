package cluster

import (
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

// Gossip tells of changes to the zone's servers from several goroutines, which
// must not put back the endpoints from before a change (nor race, with -race).
func TestEndpointsNeverOlder(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	c, _ := zoneServer(t, 1, true)
	var stop atomic.Bool
	var wg sync.WaitGroup
	defer func() { stop.Store(true); wg.Wait() }()
	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				c.trackClusterEndpoints()
			}
		})
	}
	for i := range 20000 {
		want := []string{strconv.Itoa(i)}
		c.gossipCluster.LocalMetadata().SetString("agent_endpoint", want[0]).SetString("tunnel_server", want[0])
		c.trackClusterEndpoints()
		if agents, tunnels := c.GetAgentEndpoints(), c.GetTunnelServers(); !slices.Equal(agents, want) || !slices.Equal(tunnels, want) {
			t.Fatalf("agent endpoints %v and tunnel servers %v, want %v", agents, tunnels, want)
		}
	}
}
