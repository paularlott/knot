package cluster

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceutil"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/util/rest"
)

// nodeSpaces is the container service of a server in a cluster. What it is
// asked to do to a space that is on another server is done by that server,
// which has the space's container and volumes; the rest is done here.
type nodeSpaces struct {
	service.Container // this server's own
	cluster           *Cluster
}

// spaceActionReply is what a server answers when asked to act on a space.
type spaceActionReply struct {
	Space   *model.Space `json:"space" msgpack:"space"` // as it is now
	Error   string       `json:"error" msgpack:"error"`
	Refused bool         `json:"refused" msgpack:"refused"` // Error is a service.StartRefusedError
}

const (
	// spaceTemplateWait is how long a space's template and owner, made just
	// now on another server, are waited for.
	spaceTemplateWait = 10 * time.Second
	// maxClockWait is the most a server waits for its clock to pass that of
	// the one asking.
	maxClockWait = 5 * time.Second
)

// ContainerService returns the container service to use on this server: local,
// with what is on the cluster's other servers left to them. They ask this one
// through routes.
func (c *Cluster) ContainerService(local service.Container, routes *http.ServeMux) service.Container {
	if c.gossipCluster == nil {
		return local
	}
	n := &nodeSpaces{Container: local, cluster: c}
	routes.HandleFunc("POST /cluster/spaces/{space_id}/{action}", n.handleAction)
	return n
}

func (n *nodeSpaces) StartSpace(space *model.Space, template *model.Template, user *model.User) error {
	if elsewhere, nodeId := service.ShouldForwardToNode(space.NodeId); elsewhere {
		return n.ask(nodeId, "start", space)
	}
	return n.Container.StartSpace(space, template, user)
}

func (n *nodeSpaces) StopSpace(space *model.Space) error {
	elsewhere, nodeId := service.ShouldForwardToNode(space.NodeId)
	if !elsewhere {
		return n.Container.StopSpace(space)
	}
	// Its server stops what still runs when it is back: see mergeSpaces
	if service.NodeOffline(nodeId) {
		return spaceutil.MarkSpaceStopped(space)
	}
	return n.ask(nodeId, "stop", space)
}

func (n *nodeSpaces) RestartSpace(space *model.Space) error {
	if elsewhere, nodeId := service.ShouldForwardToNode(space.NodeId); elsewhere {
		return n.ask(nodeId, "restart", space)
	}
	return n.Container.RestartSpace(space)
}

func (n *nodeSpaces) DeleteSpace(space *model.Space) {
	elsewhere, nodeId := service.ShouldForwardToNode(space.NodeId)
	if !elsewhere || service.NodeOffline(nodeId) {
		n.Container.DeleteSpace(space)
		return
	}

	asked := *space
	go func() {
		if n.ask(nodeId, "delete", &asked) == nil {
			return
		}
		// Not deleted, so it can be tried again
		db := database.GetInstance()
		space, err := db.GetSpace(asked.Id)
		if err != nil || space.IsDeleted || !space.IsDeleting {
			return
		}
		space.IsDeleting = false
		space.UpdatedAt = hlc.Now()
		if err := db.SaveSpace(space, []string{"IsDeleting", "UpdatedAt"}); err != nil {
			n.cluster.logger.WithError(err).Error("failed to save a space that could not be deleted", "space_id", space.Id)
			return
		}
		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		sse.PublishSpaceChanged(space.Id, space.UserId)
	}()
}

// ask has the server the space is on act on it, and brings space up to date
// with what that server made of it.
func (n *nodeSpaces) ask(nodeId, action string, space *model.Space) error {
	err := n.call(nodeId, action, space)
	if err != nil && !service.IsStartRefused(err) {
		n.cluster.logger.WithError(err).Warn("the server a space is on did not do as asked", "action", action, "space_id", space.Id, "space_name", space.Name, "node_id", nodeId)
	}
	return err
}

func (n *nodeSpaces) call(nodeId, action string, space *model.Space) error {
	if service.NodeOffline(nodeId) {
		name := nodeId
		if node := service.GetTransport().GetNodeByIDString(nodeId); node != nil && node.Metadata.GetString("hostname") != "" {
			name = node.Metadata.GetString("hostname")
		}
		return &service.NodeForwardError{Status: http.StatusServiceUnavailable, Message: fmt.Sprintf("the space is on server %s, which is offline", name)}
	}

	var reply spaceActionReply
	if err := service.CallNode(nodeId, "/cluster/spaces/"+space.Id+"/"+action, space, &reply); err != nil {
		return err
	}
	if reply.Space != nil {
		if err := n.cluster.mergeSpaces([]*model.Space{reply.Space}); err != nil {
			return err
		}
		if now, err := database.GetInstance().GetSpace(space.Id); err == nil {
			*space = *now
		}
	}
	if reply.Refused {
		return &service.StartRefusedError{Reason: reply.Error}
	}
	if reply.Error != "" {
		return errors.New(reply.Error)
	}
	return nil
}

// handleAction acts on a space of this server for another server, which has
// seen to it that whoever wants it may. Only the cluster key opens it. The
// space is sent as the other server has it, as that may be newer than what
// has got here by gossip.
func (n *nodeSpaces) handleAction(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, format string, args ...any) {
		service.WriteForwardError(w, r, &service.NodeForwardError{Status: status, Message: fmt.Sprintf(format, args...)})
	}
	if !service.IsForwarded(r) {
		refuse(http.StatusUnauthorized, "unauthorized")
		return
	}
	if service.RelayForwarded(w, r) {
		return
	}

	sent, id := &model.Space{}, r.PathValue("space_id")
	if err := rest.DecodeRequestBody(w, r, sent); err != nil {
		return
	}
	if sent.Id != id {
		refuse(http.StatusBadRequest, "the space sent is not the one named")
		return
	}
	if err := n.cluster.mergeSpaces([]*model.Space{sent}); err != nil {
		refuse(http.StatusInternalServerError, "%v", err)
		return
	}
	// What is recorded here from now on must be newer than what was sent
	if ahead := sent.UpdatedAt.Ahead(time.Now()); ahead > 0 {
		time.Sleep(min(ahead, maxClockWait))
	}

	db := database.GetInstance()
	space, err := db.GetSpace(id)
	if err == nil && space.IsDeleted && r.PathValue("action") == "delete" {
		rest.WriteResponse(http.StatusOK, w, r, spaceActionReply{Space: space}) // done already
		return
	}
	if err != nil || space.IsDeleted {
		refuse(http.StatusNotFound, "space not found")
		return
	}
	if elsewhere, _ := service.ShouldForwardToNode(space.NodeId); elsewhere || space.NodeId == "" {
		refuse(http.StatusConflict, "the space is not on server %s; if it has just moved, try again shortly", config.GetServerConfig().Hostname)
		return
	}
	template, user, err := spaceTemplateAndOwner(r, space)
	if err != nil {
		refuse(http.StatusNotFound, "%v", err)
		return
	}

	switch r.PathValue("action") {
	case "start":
		err = n.Container.StartSpace(space, template, user)
	case "stop":
		err = n.Container.StopSpace(space)
	case "restart":
		err = n.Container.RestartSpace(space)
	case "delete":
		n.Container.DeleteSpace(space)
	default:
		refuse(http.StatusNotFound, "unknown action")
		return
	}

	reply := spaceActionReply{Refused: service.IsStartRefused(err)}
	if err != nil {
		reply.Error = err.Error()
	}
	// Read again: the runtime is still at work on space
	if now, err := db.GetSpace(id); err == nil {
		reply.Space = now
	}
	rest.WriteResponse(http.StatusOK, w, r, reply)
}

// spaceTemplateAndOwner loads what a space is run with, waiting for what is
// still on its way here by gossip.
func spaceTemplateAndOwner(r *http.Request, space *model.Space) (*model.Template, *model.User, error) {
	db := database.GetInstance()
	for deadline := time.Now().Add(spaceTemplateWait); ; {
		template, err := db.GetTemplate(space.TemplateId)
		if err == nil {
			var user *model.User
			if user, err = db.GetUser(space.UserId); err == nil {
				return template, user, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, nil, fmt.Errorf("the space's template or owner is not on server %s: %w", config.GetServerConfig().Hostname, err)
		}
		select {
		case <-r.Context().Done():
			return nil, nil, r.Context().Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
