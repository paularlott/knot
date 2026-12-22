package cluster

import (
	"slices"
	"time"

	"github.com/paularlott/knot/internal/cluster/leafmsg"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/paularlott/knot/internal/log"
)

const (
	leafSessionQueueSize = 100
)

type leafSessionMsg struct {
	Type    leafmsg.MessageType
	Payload interface{}
}

type leafSession struct {
	Id    uuid.UUID
	Zone  string
	ws    *websocket.Conn
	ch    chan *leafSessionMsg
	user  *model.User // replaced, under leafSessionMux, when the user changes
	token *model.Token

	systemScripts map[string]bool // the scripts its templates run, see leafSystemScripts
	globalSinks   bool            // whether the last full sync included the global event sinks
}

func (s *leafSession) SendMessage(msgType leafmsg.MessageType, payload interface{}) {
	select {
	case s.ch <- &leafSessionMsg{
		Type:    msgType,
		Payload: payload,
	}:

	default:
		log.Error("failed to send message: queue is full", "zone", s.Zone)
	}
}

func (c *Cluster) registerLeaf(ws *websocket.Conn, user *model.User, token *model.Token, zone string) *leafSession {
	newSessionId, err := uuid.NewV7()
	if err != nil {
		c.logger.Fatal("failed to create leaf ID:", "err", err)
	}

	c.leafSessionMux.Lock()
	defer c.leafSessionMux.Unlock()

	// A copy, as the database cache shares its record with whoever edits it
	owner := *user
	session := &leafSession{
		Id:    newSessionId,
		Zone:  zone,
		ws:    ws,
		ch:    make(chan *leafSessionMsg, leafSessionQueueSize),
		user:  &owner,
		token: token,
	}
	c.leafSessions[newSessionId] = session

	// Start a go routine to listen for messages on ch and send to the leaf
	go func() {
		for message := range session.ch {
			attempts := 3
			for i := 1; i <= attempts; i++ {
				err := leafmsg.WriteMessage(ws, message.Type, message.Payload)
				if err == nil {
					break
				}

				log.Warn("attempt failed to write message to leaf", "error", err, "zone", session.Zone, "i", i)

				time.Sleep(time.Duration(i) * time.Second)

				if i == attempts {
					log.Error("failed to write message to leaf after attempts", "zone", session.Zone, "attempts", attempts)
				}
			}
		}
	}()

	return session
}

func (c *Cluster) unregisterLeaf(session *leafSession) {
	c.leafSessionMux.Lock()
	defer c.leafSessionMux.Unlock()

	delete(c.leafSessions, session.Id)
	close(session.ch)
}

// sendToLeafNodes sends each leaf its user's view of a list of records, see
// leafPayload.
func (c *Cluster) sendToLeafNodes(msgType leafmsg.MessageType, payload interface{}) {
	c.leafSessionMux.Lock()
	defer c.leafSessionMux.Unlock()

	var templates []*model.Template
	if msgType == leafmsg.MessageGossipTemplate {
		var err error
		if templates, err = database.GetInstance().GetTemplates(); err != nil {
			c.logger.WithError(err).Error("error while getting templates for leaf:")
		}
	}

	for _, session := range c.leafSessions {
		if !session.user.Active || session.user.IsDeleted {
			continue
		}

		// A script goes before a template that starts to run it, and is removed
		// after the last one that did.
		before := session.systemScripts
		if templates != nil {
			session.systemScripts = leafSystemScripts(session.user, templates)
			c.sendScriptsNotIn(session, session.systemScripts, before)
		}
		if view := leafPayload(session.user, session.systemScripts, payload); view != nil {
			session.SendMessage(msgType, view)
		}
		c.sendScriptsNotIn(session, before, session.systemScripts)

		// A change to a role can change which event sinks its holders see
		if msgType == leafmsg.MessageGossipRole && session.globalSinks != leafSeesGlobalSinks(session.user) {
			go c.handleLeafFullSync(session)
		}
	}
}

// sendScriptsNotIn sends a leaf its user's view of the scripts in ids that
// aren't in others.
func (c *Cluster) sendScriptsNotIn(session *leafSession, ids, others map[string]bool) {
	for id := range ids {
		if others[id] {
			continue
		}
		script, err := database.GetInstance().GetScript(id)
		if err != nil || script == nil {
			c.logger.Warn("script of a template not found", "script_id", id)
			continue
		}
		if view := leafPayload(session.user, session.systemScripts, &[]*model.Script{script}); view != nil {
			session.SendMessage(leafmsg.MessageGossipScript, view)
		}
	}
}

// sendUsersToLeafNodes sends the users to their own leaves, and everything
// again to the leaf of a user whose groups, roles or status changed, as what
// they may see has changed with them.
func (c *Cluster) sendUsersToLeafNodes(users []*model.User) {
	c.leafSessionMux.Lock()
	defer c.leafSessionMux.Unlock()

	for _, session := range c.leafSessions {
		for _, user := range users {
			if session.user.Id != user.Id || session.user.UpdatedAt.After(user.UpdatedAt) {
				continue
			}
			before, now := session.user, *user
			session.user = &now
			session.SendMessage(leafmsg.MessageGossipUser, []*model.User{leafUser(&now)})
			if before.Active != now.Active || !slices.Equal(before.Groups, now.Groups) || !slices.Equal(before.Roles, now.Roles) {
				go c.handleLeafFullSync(session)
			}
		}
	}
}
