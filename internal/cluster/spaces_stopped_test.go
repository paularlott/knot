package cluster

import (
	"testing"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type stoppedContainers struct {
	removedContainers
	stopped []string
}

func (c *stoppedContainers) StopOrphanedSpace(space *model.Space) {
	c.stopped = append(c.stopped, space.Id)
}

// A space that ran on here while another server, which couldn't reach this
// one, recorded it as stopped: it is stopped once the newer record arrives.
func TestMergeStoppedElsewhere(t *testing.T) {
	const zone = "here"
	for _, tc := range []struct {
		name string
		edit func(local, remote *model.Space)
		want bool
	}{
		{"stopped", func(_, _ *model.Space) {}, true},
		{"stopped and being deleted", func(_, r *model.Space) { r.IsDeleting = true }, true},
		{"older than the local record", func(l, r *model.Space) { r.UpdatedAt = l.UpdatedAt - 1 }, false},
		{"already stopped here", func(l, _ *model.Space) { l.IsDeployed = false }, false},
		{"still running", func(_, r *model.Space) { r.IsDeployed = true }, false},
		{"on another server", func(l, r *model.Space) { l.NodeId, r.NodeId = "other-node", "other-node" }, false},
		{"on no one server", func(l, r *model.Space) { l.NodeId, r.NodeId = "", "" }, false},
		{"in another zone", func(l, r *model.Space) { l.Zone, r.Zone = "there", "there" }, false},
		{"moved", func(_, r *model.Space) { r.NodeId = "other-node" }, false}, // cleaned up instead
		{"deleted", func(_, r *model.Space) { r.IsDeleted = true }, false},    // removed instead
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := responsesCluster(t)
			c.spaceCleanupBusy, c.spaceCleanupQ = map[string]bool{}, make(chan *spaceCleanupTask, 1)
			config.GetServerConfig().Zone = zone
			db := database.GetInstance()
			if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: "this-node"}); err != nil {
				t.Fatal(err)
			}
			prev := service.GetContainerService()
			containers := &stoppedContainers{}
			service.SetContainerService(containers)
			t.Cleanup(func() { service.SetContainerService(prev) })

			id := newId()
			t.Cleanup(func() { db.DeleteSpace(&model.Space{Id: id}) })
			local := model.Space{Id: id, Name: "s" + id[24:], UserId: "u", Zone: zone, NodeId: "this-node", TemplateId: "none", ContainerId: "c1", IsDeployed: true, UpdatedAt: hlc.Now()}
			remote := local
			remote.IsDeployed, remote.UpdatedAt = false, hlc.Now()
			tc.edit(&local, &remote)
			if err := db.SaveSpace(&local, nil); err != nil {
				t.Fatal(err)
			}
			for range 2 { // the same record comes by gossip and by sync
				if err := c.mergeSpaces([]*model.Space{&remote}); err != nil {
					t.Fatal(err)
				}
			}
			if got := len(containers.stopped); got > 1 || (got == 1) != tc.want {
				t.Errorf("stopped %d times, want stopped %v", got, tc.want)
			}
		})
	}
}
