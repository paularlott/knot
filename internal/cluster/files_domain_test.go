package cluster

import (
	"testing"
	"time"

	"github.com/paularlott/knot/internal/config"
)

// Origin servers keep advertising the value they always have, so they stay
// compatible with older servers; leaf nodes advertise their own domain and so
// never replicate files with origin servers.
func TestLocalFilesDomain(t *testing.T) {
	prev := config.GetServerConfig()
	t.Cleanup(func() { config.SetServerConfig(prev) })

	config.SetServerConfig(&config.ServerConfig{})
	if d := localFilesDomain(); d != "1" {
		t.Errorf("origin domain %q", d)
	}
	config.SetServerConfig(&config.ServerConfig{LeafNode: true})
	if d := localFilesDomain(); d != filesDomainLeaf {
		t.Errorf("leaf domain %q", d)
	}
	var c Cluster
	if c.isFilesNode(nil) {
		t.Error("nil node counted as a files node")
	}
}

// A server is in this one's zone by the zone in its metadata, an empty one
// being a zone like any other; one that isn't known is in no zone.
func TestSameZone(t *testing.T) {
	for _, zone := range []string{"here", ""} {
		var c Cluster
		g, addr := gossipServer(t, zone)
		c.gossipCluster = g
		mate, _ := gossipServer(t, zone, addr)
		other, _ := gossipServer(t, "elsewhere", addr)
		mateId, otherId := mate.LocalNode().ID.String(), other.LocalNode().ID.String()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			n := g.GetNodeByIDString(otherId)
			if g.GetNodeByIDString(mateId) != nil && n != nil && n.Metadata.GetString("zone") == "elsewhere" && c.SameZone(mateId) {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("zone %q: the servers never met", zone)
			}
		}
		if c.SameZone(otherId) || c.SameZone("00000000-0000-0000-0000-000000000001") {
			t.Errorf("zone %q: a server of another zone, or none, counted as in it", zone)
		}
	}
}
