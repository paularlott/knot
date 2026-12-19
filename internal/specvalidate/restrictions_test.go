package specvalidate

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

func TestValidateRestrictionsBlock(t *testing.T) {
	valid := []struct{ platform, job string }{
		{model.PlatformDocker, "image: x\nrestrictions: {}\n"},
		{model.PlatformDocker, "image: x\nrestrictions:\n"},
		{model.PlatformApple, "image: x\nrestrictions:\n  network:\n    allow: [github.com:443, \"*.npmjs.org:443\", 10.0.0.5:5432]\n  user_secrets: true\n  ssh_key: false\n  events: true\n  update_custom_fields: [status, branch]\n"},
		{model.PlatformKvm, "image: ubuntu-26.04\nrestrictions: {}\n"},
		// Host devices and host paths are the template author's choice.
		{model.PlatformKvm, "image: x\nrestrictions: {}\ndevices: [pci_0000_01_00_0, usb_1_1]\n"},
		{model.PlatformDocker, "image: x\nrestrictions: {}\nprivileged: true\ndevices: [\"/dev/fuse:/dev/fuse\"]\ncap_add: [CAP_SYS_ADMIN]\nvolumes: [\"/srv:/srv\"]\n"},
		// Template expressions in the block are checked at start, as on save.
		{model.PlatformDocker, "image: x\nrestrictions:\n  network:\n    allow: [\"${{ fields.host }}:443\", github.com:443]\n  ssh_key: ${{ .custom.ssh }}\n"},
		{model.PlatformKvm, "image: x\nrestrictions:\n  network:\n    allow: ${{ .custom.allow }}\n  update_custom_fields: [\"${{ .custom.f }}\"]\n"},
		// An ordinary container keeps its network.
		{model.PlatformDocker, "image: x\nnetwork: bridge\nports: [\"80:80\"]\n"},
	}
	for _, c := range valid {
		if issues := ValidateTemplateSpec(c.platform, c.job, ""); len(issues) != 0 {
			t.Errorf("%s %q: %+v", c.platform, c.job, issues)
		}
	}

	invalid := []struct{ platform, job, want string }{
		{model.PlatformDocker, "image: x\nrestrictions: 3\n", "restrictions must be a mapping"},
		{model.PlatformDocker, "image: x\nrestrictions:\n  colour: true\n", `unknown restrictions field "colour"`},
		{model.PlatformDocker, "image: x\nrestrictions:\n  network:\n    egress: [a.com:443]\n", `unknown restrictions network field "egress"`},
		{model.PlatformDocker, "image: x\nrestrictions:\n  network:\n    allow: [nohost]\n", "host:port"},
		{model.PlatformDocker, "image: x\nrestrictions:\n  network: yes\n", "restrictions network must be a mapping"},
		{model.PlatformDocker, "image: x\nrestrictions:\n  ssh_key: \"true\"\n", "restrictions ssh_key must be true or false"},
		{model.PlatformDocker, "image: x\nrestrictions:\n  user_secrets: maybe\n", "restrictions user_secrets must be true or false"},
		{model.PlatformDocker, "image: x\nrestrictions:\n  events: 1\n", "restrictions events must be true or false"},
		{model.PlatformDocker, "image: x\nrestrictions:\n  update_custom_fields: status\n", "update_custom_fields must be a list"},
		{model.PlatformDocker, "image: x\nrestrictions: {}\nnetwork: bridge\n", "network cannot be used in a restricted space"},
		{model.PlatformPodman, "image: x\nrestrictions: {}\nports: [\"80:80\"]\n", "ports cannot be used in a restricted space"},
		{model.PlatformDocker, "image: x\nrestrictions: {}\ndns: [1.1.1.1]\n", "dns cannot be used"},
		{model.PlatformDocker, "image: x\nrestrictions: {}\nadd_host: [\"a:1.2.3.4\"]\n", "add_host cannot be used"},
		{model.PlatformKvm, "image: x\nrestrictions: {}\nnetwork:\n  mode: nat\n", "network cannot be used in a restricted virtual machine"},
	}
	for _, c := range invalid {
		issues := ValidateTemplateSpec(c.platform, c.job, "")
		found := false
		for _, i := range issues {
			if strings.Contains(i.Message, c.want) {
				found = true
				if i.Line == 0 {
					t.Errorf("%q: issue without a line: %+v", c.job, i)
				}
			}
		}
		if !found {
			t.Errorf("%s %q: want an issue with %q, got %+v", c.platform, c.job, c.want, issues)
		}
	}
}

func TestNomadRejectsRestrictions(t *testing.T) {
	parse := func(string) error { return nil }
	issues := ValidateTemplateSpecWithNomadParser(model.PlatformNomad, "job: x\nrestrictions: {}\n", "", parse)
	if len(issues) != 1 || issues[0].Message != "restrictions are not supported on Nomad" {
		t.Fatalf("got %+v", issues)
	}
}

// ValidateRestrictions, run when a template is saved, reports only what the
// restrictions block decides: nothing for a spec without one, whatever else
// is wrong with it.
func TestValidateRestrictions(t *testing.T) {
	none := []struct{ platform, job string }{
		// No block: other spec issues are not reported here.
		{model.PlatformDocker, "colour: red\n"},
		{model.PlatformKvm, "image: x\n"},
		{model.PlatformNomad, "job \"x\" {}\n"},
		{model.PlatformManual, ""},
		// Valid blocks.
		{model.PlatformDocker, "image: x\nrestrictions: {}\n"},
		{model.PlatformPodman, "restrictions:\n  network:\n    allow: [github.com:443]\n  ssh_key: true\ncolour: red\n"},
		{model.PlatformApple, "image: x\nrestrictions:\n"},
		{model.PlatformContainer, "image: x\nrestrictions: {}\n"},
		{model.PlatformKvm, "image: x\nrestrictions: {}\n"},
		{model.PlatformKvm, "image: x\nrestrictions: {}\ndevices: [pci_0000_01_00_0]\n"},
		{model.PlatformDocker, "image: x\nrestrictions: {}\nprivileged: true\ndevices: [\"/dev/fuse:/dev/fuse\"]\nvolumes: [\"/srv:/srv\"]\n"},
		// Unparsable before variables are resolved: left to the start.
		{model.PlatformDocker, "image: x\nrestrictions: {}\n${{ if .custom.x }}\n  bad: [\n${{ end }}\n"},
		// Values written as template expressions are checked once resolved.
		{model.PlatformDocker, "image: x\nrestrictions:\n  network:\n    allow: [\"${{ .custom.host }}:443\", github.com:443]\n  user_secrets: ${{ .custom.secrets }}\n"},
		{model.PlatformDocker, "image: x\nrestrictions:\n  network:\n    allow: ${{ .custom.allow }}\n  update_custom_fields: ${{ .custom.fields }}\n"},
	}
	for _, c := range none {
		if issues := ValidateRestrictions(c.platform, c.job); len(issues) != 0 {
			t.Errorf("%s %q: %+v", c.platform, c.job, issues)
		}
	}

	refused := []struct{ platform, job, want string }{
		{model.PlatformNomad, "job \"x\" {}\nrestrictions: {}\n", "restrictions are not supported on Nomad"},
		{model.PlatformManual, "restrictions: {}\n", "restrictions are not supported on manual templates"},
		{"other", "restrictions: {}\n", `restrictions are not supported on platform "other"`},
		{model.PlatformDocker, "image: x\nrestrictions: 3\n", "restrictions must be a mapping"},
		{model.PlatformDocker, "image: x\nrestrictions:\n  colour: true\n", `unknown restrictions field "colour"`},
		{model.PlatformDocker, "image: x\nrestrictions:\n  network:\n    allow: [nohost]\n", "host:port"},
		{model.PlatformDocker, "image: x\nrestrictions:\n  user_secrets: yes\n", "restrictions user_secrets must be true or false"},
		{model.PlatformDocker, "image: x\nrestrictions: {}\nnetwork: bridge\n", "network cannot be used in a restricted space"},
		{model.PlatformPodman, "image: x\nrestrictions: {}\nports: [\"80:80\"]\n", "ports cannot be used in a restricted space"},
		{model.PlatformApple, "image: x\nrestrictions: {}\ndns: [1.1.1.1]\n", "dns cannot be used"},
		{model.PlatformContainer, "image: x\nrestrictions: {}\nadd_host: [\"a:1.2.3.4\"]\n", "add_host cannot be used"},
		{model.PlatformKvm, "image: x\nrestrictions:\n  ssh: true\n", `unknown restrictions field "ssh"`},
		{model.PlatformKvm, "image: x\nrestrictions: {}\nnetwork:\n  mode: nat\n", "network cannot be used in a restricted virtual machine"},
	}
	for _, c := range refused {
		issues := ValidateRestrictions(c.platform, c.job)
		found := false
		for _, i := range issues {
			if strings.Contains(i.Message, c.want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s %q: want an issue with %q, got %+v", c.platform, c.job, c.want, issues)
		}
	}

	// Only restriction issues: the unknown field and the bad memory value
	// are ValidateTemplateSpec's.
	issues := ValidateRestrictions(model.PlatformDocker, "image: x\ncolour: red\nmemory: lots\nrestrictions: {}\nports: [\"80:80\"]\n")
	if len(issues) != 1 || !strings.Contains(issues[0].Message, "ports cannot be used") || issues[0].Line != 5 {
		t.Errorf("mixed spec: %+v", issues)
	}
}

// A restricted container spec's volumes that its start would refuse are
// refused on save and by the validate endpoint, by the platform's rules
// (both runtimes' for the generic container platform); ordinary specs and
// template expressions are left alone.
func TestRestrictedVolumes(t *testing.T) {
	job := func(volume string) string {
		return "image: x\nrestrictions: {}\nvolumes:\n  - \"" + volume + "\"\n"
	}
	docker := []string{model.PlatformDocker, model.PlatformPodman}
	apple := []string{model.PlatformApple}
	all := []string{model.PlatformDocker, model.PlatformPodman, model.PlatformApple, model.PlatformContainer}
	both := []string{model.PlatformContainer}
	cases := []struct {
		volume    string
		refusedOn []string
		want      string
	}{
		{"/srv/knot:/usr/local/bin/knot", all, "where its agent"},
		{"bin:/usr/local/bin/", all, "where its agent"},
		{"usr:/usr:ro", all, "where its agent"},
		{"root:/", all, "where its agent"},
		{"/srv/x:/run/knot", append(append([]string{}, docker...), both...), "agent's socket"},
		{"/srv/r:/etc/resolv.conf:ro", all, "resolv.conf"},
		{"etc:/etc", append(append([]string{}, apple...), both...), "resolv.conf"},
		{"scratch:/tmp", append(append([]string{}, apple...), both...), "agent's socket"},
		{"/tmp/.knot-agent.sock", append(append([]string{}, apple...), both...), "agent's socket"},
	}
	for _, c := range cases {
		for _, platform := range all {
			refused := false
			for _, p := range c.refusedOn {
				refused = refused || p == platform
			}
			for what, issues := range map[string][]Issue{
				"save":     ValidateRestrictions(platform, job(c.volume)),
				"validate": ValidateTemplateSpec(platform, job(c.volume), ""),
			} {
				found := false
				for _, i := range issues {
					if strings.Contains(i.Message, "cannot mount a volume") {
						found = true
						if !strings.Contains(i.Message, c.want) || i.Line != 4 {
							t.Errorf("%s %s %q: %+v", what, platform, c.volume, i)
						}
					}
				}
				if found != refused {
					t.Errorf("%s %s %q: refused=%v, want %v: %+v", what, platform, c.volume, found, refused, issues)
				}
			}
		}
	}

	// Allowed on every platform: mounts above the socket directory, other
	// paths, template expressions; and any volume in an ordinary spec or
	// on KVM, which has no volumes key of this kind.
	for _, platform := range all {
		for _, v := range []string{"home:/home", "run:/run", "lib:/usr/local/lib", "/srv/data", "conf:/etc/app", "${{ .custom.vol }}:/usr/local/bin"} {
			if issues := ValidateRestrictions(platform, job(v)); len(issues) != 0 {
				t.Errorf("save %s %q: %+v", platform, v, issues)
			}
		}
		ordinary := "image: x\nvolumes:\n  - \"bin:/usr/local/bin\"\n  - \"etc:/etc\"\n  - \"r:/etc/resolv.conf\"\n"
		if issues := ValidateTemplateSpec(platform, ordinary, ""); len(issues) != 0 {
			t.Errorf("ordinary %s: %+v", platform, issues)
		}
		if issues := ValidateRestrictions(platform, ordinary); len(issues) != 0 {
			t.Errorf("ordinary save %s: %+v", platform, issues)
		}
	}
	if issues := ValidateRestrictions(model.PlatformDocker, "image: x\nrestrictions: {}\nvolumes: ${{ .custom.vols }}\n"); len(issues) != 0 {
		t.Errorf("templated list: %+v", issues)
	}
}
