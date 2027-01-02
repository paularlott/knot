package cluster

import (
	"context"
	"errors"
	"maps"
	"math/rand"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container/helper"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/sse"
)

type spaceCleanupTask struct {
	space *model.Space
	began time.Time // when it was first tried
}

var (
	// spaceCleanupRetry is the wait before a clean-up that failed is tried
	// again, and spaceCleanupGiveUp how long that goes on: a server that is
	// back may be up before its container runtime is.
	spaceCleanupRetry  = 5 * time.Second
	spaceCleanupGiveUp = 10 * time.Minute
)

func (c *Cluster) handleSpaceFullSync(sender *gossip.Node, packet *gossip.Packet) (interface{}, error) {
	c.logger.Debug("Received space full sync request")

	spaces := []*model.Space{}
	if err := packet.Unmarshal(&spaces); err != nil {
		c.logger.WithError(err).Error("Failed to unmarshal space full sync request")
		return nil, err
	}

	// Get the list of spaces in the system
	db := database.GetInstance()
	existingSpaces, err := db.GetSpaces()
	if err != nil {
		return nil, err
	}

	// Merge the spaces in the background
	go c.mergeSpaces(spaces)

	// Return the full dataset directly as response
	return existingSpaces, nil
}

func (c *Cluster) handleSpaceGossip(sender *gossip.Node, packet *gossip.Packet) error {
	c.logger.Trace("Received space gossip request")

	spaces := []*model.Space{}
	if err := packet.Unmarshal(&spaces); err != nil {
		c.logger.WithError(err).Error("Failed to unmarshal space gossip request")
		return err
	}

	// Merge the spaces in the background
	go c.mergeSpaces(spaces)

	return nil
}

func (c *Cluster) GossipSpace(space *model.Space) {
	if c.gossipCluster != nil {
		c.logger.Trace("Gossipping space")

		spaces := []*model.Space{space}
		c.gossipCluster.Send(SpaceGossipMsg, &spaces)
	}
}

func (c *Cluster) DoSpaceFullSync(node *gossip.Node) error {
	if c.gossipCluster != nil {
		// Get the list of spaces in the system
		db := database.GetInstance()
		spaces, err := db.GetSpaces()
		if err != nil {
			return err
		}

		// Exchange the space list with the remote node
		if err := c.gossipCluster.SendToWithResponse(node, SpaceFullSyncMsg, &spaces, &spaces); err != nil {
			return err
		}

		// Merge the spaces with the local spaces
		if err := c.mergeSpaces(spaces); err != nil {
			c.logger.WithError(err).Error("Failed to merge spaces")
			return err
		}
	}

	return nil
}

const (
	// spaceSyncInterval is how often WaitSpacesSynced looks for servers to
	// sync with.
	spaceSyncInterval = 2 * time.Second
	// spaceSyncRounds is how many times it asks the servers that don't
	// answer, once another has.
	spaceSyncRounds = 5
	// spaceSyncTimeout is how long it waits for a first server to answer,
	// and spaceSyncAlone how long when no other is configured or known.
	spaceSyncTimeout = 2 * time.Minute
	spaceSyncAlone   = 5 * time.Second
)

// WaitSpacesSynced blocks until this server has the space records of the
// servers it can reach, or none has answered for a while: a server left alone
// goes ahead with its own. It reports false when ctx ends first. It returns at
// once when this server isn't in a cluster.
func (c *Cluster) WaitSpacesSynced(ctx context.Context) bool {
	if c.gossipCluster == nil {
		return true
	}
	alone := spaceSyncAlone
	if c.hasPeers {
		alone = spaceSyncTimeout
		c.logger.Info("waiting for another server of the cluster before starting again the spaces that were running", "for_up_to", spaceSyncTimeout)
	}
	synced := waitSynced(ctx, spaceSyncInterval, alone, spaceSyncTimeout, func() []*gossip.Node {
		return slices.DeleteFunc(c.gossipCluster.AliveNodes(), c.gossipCluster.NodeIsLocal)
	}, c.DoSpaceFullSync)
	if ctx.Err() != nil {
		return false
	}
	if !synced && c.hasPeers {
		c.logger.Warn("no other server of the cluster has answered: going ahead with this server's own records of its spaces; what was changed on another meanwhile is applied when it answers")
	}
	return true
}

// waitSynced reports whether it has synced with a server. It gives up on a
// first one after alone, or after limit if it has seen any.
func waitSynced(ctx context.Context, interval, alone, limit time.Duration, others func() []*gossip.Node, syncWith func(*gossip.Node) error) bool {
	synced := make(map[gossip.NodeID]bool)
	began := time.Now()
	for rounds := 0; ; {
		waiting := false
		for _, node := range others() {
			if synced[node.ID] {
				continue
			}
			if err := syncWith(node); err != nil {
				waiting = true
				alone = limit
				continue
			}
			synced[node.ID] = true
		}
		if len(synced) > 0 {
			if rounds++; !waiting || rounds >= spaceSyncRounds {
				return true
			}
		} else if time.Since(began) >= alone {
			return false
		}

		select {
		case <-ctx.Done():
			return false
		case <-time.After(interval):
		}
	}
}

// hasOtherPeers reports whether peers lists a server other than the one at
// advertiseAddr, told apart as the gossip library does.
func hasOtherPeers(peers []string, advertiseAddr string) bool {
	self := advertiseAddr
	web := strings.HasPrefix(self, "http://") || strings.HasPrefix(self, "https://")
	if u, err := url.Parse(self); web && err == nil {
		self = u.Host
	}
	return slices.ContainsFunc(peers, func(peer string) bool {
		if web {
			u, err := url.Parse(peer)
			if err != nil {
				return true // for Join to refuse, saying why
			}
			peer = u.Host
		}
		return peer != self
	})
}

func (c *Cluster) EnqueueSpaceCleanup(space *model.Space) {
	if space == nil {
		return
	}

	c.spaceCleanupMux.Lock()
	if c.spaceCleanupBusy[space.Id] {
		c.spaceCleanupMux.Unlock()
		return
	}
	c.spaceCleanupBusy[space.Id] = true
	c.spaceCleanupMux.Unlock()

	c.spaceCleanupQ <- &spaceCleanupTask{space: space}
}

func (c *Cluster) runSpaceCleanupQueue() {
	for task := range c.spaceCleanupQ {
		if task == nil || task.space == nil {
			continue
		}

		if task.began.IsZero() {
			task.began = time.Now()
		}
		if err := cleanupMovedSpace(task.space); err != nil {
			if time.Since(task.began) < spaceCleanupGiveUp {
				c.logger.Warn("Failed to clean migrated space artifacts, trying again", "error", err, "name", task.space.Name)
				time.AfterFunc(spaceCleanupRetry, func() { c.spaceCleanupQ <- task })
				continue
			}
			c.logger.Error("Failed to clean migrated space artifacts", "error", err, "name", task.space.Name)
		}

		c.spaceCleanupMux.Lock()
		delete(c.spaceCleanupBusy, task.space.Id)
		c.spaceCleanupMux.Unlock()
	}
}

// cleanupMovedSpace removes what a space that has moved left on this server.
func cleanupMovedSpace(space *model.Space) error {
	template, err := database.GetInstance().GetTemplate(space.TemplateId)
	if err != nil {
		return err
	}
	return helper.NewContainerHelper().CleanupMigratedSpaceArtifacts(space, template)
}

// Merges the spaces from a cluster member with the local spaces
func (c *Cluster) mergeSpaces(spaces []*model.Space) error {
	c.logger.Trace("Merging spaces", "number_spaces", len(spaces))
	c.spaceMergeMux.Lock()
	unlock := sync.OnceFunc(c.spaceMergeMux.Unlock)
	defer unlock()

	// Get the list of spaces in the system
	db := database.GetMergeInstance()
	localSpaces, err := db.GetSpaces()
	if err != nil {
		return err
	}

	localNodeId, err := c.GetLocalNodeId()
	if err != nil {
		return err
	}

	// Convert the list of local spaces to a map
	localSpacesMap := make(map[string]*model.Space)
	for _, space := range localSpaces {
		localSpacesMap[space.Id] = space
	}

	// Merge the spaces
	var agentUpdates []spaceAgentUpdate
	var cleanups, orphans, stopped, ignored []*model.Space
	for _, space := range spaces {
		if localSpace, ok := localSpacesMap[space.Id]; ok {
			// If the remote space is newer than the local space then use its data
			if space.UpdatedAt.After(localSpace.UpdatedAt) {
				wasHere := localSpace.NodeId != "" && localSpace.NodeId == localNodeId
				if wasHere && space.NodeId == localNodeId && !space.IsDeleted && space.ContainerId == "" {
					// Moved off this server and back before it heard of the
					// first: what the space has here is still there
					space.ContainerId = localSpace.ContainerId
					if came := space.VolumeData.Moved(); len(space.VolumeData) == len(came) {
						space.VolumeData = model.VolumeDataMap{}
						maps.Copy(space.VolumeData, localSpace.VolumeData)
						for key, path := range came {
							had := false
							for own, data := range localSpace.VolumeData {
								had = had || own == key || data.RealName(own) == path.RealName(key)
							}
							if !had {
								space.VolumeData[key] = path
							}
						}
					}
				}
				shouldQueueCleanup := wasHere && space.NodeId != localNodeId
				var cleanupSpace *model.Space
				if shouldQueueCleanup {
					cleanupSpace = &model.Space{
						Id:          localSpace.Id,
						UserId:      localSpace.UserId,
						TemplateId:  localSpace.TemplateId,
						Name:        localSpace.Name,
						NodeId:      localSpace.NodeId,
						ContainerId: localSpace.ContainerId,
						VolumeData:  make(model.VolumeDataMap),
					}
					for volumeName, volume := range localSpace.VolumeData {
						cleanupSpace.VolumeData[volumeName] = volume
					}
				}

				if err := db.SaveSpace(space, []string{}); err != nil {
					c.mergeFailed(err, "Failed to update space", "name", space.Name)
					continue
				}

				// Keep the in-memory lease routing view converged with the
				// merged record — covers servers that missed a lease gossip
				// push (e.g. joined after the grant).
				service.GetPoolService().SyncSpaceLease(space)

				// The space's agent may hold its connection to this server
				// rather than the one the restriction was made on.
				update := spaceAgentUpdate{
					spaceId:      space.Id,
					restrictions: (space.Restrictions.Active && space.Restrictions.Locked) != (localSpace.Restrictions.Active && localSpace.Restrictions.Locked),
					sshKeys:      space.UserId != localSpace.UserId || !slices.Equal(space.SharedUserIds(), localSpace.SharedUserIds()),
				}
				if update.sshKeys || space.IsDeleted {
					spaceconn.SpaceChanged(space.Id)
				}
				if update.restrictions || update.sshKeys {
					agentUpdates = append(agentUpdates, update)
				}

				// Deleted by a server that can't remove what is hosted here. A
				// space on no one node is removed by the server that deletes
				// it, unless that was along with its owner, in another zone;
				// DeleteUser does it if the owner's deletion arrives after.
				if space.IsDeleted && !localSpace.IsDeleted && space.UserId == localSpace.UserId && service.SpaceHostedHere(space) {
					remove := space.NodeId != ""
					if !remove {
						owner, err := db.GetUser(space.UserId)
						remove = err == nil && owner.IsDeleted
					}
					if remove {
						orphan := *localSpace // with the container and volumes this server knows of
						orphan.IsDeleted, orphan.Name = true, space.Name
						orphans = append(orphans, &orphan)
					}
				}

				// Stopped by a server that couldn't reach this one, where it
				// runs on, or has been started again after a restart.
				if localSpace.IsDeployed && !space.IsDeployed && !space.IsDeleted && space.NodeId != "" && service.SpaceHostedHere(space) {
					stopped = append(stopped, space)
				}

				if space.StopIgnored() {
					ignored = append(ignored, space)
				}

				if shouldQueueCleanup {
					cleanups = append(cleanups, cleanupSpace)
				}

				// Only publish SSE events when stateful fields that the UI cares about change
				// This prevents spamming events during startup when only UpdatedAt changes
				stateChanged := space.IsDeleted != localSpace.IsDeleted ||
					space.IsDeployed != localSpace.IsDeployed ||
					space.IsPending != localSpace.IsPending ||
					space.StartFailed != localSpace.StartFailed ||
					space.SharedWithUserId != localSpace.SharedWithUserId ||
					space.LeaseId != localSpace.LeaseId

				if space.IsDeleted {
					if stateChanged {
						sse.PublishSpaceDeleted(space.Id, space.UserId)
					}
				} else if stateChanged {
					sse.PublishSpaceChanged(space.Id, space.UserId)
				}
			} else if known := *localSpace; known.TakeAsked(space) {
				// Changed later here, but by who hadn't heard of what was asked
				now, err := takeAsked(db, space)
				if err != nil {
					c.mergeFailed(err, "Failed to save what was asked of a space", "name", space.Name)
					continue
				}
				if now.StopIgnored() {
					ignored = append(ignored, now)
				}
				if now.IsDeleted && !localSpace.IsDeleted {
					spaceconn.SpaceChanged(now.Id)
					sse.PublishSpaceDeleted(now.Id, now.UserId)
				}
			}
		} else {
			// If the space doesn't exist locally, create it (even if deleted) to prevent resurrection
			if err := db.SaveSpace(space, []string{}); err != nil {
				c.mergeFailed(err, "Failed to save space", "name", space.Name, "is_deleted", space.IsDeleted)
			} else {
				service.GetPoolService().SyncSpaceLease(space)
			}

			if space.IsDeleted {
				// Usage history ages out via retention and local reapers.
			} else {
				sse.PublishSpaceChanged(space.Id, space.UserId)
			}
		}
	}

	unlock()

	for _, space := range orphans {
		service.GetContainerService().DeleteSpace(space)
	}
	for _, space := range stopped {
		service.GetContainerService().StopOrphanedSpace(space)
	}
	for _, space := range ignored {
		if space.Zone == config.GetServerConfig().Zone {
			go helper.NewContainerHelper().StopAsAsked(space.Id)
		}
	}

	// An agent may not be answering, and the clean-up queue may be full, so
	// none of these waits for another.
	var wg sync.WaitGroup
	for _, update := range agentUpdates {
		wg.Go(func() { c.updateSpaceAgent(update) })
	}
	for _, space := range cleanups {
		c.EnqueueSpaceCleanup(space)
	}
	wg.Wait()

	return nil
}

// takeAsked saves, with the version of a Nomad space held here, what was asked of
// it that only an older version has, and returns the result. The stamp stays, as
// the others do the same.
func takeAsked(db database.DbDriver, older *model.Space) (*model.Space, error) {
	for {
		now, err := db.GetSpace(older.Id)
		if err != nil || !now.TakeAsked(older) {
			return now, err
		}
		err = db.SaveSpace(now, []string{"AskedAt", "AskedToRun", "IsDeleted", "Name", "NomadNamespace", "ContainerId", "UpdatedAt"})
		if !errors.Is(err, database.ErrNewerHeld) { // changed in between
			return now, err
		}
	}
}

// spaceAgentUpdate is what a merged change to a space has its agent told.
type spaceAgentUpdate struct {
	spaceId      string
	restrictions bool
	sshKeys      bool
}

// updateSpaceAgent tells a space's agent, if it is connected to this server,
// of a merged change. It sends the space as now stored, one update at a time,
// so whichever of two merges gets here last, the agent ends with the newest.
func (c *Cluster) updateSpaceAgent(update spaceAgentUpdate) {
	mux, _ := c.spaceAgentMuxes.LoadOrStore(update.spaceId, &sync.Mutex{})
	mux.(*sync.Mutex).Lock()
	defer mux.(*sync.Mutex).Unlock()

	db := database.GetInstance()
	space, err := db.GetSpace(update.spaceId)
	if err != nil {
		c.logger.Error("Failed to get space", "error", err, "space_id", update.spaceId)
		return
	}

	if update.restrictions {
		agent_server.PushRestrictions(space)
	}

	if update.sshKeys {
		owner, err := db.GetUser(space.UserId)
		if err != nil {
			c.logger.Error("Failed to get user", "error", err, "name", space.Name)
			return
		}
		service.GetUserService().UpdateSpaceSSHKeys(space, owner)
	}
}

// Gossips a subset of the space to the cluster
func (c *Cluster) gossipSpaces() {
	// Get the list of spaces in the system
	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		c.logger.WithError(err).Error("Failed to get groups")
		return
	}

	batchSize := c.gossipCluster.CalcPayloadSize(len(spaces))
	if batchSize == 0 {
		return // No keys to send in this batch
	}

	c.logger.Trace("Gossipping spaces", "batch_size", batchSize, "total", len(spaces))

	// Shuffle the spaces
	rand.Shuffle(len(spaces), func(i, j int) {
		spaces[i], spaces[j] = spaces[j], spaces[i]
	})

	// Get the 1st number of spaces up to the batch size & broadcast
	spaces = spaces[:batchSize]
	c.gossipCluster.Send(SpaceGossipMsg, &spaces)
}
