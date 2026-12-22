package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type renameUserTransport struct {
	spaceGossipTransport
	spaces map[string]*model.Space
}

func (r *renameUserTransport) GossipSpace(space *model.Space) { r.spaces[space.Id] = space }

func (r *renameUserTransport) GossipUser(*model.User) {}

type renameUserService struct{ service.UserService }

func (renameUserService) UpdateUserSpaces(*model.User) {}

// The spaces of a user whose username or email changes keep their volumes,
// whichever server and zone they are in. A change that would lose one is refused.
func TestUserChangeKeepsVolumes(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
		Audit:    config.AuditConfig{Routing: "external"},
		Zone:     "z-here",
	})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	model.SetRoleCache(nil)
	transport := &renameUserTransport{spaces: map[string]*model.Space{}}
	prevTransport, prevUsers := service.GetTransport(), service.GetUserService()
	service.SetTransport(transport)
	service.SetUserService(renameUserService{})
	t.Cleanup(func() { service.SetTransport(prevTransport); service.SetUserService(prevUsers) })

	db := database.GetInstance()
	admin := &model.User{Id: "33333333-3333-7333-8333-333333333333", Username: "ur-admin", Email: "ur-admin@test.local", Active: true, Roles: []string{model.RoleAdminUUID}}
	owner := &model.User{Id: "44444444-4444-7444-8444-444444444444", Username: "ur-old", Email: "ur-old@test.local", Active: true}
	for _, user := range []*model.User{admin, owner} {
		if err := db.SaveUser(user, nil); err != nil {
			t.Fatal(err)
		}
	}
	template := func(id, volumes string) {
		if err := db.SaveTemplate(&model.Template{Id: id, Name: id, Platform: model.PlatformDocker, Active: true, Volumes: volumes}, nil); err != nil {
			t.Fatal(err)
		}
	}
	template("ur-named", "volumes:\n  ${{ .user.username }}-${{ .space.name }}:\n  mail-${{ .user.email }}:\n")
	template("ur-broken", "volumes: [")
	template("ur-namespace", "volumes:\n  - {name: data, namespace: \"${{ .user.username }}\"}\n")
	create := func(name string, user *model.User, templateId, zone, node string, volumes model.VolumeDataMap) *model.Space {
		space := model.NewSpace(name, "", user.Id, templateId, "bash", &[]model.AltNameEntry{}, zone, "", nil)
		space.NodeId, space.VolumeData = node, volumes
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(space) })
		return space
	}
	volumes := func(username, name string) model.VolumeDataMap {
		return model.VolumeDataMap{
			username + "-" + name:    {Id: username + "-" + name, Namespace: "_docker"},
			"mail-ur-old@test.local": {Id: "mail-ur-old@test.local", Namespace: "_docker"},
		}
	}
	here := create("here", owner, "ur-named", "z-here", "", volumes("ur-old", "here"))
	there := create("there", owner, "ur-named", "z-there", "other-node", volumes("ur-old", "there"))
	create("broken", owner, "ur-broken", "z-here", "", model.VolumeDataMap{"x": {Id: "x"}})
	shared := create("shared", admin, "ur-named", "z-here", "", volumes("ur-admin", "shared"))

	update := func(username, email string) int {
		body, _ := json.Marshal(map[string]any{"username": username, "email": email, "preferred_shell": "bash", "timezone": "UTC", "active": true})
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.SetPathValue("user_id", owner.Id)
		req = req.WithContext(context.WithValue(req.Context(), "user", admin))
		rec := httptest.NewRecorder()
		HandleUpdateUser(rec, req)
		if rec.Code != http.StatusOK {
			t.Logf("answer: %s", rec.Body)
		}
		return rec.Code
	}
	if code := update("ur-new", "ur-new@test.local"); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	for _, space := range []*model.Space{here, there} {
		saved, err := db.GetSpace(space.Id)
		if err != nil {
			t.Fatal(err)
		}
		for _, got := range []*model.Space{saved, transport.spaces[space.Id]} {
			if got == nil {
				t.Errorf("%s wasn't sent to the other servers", space.Name)
				continue
			}
			if len(got.VolumeData) != 2 || got.VolumeData["ur-new-"+space.Name].Id != "ur-old-"+space.Name ||
				got.VolumeData["mail-ur-new@test.local"].Id != "mail-ur-old@test.local" {
				t.Errorf("%s has %v", space.Name, got.VolumeData)
			}
		}
	}
	if len(transport.spaces) != 2 || transport.spaces[shared.Id] != nil {
		t.Errorf("%d spaces changed, want 2", len(transport.spaces))
	}

	create("nomad", owner, "ur-namespace", "z-there", "", model.VolumeDataMap{"data": {Id: "data", Namespace: "ur-new", Type: "csi"}})
	if code := update("ur-newer", "ur-new@test.local"); code != http.StatusBadRequest {
		t.Errorf("status %d, want 400", code)
	}
	if got, _ := db.GetUser(owner.Id); got.Username != "ur-new" {
		t.Errorf("username = %s", got.Username)
	}
	if code := update("ur-new", "ur-newer@test.local"); code != http.StatusOK {
		t.Errorf("status %d, want 200", code)
	}
}
