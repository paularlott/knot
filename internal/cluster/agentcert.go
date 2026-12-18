package cluster

import (
	"strings"
	"sync"

	"github.com/paularlott/gossip"
)

// AgentCertMetadataKey is the gossip metadata key in which a node gives the
// fingerprint of its agent TLS certificate. The certificate is derived from
// the server's encryption key, and a space's agent pins the fingerprint it
// was started with for every server it connects to: a zone member that
// serves another certificate (its encryption key differs) cannot be reached
// by the agents of spaces started elsewhere in the zone, nor they by its.
// A node that does not send the key is not checked.
const AgentCertMetadataKey = "agent_cert"

// agentCertMismatch reports whether a zone member's agent certificate
// fingerprint (theirs) differs from this server's (own). Either being
// unknown is not a mismatch.
func agentCertMismatch(own, theirs string) bool {
	return own != "" && theirs != "" && !strings.EqualFold(own, theirs)
}

// agentCertWatch remembers which zone members have been reported as
// serving another agent certificate, so each is warned about once until it
// changes.
type agentCertWatch struct {
	mu       sync.Mutex
	reported map[string]string // node id -> fingerprint reported
}

// note records the fingerprint a zone member serves and reports whether a
// mismatch with own is new: not reported before, or reported for another
// fingerprint. A node that matches again is forgotten.
func (w *agentCertWatch) note(nodeID, own, theirs string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !agentCertMismatch(own, theirs) {
		delete(w.reported, nodeID)
		return false
	}
	if w.reported == nil {
		w.reported = map[string]string{}
	}
	if w.reported[nodeID] == theirs {
		return false
	}
	w.reported[nodeID] = theirs
	return true
}

// checkAgentCerts warns about the members of zone whose agent certificate
// differs from this server's: spaces' agents cannot hold a session with
// both, so a space is reachable only through the servers that share the
// certificate of the server that started it.
func (c *Cluster) checkAgentCerts(nodes []*gossip.Node, zone string) {
	if c.gossipCluster == nil || c.agentCertFingerprint == "" {
		return
	}
	self := c.gossipCluster.LocalNode().ID
	for _, n := range nodes {
		if n.ID == self || n.Metadata.GetString("zone") != zone {
			continue
		}
		theirs := n.Metadata.GetString(AgentCertMetadataKey)
		if c.agentCerts.note(n.ID.String(), c.agentCertFingerprint, theirs) {
			name := n.Metadata.GetString("hostname")
			if name == "" {
				name = n.ID.String()
			}
			c.logger.Warn("zone member serves a different agent TLS certificate: its encryption key differs from this server's, so space agents cannot connect to both; every server in a zone must use the same encryption key (server.encrypt / --encrypt)",
				"node", name, "zone", zone, "agent_endpoint", n.Metadata.GetString("agent_endpoint"))
		}
	}
}
