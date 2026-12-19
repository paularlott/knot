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
	"github.com/paularlott/knot/internal/specvalidate"
)

// templateSaver drives the template save routes as a template manager.
type templateSaver struct {
	t    *testing.T
	user *model.User
}

func newTemplateSaver(t *testing.T) *templateSaver {
	t.Helper()
	setupDataAccessAudit(t)
	service.SetTransport(templateTransport{})
	role := model.NewRole("template-saver-"+uuid.NewString(), []uint16{model.PermissionManageTemplates}, "")
	model.SaveRoleToCache(role)
	user := &model.User{Id: uuid.NewString(), Username: "ts" + uuid.NewString()[:6], Active: true, Roles: []string{role.Id}}
	user.Email = user.Username + "@test.local"
	if err := database.GetInstance().SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	return &templateSaver{t: t, user: user}
}

func (s *templateSaver) body(fields map[string]any) string {
	fields["active"] = true
	b, _ := json.Marshal(fields)
	return string(b)
}

func (s *templateSaver) create(fields map[string]any) (int, string) {
	rr := httptest.NewRecorder()
	HandleCreateTemplate(rr, filesRequest("POST", "/api/templates", s.body(fields), s.user))
	return rr.Code, rr.Body.String()
}

func (s *templateSaver) update(id string, fields map[string]any) (int, string) {
	req := filesRequest("PUT", "/api/templates/"+id, s.body(fields), s.user)
	req.SetPathValue("template_id", id)
	rr := httptest.NewRecorder()
	HandleUpdateTemplate(rr, req)
	return rr.Code, rr.Body.String()
}

func (s *templateSaver) importYAML(name, platform, job string) (int, string) {
	y := "name: " + name + "\nplatform: " + platform + "\nactive: true\ncompute_units: 0\njob: |\n"
	for _, line := range strings.SplitAfter(strings.TrimSuffix(job, "\n"), "\n") {
		y += "  " + line
	}
	b, _ := json.Marshal(y + "\n")
	rr := httptest.NewRecorder()
	HandleImportTemplate(rr, filesRequest("POST", "/api/templates/import", string(b), s.user))
	return rr.Code, rr.Body.String()
}

// restore sends records to POST /api/restore/{kind} as an admin.
func restoreRecords(t *testing.T, kind string, records ...any) (restored, skipped int, errs []string) {
	t.Helper()
	var body strings.Builder
	for _, x := range records {
		b, _ := json.Marshal(x)
		body.Write(b)
		body.WriteString("\n")
	}
	admin := &model.User{Id: uuid.NewString(), Active: true, Roles: []string{model.RoleAdminUUID}}
	req := filesRequest("POST", "/api/restore/"+kind, body.String(), admin)
	req.SetPathValue("kind", kind)
	rr := httptest.NewRecorder()
	HandleRestoreKind(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("restore %s: %d %s", kind, rr.Code, rr.Body.String())
	}
	var res struct {
		Restored int      `json:"restored"`
		Skipped  int      `json:"skipped"`
		Errors   []string `json:"errors"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	return res.Restored, res.Skipped, res.Errors
}

func storedTemplate(t *testing.T, platform, job string, deleted bool) *model.Template {
	t.Helper()
	tpl := &model.Template{Id: uuid.NewString(), Name: "fx-" + uuid.NewString()[:8], Platform: platform, Job: job, Active: true, IsDeleted: deleted, MaxUptimeUnit: "disabled", IdleTimeoutUnit: "disabled"}
	if err := database.GetInstance().SaveTemplate(tpl, nil); err != nil {
		t.Fatal(err)
	}
	return tpl
}

// A template is restricted or ordinary from its creation: update, import
// over it and restore refuse to add or remove its restrictions block, while
// the block's contents and the rest of the template still change.
func TestTemplateRestrictedSettingFixed(t *testing.T) {
	s := newTemplateSaver(t)
	db := database.GetInstance()

	const (
		ordinaryJob = "image: x\n"
		restrictJob = "image: x\nrestrictions: {}\n"
		allowJob    = "image: x\nrestrictions:\n  network:\n    allow: [github.com:443]\n"
	)
	jobOf := func(id string) string {
		t.Helper()
		tpl, err := db.GetTemplate(id)
		if err != nil || tpl == nil {
			t.Fatalf("template %s: %v", id, err)
		}
		return tpl.Job
	}
	refused := func(what string, code int, res string) {
		t.Helper()
		if code != http.StatusBadRequest || !strings.Contains(res, "fixed when it is created") {
			t.Errorf("%s: %d %s", what, code, res)
		}
	}

	ordinary := storedTemplate(t, model.PlatformDocker, ordinaryJob, false)
	restricted := storedTemplate(t, model.PlatformDocker, restrictJob, false)

	code, res := s.update(ordinary.Id, map[string]any{"name": ordinary.Name, "platform": model.PlatformDocker, "job": restrictJob})
	refused("update adding the block", code, res)
	code, res = s.update(restricted.Id, map[string]any{"name": restricted.Name, "platform": model.PlatformDocker, "job": ordinaryJob})
	refused("update removing the block", code, res)
	code, res = s.importYAML(ordinary.Name, model.PlatformDocker, restrictJob)
	refused("import adding the block", code, res)
	code, res = s.importYAML(restricted.Name, model.PlatformDocker, ordinaryJob)
	refused("import removing the block", code, res)
	if jobOf(ordinary.Id) != ordinaryJob || jobOf(restricted.Id) != restrictJob {
		t.Fatalf("a refused save changed a template")
	}

	// The allow list and the rest of the template change.
	if code, res := s.update(restricted.Id, map[string]any{"name": restricted.Name, "platform": model.PlatformDocker, "job": allowJob, "description": "edited"}); code != http.StatusOK {
		t.Fatalf("allow list edit: %d %s", code, res)
	}
	if jobOf(restricted.Id) != allowJob {
		t.Errorf("allow list edit not stored")
	}
	if code, res := s.update(ordinary.Id, map[string]any{"name": ordinary.Name, "platform": model.PlatformDocker, "job": "image: y\n"}); code != http.StatusOK {
		t.Fatalf("ordinary edit: %d %s", code, res)
	}

	// A deleted template has no spaces left: an import over it creates it
	// afresh, restricted or not.
	deleted := storedTemplate(t, model.PlatformDocker, ordinaryJob, true)
	if code, res := s.importYAML(deleted.Name, model.PlatformDocker, restrictJob); code != http.StatusOK {
		t.Fatalf("import over a deleted template: %d %s", code, res)
	}
	if tpl, _ := db.GetTemplate(deleted.Id); tpl == nil || tpl.IsDeleted || !egress.TemplateRestricted(tpl) {
		t.Errorf("import over a deleted template: %+v", tpl)
	}

	// Restore skips a record that would change a live template of its id,
	// and restores the rest.
	flipped := *ordinary
	flipped.Job = restrictJob
	unflipped := *restricted
	unflipped.Job = ordinaryJob
	edited := *restricted
	edited.Job = restrictJob
	overDeleted := *storedTemplate(t, model.PlatformDocker, ordinaryJob, true)
	overDeleted.IsDeleted = false
	overDeleted.Job = restrictJob
	fresh := model.Template{Id: uuid.NewString(), Name: "fx-" + uuid.NewString()[:8], Platform: model.PlatformDocker, Job: restrictJob, Active: true, MaxUptimeUnit: "disabled", IdleTimeoutUnit: "disabled"}
	restoredN, skipped, errs := restoreRecords(t, "templates", &flipped, &unflipped, &edited, &overDeleted, &fresh)
	if restoredN != 3 || skipped != 2 || len(errs) != 2 {
		t.Fatalf("restore: restored %d skipped %d %v", restoredN, skipped, errs)
	}
	for i, x := range []*model.Template{&flipped, &unflipped} {
		if !strings.Contains(errs[i], x.Name) || !strings.Contains(errs[i], specvalidate.RestrictedFixedMessage) {
			t.Errorf("restore error %d: %q", i, errs[i])
		}
	}
	if jobOf(ordinary.Id) != "image: y\n" || jobOf(restricted.Id) != restrictJob || jobOf(overDeleted.Id) != restrictJob || jobOf(fresh.Id) != restrictJob {
		t.Errorf("restore stored the wrong jobs")
	}
}

// KVM devices entries in forms virt-install can never resolve are refused
// on every save, for restricted and ordinary templates; the forms it
// resolves, and template expressions, save.
func TestTemplateSaveRefusesKvmDeviceForms(t *testing.T) {
	s := newTemplateSaver(t)
	db := database.GetInstance()

	ordinaryJob := func(device string) string {
		return "image: x\nnetwork:\n  mode: nat\ndevices:\n  - \"" + device + "\"\n"
	}
	restrictedJob := func(device string) string {
		return "image: x\nrestrictions: {}\ndevices:\n  - \"" + device + "\"\n"
	}
	newName := func() string { return "kd-" + uuid.NewString()[:8] }
	ordinary := storedTemplate(t, model.PlatformKvm, ordinaryJob("usb_1_1"), false)
	restricted := storedTemplate(t, model.PlatformKvm, restrictedJob("usb_1_1"), false)

	for _, device := range []string{"usb_002_003", "USB_1_1", "1.1.1", "usb_01_1", "PCI_0000_01_00_0"} {
		for _, kind := range []struct {
			what     string
			job      func(string) string
			existing *model.Template
		}{{"ordinary", ordinaryJob, ordinary}, {"restricted", restrictedJob, restricted}} {
			job := kind.job(device)
			want := func(what string, code int, res string) {
				t.Helper()
				if code != http.StatusBadRequest || !strings.Contains(res, "invalid devices") || !strings.Contains(res, device) {
					t.Errorf("%s %s %s: %d %s", what, kind.what, device, code, res)
				}
			}
			code, res := s.create(map[string]any{"name": newName(), "platform": model.PlatformKvm, "job": job})
			want("create", code, res)
			code, res = s.update(kind.existing.Id, map[string]any{"name": kind.existing.Name, "platform": model.PlatformKvm, "job": job})
			want("update", code, res)
			code, res = s.importYAML(newName(), model.PlatformKvm, job)
			want("import new", code, res)
			code, res = s.importYAML(kind.existing.Name, model.PlatformKvm, job)
			want("import over existing", code, res)

			rec := model.Template{Id: uuid.NewString(), Name: newName(), Platform: model.PlatformKvm, Job: job, Active: true, MaxUptimeUnit: "disabled", IdleTimeoutUnit: "disabled"}
			if n, skipped, errs := restoreRecords(t, "templates", &rec); n != 0 || skipped != 1 || len(errs) != 1 || !strings.Contains(errs[0], "invalid devices") {
				t.Errorf("restore %s %s: %d %d %v", kind.what, device, n, skipped, errs)
			}
			if tpl, _ := db.GetTemplate(rec.Id); tpl != nil {
				t.Errorf("restore %s %s: stored", kind.what, device)
			}
		}
	}

	for _, device := range []string{"usb_1_1", "2.3", "002.003", "0x8086:0x1234", "pci_0000_01_00_0", "${{ .var.gpu }}"} {
		if code, res := s.create(map[string]any{"name": newName(), "platform": model.PlatformKvm, "job": ordinaryJob(device)}); code != http.StatusCreated {
			t.Errorf("create ordinary %s: %d %s", device, code, res)
		}
		if code, res := s.create(map[string]any{"name": newName(), "platform": model.PlatformKvm, "job": restrictedJob(device)}); code != http.StatusCreated {
			t.Errorf("create restricted %s: %d %s", device, code, res)
		}
	}
}

// A custom field default becomes a space's value, so a template refuses
// one over the values' cap, and restore skips a template or space whose
// default or value is over it.
func TestCustomFieldValueCapOnSaveAndRestore(t *testing.T) {
	s := newTemplateSaver(t)
	over := strings.Repeat("v", service.MaxCustomFieldValueSize+1)
	atCap := strings.Repeat("v", service.MaxCustomFieldValueSize)

	fields := func(def string) []map[string]any { return []map[string]any{{"name": "big", "default": def}} }
	code, res := s.create(map[string]any{"name": "cf-" + uuid.NewString()[:8], "platform": model.PlatformDocker, "job": "image: x\n", "custom_fields": fields(over)})
	if code != http.StatusBadRequest || !strings.Contains(res, "custom_fields[0].default") {
		t.Errorf("create over the cap: %d %.200s", code, res)
	}
	existing := storedTemplate(t, model.PlatformDocker, "image: x\n", false)
	code, res = s.update(existing.Id, map[string]any{"name": existing.Name, "platform": model.PlatformDocker, "job": "image: x\n", "custom_fields": fields(over)})
	if code != http.StatusBadRequest || !strings.Contains(res, "custom_fields[0].default") {
		t.Errorf("update over the cap: %d %.200s", code, res)
	}
	if code, res := s.update(existing.Id, map[string]any{"name": existing.Name, "platform": model.PlatformDocker, "job": "image: x\n", "custom_fields": fields(atCap)}); code != http.StatusOK {
		t.Errorf("update at the cap: %d %.200s", code, res)
	}

	tpl := func(def string) *model.Template {
		return &model.Template{Id: uuid.NewString(), Name: "cf-" + uuid.NewString()[:8], Platform: model.PlatformDocker, Job: "image: x\n", Active: true, MaxUptimeUnit: "disabled", IdleTimeoutUnit: "disabled", CustomFields: []model.TemplateCustomField{{Name: "big", Type: "text", Default: def}}}
	}
	bigTpl, okTpl := tpl(over), tpl(atCap)
	if n, skipped, errs := restoreRecords(t, "templates", bigTpl, okTpl); n != 1 || skipped != 1 || len(errs) != 1 || !strings.Contains(errs[0], bigTpl.Name) || !strings.Contains(errs[0], "the limit is") {
		t.Errorf("restore templates: %d %d %v", n, skipped, errs)
	}

	space := func(value string) *model.Space {
		return &model.Space{Id: uuid.NewString(), Name: "cf" + uuid.NewString()[:8], UserId: s.user.Id, TemplateId: okTpl.Id, CustomFields: []model.SpaceCustomField{{Name: "big", Value: value}}}
	}
	bigSpace, okSpace := space(over), space(atCap)
	if n, skipped, errs := restoreRecords(t, "spaces", bigSpace, okSpace); n != 1 || skipped != 1 || len(errs) != 1 || !strings.Contains(errs[0], bigSpace.Name) || !strings.Contains(errs[0], "the limit is") {
		t.Errorf("restore spaces: %d %d %v", n, skipped, errs)
	}
	db := database.GetInstance()
	if got, _ := db.GetSpace(bigSpace.Id); got != nil {
		t.Errorf("space over the cap was restored")
	}
	if got, err := db.GetSpace(okSpace.Id); err != nil || got == nil {
		t.Errorf("space at the cap was not restored: %v", err)
	}
}
