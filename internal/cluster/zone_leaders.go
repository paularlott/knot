package cluster

import (
	"strconv"

	"github.com/paularlott/gossip"
)

// leaderTermKey is where a server says in its metadata that it leads its zone,
// for the other zones' servers, which aren't in its election: the term it leads
// at, or 0. It is for display only.
const leaderTermKey = "leader_term"

// announceLeadership keeps leaderTermKey up to date. The election calls back on
// each change, with the latest state last, and waits for it meanwhile.
func (c *Cluster) announceLeadership() {
	metadata := c.gossipCluster.LocalMetadata()
	c.election.WatchLeadership(func(isLeader bool, term uint64) {
		if !isLeader {
			term = 0
		}
		if value := strconv.FormatUint(term, 10); metadata.GetString(leaderTermKey) != value {
			metadata.SetString(leaderTermKey, value)
		}
	})
}

// ZoneLeaders returns the id of the server that leads each zone that has a
// leader, for display: nothing may be decided by it. This server's own zone is
// as its election has it now, and another is as that zone's servers say. It is
// empty when this server isn't clustered.
func (c *Cluster) ZoneLeaders() map[string]string {
	if c.election == nil {
		return nil
	}
	zone := c.gossipCluster.LocalMetadata().GetString("zone")
	leaders := claimedLeaders(c.gossipCluster.AliveNodes(), zone)
	if c.election.HasLeader() {
		leaders[zone] = c.election.GetLeaderID().String()
	}
	return leaders
}

// claimedLeaders returns the leaders of the zones but one by what their servers
// say. A server is believed while it is alive, and of two in a zone the one at
// the higher term: the other has yet to hear that it was replaced.
func claimedLeaders(nodes []*gossip.Node, except string) map[string]string {
	leaders, terms := map[string]string{}, map[string]uint64{}
	for _, node := range nodes {
		zone, id := node.Metadata.GetString("zone"), node.ID.String()
		term := node.Metadata.GetUint64(leaderTermKey)
		if zone == except || term == 0 || !node.Alive() {
			continue
		}
		if term > terms[zone] || (term == terms[zone] && id > leaders[zone]) {
			leaders[zone], terms[zone] = id, term
		}
	}
	return leaders
}
