package service

import (
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
)

// SpaceHostedHere reports whether what a space runs, and its volumes, are this
// server's to remove: it is in this zone and, if on one node, on this one.
func SpaceHostedHere(space *model.Space) bool {
	elsewhere, _ := ShouldForwardToNode(space.NodeId)
	return !elsewhere && space.Zone == config.GetServerConfig().Zone
}
