package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/service"
)

type templateTransport struct{ nopTransport }

func (templateTransport) GossipTemplate(*model.Template) {}

// A template's restrictions block is validated whenever the template is
// saved, by create, update and import: a platform that can't be restricted
// and a malformed block are refused with the issues, not stored to give an
// ordinary space or fail at start.
func TestTemplateSaveValidatesRestrictions(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(templateTransport{})
	db := database.GetInstance()

	role := model.NewRole("template-restrictions-"+uuid.NewString(), []uint16{model.PermissionManageTemplates}, "")
	model.SaveRoleToCache(role)
	user := &model.User{Id: uuid.NewString(), Username: "tr" + uuid.NewString()[:6], Active: true, Roles: []string{role.Id}}
	user.Email = user.Username + "@test.local"
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}

	const (
		nomadJob     = "job \"x\" {}\nrestrictions: {}\n"
		malformedJob = "image: x\nrestrictions:\n  colour: true\n"
		portsJob     = "image: x\nrestrictions: {}\nports: [\"80:80\"]\n"
		validJob     = "image: x\nrestrictions:\n  network:\n    allow: [github.com:443]\n"
	)
	refusals := []struct {
		what, platform, job, want string
	}{
		{"restricted Nomad", model.PlatformNomad, nomadJob, "restrictions are not supported on Nomad"},
		{"malformed block", model.PlatformDocker, malformedJob, `unknown restrictions field \"colour\"`},
		{"ports in a restricted space", model.PlatformPodman, portsJob, "ports cannot be used in a restricted space"},
	}
	body := func(name, platform, job string) string {
		b, _ := json.Marshal(map[string]any{"name": name, "platform": platform, "job": job, "active": true})
		return string(b)
	}
	create := func(name, platform, job string) (int, string) {
		rr := httptest.NewRecorder()
		HandleCreateTemplate(rr, filesRequest("POST", "/api/templates", body(name, platform, job), user))
		return rr.Code, rr.Body.String()
	}
	update := func(id, name, platform, job string) (int, string) {
		req := filesRequest("PUT", "/api/templates/"+id, body(name, platform, job), user)
		req.SetPathValue("template_id", id)
		rr := httptest.NewRecorder()
		HandleUpdateTemplate(rr, req)
		return rr.Code, rr.Body.String()
	}
	importYAML := func(name, platform, job string) (int, string) {
		y := "name: " + name + "\nplatform: " + platform + "\nactive: true\ncompute_units: 0\njob: |\n"
		for _, line := range strings.SplitAfter(strings.TrimSuffix(job, "\n"), "\n") {
			y += "  " + line
		}
		b, _ := json.Marshal(y + "\n")
		rr := httptest.NewRecorder()
		HandleImportTemplate(rr, filesRequest("POST", "/api/templates/import", string(b), user))
		return rr.Code, rr.Body.String()
	}
	exists := func(name string) bool {
		tpl, err := db.GetTemplateByName(name)
		return err == nil && tpl != nil
	}
	newName := func() string { return "rt-" + uuid.NewString()[:8] }

	// An existing ordinary template, for update and import over it.
	existing := &model.Template{Id: uuid.NewString(), Name: newName(), Platform: model.PlatformDocker, Job: "image: x\n", Active: true, MaxUptimeUnit: "disabled", IdleTimeoutUnit: "disabled"}
	if err := db.SaveTemplate(existing, nil); err != nil {
		t.Fatal(err)
	}
	unchanged := func(what string) {
		t.Helper()
		tpl, err := db.GetTemplate(existing.Id)
		if err != nil || tpl.Job != "image: x\n" || tpl.Platform != model.PlatformDocker {
			t.Errorf("%s: the existing template was changed: %+v %v", what, tpl, err)
		}
	}

	for _, c := range refusals {
		name := newName()
		if code, res := create(name, c.platform, c.job); code != http.StatusBadRequest || !strings.Contains(res, c.want) || !strings.Contains(res, `"errors"`) {
			t.Errorf("create, %s: %d %s", c.what, code, res)
		}
		if exists(name) {
			t.Errorf("create, %s: the template was stored", c.what)
		}

		if code, res := update(existing.Id, existing.Name, c.platform, c.job); code != http.StatusBadRequest || !strings.Contains(res, c.want) {
			t.Errorf("update, %s: %d %s", c.what, code, res)
		}
		unchanged("update, " + c.what)

		name = newName()
		if code, res := importYAML(name, c.platform, c.job); code != http.StatusBadRequest || !strings.Contains(res, c.want) {
			t.Errorf("import new, %s: %d %s", c.what, code, res)
		}
		if exists(name) {
			t.Errorf("import new, %s: the template was stored", c.what)
		}
		if code, res := importYAML(existing.Name, c.platform, c.job); code != http.StatusBadRequest || !strings.Contains(res, c.want) {
			t.Errorf("import over existing, %s: %d %s", c.what, code, res)
		}
		unchanged("import over existing, " + c.what)
	}

	// A valid restricted docker template saves, by each path, and is
	// restricted.
	restricted := func(what, name string) {
		t.Helper()
		tpl, err := db.GetTemplateByName(name)
		if err != nil || tpl == nil || !egress.TemplateRestricted(tpl) {
			t.Errorf("%s: template not stored restricted: %+v %v", what, tpl, err)
		}
	}
	name := newName()
	if code, res := create(name, model.PlatformDocker, validJob); code != http.StatusCreated {
		t.Fatalf("create valid: %d %s", code, res)
	}
	restricted("create", name)
	// A template is restricted from its creation: the valid block saves
	// over a restricted one.
	existingRestricted := &model.Template{Id: uuid.NewString(), Name: newName(), Platform: model.PlatformDocker, Job: "image: x\nrestrictions: {}\n", Active: true, MaxUptimeUnit: "disabled", IdleTimeoutUnit: "disabled"}
	if err := db.SaveTemplate(existingRestricted, nil); err != nil {
		t.Fatal(err)
	}
	if code, res := update(existingRestricted.Id, existingRestricted.Name, model.PlatformDocker, validJob); code != http.StatusOK {
		t.Fatalf("update valid: %d %s", code, res)
	}
	restricted("update", existingRestricted.Name)
	if code, res := importYAML(existingRestricted.Name, model.PlatformDocker, validJob); code != http.StatusOK {
		t.Fatalf("import valid over existing: %d %s", code, res)
	}
	restricted("import over existing", existingRestricted.Name)
	name = newName()
	if code, res := importYAML(name, model.PlatformDocker, validJob); code != http.StatusCreated {
		t.Fatalf("import valid: %d %s", code, res)
	}
	restricted("import", name)

	// Other spec issues still save, as before: only restriction issues
	// refuse a save.
	name = newName()
	if code, res := create(name, model.PlatformDocker, "image: x\ncolour: red\n"); code != http.StatusCreated {
		t.Errorf("unrelated spec issue: %d %s", code, res)
	}
}

// A restore writes templates too: each is checked as a save is, and an
// invalid one is skipped with its name in the errors while the rest are
// restored.
func TestRestoreTemplatesValidatesRestrictions(t *testing.T) {
	setupDataAccessAudit(t)
	db := database.GetInstance()
	user := &model.User{Id: uuid.NewString(), Active: true, Roles: []string{model.RoleAdminUUID}}

	tpl := func(platform, job string, deleted bool) *model.Template {
		return &model.Template{Id: uuid.NewString(), Name: "rr-" + uuid.NewString()[:8], Platform: platform, Job: job, Active: true, IsDeleted: deleted, MaxUptimeUnit: "disabled", IdleTimeoutUnit: "disabled"}
	}
	nomad := tpl(model.PlatformNomad, "job \"x\" {}\nrestrictions: {}\n", false)
	malformed := tpl(model.PlatformDocker, "image: x\nrestrictions:\n  colour: true\n", false)
	valid := tpl(model.PlatformDocker, "image: x\nrestrictions:\n  network:\n    allow: [github.com:443]\n", false)
	ordinary := tpl(model.PlatformNomad, "job \"x\" {}\n", false)
	deleted := tpl(model.PlatformNomad, "job \"x\" {}\nrestrictions: {}\n", true)

	var body strings.Builder
	for _, x := range []*model.Template{nomad, malformed, valid, ordinary, deleted} {
		b, _ := json.Marshal(x)
		body.Write(b)
		body.WriteString("\n")
	}
	req := filesRequest("POST", "/api/restore/templates", body.String(), user)
	req.SetPathValue("kind", "templates")
	rr := httptest.NewRecorder()
	HandleRestoreKind(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", rr.Code, rr.Body.String())
	}
	var res struct {
		Restored int      `json:"restored"`
		Skipped  int      `json:"skipped"`
		Errors   []string `json:"errors"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Restored != 3 || res.Skipped != 2 || len(res.Errors) != 2 {
		t.Fatalf("result: %+v", res)
	}
	if !strings.Contains(res.Errors[0], "record 1") || !strings.Contains(res.Errors[0], nomad.Name) || !strings.Contains(res.Errors[0], "not supported on Nomad") {
		t.Errorf("nomad error: %q", res.Errors[0])
	}
	if !strings.Contains(res.Errors[1], "record 2") || !strings.Contains(res.Errors[1], malformed.Name) || !strings.Contains(res.Errors[1], `unknown restrictions field "colour"`) {
		t.Errorf("malformed error: %q", res.Errors[1])
	}
	for _, x := range []*model.Template{nomad, malformed} {
		if got, err := db.GetTemplate(x.Id); err == nil && got != nil {
			t.Errorf("%s was restored", x.Name)
		}
	}
	for _, x := range []*model.Template{valid, ordinary, deleted} {
		if got, err := db.GetTemplate(x.Id); err != nil || got == nil {
			t.Errorf("%s was not restored: %v", x.Name, err)
		}
	}
}
