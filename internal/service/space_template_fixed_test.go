package service

import (
	"errors"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// UpdateSpace, which every route that saves a space uses, refuses another
// template and stores nothing; the space's own template, or a blank one,
// keeps it.
func TestUpdateSpaceTemplateFixed(t *testing.T) {
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
	})
	model.SetRoleCache(nil)
	db := database.GetInstance()
	user := newTestUser(t)

	space := newTestSpace(t, "template-fixed")
	space.TemplateId = "tpl-a"
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatalf("SaveSpace: %v", err)
	}
	t.Cleanup(func() { db.DeleteSpace(space) })

	loaded, err := GetSpaceService().GetSpace(space.Id, user)
	if err != nil {
		t.Fatalf("GetSpace: %v", err)
	}
	loaded.TemplateId = "tpl-b"
	loaded.Description = "changed"
	if err := GetSpaceService().UpdateSpace(loaded, user); !errors.Is(err, ErrSpaceTemplateFixed) {
		t.Fatalf("UpdateSpace with another template = %v, want ErrSpaceTemplateFixed", err)
	}
	if after, _ := db.GetSpace(space.Id); after.TemplateId != "tpl-a" || after.Description != "test" {
		t.Fatalf("a refused update changed the space: template %q description %q", after.TemplateId, after.Description)
	}

	for _, templateId := range []string{"tpl-a", ""} {
		loaded, _ := GetSpaceService().GetSpace(space.Id, user)
		loaded.TemplateId = templateId
		loaded.Description = "edit " + templateId
		if err := GetSpaceService().UpdateSpace(loaded, user); err != nil {
			t.Fatalf("UpdateSpace with template %q: %v", templateId, err)
		}
		if loaded.TemplateId != "tpl-a" {
			t.Errorf("template %q: space carries %q after the update", templateId, loaded.TemplateId)
		}
		if after, _ := db.GetSpace(space.Id); after.TemplateId != "tpl-a" || after.Description != "edit "+templateId {
			t.Fatalf("template %q: stored template %q description %q", templateId, after.TemplateId, after.Description)
		}
	}
}
