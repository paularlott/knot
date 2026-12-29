package cluster

import (
	"context"

	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/startlog"
)

// startLogRequest asks a server of the zone for the lines it has of a space's
// start-up log after a stamp of its own. A server that doesn't know the message
// doesn't answer, as one that is down.
type startLogRequest struct {
	SpaceId string        `msgpack:"space_id"`
	After   hlc.Timestamp `msgpack:"after"`
}

// startLogServers lists how to ask this zone's live servers for start-up logs.
func (c *Cluster) startLogServers() map[string]startlog.Ask {
	servers := map[string]startlog.Ask{
		c.gossipCluster.LocalNode().ID.String(): func(_ context.Context, spaceId string, after hlc.Timestamp) (*startlog.Reply, error) {
			return startLogSince(spaceId, after), nil
		},
	}
	for _, node := range c.gossipCluster.AliveNodes() {
		if c.gossipCluster.NodeIsLocal(node) || !inOurZone(node) {
			continue
		}
		servers[node.ID.String()] = func(ctx context.Context, spaceId string, after hlc.Timestamp) (*startlog.Reply, error) {
			reply := &startlog.Reply{}
			err := c.gossipCluster.SendToWithResponseContext(ctx, node, StartLogMsg, &startLogRequest{SpaceId: spaceId, After: after}, reply)
			return reply, err
		}
	}
	return servers
}

// handleStartLog answers another server of the zone, which has seen to it that
// whoever wants the log may have it.
func (c *Cluster) handleStartLog(sender *gossip.Node, packet *gossip.Packet) (interface{}, error) {
	if !inOurZone(sender) {
		c.logger.Debug("Ignoring start-up log request from a different zone")
		return &startlog.Reply{}, nil
	}
	var request startLogRequest
	if err := packet.Unmarshal(&request); err != nil {
		return nil, err
	}
	return startLogSince(request.SpaceId, request.After), nil
}

// startLogSince returns what this server has of a space's start-up log. An old
// log of a space that is now on another server says nothing of it any more: the
// newer one there may have been dropped already.
func startLogSince(spaceId string, after hlc.Timestamp) *startlog.Reply {
	reply, old := startlog.Since(spaceId, after)
	if old {
		space, err := database.GetInstance().GetSpace(spaceId)
		elsewhere := err != nil
		if err == nil {
			elsewhere, _ = service.ShouldForwardToNode(space.NodeId)
		}
		if elsewhere {
			return &startlog.Reply{Now: reply.Now, Last: reply.Now}
		}
	}
	return reply
}
