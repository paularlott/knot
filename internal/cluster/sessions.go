package cluster

import (
	"math/rand"
	"time"

	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/sse"
)

func (c *Cluster) handleSessionFullSync(sender *gossip.Node, packet *gossip.Packet) (interface{}, error) {
	c.logger.Debug("Received session full sync request")

	// If the sender doesn't match our zone then ignore the request
	cfg := config.GetServerConfig()
	if sender.Metadata.GetString("zone") != cfg.Zone {
		c.logger.Debug("Ignoring session full sync request from a different zone")
		return []*model.Session{}, nil
	}

	sessions := []*model.Session{}
	if err := packet.Unmarshal(&sessions); err != nil {
		c.logger.WithError(err).Error("Failed to unmarshal token full sync request")
		return nil, err
	}

	// Get the list of sessions in the system
	db := database.GetSessionStorage()
	existingSessions, err := db.GetSessions()
	if err != nil {
		return nil, err
	}

	// Merge the sessions in the background
	go c.mergeSessions(sessions)

	// Return the full dataset directly as response
	return existingSessions, nil
}

func (c *Cluster) handleSessionGossip(sender *gossip.Node, packet *gossip.Packet) error {
	c.logger.Trace("Received session gossip request")

	// If the sender doesn't match our zone then ignore the request
	cfg := config.GetServerConfig()
	if sender.Metadata.GetString("zone") != cfg.Zone {
		c.logger.Debug("Ignoring session gossip request from a different zone")
		return nil
	}

	sessions := []*model.Session{}
	if err := packet.Unmarshal(&sessions); err != nil {
		c.logger.WithError(err).Error("Failed to unmarshal session gossip request")
		return err
	}

	// Merge the sessions in the background
	go c.mergeSessions(sessions)

	return nil
}

func (c *Cluster) GossipSession(session *model.Session) {
	if c.sessionGossip && c.gossipCluster != nil {
		sessions := []*model.Session{session}
		c.gossipCluster.Send(SessionGossipMsg, &sessions)
	}
}

func (c *Cluster) DoSessionFullSync(node *gossip.Node) error {
	if c.sessionGossip && c.gossipCluster != nil {

		// If the node doesn't match our zone then ignore the request
		cfg := config.GetServerConfig()
		if node.Metadata.GetString("zone") != cfg.Zone {
			c.logger.Debug("Ignoring session full sync with node from a different zone")
			return nil
		}

		// Get the list of sessions in the system
		db := database.GetSessionStorage()
		sessions, err := db.GetSessions()
		if err != nil {
			return err
		}

		// Exchange the session list with the remote node
		if err := c.gossipCluster.SendToWithResponse(node, SessionFullSyncMsg, &sessions, &sessions); err != nil {
			return err
		}

		// Merge the sessions with the local sessions
		if err := c.mergeSessions(sessions); err != nil {
			c.logger.WithError(err).Error("Failed to merge sessions")
			return err
		}
	}

	return nil
}

// mergeLookupLimit is the largest batch of gossiped sessions that
// mergeSessions looks up one at a time.
const mergeLookupLimit = 8

// Merges the sessions from a cluster member with the local sessions
func (c *Cluster) mergeSessions(sessions []*model.Session) error {
	c.logger.Trace("Merging sessions", "number_sessions", len(sessions))
	c.sessionMergeMux.Lock()
	defer c.sessionMergeMux.Unlock()

	db := database.GetSessionStorage()

	// Gossip of a request's session refresh carries one session, so look
	// those up by ID rather than reading every session, which for a database
	// session store is a query per request. Full syncs load them all.
	localSessionsMap := make(map[string]*model.Session)
	if len(sessions) <= mergeLookupLimit {
		for _, session := range sessions {
			localSession, err := db.GetSession(session.Id)
			if err != nil {
				return err
			}
			if localSession != nil {
				localSessionsMap[session.Id] = localSession
			}
		}
	} else {
		localSessions, err := db.GetSessions()
		if err != nil {
			return err
		}
		for _, session := range localSessions {
			localSessionsMap[session.Id] = session
		}
	}

	// Merge the sessions
	for _, session := range sessions {
		if localSession, ok := localSessionsMap[session.Id]; ok {
			// A deletion always wins, whatever the timestamps: a server that
			// refreshed the session before hearing of its logout gossips a
			// newer, live copy, which must neither bring it back here nor
			// make this server ignore the older deletion.
			if localSession.IsDeleted && !session.IsDeleted {
				continue
			}
			// If the remote session is newer than the local session then use
			// its data; a deletion is taken whenever it arrives.
			if session.UpdatedAt.After(localSession.UpdatedAt) || (session.IsDeleted && !localSession.IsDeleted) {
				if err := db.SaveSession(session); err != nil {
					c.logger.Error("Failed to update session", "error", err, "id", session.Id)
				}

				// If the session is now deleted, invalidate it via SSE
				if session.IsDeleted && !localSession.IsDeleted {
					sse.GetHub().InvalidateSession(session.Id)
				}

				if session.IsDeleted {
					sse.PublishSessionsDeleted(session.Id)
				} else {
					sse.PublishSessionsChanged(session.Id)
				}
			} else if session.ProviderTokenAt.After(localSession.ProviderTokenAt) {
				// The provider grant is ordered on its own: an older copy
				// of the session can still carry the newer grant.
				localSession.KeepNewerProviderToken(session)
				if err := db.SaveSession(localSession); err != nil {
					c.logger.Error("Failed to update session", "error", err, "id", session.Id)
				}
			}
		} else if session.ExpiresAfter.After(time.Now().UTC()) {
			// If the session doesn't exist locally and hasn't expired, create it (even if deleted) to prevent resurrection
			if err := db.SaveSession(session); err != nil {
				c.logger.Error("Failed to save session", "error", err, "id", session.Id, "is_deleted", session.IsDeleted)
			}

			if !session.IsDeleted {
				sse.PublishSessionsChanged(session.Id)
			}
		}
		// Note: We don't save expired sessions since they're already obsolete
	}

	return nil
}

// Gossips a subset of the sessions to the cluster
func (c *Cluster) gossipSessions() {
	if !c.sessionGossip || c.gossipCluster == nil {
		return
	}

	// Get the list of sessions in the system
	db := database.GetSessionStorage()
	sessions, err := db.GetSessions()
	if err != nil {
		c.logger.WithError(err).Error("Failed to get sessions")
		return
	}

	// Shuffle the sessions
	rand.Shuffle(len(sessions), func(i, j int) {
		sessions[i], sessions[j] = sessions[j], sessions[i]
	})

	batchSize := c.gossipCluster.CalcPayloadSize(len(sessions))
	if batchSize > 0 {
		sessions = sessions[:batchSize]
		c.gossipCluster.Send(SessionGossipMsg, &sessions)
	}
}
