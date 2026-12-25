package proxy

import (
	"net/http"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/database/model"
)

// spaceSession returns the session of the space's agent, waiting for the agent
// if this server has only just started. Without one it answers the request and
// returns nil: 503 if the agent should be back shortly, so that a proxy or
// browser tries again, else 404. Call it after the access checks.
func spaceSession(w http.ResponseWriter, r *http.Request, space *model.Space) *agent_server.Session {
	session, expected := agent_server.WaitForSession(r.Context(), space)
	if session != nil {
		return session
	}
	if expected {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
	} else {
		w.WriteHeader(http.StatusNotFound)
	}
	return nil
}
