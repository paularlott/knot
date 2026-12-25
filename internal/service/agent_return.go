package service

import (
	"sync/atomic"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
)

// agentsReturnBy is when the agents of the running spaces should all have
// connected again after this server started, in Unix nanoseconds.
var agentsReturnBy atomic.Int64

// ExpectAgents has the agents of running spaces expected to connect within d,
// as they do after this server starts.
func ExpectAgents(d time.Duration) {
	agentsReturnBy.Store(time.Now().Add(d).UnixNano())
}

// AgentMayReturn reports whether the agent of a space, if it isn't connected,
// is likely to be soon: the space should be running, and this server started
// too recently for its agent to have been sure to connect again.
func AgentMayReturn(space *model.Space) bool {
	return time.Now().UnixNano() < agentsReturnBy.Load() &&
		space.IsDeployed && !space.IsPending && !space.IsDeleting && !space.IsDeleted &&
		(space.Zone == "" || space.Zone == config.GetServerConfig().Zone)
}
