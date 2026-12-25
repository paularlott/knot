package agent_server

import (
	"context"
	"time"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// agentReturnWindow is how long after this server starts taking agents a
// request for a space without one waits for it. An agent tries again each
// second, or every few seconds once the server has been away for longer, and
// reports its ports within two more.
const agentReturnWindow = 15 * time.Second

// sessionWait is the longest one request waits. The knot command and agents
// give up on an answer after 5 seconds.
var sessionWait = 4 * time.Second

// agentReported is closed, and replaced, when an agent first reports its
// state. Guarded by sessionMutex, as is Session.reported.
var agentReported = make(chan struct{})

// setReported notes that the agent has reported its state, so its ports,
// services and health are known.
func (s *Session) setReported() {
	sessionMutex.Lock()
	defer sessionMutex.Unlock()

	if !s.reported {
		s.reported = true
		close(agentReported)
		agentReported = make(chan struct{})
	}
}

func (s *Session) hasReported() bool {
	sessionMutex.RLock()
	defer sessionMutex.RUnlock()

	return s.reported
}

// WaitForSession is GetSession for a request that needs the space's agent. If
// this server has only just started, it gives the agent of a running space a
// few seconds to connect again and report its ports. expected is whether it
// did so: without a session, the space is then likely to be back shortly.
//
// Check that the caller may use the space first: the wait shows that it is
// there.
func WaitForSession(ctx context.Context, space *model.Space) (session *Session, expected bool) {
	if service.AgentMayReturn(space) {
		return waitReported(ctx, space.Id), true
	}
	return GetSession(space.Id), false
}

// waitReported returns nil if the agent hasn't reported in time, even if it
// has connected, as its ports would look as if they weren't there.
func waitReported(ctx context.Context, spaceId string) *Session {
	timeout := time.NewTimer(sessionWait)
	defer timeout.Stop()

	for {
		sessionMutex.RLock()
		session, changed := sessions[spaceId], agentReported
		reported := session != nil && session.reported
		sessionMutex.RUnlock()
		if reported {
			return session
		}

		select {
		case <-changed:
		case <-timeout.C:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}
