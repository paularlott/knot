package egress

import (
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

func TestTemplateRestricted(t *testing.T) {
	cases := []struct {
		platform, job string
		want          bool
	}{
		{model.PlatformDocker, "image: x\nrestrictions: {}\n", true},
		{model.PlatformPodman, "image: x\nrestrictions:\n  network:\n    allow: [a.com:443]\n", true},
		{model.PlatformKvm, "image: x\nrestrictions:\n", true},
		{model.PlatformDocker, "image: x\n\"restrictions\": {}\n", true},
		// Inside a condition on lines of its own it still counts.
		{model.PlatformDocker, "image: x\n${{ if .custom.r }}\nrestrictions: {}\n${{ end }}\n", true},
		{model.PlatformDocker, "image: x\n", false},
		{model.PlatformDocker, "image: x\nlabels:\n  restrictions: y\n", false},
		{model.PlatformDocker, "image: x\nenvironment: [\"restrictions: 1\"]\n", false},
		{model.PlatformNomad, "restrictions: {}\n", false},
		{model.PlatformManual, "restrictions: {}\n", false},
	}
	for _, c := range cases {
		if got := TemplateRestricted(&model.Template{Platform: c.platform, Job: c.job}); got != c.want {
			t.Errorf("%s %q: restricted=%v, want %v", c.platform, c.job, got, c.want)
		}
	}
	if TemplateRestricted(nil) {
		t.Error("nil template is not restricted")
	}
}

func TestParseRestrictions(t *testing.T) {
	r, present, err := ParseRestrictions("image: x\n")
	if err != nil || present || r != nil {
		t.Fatalf("no block: %v %v %v", r, present, err)
	}

	for _, job := range []string{"image: x\nrestrictions: {}\n", "image: x\nrestrictions:\n"} {
		r, present, err = ParseRestrictions(job)
		if err != nil || !present {
			t.Fatalf("%q: present=%v err=%v", job, present, err)
		}
		if r.SSHKey || r.UserSecrets || r.Events || len(r.Network.Allow) != 0 || len(r.UpdateCustomFields) != 0 {
			t.Fatalf("%q: everything must default off, got %+v", job, r)
		}
	}

	r, _, err = ParseRestrictions(`image: x
restrictions:
  network:
    allow:
      - github.com:443
      - "*.example.com:443"
  user_secrets: true
  ssh_key: true
  events: true
  update_custom_fields: [status, branch]
`)
	if err != nil {
		t.Fatal(err)
	}
	if !r.SSHKey || !r.UserSecrets || !r.Events || !slices.Equal(r.Network.Allow, []string{"github.com:443", "*.example.com:443"}) {
		t.Fatalf("unexpected %+v", r)
	}
	if !r.FieldListed("status") || r.FieldListed("other") || (*Restrictions)(nil).FieldListed("status") {
		t.Fatal("FieldListed")
	}
	p, err := r.Policy()
	if err != nil || len(p.Entries) != 2 {
		t.Fatalf("policy %v %v", p, err)
	}

	for job, want := range map[string]string{
		"image: x\nrestrictions: 3\n":                               "mapping",
		"image: x\nrestrictions:\n  egress: []\n":                   "egress",
		"image: x\nrestrictions:\n  colour: true\n":                 "colour",
		"image: x\nrestrictions:\n  ssh_key: maybe\n":               "bool",
		"image: x\nrestrictions:\n  events: yes please\n":           "bool",
		"image: x\nrestrictions:\n  network:\n    allow: [nope]\n":  "host:port",
		"image: x\nrestrictions:\n  network:\n    allow: a.com:1\n": "[]string",
	} {
		_, present, err := ParseRestrictions(job)
		if err == nil || !present || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want an error naming %q, got present=%v err=%v", job, want, present, err)
		}
	}
}
