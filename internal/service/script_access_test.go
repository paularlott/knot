package service

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// scriptAccessUser saves a user holding exactly the permissions.
func scriptAccessUser(t *testing.T, permissions ...uint16) *model.User {
	t.Helper()
	role := model.NewRole("role-"+uuid.NewString()[:8], permissions, "")
	model.SaveRoleToCache(role)
	name := "u" + uuid.NewString()[:8]
	user := &model.User{Id: uuid.NewString(), Username: name, Email: name + "@test.local", Active: true, Roles: []string{role.Id}}
	if err := database.GetInstance().SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	return user
}

func scriptAccessScript(t *testing.T, owner string, groups ...string) *model.Script {
	t.Helper()
	script := &model.Script{Id: uuid.NewString(), Name: "script" + uuid.NewString()[:8], UserId: owner, Groups: groups, Active: true}
	if err := database.GetInstance().SaveScript(script, nil); err != nil {
		t.Fatal(err)
	}
	return script
}

// A pool takes only a startup script its owner may run.
func TestPoolStartupScriptNeedsPermission(t *testing.T) {
	setupPoolTestDB(t)
	user := scriptAccessUser(t, model.PermissionUsePools, model.PermissionExecuteScripts)
	template := newPoolTestTemplate(t, "t-"+uuid.NewString()[:8])
	private := scriptAccessScript(t, uuid.NewString())

	pool := model.NewPoolDefinition("p"+uuid.NewString()[:8], template.Id, private.Id, 1, user.Id)
	if err := GetPoolService().Create(pool, user); !errors.Is(err, ErrStartupScriptDenied) {
		t.Errorf("create: %v", err)
	}
	pool.StartupScriptId, pool.Active = "", false
	if err := GetPoolService().UpdateStartupScript(pool, private.Id, user); !errors.Is(err, ErrStartupScriptDenied) || pool.StartupScriptId != "" {
		t.Errorf("update: %v, script %q", err, pool.StartupScriptId)
	}
	if err := GetPoolService().UpdateStartupScript(pool, scriptAccessScript(t, "").Id, user); err != nil {
		t.Errorf("a global script: %v", err)
	}
}

// A sink's script is checked again before it runs: a user's sink runs what
// the user may, a global one global scripts, whoever the event is about, and
// personal ones of those who manage global sinks.
func TestSinkScriptCheckedBeforeRunning(t *testing.T) {
	setupPoolTestDB(t)
	runner := scriptAccessUser(t, model.PermissionExecuteScripts, model.PermissionExecuteOwnScripts)
	nobody := scriptAccessUser(t)
	manager := scriptAccessUser(t, model.PermissionManageGlobalEvents)

	for name, tc := range map[string]struct {
		sinkOwner string
		script    *model.Script
		user      *model.User
		want      bool
	}{
		"own":                              {runner.Id, scriptAccessScript(t, runner.Id), runner, true},
		"another user's":                   {runner.Id, scriptAccessScript(t, nobody.Id), runner, false},
		"another group's":                  {runner.Id, scriptAccessScript(t, "", uuid.NewString()), runner, false},
		"permission lost":                  {nobody.Id, scriptAccessScript(t, ""), nobody, false},
		"global sink, global script":       {"", scriptAccessScript(t, "", uuid.NewString()), nobody, true},
		"global sink, manager's script":    {"", scriptAccessScript(t, manager.Id), nobody, true},
		"global sink, other user's script": {"", scriptAccessScript(t, runner.Id), nobody, false},
	} {
		sink := &model.EventSink{Id: "s", UserId: tc.sinkOwner, SinkType: "script", ScriptId: tc.script.Id}
		if got := sinkMayRunScript(sink, tc.script, tc.user); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}

	script := scriptAccessScript(t, nobody.Id)
	sink := &model.EventSink{Id: "s", UserId: runner.Id, SinkType: "script", ScriptId: script.Id}
	if err := newTestDispatcher().deliverScript(&deliveryTask{envelope: deliveryEnvelope("e"), sink: sink}); err == nil {
		t.Error("another user's script was run")
	}
}
