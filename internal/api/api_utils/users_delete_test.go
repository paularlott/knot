package api_utils

import (
	"slices"
	"testing"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// deleteTransport records the spaces gossiped.
type deleteTransport struct {
	service.Transport
	spaces []model.Space
}

func (t *deleteTransport) GossipSpace(space *model.Space) { t.spaces = append(t.spaces, *space) }
func (t *deleteTransport) GossipUser(*model.User)         {}
func (t *deleteTransport) GossipSession(*model.Session)   {}

// deleteContainers records the spaces whose containers and volumes are removed.
type deleteContainers struct {
	service.Container
	removed []string
}

func (c *deleteContainers) DeleteSpace(space *model.Space) { c.removed = append(c.removed, space.Name) }

func TestDeleteUserSpaces(t *testing.T) {
	const ann, ben, cat = "ann", "ben", "cat"
	type space struct {
		name, owner, zone string
		node              string
		shares            []string
		deleted           bool
	}
	spaces := []space{
		{name: "own", owner: ann, zone: "here"},
		{name: "own-other-zone", owner: ann, zone: "there"},
		{name: "own-this-node", owner: ann, zone: "here", node: "this-node"},
		{name: "own-other-node", owner: ann, zone: "here", node: "other-node"},
		{name: "shared", owner: ben, zone: "here", shares: []string{ann, cat}},
		{name: "shared-alone", owner: ben, zone: "here", shares: []string{ann}},
		{name: "own-deleted", owner: ann, zone: "here", deleted: true},
		{name: "own-deleted-other-zone", owner: ann, zone: "there", deleted: true},
	}
	for _, c := range []struct {
		name     string
		merged   bool // deleted on another server, which sends the spaces it changed
		deleted  []string
		removed  []string
		gossiped []string
		shares   map[string][]string
	}{
		{
			name:     "deleted here",
			deleted:  []string{"own", "own-other-zone", "own-this-node", "own-other-node", "own-deleted", "own-deleted-other-zone"},
			removed:  []string{"own", "own-this-node", "own-deleted"},
			gossiped: []string{"own", "own-other-zone", "own-this-node", "own-other-node", "shared", "shared-alone", "own-deleted", "own-deleted-other-zone"},
			shares:   map[string][]string{"shared": {cat}, "shared-alone": {}},
		},
		{
			// The live copies may be old: own a space since transferred, and
			// shared one since changed.
			name:    "deleted on another server",
			merged:  true,
			deleted: []string{"own-deleted", "own-deleted-other-zone"},
			removed: []string{"own-deleted"},
			shares:  map[string][]string{"shared": {ann, cat}, "shared-alone": {ann}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			prevConfig, prevTransport, prevContainers := config.GetServerConfig(), service.GetTransport(), service.GetContainerService()
			transport, containers := &deleteTransport{}, &deleteContainers{}
			config.SetServerConfig(&config.ServerConfig{Zone: "here", BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
			service.SetTransport(transport)
			service.SetContainerService(containers)
			t.Cleanup(func() {
				config.SetServerConfig(prevConfig)
				service.SetTransport(prevTransport)
				service.SetContainerService(prevContainers)
			})

			db := database.GetInstance()
			if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: "this-node"}); err != nil {
				t.Fatal(err)
			}
			before := map[string]*model.Space{}
			for _, s := range spaces {
				stored := &model.Space{Id: c.name + s.name, Name: s.name, UserId: s.owner, Zone: s.zone, NodeId: s.node, IsDeployed: true, VolumeData: model.VolumeDataMap{"data": {Id: "data"}}, TemplateId: "none", Shares: s.shares, IsDeleted: s.deleted, UpdatedAt: hlc.Now()}
				if err := db.SaveSpace(stored, nil); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.DeleteSpace(&model.Space{Id: stored.Id}) })
				before[s.name] = stored
			}
			user := &model.User{Id: ann, Username: ann, Email: ann, Active: !c.merged, IsDeleted: c.merged, UpdatedAt: hlc.Now()}
			if err := db.SaveUser(user, nil); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.DeleteUser(user) })

			if err := NewApiUtilsUsers().DeleteUser(user); err != nil {
				t.Fatal(err)
			}

			for _, g := range transport.spaces {
				if g.NodeId == "other-node" && (!g.IsDeleted || !g.IsDeployed || len(g.VolumeData) != 1) {
					t.Errorf("the node hosting %s isn't sent what to remove", g.Id)
				}
			}
			var deleted, gossiped []string
			for _, s := range spaces {
				stored, err := db.GetSpace(before[s.name].Id)
				if err != nil {
					t.Fatal(err)
				}
				if stored.IsDeleted {
					deleted = append(deleted, s.name)
				}
				if want, ok := c.shares[s.name]; ok && !slices.Equal(stored.SharedUserIds(), want) {
					t.Errorf("%s is shared with %v, want %v", s.name, stored.SharedUserIds(), want)
				}
				if c.merged && stored.UpdatedAt != before[s.name].UpdatedAt {
					t.Errorf("%s: a copy that may be old was made the newest", s.name)
				}
				if slices.ContainsFunc(transport.spaces, func(g model.Space) bool { return g.Id == stored.Id }) {
					gossiped = append(gossiped, s.name)
				}
			}
			slices.Sort(containers.removed)
			slices.Sort(c.removed)
			for what, lists := range map[string][2][]string{
				"deleted":            {deleted, c.deleted},
				"containers removed": {containers.removed, c.removed},
				"gossiped":           {gossiped, c.gossiped},
			} {
				got, want := slices.Sorted(slices.Values(lists[0])), slices.Sorted(slices.Values(lists[1]))
				if !slices.Equal(got, want) {
					t.Errorf("%s %v, want %v", what, got, want)
				}
			}
		})
	}
}
