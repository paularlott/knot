package service

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

func newTestUser(t *testing.T) *model.User {
	t.Helper()
	return &model.User{
		Id:    "user-admin",
		Roles: []string{model.RoleAdminUUID},
	}
}

func newTestSpace(t *testing.T, name string) *model.Space {
	t.Helper()
	altNames := []model.AltNameEntry{}
	space := model.NewSpace(name, "test", "user-admin", "", "bash", &altNames, "", "", nil)
	space.Stack = "mystack"
	space.StackPrefix = "myapp"
	return space
}

// TestUpdateSpaceStackPrefixProves that the server-managed prefix is persisted
// through the update whitelist: it is cleared when the stack name is removed
// (detaching the space) and preserved while the space stays in a stack.
func TestUpdateSpaceStackPrefix(t *testing.T) {
	// Configure an embedded BadgerDB and a full-permission admin role for this
	// test. Setup is done inline (not in TestMain) because other tests in this
	// package set their own config/role caches.
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
	})
	model.SetRoleCache(nil)

	db := database.GetInstance()
	user := newTestUser(t)

	t.Run("clearing the stack name clears the prefix", func(t *testing.T) {
		space := newTestSpace(t, "detach-space")
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatalf("SaveSpace create: %v", err)
		}
		// The database lives for the whole test process: leave it as
		// found, so the test can run again (go test -count).
		t.Cleanup(func() { db.DeleteSpace(space) })

		// Reload through the service (ownership/zone checks), detach and clear prefix.
		loaded, err := GetSpaceService().GetSpace(space.Id, user)
		if err != nil {
			t.Fatalf("GetSpace: %v", err)
		}
		loaded.Stack = ""
		loaded.StackPrefix = ""

		if err := GetSpaceService().UpdateSpace(loaded, user); err != nil {
			t.Fatalf("UpdateSpace: %v", err)
		}

		after, err := db.GetSpace(space.Id)
		if err != nil {
			t.Fatalf("db.GetSpace: %v", err)
		}
		if after.Stack != "" {
			t.Errorf("Stack = %q, want empty", after.Stack)
		}
		if after.StackPrefix != "" {
			t.Errorf("StackPrefix = %q, want empty (detach should clear the prefix)", after.StackPrefix)
		}
	})

	t.Run("a set prefix is persisted through update", func(t *testing.T) {
		space := newTestSpace(t, "keep-space")
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatalf("SaveSpace create: %v", err)
		}
		// The database lives for the whole test process: leave it as
		// found, so the test can run again (go test -count).
		t.Cleanup(func() { db.DeleteSpace(space) })

		loaded, err := GetSpaceService().GetSpace(space.Id, user)
		if err != nil {
			t.Fatalf("GetSpace: %v", err)
		}
		loaded.Description = "updated description"
		// StackPrefix is left at its loaded value ("myapp"); staying in the stack
		// should persist it (proves StackPrefix is in the update whitelist).

		if err := GetSpaceService().UpdateSpace(loaded, user); err != nil {
			t.Fatalf("UpdateSpace: %v", err)
		}

		after, err := db.GetSpace(space.Id)
		if err != nil {
			t.Fatalf("db.GetSpace: %v", err)
		}
		if after.Stack != "mystack" {
			t.Errorf("Stack = %q, want %q", after.Stack, "mystack")
		}
		if after.StackPrefix != "myapp" {
			t.Errorf("StackPrefix = %q, want %q", after.StackPrefix, "myapp")
		}
	})
}

// A custom field value over MaxCustomFieldValueSize is refused before
// anything is looked up or stored, so it is never gossiped.
func TestSetSpaceCustomFieldValueCapped(t *testing.T) {
	model.SetRoleCache(nil)
	user := newTestUser(t)
	err := GetSpaceService().SetSpaceCustomField("no-such-space", "f", strings.Repeat("v", MaxCustomFieldValueSize+1), user)
	if err == nil || !strings.Contains(err.Error(), "the limit is") {
		t.Fatalf("got %v", err)
	}
	if CustomFieldValueTooLarge("f", strings.Repeat("v", MaxCustomFieldValueSize)) != "" {
		t.Fatal("a value at the limit was refused")
	}
}

// CreateSpace and UpdateSpace, which the space API, pools and stacks use,
// refuse a custom field value over MaxCustomFieldValueSize and store
// nothing.
func TestCreateUpdateSpaceCustomFieldCapped(t *testing.T) {
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
	})
	model.SetRoleCache(nil)
	db := database.GetInstance()
	user := newTestUser(t)
	big := []model.SpaceCustomField{{Name: "f", Value: strings.Repeat("v", MaxCustomFieldValueSize+1)}}

	altNames := []model.AltNameEntry{}
	created := model.NewSpace("capped-create", "test", user.Id, "no-such-template", "bash", &altNames, "", "", big)
	if err := GetSpaceService().CreateSpace(created, user); err == nil || !strings.Contains(err.Error(), "the limit is") {
		t.Fatalf("CreateSpace = %v, want the size refusal", err)
	}

	space := newTestSpace(t, "capped-update")
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatalf("SaveSpace: %v", err)
	}
	t.Cleanup(func() { db.DeleteSpace(space) })
	loaded, err := GetSpaceService().GetSpace(space.Id, user)
	if err != nil {
		t.Fatalf("GetSpace: %v", err)
	}
	loaded.CustomFields = big
	if err := GetSpaceService().UpdateSpace(loaded, user); err == nil || !strings.Contains(err.Error(), "the limit is") {
		t.Fatalf("UpdateSpace = %v, want the size refusal", err)
	}
	after, err := db.GetSpace(space.Id)
	if err != nil {
		t.Fatalf("db.GetSpace: %v", err)
	}
	if len(after.CustomFields) != 0 {
		t.Fatalf("the oversized value was stored")
	}
	if err := CustomFieldsTooLarge([]model.SpaceCustomField{{Name: "f", Value: strings.Repeat("v", MaxCustomFieldValueSize)}}); err != nil {
		t.Fatalf("a value at the limit was refused: %v", err)
	}
}
