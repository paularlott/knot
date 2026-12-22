package proxy

import (
	"net/http"
	"net/url"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
)

// handleCodeServerProxy proxies a request to a space's code-server host,
// "<owner>--<space>--code.<wildcard domain>", which PortRoutes signs in as
// it does web VNC's.
func handleCodeServerProxy(w http.ResponseWriter, r *http.Request, host webHost) {
	user, ok := r.Context().Value("user").(*model.User)
	if !ok || user == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if !user.HasPermission(model.PermissionUseCodeServer) {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	// Load the space, by its owner's name for it
	owner := service.ResolveWebHostUser(host.User)
	if owner == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	space := service.ResolveWebHostName(owner.Id, host.Name)
	if space == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Check user access to the space
	r, release, ok := spaceconn.Open(r, user, space, spaceconn.OwnerOrShared)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer release()

	// Get the space session
	agentSession := agent_server.GetSession(space.Id)
	if agentSession == nil || !agentSession.HasCodeServer {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Open a new stream to the agent
	stream, err := agentSession.MuxSession.Open()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer stream.Close()

	// Write the code-server command
	err = msg.WriteCommand(stream, msg.CmdCodeServer)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	targetURL, err := url.Parse("http://127.0.0.1/")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// An API token is for knot, not for what runs in the space.
	r.Header.Del("Authorization")

	// code-server takes a websocket only when its Origin is the host it was
	// asked for, which it reads from these before Host.
	r.Header.Del("Forwarded")
	r.Header.Del("X-Forwarded-Host")

	proxy := CreateAgentReverseProxy(targetURL, stream, nil, r.Host)
	proxy.ServeHTTP(w, r)
}
