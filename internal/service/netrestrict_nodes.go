package service

import (
	"fmt"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container/runtime"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
)

// RestrictedMetadataKey is the gossip metadata key in which a node lists the
// runtimes it can run restricted spaces on.
const RestrictedMetadataKey = "restricted"

// NodeNetRestrictionRefusal says why nodeId must not run (or be sent a start
// for) a space from template, or "" when it may: always "" for a template
// without restriction or a runtime that is not node-local. The local node is
// judged by what it detects; other nodes by their gossip metadata.
func NodeNetRestrictionRefusal(template *model.Template, nodeId string) string {
	if template == nil || nodeId == "" || !template.IsNodeRuntime() || !egress.TemplateRestricted(template) {
		return ""
	}
	var runtimes []string
	label := nodeId
	if nodeId == localNodeId() {
		runtimes = runtime.DetectNetRestrictionRuntimes()
		if cfg := config.GetServerConfig(); cfg != nil && cfg.Hostname != "" {
			label = cfg.Hostname
		}
	} else {
		transport := GetTransport()
		if transport == nil {
			return "the space's node cannot be checked for restriction support"
		}
		node := transport.GetNodeByIDString(nodeId)
		if node == nil {
			return "the space's node is not available"
		}
		runtimes = nodeRuntimes(node.Metadata.GetString, true)
		if h := node.Metadata.GetString("hostname"); h != "" {
			label = h
		}
	}
	if !hasRequiredRuntime(template, runtimes) {
		return fmt.Sprintf("node %s cannot run restricted %s spaces", label, template.Platform)
	}
	return ""
}

// SpaceNodeNetRestrictionRefusal applies NodeNetRestrictionRefusal to the node a
// space is pinned to. A template that cannot be read is refused.
func SpaceNodeNetRestrictionRefusal(space *model.Space) string {
	if space == nil || space.NodeId == "" {
		return ""
	}
	template, err := database.GetInstance().GetTemplate(space.TemplateId)
	if err != nil || template == nil {
		return "the space's template cannot be read"
	}
	return NodeNetRestrictionRefusal(template, space.NodeId)
}
