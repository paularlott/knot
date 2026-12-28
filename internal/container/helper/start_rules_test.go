package helper

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// A start, and a restart before anything is stopped, are refused for a disabled owner
// and for a virtual machine without an address; a restart also when there is nothing
// here to run the space with. The space stays as it was.
func TestStartAndRestartRefused(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	db := database.GetInstance()

	for name, tt := range map[string]struct {
		template model.Template
		active   bool
		rule     bool
	}{
		"disabled owner": {model.Template{Platform: "none"}, false, true},
		"no address":     {model.Template{Platform: model.PlatformKvm}, true, true},
		"no runtime":     {model.Template{Platform: "none"}, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			id := uuid.NewString()
			user := &model.User{Id: id, Username: id, Email: id + "@test.local", Active: tt.active}
			template := tt.template
			template.Id, template.Name = uuid.NewString(), "t"
			space := &model.Space{Id: uuid.NewString(), Name: "s", UserId: id, TemplateId: template.Id, IsDeployed: true}
			if err := errors.Join(db.SaveUser(user, nil), db.SaveTemplate(&template, nil), db.SaveSpace(space, nil)); err != nil {
				t.Fatal(err)
			}

			asked := *user
			asked.Active = true // as read before
			var rule *service.StartRuleError
			if err := NewContainerHelper().RestartSpace(space); err == nil || errors.As(err, &rule) != tt.rule {
				t.Errorf("restart: %v", err)
			}
			if stored, err := db.GetSpace(space.Id); err != nil || stored.IsPending || !stored.IsDeployed {
				t.Errorf("a refused restart touched the space: %+v (%v)", stored, err)
			}
			if tt.rule {
				if err := NewContainerHelper().StartSpace(space, &template, &asked); !errors.As(err, &rule) || rule.Status != 423 {
					t.Errorf("start: %v", err)
				}
			}
			if template.Platform != "none" {
				return
			}
			if err := NewContainerHelper().StopSpace(space); err == nil {
				t.Error("stopped without a runtime")
			}
			if stored, err := db.GetSpace(space.Id); err != nil || stored.IsPending {
				t.Errorf("a stop that failed left the space pending: %+v (%v)", stored, err)
			}
		})
	}
}

// What ran before the restart of the host isn't started again for a disabled owner, but
// marked stopped, so that it can be started once they are enabled.
func TestStartExitedDisabledOwner(t *testing.T) {
	e := newExitedTest(t)
	if err := database.GetInstance().SaveUser(&model.User{Id: "off", Username: "off", Email: "off@test.local"}, nil); err != nil {
		t.Fatal(err)
	}
	off := e.space(func(s *model.Space) { s.UserId = "off" })
	on := e.space(nil)
	e.run(t.Context())
	e.wantStarted(on)
	if e.deployed(off) || !e.deployed(on) {
		t.Errorf("recorded as running: %v for the disabled owner, %v for the other", e.deployed(off), e.deployed(on))
	}
}
