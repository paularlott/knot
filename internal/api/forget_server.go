package api

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/audit"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
)

// HandleForgetServer has the cluster stop counting a server that is gone for good. It is for
// admins only, whatever permissions others have: said of a server that is still running,
// cut off from the others, it takes away what keeps two servers from acting on a space.
func HandleForgetServer(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	if !user.IsAdmin() {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "Only an admin can forget a server"})
		return
	}
	nodeId := r.PathValue("node_id")
	if !validate.UUID(nodeId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid server ID"})
		return
	}

	transport := service.GetTransport()
	hostname := ""
	if node := transport.GetNodeByIDString(nodeId); node != nil {
		hostname = node.Metadata.GetString("hostname")
	} else {
		for _, lost := range transport.LostServers() {
			if lost.Id == nodeId {
				hostname = lost.Hostname
			}
		}
	}

	switch err := transport.ForgetServer(nodeId); {
	case errors.Is(err, service.ErrServerUnknown):
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	case errors.Is(err, service.ErrServerNotOffline):
		rest.WriteResponse(http.StatusConflict, w, r, ErrorResponse{Error: err.Error()})
		return
	case err != nil:
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	name := hostname
	if name == "" {
		name = nodeId
	}
	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventServerForget,
		fmt.Sprintf("Forgot server %s", name),
		&map[string]interface{}{
			"node_id":  nodeId,
			"hostname": hostname,
		},
	)

	w.WriteHeader(http.StatusOK)
}
