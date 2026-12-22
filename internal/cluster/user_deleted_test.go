package cluster

import (
	"slices"
	"testing"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type removedContainers struct {
	service.Container
	removed []model.Space
}

func (c *removedContainers) DeleteSpace(space *model.Space) { c.removed = append(c.removed, *space) }

// A user deleted on another server, by the user's record and the spaces'
// arriving in either order: what runs here of their spaces is removed, but
// this server's copy of a space, if older, does no harm.
func TestMergeDeletedUserSpaces(t *testing.T) {
	const zone = "here"
	setup := func(t *testing.T) (*Cluster, *removedContainers, []string) {
		c := responsesCluster(t)
		config.GetServerConfig().Zone = zone
		if err := database.GetInstance().SaveCfgValue(&model.CfgValue{Name: "node_id", Value: "this-node"}); err != nil {
			t.Fatal(err)
		}
		_, users := mergedSpaces(t, c, "", 0)
		prevUsers, prevContainers := service.GetUserService(), service.GetContainerService()
		containers := &removedContainers{}
		service.SetUserService(api_utils.NewApiUtilsUsers())
		service.SetContainerService(containers)
		t.Cleanup(func() {
			service.SetUserService(prevUsers)
			service.SetContainerService(prevContainers)
		})
		return c, containers, users
	}
	store := func(t *testing.T, c *Cluster, space model.Space) {
		t.Helper()
		if err := c.mergeSpaces([]*model.Space{&space}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(t *testing.T, id string) *model.Space {
		t.Helper()
		space, err := database.GetInstance().GetSpace(id)
		if err != nil {
			t.Fatal(err)
		}
		return space
	}
	newSpace := func(t *testing.T, owner, zone string, shares ...string) model.Space {
		id := newId()
		t.Cleanup(func() { database.GetInstance().DeleteSpace(&model.Space{Id: id}) })
		return model.Space{Id: id, Name: "s" + id[24:], UserId: owner, Zone: zone, TemplateId: "none", Shares: shares, ContainerId: "c1", IsDeployed: true, UpdatedAt: hlc.Now()}
	}
	deleteUser := func(t *testing.T, c *Cluster, id string) {
		t.Helper()
		user := testUser(id, hlc.Now())
		user.IsDeleted, user.Active = true, false
		if err := c.mergeUsers([]*model.User{user}); err != nil {
			t.Fatal(err)
		}
	}

	for _, host := range []struct{ name, zone, node string }{
		{"on no one node", zone, ""},
		{"on this node", zone, "this-node"},
		{"on another node", zone, "other-node"},
		{"in another zone", "there", ""},
	} {
		for _, userFirst := range []bool{true, false} {
			name := "space " + host.name + ", space first"
			if userFirst {
				name = "space " + host.name + ", user first"
			}
			t.Run(name, func(t *testing.T) {
				c, containers, users := setup(t)
				space := newSpace(t, users[0], host.zone)
				space.NodeId = host.node
				store(t, c, space)
				deleted := space
				deleted.IsDeleted, deleted.Name, deleted.UpdatedAt = true, space.Id, hlc.Now()
				if host.node != "" { // as deleted by a server that never knew of its container
					deleted.ContainerId, deleted.IsDeployed = "", false
				}
				if userFirst {
					deleteUser(t, c, users[0])
					store(t, c, deleted)
				} else {
					store(t, c, deleted)
					deleteUser(t, c, users[0])
				}
				if !get(t, space.Id).IsDeleted {
					t.Error("the space isn't deleted")
				}
				if host.zone != zone || host.node == "other-node" {
					if len(containers.removed) != 0 {
						t.Error("removed the container of a space hosted elsewhere")
					}
				} else if len(containers.removed) != 1 || containers.removed[0].Id != space.Id || containers.removed[0].ContainerId != "c1" || !containers.removed[0].IsDeleted {
					t.Errorf("removed the containers of %+v, want of the space, once", containers.removed)
				}
			})
		}
	}

	// The server that deleted the user had missed the transfer
	t.Run("space transferred, deleted as the old owner's", func(t *testing.T) {
		c, containers, users := setup(t)
		space := newSpace(t, users[1], zone)
		space.NodeId = "this-node"
		store(t, c, space)
		old := space
		old.UserId, old.IsDeleted, old.UpdatedAt = users[0], true, hlc.Now()
		store(t, c, old)
		deleteUser(t, c, users[0])
		if len(containers.removed) != 0 {
			t.Error("removed the new owner's container and volumes")
		}
	})

	t.Run("space transferred, not yet known here", func(t *testing.T) {
		c, containers, users := setup(t)
		space := newSpace(t, users[0], zone)
		store(t, c, space)
		transferred := space
		transferred.UserId, transferred.UpdatedAt = users[1], hlc.Now()

		deleteUser(t, c, users[0])
		if len(containers.removed) != 0 {
			t.Error("removed the new owner's container and volumes")
		}
		if stored := get(t, space.Id); stored.IsDeleted || stored.UpdatedAt != space.UpdatedAt {
			t.Error("the older copy was deleted, or made the newest")
		}
		store(t, c, transferred)
		if stored := get(t, space.Id); stored.IsDeleted || stored.UserId != users[1] {
			t.Errorf("space ends deleted %v and of %s, want the new owner's", stored.IsDeleted, stored.UserId)
		}
	})

	t.Run("shared space changed, not yet known here", func(t *testing.T) {
		c, containers, users := setup(t)
		space := newSpace(t, users[1], zone, users[0])
		space.ContainerId, space.IsDeployed = "", false
		store(t, c, space)
		started := space
		started.ContainerId, started.IsDeployed, started.UpdatedAt = "c2", true, hlc.Now()

		deleteUser(t, c, users[0])
		store(t, c, started)
		if stored := get(t, space.Id); stored.IsDeleted || !stored.IsDeployed || stored.ContainerId != "c2" {
			t.Errorf("the owner's changes were lost: %+v", stored)
		}
		unshared := started
		unshared.Shares, unshared.UpdatedAt = nil, hlc.Now()
		store(t, c, unshared)
		if stored := get(t, space.Id); slices.Contains(stored.SharedUserIds(), users[0]) {
			t.Error("still shared with the deleted user")
		}
		if len(containers.removed) != 0 {
			t.Error("removed the container of a shared space")
		}
	})

	// An ordinary deletion has already removed what ran.
	t.Run("space deleted by its owner", func(t *testing.T) {
		c, containers, users := setup(t)
		space := newSpace(t, users[0], zone)
		store(t, c, space)
		space.IsDeleted, space.UpdatedAt = true, hlc.Now()
		store(t, c, space)
		if len(containers.removed) != 0 {
			t.Error("the container was removed again")
		}
	})
}
