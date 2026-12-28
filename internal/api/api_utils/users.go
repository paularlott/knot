package api_utils

import (
	"errors"
	"slices"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/tunnel_server"
	"github.com/paularlott/knot/internal/util"

	"github.com/paularlott/knot/internal/log"
)

type ApiUtilsUsers struct {
}

func NewApiUtilsUsers() *ApiUtilsUsers {
	return &ApiUtilsUsers{}
}

func (auu *ApiUtilsUsers) DeleteUser(toDelete *model.User) error {
	var hasError = false

	db := database.GetInstance()

	log.Debug("delete user: Deleting user", "delete", toDelete.Id)

	// Stop all spaces and delete all volumes
	spaces, err := db.GetSpacesForUser(toDelete.Id)
	if err != nil {
		return err
	}

	// Deleted on another server, which sends the spaces it changed: this one's
	// copies may be older, of a space since transferred or changed, so they are
	// left alone. mergeSpaces removes what is hosted here of those it deleted,
	// except for spaces on no one node that arrived before the user did.
	if toDelete.IsDeleted {
		for _, space := range spaces {
			if space.IsDeleted && space.UserId == toDelete.Id && space.NodeId == "" && service.SpaceHostedHere(space) {
				service.GetContainerService().DeleteSpace(space)
			}
		}
		spaces = nil
	}

	for _, space := range spaces {
		// A space shared with the user isn't theirs: only the share goes
		if space.UserId != toDelete.Id {
			auu.removeDeletedUserShare(space, toDelete.Id)
			continue
		}

		// Elsewhere, mergeSpaces does this when the deleted space gets there
		if service.SpaceHostedHere(space) {
			log.Debug("delete user: Deleting space", "space_id", space.Id)
			service.GetContainerService().DeleteSpace(space)
		}

		space.IsDeleted = true
		space.Name = space.Id
		space.UpdatedAt = hlc.Now()
		db.SaveSpace(space, []string{"IsDeleted", "Name", "UpdatedAt"})
		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
	}

	// Delete pools owned by the user
	pools, err := db.GetPoolDefinitionsByUser(toDelete.Id)
	if err == nil {
		for _, pool := range pools {
			log.Debug("delete user: Deleting pool", "pool_id", pool.Id)
			pool.IsDeleted = true
			pool.Name = pool.Id
			pool.UpdatedAt = hlc.Now()
			db.SavePoolDefinition(pool, []string{"IsDeleted", "Name", "UpdatedAt"})
			if transport := service.GetTransport(); transport != nil {
				transport.GossipPoolDefinition(pool)
			}
		}
	}

	// Delete the user's chat conversations (tombstone + gossip so every server
	// drops them and connected chat windows reload).
	if conversations, err := db.GetConversationsByUser(toDelete.Id); err == nil {
		for _, conv := range conversations {
			conv.IsDeleted = true
			conv.UpdatedAt = hlc.Now()
			if err := db.SaveConversation(conv); err != nil {
				log.Debug("delete user: failed to delete conversation", "user_id", toDelete.Id, "conversation_id", conv.Id, "error", err)
				continue
			}
			if transport := service.GetTransport(); transport != nil {
				transport.GossipConversation(conv)
			}
		}
	}

	// Delete the user's MCP servers
	if mcpServers, err := db.GetMCPServersByUser(toDelete.Id); err == nil {
		for _, server := range mcpServers {
			if server.IsDeleted {
				continue
			}
			server.Namespace = server.Id
			server.IsDeleted = true
			server.UpdatedUserId = toDelete.Id
			server.UpdatedAt = hlc.Now()
			if err := db.SaveMCPServer(server, nil); err != nil {
				log.Debug("delete user: failed to delete MCP server", "user_id", toDelete.Id, "mcp_server_id", server.Id, "error", err)
				continue
			}
			if transport := service.GetTransport(); transport != nil {
				transport.GossipMCPServer(server)
			}
		}
	}

	// Delete the user's file storage buckets and their grants on others'
	if store := filestore.Get(); store != nil {
		if n := store.DeleteUser(toDelete.Id); n > 0 {
			log.Debug("delete user: deleted buckets", "user_id", toDelete.Id, "buckets", n)
		}
	}

	// Delete the user
	if !hasError {
		log.Debug("delete user: Deleting user  from database", "delete", toDelete.Id)
		toDelete.IsDeleted = true
		toDelete.Active = false
		toDelete.Username = toDelete.Id
		toDelete.Email = toDelete.Id
		toDelete.UpdatedAt = hlc.Now()
		err = db.SaveUser(toDelete, []string{"IsDeleted", "Active", "UpdatedAt", "Username", "Email"})
		if err != nil {
			return err
		}

		if transport := service.GetTransport(); transport != nil {
			transport.GossipUser(toDelete)
		}
		spaceconn.UserChanged(toDelete.Id)
		tunnel_server.CloseUserTunnels(toDelete.Id)
		sse.PublishUsersDeleted(toDelete.Id)
		auu.RemoveUsersSessions(toDelete)
		auu.RemoveUsersTokens(toDelete)
	}

	return nil
}

func (auu *ApiUtilsUsers) removeDeletedUserShare(space *model.Space, userId string) {
	shares := space.SharedUserIds()
	if space.IsDeleted || !slices.Contains(shares, userId) {
		return
	}

	space.Shares = slices.DeleteFunc(slices.Clone(shares), func(id string) bool { return id == userId })
	space.SharedWithUserId = ""
	space.NormalizeShares()
	space.UpdatedAt = hlc.Now()
	if err := database.GetInstance().SaveSpace(space, []string{"Shares", "SharedWithUserId", "UpdatedAt"}); err != nil {
		log.WithError(err).Error("delete user: failed to remove share", "space_id", space.Id)
		return
	}
	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChangedWithShares(space.Id, space.UserId, space.SharedUserIds(), shares)
}

// Delete the sessions owned by a user
func (auu *ApiUtilsUsers) RemoveUsersSessions(user *model.User) {
	store := database.GetSessionStorage()

	// Find sessions for the user and delete them
	sessions, err := store.GetSessionsForUser(user.Id)
	if err == nil && sessions != nil {
		for _, session := range sessions {
			session.IsDeleted = true
			session.ExpiresAfter = time.Now().Add(model.SessionExpiryDuration).UTC()
			session.UpdatedAt = hlc.Now()
			store.SaveSession(session)
			if transport := service.GetTransport(); transport != nil {
				transport.GossipSession(session)
			}
		}
	}
}

// Delete the tokens owned by a user
func (auu *ApiUtilsUsers) RemoveUsersTokens(user *model.User) {
	db := database.GetInstance()

	// Find API tokens for the user and delete them
	tokens, err := db.GetTokensForUser(user.Id)
	if err == nil && tokens != nil {
		for _, token := range tokens {
			db.DeleteToken(token)
		}
	}
}

func (auu *ApiUtilsUsers) UpdateSpacesSSHKey(user *model.User) {
	db := database.GetInstance()

	log.Debug("Updating agent SSH key for user", "user", user.Id)

	// Load the list of spaces for the user
	spaces, err := db.GetSpacesForUser(user.Id)
	if err != nil {
		log.Debug("Failed to get spaces for user :", "user", user.Id)
		return
	}

	// Loop through all spaces updating the active ones
	for _, space := range spaces {
		auu.UpdateSpaceSSHKeys(space, user)
	}

	log.Debug("Finished updating agent SSH key for user", "user", user.Id)
}

func (auu *ApiUtilsUsers) UpdateSpaceSSHKeys(space *model.Space, user *model.User) {
	// First, as the agent may be slow to answer
	spaceconn.SpaceChanged(space.Id)

	db := database.GetInstance()
	cfg := config.GetServerConfig()

	template, err := db.GetTemplate(space.TemplateId)
	if err != nil || template == nil {
		log.Debug("Update SSH Keys: Failed to get template for space :", "space_id", space.Id)
		return
	}

	if space.IsDeployed || template.IsManual() {
		// Get the agent state
		agentState := agent_server.GetSession(space.Id)
		if agentState == nil {
			// Silently ignore if space is on a different server
			if space.Zone == "" || space.Zone == cfg.Zone {
				log.Debug("Update SSH Keys: Agent state not found for space", "space_id", space.Id)
			}

			return
		}

		// If agent accepting SSH keys then update
		if agentState.SSHPort > 0 {
			agentState.SSHKeysMux.Lock()
			defer agentState.SSHKeysMux.Unlock()

			// The space or user may have changed since the caller read them,
			// and the agent keeps the keys it is sent last.
			if space, err = db.GetSpace(space.Id); err != nil {
				log.WithError(err).Debug("Update SSH Keys: Failed to get space")
				return
			}
			sources := agent_server.SSHKeySources(space)
			if user, err = agent_server.SSHKeyOwner(space); err != nil {
				log.WithError(err).Debug("Update SSH Keys: Failed to get owning user for space", "space_id", space.Id)
				return
			}

			keys := []string{}
			usernames := []string{}
			// Add the owning user's keys. The private key is owner-only and is not copied from shared users.
			owner := user
			if space.UserId != user.Id {
				if loadedOwner, err := db.GetUser(space.UserId); err == nil && loadedOwner != nil {
					owner = loadedOwner
				} else {
					log.Debug("Update SSH Keys: Failed to get owning user for space", "space_id", space.Id, "user_id", space.UserId)
					return
				}
			}
			// A restricted space gets the owner's private key only with
			// restrictions ssh_key: true.
			sshPrivateKey := ""
			if service.GivesSSHKey(space, template, agentState.ViaRelay) {
				sshPrivateKey = util.DecryptSSHPrivateKey(cfg.EncryptionKey, owner.SSHPrivateKey)
			}
			if owner.SSHPublicKey != "" {
				keys = append(keys, util.SplitSSHPublicKeys(owner.SSHPublicKey)...)
			}
			if owner.GitHubUsername != "" {
				usernames = append(usernames, owner.GitHubUsername)
			}

			// If space is shared then get the other users keys
			for _, other := range agent_server.SSHKeyShares(space) {
				if other.SSHPublicKey != "" {
					keys = append(keys, util.SplitSSHPublicKeys(other.SSHPublicKey)...)
				}
				if other.GitHubUsername != "" {
					usernames = append(usernames, other.GitHubUsername)
				}
			}

			log.Debug("Sending SSH public key to agent", "sending", space.Id)
			if err := agentState.SendUpdateAuthorizedKeys(keys, sshPrivateKey, usernames); err != nil {
				log.WithError(err).Debug("Failed to send SSH public key to agent:")
			} else {
				agentState.SSHKeySources = sources
			}
		}
	}
}

// For disabled users ensure all spaces are stopped, for enabled users update the SSH key on the agents
func (auu *ApiUtilsUsers) UpdateUserSpaces(user *model.User) {
	cfg := config.GetServerConfig()

	// If the user is disabled then stop all spaces
	if !user.Active {
		if service.CheckStartOwner(user.Id) == nil {
			return // enabled again since
		}

		spaceconn.UserChanged(user.Id)
		tunnel_server.CloseUserTunnels(user.Id)

		// Kill the sessions to logout the user, but leave the tokens there until they expire
		auu.RemoveUsersSessions(user)

		spaces, err := database.GetInstance().GetSpacesForUser(user.Id)
		if err != nil {
			return
		}

		for _, space := range spaces {
			// Skip over spaces shared with the user but not owned by them
			if space.UserId == user.Id && space.IsDeployed && (space.Zone == "" || space.Zone == cfg.Zone) {
				// Its own server hears of the user too, and stops it
				if elsewhere, nodeId := service.ShouldForwardToNode(space.NodeId); elsewhere && !service.NodeOffline(nodeId) {
					continue
				}
				// Those before it may have taken minutes to stop
				var disabled *service.StartRuleError
				if !errors.As(service.CheckStartOwner(user.Id), &disabled) {
					return
				}
				service.GetContainerService().StopSpace(space)
			}
		}
	} else {
		// Update the SSH key on the agents
		auu.UpdateSpacesSSHKey(user)
	}
}

// Make sure ApiUtilsUsers implements service.UserService
var _ service.UserService = (*ApiUtilsUsers)(nil)
