package cluster

import (
	"cmp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/service"
)

// rememberServer keeps a server's name for when it is lost, and has gone from the node list.
func (c *Cluster) rememberServer(node *gossip.Node) {
	if name := node.Metadata.GetString("hostname"); name != "" {
		c.serverNames.Store(node.ID, name)
	}
}

// LostServers returns the servers of this one's zone that are counted for its locks and its
// leader, but were lost so long ago that Nodes doesn't have them.
func (c *Cluster) LostServers() (lost []service.LostServer) {
	if c.election == nil {
		return nil
	}
	members, _, _ := c.election.Members()
	for _, id := range members {
		if id == c.gossipCluster.LocalNode().ID || c.gossipCluster.GetNode(id) != nil {
			continue
		}
		name, _ := c.serverNames.Load(id)
		hostname, _ := name.(string)
		lost = append(lost, service.LostServer{Id: id.String(), Hostname: hostname})
	}
	slices.SortFunc(lost, func(a, b service.LostServer) int { return cmp.Compare(a.Id, b.Id) })
	return lost
}

// ForgetServer has all servers stop counting one that is gone for good. Until then a zone
// may have to wait for the locks that it could have given. Only someone who knows that it
// won't come back can say so: from here it looks the same as one that is cut off.
func (c *Cluster) ForgetServer(id string) error {
	parsed, err := uuid.Parse(id)
	if err != nil || c.election == nil {
		return service.ErrServerUnknown
	}
	nodeId := gossip.NodeID(parsed)
	if nodeId == c.gossipCluster.LocalNode().ID {
		return service.ErrServerNotOffline
	}
	if node := c.gossipCluster.GetNode(nodeId); node != nil {
		if node.GetObservedState() != gossip.NodeDead {
			return service.ErrServerNotOffline
		}
	} else if !slices.ContainsFunc(c.LostServers(), func(s service.LostServer) bool { return s.Id == nodeId.String() }) {
		return service.ErrServerUnknown
	}
	forget := serverForget{Id: nodeId, At: hlc.Now()}
	c.serverForgotten(forget)
	if err := c.gossipCluster.SendReliable(ServerForgetMsg, []serverForget{forget}); err != nil { // to all zones
		c.logger.WithError(err).Warn("not every server may know yet that one was forgotten", "node_id", id)
	}
	return nil
}

// serverForget is what servers tell each other of a server that was forgotten.
type serverForget struct {
	Id gossip.NodeID
	At hlc.Timestamp // when someone had it forgotten
}

type forgottenServer struct {
	at   hlc.Timestamp
	told time.Time // when this server was told
	back bool      // it has been here since, so that it counts
}

// forgetWithin is for how long a server that was told to forget another waits until it sees
// for itself that the other is dead.
const forgetWithin = 2 * time.Minute

func (c *Cluster) seemsDead(id gossip.NodeID) bool {
	node := c.gossipCluster.GetNode(id)
	return node == nil || node.GetObservedState() == gossip.NodeDead
}

// serverForgotten takes note that a server was forgotten, and forgets it if it is dead from
// here too. A server that was cut off itself takes a moment to see that.
func (c *Cluster) serverForgotten(forget serverForget) {
	c.forgottenMux.Lock()
	known := c.forgotten[forget.Id]
	if known == nil || forget.At.After(known.at) {
		if c.forgotten == nil {
			c.forgotten = map[gossip.NodeID]*forgottenServer{}
		}
		c.forgotten[forget.Id] = &forgottenServer{at: forget.At, told: time.Now()}
	} else if known.back { // old news, from a server that missed that it is back
		c.forgottenMux.Unlock()
		return
	}
	c.forgottenMux.Unlock()

	if c.election != nil && c.seemsDead(forget.Id) {
		c.election.ForgetNodeLocal(forget.Id)
		c.serverNames.Delete(forget.Id)
	}
}

// forgottenStateChange has a forgotten server that is back count again. Any server that is
// back may have missed which others were forgotten meanwhile, and is told.
func (c *Cluster) forgottenStateChange(node *gossip.Node, prev gossip.NodeState) {
	c.forgottenMux.Lock()
	defer c.forgottenMux.Unlock()
	known := c.forgotten[node.ID]
	switch state := node.GetObservedState(); {
	case state == gossip.NodeAlive && prev != gossip.NodeAlive:
		if known != nil {
			known.back = true
		}
		var forgets []serverForget
		for id, f := range c.forgotten {
			if !f.back && c.seemsDead(id) {
				forgets = append(forgets, serverForget{Id: id, At: f.at})
			}
		}
		if len(forgets) > 0 {
			go c.gossipCluster.SendToReliable(node, ServerForgetMsg, forgets)
		}
	case state == gossip.NodeDead && known != nil && !known.back && time.Since(known.told) < forgetWithin:
		go c.serverForgotten(serverForget{Id: node.ID, At: known.at})
	}
}

func (c *Cluster) handleServerForget(_ *gossip.Node, packet *gossip.Packet) error {
	var forgets []serverForget
	if err := packet.Unmarshal(&forgets); err != nil {
		c.logger.WithError(err).Error("Failed to unmarshal server forget message")
		return err
	}
	for _, forget := range forgets {
		if forget.Id != c.gossipCluster.LocalNode().ID {
			c.serverForgotten(forget)
		}
	}
	return nil
}
