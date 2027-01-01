package specvalidate

import (
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

var commentsOnly = map[string]string{
	"one comment":          "# None: Adminer keeps nothing, so a restart starts clean and logs everyone out.",
	"several, blank lines": "# one\n\n  # two\n\n",
	"marker":               "---\n# one\n",
	"marker after":         "# one\n---\n",
	"both markers":         "# one\n---\n...\n",
}

var emptyTestJobs = map[string]string{
	model.PlatformDocker:    "image: adminer\n",
	model.PlatformPodman:    "image: adminer\n",
	model.PlatformApple:     "image: adminer\n",
	model.PlatformContainer: "image: adminer\n",
	model.PlatformNomad:     "job \"x\" {}\n",
	model.PlatformKvm:       "image: debian\nnetwork:\n  mode: nat\n",
}

// Volumes that hold only comments are as good as none.
func TestCommentsOnlyVolumes(t *testing.T) {
	parse := func(string) error { return nil }
	for platform, job := range emptyTestJobs {
		if issues := ValidateTemplateSpecWithNomadParser(platform, job, "", parse); len(issues) != 0 {
			t.Fatalf("%s: the test's job is refused: %v", platform, issues)
		}
		for name, volumes := range commentsOnly {
			if issues := ValidateTemplateSpecWithNomadParser(platform, job, volumes, parse); len(issues) != 0 {
				t.Errorf("%s, %s: %v", platform, name, issues)
			}
		}

		issues := ValidateTemplateSpecWithNomadParser(platform, job, "# one\nvolumes: [\n", parse)
		if len(issues) != 1 || issues[0].Field != "volumes" || issues[0].Line == 0 {
			t.Errorf("%s: broken YAML: %v", platform, issues)
		}

		volumes := "# one\nvolumes:\n  data:\n"
		switch platform {
		case model.PlatformNomad:
			volumes = "# one\nvolumes:\n  - name: data\n    plugin_id: p\n"
		case model.PlatformKvm:
			volumes = "# one\n" + "sync:\n  - local: /src\n    remote: src:foo\n"
		}
		if issues := ValidateTemplateSpecWithNomadParser(platform, job, volumes, parse); len(issues) != 0 {
			t.Errorf("%s: a comment and content: %v", platform, issues)
		}

		if platform == model.PlatformKvm {
			continue
		}
		for _, volumes := range []string{"volumes:", "volumes: {}"} {
			if platform == model.PlatformNomad && volumes == "volumes: {}" {
				volumes = "volumes: []"
			}
			if issues := ValidateTemplateSpecWithNomadParser(platform, job, volumes, parse); len(issues) != 1 {
				t.Errorf("%s: %q: %v", platform, volumes, issues)
			}
		}
	}
}

func TestCommentsOnlyVolumeDefinition(t *testing.T) {
	for platform := range emptyTestJobs {
		if platform == model.PlatformKvm {
			continue
		}
		for name, definition := range commentsOnly {
			issues := ValidateVolumeSpec(platform, definition)
			if len(issues) != 1 || issues[0].Message != "volume definition is required" {
				t.Errorf("%s, %s: %v", platform, name, issues)
			}
		}
	}
}

func TestCommentsOnlyJob(t *testing.T) {
	for platform, want := range map[string]string{
		model.PlatformDocker:    "container specification is required",
		model.PlatformPodman:    "container specification is required",
		model.PlatformApple:     "container specification is required",
		model.PlatformContainer: "container specification is required",
		model.PlatformKvm:       "virtual machine specification is required",
	} {
		for name, job := range commentsOnly {
			issues := ValidateTemplateSpec(platform, job, "")
			if len(issues) != 1 || issues[0].Message != want {
				t.Errorf("%s, %s: %v", platform, name, issues)
			}
		}
	}
}
