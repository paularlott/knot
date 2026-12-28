package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type liveNodesTransport struct{ nodesTransport }

func (liveNodesTransport) LockResource(string) (string, error) { return "lock", nil }
func (liveNodesTransport) UnlockResource(string, string)       {}
func (liveNodesTransport) GossipVolume(*model.Volume)          {}
func (n liveNodesTransport) GetNodeByIDString(id string) *gossip.Node {
	for _, node := range n.nodes {
		if node.ID.String() == id {
			return node
		}
	}
	return nil
}

type volumeRecorder struct {
	service.Container
	created []string
}

func (c *volumeRecorder) CreateVolume(v *model.Volume) error {
	c.created = append(c.created, v.NodeId)
	return nil
}

// sharedURLFixture is a server whose cluster has another, asgard, alive, with
// the same URL and the direct address given.
func sharedURLFixture(t *testing.T, directURL string) (here, there string) {
	t.Helper()
	cfg := config.GetServerConfig()
	cfg.URL, cfg.Hostname, cfg.Cluster.Key = "https://knot.example.com", "sakura", "cluster-key"
	db := database.GetInstance()
	prev, _ := db.GetCfgValue("node_id")
	t.Cleanup(func() {
		if prev != nil {
			db.SaveCfgValue(prev)
		}
	})
	here = uuid.NewString()
	if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: here}); err != nil {
		t.Fatal(err)
	}
	asgard := gossip.NewTestNode(gossip.NodeID(uuid.New()), "", map[string]string{"hostname": "asgard", "api_endpoint": cfg.URL, "direct_url": directURL})
	service.SetTransport(liveNodesTransport{nodesTransport{nodes: []*gossip.Node{asgard}}})
	return here, asgard.ID.String()
}

// With no way to reach the live server a space is on, nothing is done to the
// space here, and the user is told what to set. The same goes for a request
// that server has just forwarded, as when the space has moved.
func TestSpaceActionsSharedURL(t *testing.T) {
	_, _, bens := sharedSpacesFixture(t)
	model.SetRoleCache(nil)
	container := recordDeletes(t)
	here, there := sharedURLFixture(t, "")
	db := database.GetInstance()
	space, err := db.GetSpace(bens)
	if err != nil {
		t.Fatal(err)
	}
	template := &model.Template{Id: uuid.NewString(), Name: "t", Platform: model.PlatformDocker, Active: true}
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteTemplate(template) })
	space.NodeId, space.TemplateId = there, template.Id
	ben, err := db.GetUser(space.UserId)
	if err != nil {
		t.Fatal(err)
	}

	for action, handler := range map[string]http.HandlerFunc{"start": HandleSpaceStart, "stop": HandleSpaceStop, "restart": HandleSpaceRestart, "delete": HandleDeleteSpace} {
		for _, forwarded := range []bool{false, true} {
			space.IsDeployed = action != "start" && action != "delete"
			if err := db.SaveSpace(space, nil); err != nil {
				t.Fatal(err)
			}
			req := filesRequest("POST", "/api/spaces/"+bens+"/"+action, "", ben)
			req.SetPathValue("space_id", bens)
			status, says := http.StatusInternalServerError, "server.cluster.direct_url"
			if forwarded {
				req.Header.Set("X-Cluster-Key", "cluster-key")
				req.Header.Set(service.ForwardedHeader, here)
				status, says = http.StatusConflict, "belongs to server asgard"
			}
			rr := httptest.NewRecorder()
			handler(rr, req)
			if rr.Code != status || !strings.Contains(rr.Body.String(), says) {
				t.Errorf("%s, forwarded %v: got %d %s", action, forwarded, rr.Code, rr.Body.String())
			}
			if after, err := db.GetSpace(bens); err != nil || after.IsDeployed != space.IsDeployed || after.IsDeleting {
				t.Errorf("%s, forwarded %v: the space changed (%v)", action, forwarded, err)
			}
		}
	}
	if len(container.deleted) != 0 {
		t.Errorf("deleted %v", container.deleted)
	}
}

// A volume that is on no server yet starts on the one the request was
// forwarded to: the forwarding server chose it.
func TestVolumeStartForwarded(t *testing.T) {
	ann, _, _ := sharedSpacesFixture(t)
	here, _ := sharedURLFixture(t, "")
	c := &volumeRecorder{}
	prev := service.GetContainerService()
	service.SetContainerService(c)
	t.Cleanup(func() { service.SetContainerService(prev) })

	volume := &model.Volume{Id: uuid.NewString(), Name: "data", Platform: model.PlatformDocker}
	if err := database.GetInstance().SaveVolume(volume, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.GetInstance().DeleteVolume(volume) })
	req := filesRequest("POST", "/api/volumes/"+volume.Id+"/start", "", ann)
	req.SetPathValue("volume_id", volume.Id)
	req.Header.Set("X-Cluster-Key", "cluster-key")
	req.Header.Set(service.ForwardedHeader, here)
	rr := httptest.NewRecorder()
	HandleVolumeStart(rr, req)
	if rr.Code != http.StatusOK || len(c.created) != 1 || c.created[0] != here {
		t.Errorf("got %d %s, created on %v, want %s", rr.Code, rr.Body.String(), c.created, here)
	}
}

// A base image refresh for another server is passed to it, still naming it.
func TestRefreshBaseImagesOnNode(t *testing.T) {
	ann, _, _ := sharedSpacesFixture(t)
	var got []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Host+" "+r.URL.String()+" "+r.Header.Get("X-Cluster-User-Id"))
	}))
	defer other.Close()
	here, there := sharedURLFixture(t, other.URL)

	for node, want := range map[string]int{there: http.StatusOK, here: http.StatusConflict, "": http.StatusConflict} {
		rr := httptest.NewRecorder()
		HandleRefreshBaseImages(rr, filesRequest("POST", "/api/base-images/refresh?node="+node, "", ann))
		if rr.Code != want { // 409 here, where updates are off
			t.Errorf("node %q: got %d %s, want %d", node, rr.Code, rr.Body.String(), want)
		}
	}
	if want := "knot.example.com /api/base-images/refresh?node=" + there + " " + ann.Id; len(got) != 1 || got[0] != want {
		t.Errorf("the other server got %q, want %q", got, want)
	}
}
