package proxy

import (
	"net/http"
	"strconv"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/tunnel_server"
	"github.com/paularlott/knot/internal/util/validate"

	"github.com/paularlott/knot/internal/log"
)

func handlePortTunnel(w http.ResponseWriter, r *http.Request) {
	var err error

	user := r.Context().Value("user").(*model.User)

	spaceName := r.PathValue("space_name")
	if !validate.Name(spaceName) {
		log.Debug("Invalid space name", "space_name", spaceName)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	port := r.PathValue("port")
	portUInt, err := strconv.ParseUint(port, 10, 16)
	if err != nil || !validate.IsNumber(int(portUInt), 0, 65535) {
		log.Debug("Invalid port", "port", port)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Load the space
	db := database.GetInstance()
	space, err := db.GetSpaceByName(user.Id, spaceName)
	if err != nil {
		log.Error("Error loading space", "error", err, "space_name", spaceName)
		w.WriteHeader(http.StatusNotFound)
		return
	}

	r, release, ok := spaceconn.Open(r, user, space, spaceconn.OwnerOrShared)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer release()

	// Get the space session. Without one the answer is always 404: the knot
	// command takes 503 here for the tunnel limit.
	agentSession, _ := agent_server.WaitForSession(r.Context(), space)
	if agentSession == nil {
		log.Debug("Space session not found", "space_name", spaceName)
		w.WriteHeader(http.StatusNotFound)
		return
	}

	if err := tunnel_server.HandleCreatePortTunnel(w, r, agentSession.MuxSession, agentSession.Id, uint16(portUInt), space, user); err != nil {
		return
	}
}
