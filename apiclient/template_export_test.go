package apiclient

import (
	"testing"

	"github.com/paularlott/knot/internal/database/model"
	"go.yaml.in/yaml/v4"
)

func TestTemplateExportRoundTrip(t *testing.T) {
	exp := &TemplateExport{
		Name:         "Ubuntu Desktop",
		Description:  "Base Ubuntu 26.04",
		Platform:     "nomad",
		IconURL:      "/icons/ubuntu.svg",
		Active:       true,
		ComputeUnits: 1,
		Features: TemplateExportFeatures{
			WithTerminal: true,
			WithSSH:      true,
		},
		Groups: []string{"developers"},
		Zones:  []string{"zone1", "!zone2"},
		CustomFields: []TemplateExportCustomField{
			{Name: "branch", Description: "Git branch", Default: "main"},
			{Name: "config", Description: "Extra config", Type: "textarea", Language: "yaml"},
		},
		StartupScript: "install-tools.sh",
		Ports: []model.TemplatePort{
			{Name: "web", Port: 8080, Protocol: "http"},
		},
		Jobs: []model.SpaceJob{
			{Name: "backup", Command: "knot run-script backup", Schedule: "0 2 * * *", Enabled: true},
			{Name: "cleanup", Command: "/usr/local/bin/cleanup", Enabled: false},
		},
		Job: `job "${{.space.name}}" {
  group "app" {
    task "app" {
      driver = "docker"
      config {
        image = "${{ .server.base_image_registry }}/knot-ubuntu:26.04"
      }
    }
  }
}
`,
		Volumes: "volumes:\n  - name: data\n    type: csi\n",
	}

	// Marshal to YAML.
	yamlText, err := exp.String()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// Verify template variables survive.
	if !contains(yamlText, "${{.space.name}}") {
		t.Errorf("template variable lost in job:\n%s", yamlText)
	}
	if !contains(yamlText, "${{ .server.base_image_registry }}") {
		t.Errorf("template variable lost in image:\n%s", yamlText)
	}

	// Verify script name (not ID).
	if !contains(yamlText, "install-tools.sh") {
		t.Errorf("startup script name missing:\n%s", yamlText)
	}

	// Parse back.
	parsed, err := ParseTemplateExport([]byte(yamlText))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if parsed.Name != exp.Name {
		t.Errorf("name mismatch: %s != %s", parsed.Name, exp.Name)
	}
	if parsed.Platform != exp.Platform {
		t.Errorf("platform mismatch: %s != %s", parsed.Platform, exp.Platform)
	}
	if parsed.Job != exp.Job {
		t.Errorf("job mismatch")
	}
	if parsed.Volumes != exp.Volumes {
		t.Errorf("volumes mismatch")
	}
	if parsed.StartupScript != exp.StartupScript {
		t.Errorf("startup script mismatch: %s != %s", parsed.StartupScript, exp.StartupScript)
	}
	if len(parsed.CustomFields) != 2 || parsed.CustomFields[0].Name != "branch" {
		t.Errorf("custom fields mismatch: %+v", parsed.CustomFields)
	}
	if parsed.CustomFields[0].Default != "main" {
		t.Errorf("custom field default lost: %+v", parsed.CustomFields[0])
	}
	if len(parsed.Groups) != 1 || parsed.Groups[0] != "developers" {
		t.Errorf("groups mismatch: %+v", parsed.Groups)
	}
	if !parsed.Features.WithTerminal || !parsed.Features.WithSSH {
		t.Errorf("features mismatch: %+v", parsed.Features)
	}
	if len(parsed.Ports) != 1 || parsed.Ports[0].Name != "web" {
		t.Errorf("ports mismatch: %+v", parsed.Ports)
	}
	if len(parsed.Jobs) != 2 {
		t.Fatalf("jobs mismatch: %+v", parsed.Jobs)
	}
	if parsed.Jobs[0].Name != "backup" || parsed.Jobs[0].Schedule != "0 2 * * *" || !parsed.Jobs[0].Enabled {
		t.Errorf("job[0] mismatch: %+v", parsed.Jobs[0])
	}
	if parsed.Jobs[1].Name != "cleanup" || parsed.Jobs[1].Enabled {
		t.Errorf("job[1] mismatch: %+v", parsed.Jobs[1])
	}
}

func TestExportFromDetails(t *testing.T) {
	details := &TemplateDetails{
		Name:         "Test",
		Platform:     "docker",
		Job:          "image: x:1",
		ComputeUnits: 2,
		WithTerminal: true,
		CustomFields: []CustomFieldDef{
			{Name: "key", Description: "desc"},
		},
		Schedule: []TemplateDetailsDay{
			{Enabled: true, From: "9:00am", To: "5:00pm"},
		},
		Ports: []model.TemplatePort{
			{Name: "web", Port: 80, Protocol: "http"},
		},
		Jobs: []model.SpaceJob{
			{Name: "sync", Command: "sync-data", Schedule: "*/5 * * * *", Enabled: true},
		},
	}

	exp := ExportFromDetails(details)
	if exp.Name != "Test" {
		t.Errorf("name: %s", exp.Name)
	}
	if exp.Platform != "docker" {
		t.Errorf("platform: %s", exp.Platform)
	}
	if exp.Job != "image: x:1" {
		t.Errorf("job: %s", exp.Job)
	}
	if !exp.Features.WithTerminal {
		t.Error("with_terminal not set")
	}
	if len(exp.CustomFields) != 1 || exp.CustomFields[0].Name != "key" {
		t.Errorf("custom fields: %+v", exp.CustomFields)
	}
	if len(exp.Schedule) != 1 || !exp.Schedule[0].Enabled {
		t.Errorf("schedule: %+v", exp.Schedule)
	}
	if len(exp.Ports) != 1 || exp.Ports[0].Name != "web" {
		t.Errorf("ports: %+v", exp.Ports)
	}
	if len(exp.Jobs) != 1 || exp.Jobs[0].Name != "sync" {
		t.Errorf("jobs: %+v", exp.Jobs)
	}
}

func TestToCreateRequest(t *testing.T) {
	exp := &TemplateExport{
		Name:         "My Template",
		Platform:     "nomad",
		ComputeUnits: 1,
		Features: TemplateExportFeatures{
			WithSSH: true,
		},
		StartupScript: "script-uuid-here",
		CustomFields: []TemplateExportCustomField{
			{Name: "branch", Default: "main"},
			{Name: "config", Type: "textarea", Language: "yaml", Default: "key: value\n"},
		},
		Schedule: []TemplateExportScheduleDay{
			{Enabled: true, From: "9:00am", To: "5:00pm"},
		},
		Jobs: []model.SpaceJob{
			{Name: "backup", Command: "knot run-script backup", Schedule: "0 2 * * *", Enabled: true},
		},
	}

	req := exp.ToCreateRequest()
	if req.Name != "My Template" {
		t.Errorf("name: %s", req.Name)
	}
	if req.Platform != "nomad" {
		t.Errorf("platform: %s", req.Platform)
	}
	if !req.WithSSH {
		t.Error("with_ssh not set")
	}
	if req.StartupScriptId != "script-uuid-here" {
		t.Errorf("startup script id: %s", req.StartupScriptId)
	}
	if len(req.CustomFields) != 2 || req.CustomFields[0].Name != "branch" {
		t.Errorf("custom fields: %+v", req.CustomFields)
	}
	// Defaults and textarea languages must survive the import conversion —
	// dropping the language would silently downgrade the editor to plain
	// text on the space form.
	if req.CustomFields[0].Default != "main" {
		t.Errorf("custom field default lost: %+v", req.CustomFields[0])
	}
	if req.CustomFields[1].Language != "yaml" || req.CustomFields[1].Default != "key: value\n" {
		t.Errorf("textarea language/default lost: %+v", req.CustomFields[1])
	}
	if len(req.Schedule) != 1 || !req.Schedule[0].Enabled {
		t.Errorf("schedule: %+v", req.Schedule)
	}
	if len(req.Jobs) != 1 || req.Jobs[0].Name != "backup" || req.Jobs[0].Schedule != "0 2 * * *" {
		t.Errorf("jobs: %+v", req.Jobs)
	}
	if req.Ports == nil || req.Jobs == nil {
		t.Error("ports/jobs should default to empty slices, not nil")
	}
}

func TestTemplateExportYAMLFormat(t *testing.T) {
	// Verify the YAML output uses block scalars for job/volumes and is
	// human-readable (no JSON escaping of newlines).
	exp := &TemplateExport{
		Name:     "Test",
		Platform: "nomad",
		Job:      "line1\nline2\nline3\n",
	}

	data, err := yaml.Marshal(exp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)

	// Block scalar indicator should be present.
	if !contains(s, "job: |") {
		t.Errorf("job should use block scalar:\n%s", s)
	}
	// Lines should be on separate lines, not escaped.
	if !contains(s, "line1\n") || !contains(s, "line2\n") {
		t.Errorf("job content should be multi-line:\n%s", s)
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsStr(s, substr))
}

func containsStr(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// Required, options and show_on_create survive an export and re-import;
// older exports without them import with them unset.
func TestTemplateExportCustomFieldFlags(t *testing.T) {
	d := &TemplateDetails{CustomFields: []CustomFieldDef{
		{Name: "region", Type: "select", Options: []string{"eu", "us"}, Required: true},
		{Name: "branch", Default: "main", ShowOnCreate: true},
		{Name: "seed"},
	}}
	out, err := yaml.Marshal(ExportFromDetails(d))
	if err != nil {
		t.Fatal(err)
	}
	var back TemplateExport
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	got := defaultCustomFields(back.CustomFields)
	if !got[0].Required || len(got[0].Options) != 2 || got[0].ShowOnCreate {
		t.Errorf("region lost its flags: %+v", got[0])
	}
	if !got[1].ShowOnCreate || got[1].Required {
		t.Errorf("branch lost show_on_create: %+v", got[1])
	}
	if got[2].ShowOnCreate || got[2].Required {
		t.Errorf("seed gained flags: %+v", got[2])
	}

	var old TemplateExport
	if err := yaml.Unmarshal([]byte("name: t\ncustom_fields:\n  - name: legacy\n    default: x\n"), &old); err != nil {
		t.Fatal(err)
	}
	if f := defaultCustomFields(old.CustomFields)[0]; f.Required || f.ShowOnCreate || f.Options != nil {
		t.Errorf("legacy export gained flags: %+v", f)
	}
}

// The template switches for file storage and personal secrets survive an
// export, the YAML, an import and a re-export.
func TestTemplateExportFeatureSwitches(t *testing.T) {
	exp := ExportFromDetails(&TemplateDetails{
		Name:               "locked",
		Platform:           "container",
		DisableFileStorage: true,
		DisableUserSecrets: true,
	})
	if !exp.DisableFileStorage || !exp.DisableUserSecrets {
		t.Fatalf("ExportFromDetails dropped a switch: %+v", exp)
	}

	yamlText, err := exp.String()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !contains(yamlText, "disable_file_storage: true") || !contains(yamlText, "disable_user_secrets: true") {
		t.Fatalf("YAML missing a switch:\n%s", yamlText)
	}

	parsed, err := ParseTemplateExport([]byte(yamlText))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	req := parsed.ToCreateRequest()
	if !req.DisableFileStorage || !req.DisableUserSecrets {
		t.Fatalf("ToCreateRequest dropped a switch: %+v", req)
	}

	// Off is the default and stays out of the YAML.
	plain, err := ExportFromDetails(&TemplateDetails{Name: "open", Platform: "container"}).String()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if contains(plain, "disable_file_storage") || contains(plain, "disable_user_secrets") {
		t.Fatalf("switches that are off should be omitted:\n%s", plain)
	}
}
