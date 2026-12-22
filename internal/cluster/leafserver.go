package cluster

import (
	"net/http"
	"strings"

	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/cluster/leafmsg"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util"
)

func (c *Cluster) HandleLeafServer(w http.ResponseWriter, r *http.Request) {

	// If there's no token then consider it an error as this end point should only be
	// used by leaf nodes using an API key
	token, ok := r.Context().Value("access_token").(*model.Token)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	user, ok := r.Context().Value("user").(*model.User)
	if !ok {
		c.logger.Error("error while getting user from context")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	// Upgrade to a websocket
	ws := util.UpgradeToWS(w, r)
	if ws == nil {
		c.logger.Error("error while upgrading to websocket")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer ws.Close()

	// Wait for the register message
	register := &leafmsg.Register{}
	msg, err := leafmsg.ReadMessage(ws)
	if err != nil || msg.Type != leafmsg.MessageRegister {
		c.logger.WithError(err).Error("error while reading message from leaf:")
		return
	}

	if err := msg.UnmarshalPayload(register); err != nil {
		c.logger.WithError(err).Error("error while unmarshalling payload:")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	response := &leafmsg.RegisterResponse{
		Success:  true,
		Error:    "",
		Features: 0,
	}

	// Check the version
	ourParts := strings.Split(build.Version, ".")
	versionParts := strings.Split(register.LeafVersion, ".")
	if len(ourParts) < 2 || len(versionParts) < 2 || ourParts[0] != versionParts[0] || ourParts[1] != versionParts[1] {
		c.logger.Error("version mismatch, our version , leaf version", "version", build.Version, "version", register.LeafVersion)
		response.Success = false
		response.Error = "version mismatch"
	}

	if err := leafmsg.WriteMessage(ws, leafmsg.MessageRegister, response); err != nil {
		c.logger.WithError(err).Error("error while sending leaf register response:")
		return
	}

	if !response.Success {
		return
	}

	session := c.registerLeaf(ws, user, token, register.Zone)
	defer c.unregisterLeaf(session)

	c.logger.Info("leaf registered", "zone", session.Zone)

	// Enter the message processing loop
	for {
		msg, err := leafmsg.ReadMessage(ws)
		if err != nil {
			if !strings.Contains(err.Error(), "unexpected EOF") {
				c.logger.WithError(err).Error("error while reading message from leaf:")
			} else {
				c.logger.Info("leaf disconnected", "zone", session.Zone)
			}
			return
		}

		switch msg.Type {
		case leafmsg.MessageFullSync:
			go c.handleLeafFullSync(session)
		default:
			c.logger.Error("unknown message type from leaf", "type", msg.Type)
		}
	}
}

// handleLeafFullSync sends a leaf its user's view of everything. Records that
// are deleted or not for this user are sent as tombstones, as the leaf may hold
// a copy from before.
func (c *Cluster) handleLeafFullSync(session *leafSession) {
	db := database.GetInstance()

	// Held while loading as well as sending, so that a change made meanwhile is
	// sent after this, not overtaken by an older copy.
	c.leafSessionMux.Lock()
	defer c.leafSessionMux.Unlock()

	// The leaf may have gone since this was asked for
	if c.leafSessions[session.Id] != session {
		return
	}

	user, err := db.GetUser(session.user.Id)
	if err != nil {
		c.logger.Error("error while getting user :", "username", session.user.Username)
		return
	}
	if session.user.UpdatedAt.After(user.UpdatedAt) {
		user = session.user
	} else {
		owner := *user
		user = &owner
	}
	session.user = user

	if !user.Active || user.IsDeleted {
		session.SendMessage(leafmsg.MessageGossipUser, []*model.User{leafUser(user)})
		return
	}

	for _, records := range []struct {
		name    string
		msgType leafmsg.MessageType
		load    func() (interface{}, error)
	}{
		{"groups", leafmsg.MessageGossipGroup, func() (interface{}, error) { l, err := db.GetGroups(); return &l, err }},
		{"roles", leafmsg.MessageGossipRole, func() (interface{}, error) { l, err := db.GetRoles(); return &l, err }},
		{"user", leafmsg.MessageGossipUser, nil},
		{"templates", leafmsg.MessageGossipTemplate, func() (interface{}, error) { l, err := db.GetTemplates(); return &l, err }},
		{"template vars", leafmsg.MessageGossipTemplateVar, func() (interface{}, error) { l, err := db.GetTemplateVars(); return &l, err }},
		{"scripts", leafmsg.MessageGossipScript, func() (interface{}, error) { l, err := db.GetScripts(); return &l, err }},
		{"skills", leafmsg.MessageGossipSkill, func() (interface{}, error) { l, err := db.GetSkills(); return &l, err }},
		{"commands", leafmsg.MessageGossipCommand, func() (interface{}, error) { l, err := db.GetCommands(); return &l, err }},
		{"stack definitions", leafmsg.MessageGossipStackDefinition, func() (interface{}, error) { l, err := db.GetStackDefinitionsWithDeleted(); return &l, err }},
		{"event sinks", leafmsg.MessageGossipEventSink, func() (interface{}, error) { l, err := db.GetEventSinks(); return &l, err }},
	} {
		if records.load == nil {
			session.SendMessage(records.msgType, []*model.User{user})
			continue
		}
		all, err := records.load()
		if err != nil {
			c.logger.WithError(err).Error("error while getting records for leaf:", "records", records.name)
			return
		}
		if templates, ok := all.(*[]*model.Template); ok {
			session.systemScripts = leafSystemScripts(user, *templates)
		}
		if view := leafPayload(user, session.systemScripts, all); view != nil {
			session.SendMessage(records.msgType, view)
		}
	}
	session.globalSinks = leafSeesGlobalSinks(user)

	session.SendMessage(leafmsg.MessageFullSyncEnd, nil)
}
