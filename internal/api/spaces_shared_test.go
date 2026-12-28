package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/service"
)

type spaceTransport struct{ nopTransport }

func (spaceTransport) GossipSpace(*model.Space)            {}
func (spaceTransport) LockResource(string) (string, error) { return "lock", nil }
func (spaceTransport) UnlockResource(string, string)       {}

type deleteRecorder struct {
	service.Container
	deleted []string
}

func (c *deleteRecorder) DeleteSpace(space *model.Space) { c.deleted = append(c.deleted, space.Id) }

func recordDeletes(t *testing.T) *deleteRecorder {
	t.Helper()
	c := &deleteRecorder{}
	prev := service.GetContainerService()
	service.SetContainerService(c)
	t.Cleanup(func() { service.SetContainerService(prev) })
	return c
}

// sharedSpacesFixture gives ann two spaces in stack "dev", and shares ben's
// space, in his own stack of that name, with her.
func sharedSpacesFixture(t *testing.T) (ann *model.User, own []string, bens string) {
	t.Helper()
	setupDataAccessAudit(t)
	service.SetTransport(spaceTransport{}) // put back by setupDataAccessAudit
	db := database.GetInstance()
	add := func(user *model.User, name, shareWith string) string {
		space := model.NewSpace(name, "", user.Id, "", "bash", &[]model.AltNameEntry{}, "", "", nil)
		space.Stack = "dev"
		space.SetSingleShare(shareWith)
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(space) })
		return space.Id
	}
	user := func(name string) *model.User {
		u := model.NewUser(name+uuid.NewString()[:8], name+uuid.NewString()+"@example.com", "password", nil, nil, "", "bash", "UTC", 0, "", 0, 0, 0)
		if err := db.SaveUser(u, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteUser(u) })
		return u
	}
	ann, ben := user("ann"), user("ben")
	return ann, []string{add(ann, "dev-db", ""), add(ann, "dev-web", "")}, add(ben, "dev-api", ann.Id)
}

// Deleting a stack leaves other people's spaces, shared with the user, in
// stacks of the same name.
func TestDeleteStackKeepsSharedSpaces(t *testing.T) {
	ann, own, bens := sharedSpacesFixture(t)
	container := recordDeletes(t)

	req := filesRequest("DELETE", "/api/stacks/dev", "", ann)
	req.SetPathValue("stack_name", "dev")
	rr := httptest.NewRecorder()
	HandleStackDelete(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	slices.Sort(own)
	slices.Sort(container.deleted)
	if !slices.Equal(container.deleted, own) {
		t.Errorf("deleted %v, want only the user's own %v", container.deleted, own)
	}
	if space, err := database.GetInstance().GetSpace(bens); err != nil || space.IsDeleting {
		t.Errorf("shared space marked as deleting (%v)", err)
	}
}

// A backup has each space once, with its owner: a restore of one user's puts
// back none of those shared with them.
func TestBackupSpacesWithOwner(t *testing.T) {
	ann, own, bens := sharedSpacesFixture(t)
	for limit, want := range map[string][]string{ann.Username: own, "": append(slices.Clone(own), bens)} {
		var got []string
		if err := streamKind(context.Background(), "spaces", limit, "", "", func(v any) error {
			got = append(got, v.(*model.Space).Id)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// The test database is shared: keep to this test's spaces.
		got = slices.DeleteFunc(got, func(id string) bool { return id != bens && !slices.Contains(own, id) })
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("backup of %q has %v, want %v", limit, got, want)
		}
	}
}

func deleteSpaceRequest(user *model.User, idOrName string) *httptest.ResponseRecorder {
	req := filesRequest("DELETE", "/api/spaces/"+idOrName, "", user)
	req.SetPathValue("space_id", idOrName)
	rr := httptest.NewRecorder()
	HandleDeleteSpace(rr, req)
	return rr
}

// Only a space's owner, or a user who manages spaces, can delete it.
func TestDeleteSpaceOwner(t *testing.T) {
	for _, tc := range []struct {
		name   string
		as     string // "" for a user with nothing to do with the space
		byName bool
		admin  bool
		want   int
	}{
		{"owner by ID", "ben", false, false, http.StatusOK},
		{"owner by name", "ben", true, false, http.StatusOK},
		{"stranger", "", false, false, http.StatusNotFound},
		{"shared user by ID", "ann", false, false, http.StatusNotFound},
		{"shared user by name", "ann", true, false, http.StatusNotFound},
		{"manager", "", false, true, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ann, _, bens := sharedSpacesFixture(t)
			model.SetRoleCache(nil)
			container := recordDeletes(t)
			space, err := database.GetInstance().GetSpace(bens)
			if err != nil {
				t.Fatal(err)
			}
			user := &model.User{Id: uuid.NewString(), Username: "other", Active: true}
			switch tc.as {
			case "ann":
				user = ann
			case "ben":
				if user, err = database.GetInstance().GetUser(space.UserId); err != nil {
					t.Fatal(err)
				}
			}
			if tc.admin {
				user.Roles = []string{model.RoleAdminUUID}
			}
			target := bens
			if tc.byName {
				target = space.Name
			}

			rr := deleteSpaceRequest(user, target)
			if rr.Code != tc.want {
				t.Fatalf("got %d %s, want %d", rr.Code, rr.Body.String(), tc.want)
			}
			if deleted := len(container.deleted) == 1; deleted != (tc.want == http.StatusOK) {
				t.Errorf("deleted %v", container.deleted)
			}
			if space, err = database.GetInstance().GetSpace(bens); err != nil || space.IsDeleting != (tc.want == http.StatusOK) {
				t.Errorf("deleting = %v (%v)", space.IsDeleting, err)
			}
		})
	}
}

type nodesTransport struct {
	spaceTransport
	nodes []*gossip.Node
}

func (n nodesTransport) Nodes() []*gossip.Node { return n.nodes }

// A delete for a space on another node is refused before it is forwarded, and
// the other node checks the user it is forwarded for.
func TestDeleteSpaceForwarded(t *testing.T) {
	ann, _, bens := sharedSpacesFixture(t)
	model.SetRoleCache(nil)
	container := recordDeletes(t)
	config.GetServerConfig().Cluster.Key = "cluster-key"
	db := database.GetInstance()

	here, there := uuid.New(), uuid.New()
	prev, _ := db.GetCfgValue("node_id")
	setNode := func(id string) {
		if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: id}); err != nil {
			t.Fatal(err)
		}
	}
	if prev != nil {
		old := prev.Value
		t.Cleanup(func() { setNode(old) })
	}
	setNode(here.String())

	space, err := db.GetSpace(bens)
	if err != nil {
		t.Fatal(err)
	}
	space.NodeId = there.String()
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	ben, err := db.GetUser(space.UserId)
	if err != nil {
		t.Fatal(err)
	}

	// The other node: the same database, with its own node ID.
	forwarded := 0
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/spaces/{space_id}", middleware.ApiAuth(HandleDeleteSpace))
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded++
		setNode(there.String())
		defer setNode(here.String())
		mux.ServeHTTP(w, r)
	}))
	defer other.Close()
	metadata := gossip.NewMetadata()
	metadata.SetString("api_endpoint", other.URL)
	service.SetTransport(nodesTransport{nodes: []*gossip.Node{{ID: gossip.NodeID(there), Metadata: metadata}}})

	if rr := deleteSpaceRequest(ann, bens); rr.Code != http.StatusNotFound || forwarded != 0 {
		t.Errorf("shared user: got %d, forwarded %d times", rr.Code, forwarded)
	}

	req, _ := http.NewRequest("DELETE", other.URL+"/api/spaces/"+bens, nil)
	req.Header.Set("X-Cluster-Key", "cluster-key")
	req.Header.Set("X-Cluster-User-Id", ann.Id)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || len(container.deleted) != 0 {
		t.Errorf("shared user on the other node: got %d, deleted %v", resp.StatusCode, container.deleted)
	}

	forwarded = 0
	if rr := deleteSpaceRequest(ben, bens); rr.Code != http.StatusOK || forwarded != 1 {
		t.Errorf("owner: got %d %s, forwarded %d times", rr.Code, rr.Body.String(), forwarded)
	}
	if !slices.Equal(container.deleted, []string{bens}) {
		t.Errorf("deleted %v, want %s", container.deleted, bens)
	}
}

type stackRecorder struct {
	service.Container
	mu               sync.Mutex
	started, stopped []string
}

func (c *stackRecorder) set(space *model.Space, deployed bool, list *[]string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	*list = append(*list, space.Id)
	space.IsDeployed = deployed
	return database.GetInstance().SaveSpace(space, []string{"IsDeployed"})
}

func (c *stackRecorder) StartSpace(space *model.Space, _ *model.Template, _ *model.User) error {
	return c.set(space, true, &c.started)
}

func (c *stackRecorder) StopSpace(space *model.Space) error {
	return c.set(space, false, &c.stopped)
}

// Starting, stopping and restarting a stack leaves other people's spaces,
// shared with the user, alone.
func TestStackActionsKeepSharedSpaces(t *testing.T) {
	ann, own, bens := sharedSpacesFixture(t)
	db := database.GetInstance()
	template := &model.Template{Id: uuid.NewString(), Name: "tpl", Platform: model.PlatformManual}
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteTemplate(template) })
	for _, id := range append(slices.Clone(own), bens) {
		space, err := db.GetSpace(id)
		if err != nil {
			t.Fatal(err)
		}
		space.TemplateId = template.Id
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
	}
	container := &stackRecorder{}
	prev := service.GetContainerService()
	service.SetContainerService(container)
	t.Cleanup(func() { service.SetContainerService(prev) })

	slices.Sort(own)
	for _, action := range []struct {
		name             string
		handler          http.HandlerFunc
		started, stopped []string
	}{
		{"start", HandleStackStart, own, nil},
		{"restart", HandleStackRestart, own, own},
		{"stop", HandleStackStop, nil, own},
	} {
		// Ben's is running for a stop, and stopped for a start.
		space, err := db.GetSpace(bens)
		if err != nil {
			t.Fatal(err)
		}
		space.IsDeployed = action.stopped != nil
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		container.started, container.stopped = nil, nil

		req := filesRequest("POST", "/api/spaces/stacks/dev/"+action.name, "", ann)
		req.SetPathValue("stack_name", "dev")
		rr := httptest.NewRecorder()
		action.handler(rr, req)
		if rr.Code != http.StatusAccepted {
			t.Fatalf("%s: got %d %s", action.name, rr.Code, rr.Body.String())
		}
		slices.Sort(container.started)
		slices.Sort(container.stopped)
		if !slices.Equal(container.started, action.started) || !slices.Equal(container.stopped, action.stopped) {
			t.Errorf("%s: started %v, stopped %v; want %v, %v", action.name, container.started, container.stopped, action.started, action.stopped)
		}
	}
}

// A stack name is free for a user when only a space shared with them has it.
func TestStackExistsIgnoresShared(t *testing.T) {
	ann, own, _ := sharedSpacesFixture(t)
	exists := func() string {
		req := filesRequest("GET", "/api/stacks/dev/exists", "", ann)
		req.SetPathValue("stack_name", "dev")
		rr := httptest.NewRecorder()
		HandleStackExists(rr, req)
		return strings.TrimSpace(rr.Body.String())
	}
	if got := exists(); got != `{"exists":true}` {
		t.Errorf("with their own: %s", got)
	}
	db := database.GetInstance()
	for _, id := range own {
		space, err := db.GetSpace(id)
		if err != nil {
			t.Fatal(err)
		}
		space.Stack = ""
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := exists(); got != `{"exists":false}` {
		t.Errorf("with only a shared one: %s", got)
	}
}
