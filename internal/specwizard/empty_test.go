package specwizard

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/specvalidate"
)

var commentsOnly = []string{
	"# none",
	"# none\n\n# at all\n",
	"---\n# none\n",
	"# none\n---\n",
	"--- # none\n...\n",
}

var emptyTestJobs = map[string]string{
	"docker": "image: adminer\n",
	"nomad":  "",
	"kvm":    "image: debian\n",
}

// Volumes that hold only comments are parsed as none, and left alone by a
// build that has none to add.
func TestWizardCommentsOnlyVolumes(t *testing.T) {
	for platform, job := range emptyTestJobs {
		for _, volumes := range commentsOnly {
			spec, wizardable, reason := Parse(platform, job, volumes, nil)
			if !wizardable || len(spec.Storage) != 0 {
				t.Fatalf("%s: %q: wizardable %v (%s), spec %+v", platform, volumes, wizardable, reason, spec)
			}
			_, got, err := Build(platform, spec, job, volumes)
			if err != nil || got != volumes {
				t.Errorf("%s: %q became %q, %v", platform, volumes, got, err)
			}
		}
		if _, got, err := Build(platform, &apiclient.UnifiedSpec{Image: "x"}, job, " \n"); err != nil || got != "" {
			t.Errorf("%s: blank volumes became %q, %v", platform, got, err)
		}
	}
}

func TestWizardAddsAVolumeToComments(t *testing.T) {
	for _, platform := range []string{"docker", "nomad"} {
		for _, original := range commentsOnly {
			spec := &apiclient.UnifiedSpec{Image: "x", Storage: []apiclient.StorageEntry{
				{Kind: "volume", Name: "data", PluginID: "p", ContainerPath: "/data"},
			}}
			_, volumes, err := Build(platform, spec, emptyTestJobs[platform], original)
			if err != nil {
				t.Fatalf("%s: %q: %v", platform, original, err)
			}
			if !strings.Contains(volumes, "# none") {
				t.Errorf("%s: %q: the comment was lost:\n%s", platform, original, volumes)
			}
			for _, issue := range specvalidate.ValidateTemplateSpecWithNomadParser(platform, "image: x", volumes, func(string) error { return nil }) {
				t.Errorf("%s: %q: %v in\n%s", platform, original, issue, volumes)
			}
			parsed, _, reason := Parse(platform, emptyTestJobs[platform], volumes, nil)
			if parsed == nil || len(parsed.Storage) != 1 || parsed.Storage[0].Name != "data" {
				t.Errorf("%s: %q: the volume isn't read back (%s):\n%s", platform, original, reason, volumes)
			}
		}
	}
}

func TestWizardCommentsOnlyJob(t *testing.T) {
	for _, platform := range []string{"docker", "kvm"} {
		for _, job := range commentsOnly {
			if _, wizardable, reason := Parse(platform, job, "", nil); !wizardable {
				t.Errorf("%s: %q: %s", platform, job, reason)
			}
			got, _, err := Build(platform, &apiclient.UnifiedSpec{Image: "adminer"}, job, "")
			if err != nil || !strings.Contains(got, "image: adminer") {
				t.Errorf("%s: %q became %q, %v", platform, job, got, err)
			}
		}
	}
}

func TestWizardKvmStillRefusesVolumes(t *testing.T) {
	if _, wizardable, _ := ParseKvmYAML("image: debian\n", "# one\nvolumes:\n  data:\n"); wizardable {
		t.Error("KVM volumes were accepted")
	}
}
