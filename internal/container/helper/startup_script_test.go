package helper

import (
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A startup script runs only while the space's owner may run it, whoever
// starts the space. A script that is gone is nothing to refuse.
func TestStartupScriptNeedsOwnersPermission(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	model.SetRoleCache(nil)
	db := database.GetInstance()

	role := model.NewRole("runner", []uint16{model.PermissionExecuteScripts, model.PermissionExecuteOwnScripts}, "")
	model.SaveRoleToCache(role)
	newUser := func(name, role string) *model.User {
		name += uuid.NewString()[:8]
		user := &model.User{Id: uuid.NewString(), Username: name, Email: name + "@test.local", Active: true, Roles: []string{role}}
		if err := db.SaveUser(user, nil); err != nil {
			t.Fatal(err)
		}
		return user
	}
	owner := newUser("scriptowner", role.Id)
	admin := newUser("scriptadmin", model.RoleAdminUUID)

	newScript := func(userId string, groups ...string) string {
		script := &model.Script{Id: uuid.NewString(), Name: "s", UserId: userId, Groups: groups, Active: true}
		if err := db.SaveScript(script, nil); err != nil {
			t.Fatal(err)
		}
		return script.Id
	}
	for name, tc := range map[string]struct {
		script string
		want   bool
	}{
		"none":            {"", true},
		"gone":            {uuid.NewString(), true},
		"own":             {newScript(owner.Id), true},
		"global":          {newScript(""), true},
		"another user's":  {newScript(admin.Id), false},
		"another group's": {newScript("", uuid.NewString()), false},
	} {
		space := &model.Space{Id: uuid.NewString(), UserId: owner.Id, StartupScriptId: tc.script}
		for _, starter := range []*model.User{owner, admin} {
			if got := ownerMayRunStartupScript(space, starter); got != tc.want {
				t.Errorf("%s started by %s: %v, want %v", name, starter.Username, got, tc.want)
			}
		}
	}
}
