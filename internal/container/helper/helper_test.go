package helper

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

func TestNewContainerHelper(t *testing.T) {
	helper := NewContainerHelper()
	if helper == nil {
		t.Fatal("NewContainerHelper returned nil")
	}
}

func TestCreateClient(t *testing.T) {
	helper := NewContainerHelper()

	tests := []struct {
		name        string
		platform    string
		expectError bool
	}{
		{
			name:        "unsupported platform",
			platform:    "unsupported",
			expectError: true,
		},
		{
			name:        "manual platform",
			platform:    model.PlatformManual,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := helper.createClient(tt.platform)

			if tt.expectError {
				if err == nil {
					t.Error("Expected error but got none")
				}
				if client != nil {
					t.Error("Expected nil client on error")
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if client == nil {
					t.Error("Expected non-nil client")
				}
			}
		})
	}
}

// A restricted Nomad template, which a restore, gossip or leaf sync can
// bring in unchecked, is refused at start before the space is touched,
// rather than run as an ordinary space.
func TestStartSpaceRefusesUnrestrictablePlatform(t *testing.T) {
	space := &model.Space{Id: "s1", Name: "s1", UserId: "u1"}
	template := &model.Template{Name: "n", Platform: model.PlatformNomad, Job: "job \"x\" {}\nrestrictions: {}\n"}
	err := NewContainerHelper().StartSpace(space, template, &model.User{Id: "u1"})
	if err == nil || !service.IsStartRefused(err) || !strings.Contains(err.Error(), "cannot run restricted spaces") {
		t.Fatalf("got %v", err)
	}
	if space.IsPending {
		t.Fatal("a refused space must not be marked pending")
	}
}

// A restart whose start would be refused is refused before the space is
// stopped or marked pending, so it keeps running rather than ending up
// stopped after a restart that answered success.
func TestRestartSpaceRefusedBeforeStopping(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })

	db := database.GetInstance()
	name := "h" + uuid.NewString()[:8]
	user := &model.User{Id: uuid.NewString(), Username: name, Email: name + "@test.local", Active: true}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	template := &model.Template{Id: uuid.NewString(), Name: "n", Platform: model.PlatformNomad, Job: "job \"x\" {}\nrestrictions: {}\n"}
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	space := &model.Space{Id: uuid.NewString(), Name: "s", UserId: user.Id, TemplateId: template.Id, IsDeployed: true}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}

	err := NewContainerHelper().RestartSpace(space)
	if err == nil || !service.IsStartRefused(err) || !strings.Contains(err.Error(), "cannot run restricted spaces") {
		t.Fatalf("got %v", err)
	}
	stored, err := db.GetSpace(space.Id)
	if err != nil {
		t.Fatal(err)
	}
	if stored.IsPending || space.IsPending || !stored.IsDeployed {
		t.Fatalf("a refused restart touched the space: pending=%v deployed=%v", stored.IsPending, stored.IsDeployed)
	}
}

// A start refused after the space was marked pending, as in a restart's
// delete callback, clears the pending flag and stores that.
func TestStartSpaceRefusalClearsPending(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })

	db := database.GetInstance()
	user := &model.User{Id: uuid.NewString()}
	template := &model.Template{Id: uuid.NewString(), Name: "n", Platform: model.PlatformNomad, Job: "job \"x\" {}\nrestrictions: {}\n"}
	space := &model.Space{Id: uuid.NewString(), Name: "s", UserId: user.Id, TemplateId: template.Id, IsPending: true}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}

	err := NewContainerHelper().StartSpace(space, template, user)
	if !service.IsStartRefused(err) {
		t.Fatalf("got %v, want a refusal", err)
	}
	stored, err := db.GetSpace(space.Id)
	if err != nil {
		t.Fatal(err)
	}
	if space.IsPending || stored.IsPending {
		t.Fatalf("a refused start left the space pending: space=%v stored=%v", space.IsPending, stored.IsPending)
	}
}
