package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// deletedTransport takes what a handler tells the other servers.
type deletedTransport struct {
	service.Transport
}

func (deletedTransport) GossipTemplateVar(*model.TemplateVar) {}
func (deletedTransport) GossipAuditLog(*model.AuditLogEntry)  {}

// deletedZone has a database, and gives an admin and a way to call a handler as
// them for the record of an id or name.
func deletedZone(t *testing.T) (database.DbDriver, *model.User, func(handler http.HandlerFunc, param, id, body string) *httptest.ResponseRecorder) {
	prev, prevTransport := config.GetServerConfig(), service.GetTransport()
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB:      config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
		Audit:         config.AuditConfig{Routing: "external"},
		EncryptionKey: "0123456789abcdef0123456789abcdef",
		Zone:          "z-deleted",
	})
	service.SetTransport(deletedTransport{})
	t.Cleanup(func() { config.SetServerConfig(prev); service.SetTransport(prevTransport) })
	model.SetRoleCache(nil)
	admin := &model.User{Id: "33333333-3333-7333-8333-333333333333", Username: "del-admin", Email: "del-admin@test.local", Active: true, Roles: []string{model.RoleAdminUUID}}
	return database.GetInstance(), admin, func(handler http.HandlerFunc, param, id, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.SetPathValue(param, id)
		req.SetPathValue("field_name", "a")
		rec := httptest.NewRecorder()
		handler(rec, req.WithContext(context.WithValue(req.Context(), "user", admin)))
		return rec
	}
}

// A deleted variable can't be read, changed or deleted again, by id or by name,
// its value isn't kept, and it isn't found in place of a new one of its name.
func TestDeletedTemplateVar(t *testing.T) {
	db, admin, call := deletedZone(t)
	const update = `{"name":"SECRET_A","value":"back"}`
	for _, protected := range []bool{false, true} {
		old := model.NewTemplateVar("SECRET_A", nil, true, "s3cret", protected, false, admin.Id)
		if err := db.SaveTemplateVar(old); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteTemplateVar(old) })
		if got := call(HandleDeleteTemplateVar, "templatevar_id", "SECRET_A", ""); got.Code != http.StatusOK {
			t.Fatalf("delete: %d %s", got.Code, got.Body)
		}
		for _, id := range []string{old.Id, "SECRET_A"} {
			for name, got := range map[string]*httptest.ResponseRecorder{
				"get":    call(HandleGetTemplateVar, "templatevar_id", id, ""),
				"update": call(HandleUpdateTemplateVar, "templatevar_id", id, update),
				"delete": call(HandleDeleteTemplateVar, "templatevar_id", id, ""),
			} {
				if got.Code != http.StatusNotFound || strings.Contains(got.Body.String(), "s3cret") {
					t.Errorf("%s of deleted %s: %d %s", name, id, got.Code, got.Body)
				}
			}
		}
		stored, err := db.GetTemplateVar(old.Id)
		if err != nil {
			t.Fatal(err)
		}
		// The name tells a deletion from a local variable withheld from
		// another zone.
		if !stored.IsDeleted || stored.Value != "" || stored.Name != "SECRET_A" || !stored.Local {
			t.Errorf("stored: deleted %v, value %q, name %s, local %v", stored.IsDeleted, stored.Value, stored.Name, stored.Local)
		}
	}

	now := model.NewTemplateVar("SECRET_A", nil, false, "new", false, false, admin.Id)
	if err := db.SaveTemplateVar(now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteTemplateVar(now) })
	if got := call(HandleGetTemplateVar, "templatevar_id", "SECRET_A", ""); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), now.Id) {
		t.Errorf("new variable of the name: %d %s", got.Code, got.Body)
	}
}

// Nor can other deleted records be read, where that shows more than a name, or
// changed or put to use.
func TestDeletedRecords(t *testing.T) {
	db, admin, call := deletedZone(t)
	user := &model.User{Id: "44444444-4444-7444-8444-444444444444", Username: "gone", Email: "gone@test.local", IsDeleted: true}
	role := model.NewRole("gone", []uint16{model.PermissionManageUsers}, admin.Id)
	group := model.NewGroup("gone", admin.Id, 0, 0, 0, 0)
	token := model.NewToken("gone", admin.Id)
	volume := model.NewVolume("gone", "volumes:\n  gone:\n", admin.Id, model.PlatformDocker)
	template := &model.Template{Id: "55555555-5555-7555-8555-555555555555", Name: "gone", Platform: model.PlatformDocker, IsDeleted: true}
	space := model.NewSpace("gone", "", admin.Id, template.Id, "bash", &[]model.AltNameEntry{}, "z-deleted", "", nil)
	role.IsDeleted, group.IsDeleted, token.IsDeleted, volume.IsDeleted, space.IsDeleted = true, true, true, true, true
	for _, err := range []error{db.SaveUser(user, nil), db.SaveRole(role), db.SaveGroup(group), db.SaveToken(token), db.SaveVolume(volume, nil), db.SaveTemplate(template, nil), db.SaveSpace(space, nil)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		db.DeleteUser(user)
		db.DeleteRole(role)
		db.DeleteGroup(group)
		db.DeleteToken(token)
		db.DeleteVolume(volume)
		db.DeleteTemplate(template)
		db.DeleteSpace(space)
		model.DeleteRoleFromCache(role.Id)
	})

	const updateUser = `{"username":"gone","email":"gone@test.local","password":"Passw0rd!23","preferred_shell":"bash","timezone":"UTC","active":true}`
	for _, test := range []struct {
		name            string
		handler         http.HandlerFunc
		param, id, body string
	}{
		{"get user", HandleGetUser, "user_id", user.Id, ""},
		{"update user", HandleUpdateUser, "user_id", user.Id, updateUser},
		{"delete user", HandleDeleteUser, "user_id", user.Id, ""},
		{"update role", HandleUpdateRole, "role_id", role.Id, `{"name":"back"}`},
		{"delete role", HandleDeleteRole, "role_id", role.Id, ""},
		{"update group", HandleUpdateGroup, "group_id", group.Id, `{"name":"back"}`},
		{"delete group", HandleDeleteGroup, "group_id", group.Id, ""},
		{"update token", HandleUpdateToken, "token_id", token.Id, `{"name":"back"}`},
		{"delete token", HandleDeleteToken, "token_id", token.Id, ""},
		{"get volume", HandleGetVolume, "volume_id", volume.Id, ""},
		{"update volume", HandleUpdateVolume, "volume_id", volume.Id, `{"name":"back"}`},
		{"delete volume", HandleDeleteVolume, "volume_id", volume.Id, ""},
		{"start volume", HandleVolumeStart, "volume_id", volume.Id, ""},
		{"stop volume", HandleVolumeStop, "volume_id", volume.Id, ""},
		{"delete template", HandleDeleteTemplate, "template_id", template.Id, ""},
		{"start space", HandleSpaceStart, "space_id", space.Id, ""},
		{"stop space", HandleSpaceStop, "space_id", space.Id, ""},
		{"restart space", HandleSpaceRestart, "space_id", space.Id, ""},
		{"update space", HandleUpdateSpace, "space_id", space.Id, `{"name":"back"}`},
		{"delete space", HandleDeleteSpace, "space_id", space.Id, ""},
		{"set custom field", HandleSetSpaceCustomField, "space_id", space.Id, `{"name":"a","value":"b"}`},
		{"get custom field", HandleGetSpaceCustomField, "space_id", space.Id, ""},
		{"transfer space", HandleSpaceTransfer, "space_id", space.Id, `{"user_id":"` + admin.Id + `"}`},
		{"share space", HandleSpaceAddShare, "space_id", space.Id, `{"shares":["` + admin.Id + `"]}`},
		{"unshare space", HandleSpaceRemoveShare, "space_id", space.Id, ""},
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: went on to %v", test.name, r)
				}
			}()
			if got := call(test.handler, test.param, test.id, test.body); got.Code != http.StatusNotFound {
				t.Errorf("%s: %d %s", test.name, got.Code, got.Body)
			}
		}()
	}
	if model.GetRoleFromCache(role.Id) != nil {
		t.Error("the deleted role has its permissions again")
	}
}
