package specwizard

import (
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/specvalidate"
)

func TestContainerRestrictionsRoundTrip(t *testing.T) {
	original := `# dev space
image: ubuntu:24.04
restrictions:
  network:
    allow:
      - api.example.com:443 # the API
      - "*.cdn.example.com:443"
  update_custom_fields: [status]
environment:
  - TZ=UTC
`
	spec, wizardable, reason := ParseContainerYAML(original, "")
	if !wizardable {
		t.Fatalf("not wizardable: %s", reason)
	}
	r := spec.Restrictions
	if r == nil || !slices.Equal(r.Network.Allow, []string{"api.example.com:443", "*.cdn.example.com:443"}) || !slices.Equal(r.UpdateCustomFields, []string{"status"}) {
		t.Fatalf("restrictions not parsed: %+v", r)
	}

	// Edit: the list, a switch, and a field.
	r.Network.Allow = []string{"github.com:22", " "}
	r.SSHKey = true
	r.Events = true
	r.UpdateCustomFields = append(r.UpdateCustomFields, "branch")
	job, _, err := BuildContainerYAML(spec, original, "")
	if err != nil {
		t.Fatal(err)
	}
	got, present, err := egress.ParseRestrictions(job)
	if err != nil || !present || !slices.Equal(got.Network.Allow, []string{"github.com:22"}) || !got.SSHKey || got.UserSecrets || !got.Events ||
		!slices.Equal(got.UpdateCustomFields, []string{"status", "branch"}) {
		t.Fatalf("edit not applied: %+v %v\n%s", got, err, job)
	}
	if !strings.Contains(job, "# dev space") {
		t.Errorf("comments lost:\n%s", job)
	}

	// Everything off: restrictions: {}, still restricted.
	spec.Restrictions = &apiclient.SpecRestrictions{}
	job, _, _ = BuildContainerYAML(spec, original, "")
	if !strings.Contains(job, "restrictions: {}") || !egress.TemplateRestricted(&model.Template{Platform: model.PlatformDocker, Job: job}) {
		t.Fatalf("everything off must be restrictions: {}:\n%s", job)
	}

	// Cleared: the block is removed.
	spec.Restrictions = nil
	job, _, _ = BuildContainerYAML(spec, original, "")
	if strings.Contains(job, "restrictions") {
		t.Fatalf("the restrictions block should be removed:\n%s", job)
	}

	// A block the wizard cannot read is not dropped by it.
	if _, ok, reason := ParseContainerYAML("image: x\nrestrictions:\n  ssh_key: maybe\n", ""); ok || !strings.Contains(reason, "restrictions") {
		t.Fatalf("unreadable block: wizardable=%v %q", ok, reason)
	}
}

func TestKvmRestrictionsRoundTrip(t *testing.T) {
	original := "# my VM\nimage: ubuntu-26.04 # base\nnetwork:\n  mode: nat\nmemory: 2G\n"
	spec, _, _ := ParseKvmYAML(original, "")
	spec.Restrictions = &apiclient.SpecRestrictions{Network: apiclient.SpecNetworkRestrictions{Allow: []string{"api.anthropic.com:443"}}}

	job, _, err := BuildKvmYAML(spec, original, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains("\n"+job, "\nnetwork:") || !strings.Contains(job, "api.anthropic.com:443") || !strings.Contains(job, "# my VM") {
		t.Fatalf("a restricted VM drops its network block and keeps comments:\n%s", job)
	}
	if issues := specvalidate.ValidateTemplateSpec(model.PlatformKvm, job, ""); len(issues) != 0 {
		t.Fatalf("built restricted spec does not validate: %+v\n%s", issues, job)
	}
	back, wizardable, reason := ParseKvmYAML(job, "")
	if !wizardable || back.Restrictions == nil || back.KvmNetwork == nil {
		t.Fatalf("restricted KVM spec must be wizardable: %v %s %+v", wizardable, reason, back)
	}
	if ok, why := CheckFullyRepresentable("kvm", job, "", back); !ok {
		t.Fatalf("restricted KVM spec must be representable: %s", why)
	}

	// Lifting the restriction removes the block; the wizard then supplies
	// a network.
	back.Restrictions = nil
	back.KvmNetwork = &apiclient.SpecKvmNetwork{Mode: "nat"}
	job, _, err = BuildKvmYAML(back, job, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(job, "restrictions") || !strings.Contains(job, "mode: nat") {
		t.Fatalf("clearing the restrictions block:\n%s", job)
	}
}
