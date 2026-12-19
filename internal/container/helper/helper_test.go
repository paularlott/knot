package helper

import (
	"strings"
	"testing"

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
