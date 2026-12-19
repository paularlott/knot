package service

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

// A space start is refused for a restrictions block the space can't run
// with, whatever route the template arrived by: on a platform that can't
// restrict (it would otherwise run as an ordinary space), or malformed once
// resolved.
func TestCheckStartRestrictions(t *testing.T) {
	setupPoolTestDB(t)
	space := &model.Space{Id: "s1", Name: "s1", UserId: "u1"}
	user := &model.User{Id: "u1", Username: "u1"}

	refused := []struct {
		what string
		tpl  *model.Template
		want string
	}{
		{"restricted Nomad", &model.Template{Name: "n", Platform: model.PlatformNomad, Job: "job \"x\" {}\nrestrictions: {}\n"}, "cannot run restricted spaces"},
		{"restricted manual", &model.Template{Name: "m", Platform: model.PlatformManual, Job: "restrictions: {}\n"}, "cannot run restricted spaces"},
		{"malformed block", &model.Template{Name: "d", Platform: model.PlatformDocker, Job: "image: x\nrestrictions:\n  colour: true\n"}, "invalid restrictions block"},
		{"bad allow entry", &model.Template{Name: "k", Platform: model.PlatformKvm, Job: "image: x\nrestrictions:\n  network:\n    allow: [nohost]\n"}, "invalid restrictions block"},
	}
	for _, c := range refused {
		err := CheckStartRestrictions(space, c.tpl, user)
		if err == nil || !IsStartRefused(err) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), c.tpl.Name) {
			t.Errorf("%s: %v", c.what, err)
		}
	}

	allowed := []*model.Template{
		{Name: "plain nomad", Platform: model.PlatformNomad, Job: "job \"x\" {}\n"},
		{Name: "plain docker", Platform: model.PlatformDocker, Job: "image: x\n"},
		{Name: "restricted docker", Platform: model.PlatformDocker, Job: "image: x\nrestrictions:\n  network:\n    allow: [github.com:443]\n"},
		{Name: "restricted kvm with devices", Platform: model.PlatformKvm, Job: "image: x\nrestrictions: {}\ndevices: [pci_0000_01_00_0]\n"},
		// Unreadable YAML is left to the platform.
		{Name: "unreadable", Platform: model.PlatformDocker, Job: "image: x\nrestrictions: {}\nbad: [\n"},
	}
	for _, tpl := range allowed {
		if err := CheckStartRestrictions(space, tpl, user); err != nil {
			t.Errorf("%s: %v", tpl.Name, err)
		}
	}
}
