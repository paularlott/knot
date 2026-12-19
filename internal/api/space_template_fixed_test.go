package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// templateFixedFixture is an owner with two ordinary templates and a space
// made from the first.
func templateFixedFixture(t *testing.T) (*model.User, *model.Space, *model.Template, *model.Template) {
	t.Helper()
	owner, _, _ := restrictedFilesFixture(t)
	first := storedTemplate(t, model.PlatformDocker, "image: x\n", false)
	second := storedTemplate(t, model.PlatformDocker, "image: y\n", false)
	space := &model.Space{Id: uuid.NewString(), Name: "tf-" + uuid.NewString()[:8], UserId: owner.Id, TemplateId: first.Id, Shell: "bash"}
	if err := database.GetInstance().SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	return owner, space, first, second
}

func putSpace(t *testing.T, owner *model.User, space *model.Space, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := filesRequest("PUT", "/api/spaces/"+space.Id, string(b), owner)
	req.SetPathValue("space_id", space.Id)
	rr := httptest.NewRecorder()
	HandleUpdateSpace(rr, req)
	return rr
}

// PUT /api/spaces/{id} refuses another template with 400 and changes
// nothing; the space's own template, or none, is accepted.
func TestUpdateSpaceTemplateFixed(t *testing.T) {
	owner, space, first, second := templateFixedFixture(t)
	db := database.GetInstance()

	rr := putSpace(t, owner, space, map[string]any{"name": space.Name, "template_id": second.Id, "shell": "bash", "description": "changed"})
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), service.SpaceTemplateFixedMessage) {
		t.Fatalf("another template: got %d %s, want 400 with the fixed-template refusal", rr.Code, rr.Body.String())
	}
	if saved, _ := db.GetSpace(space.Id); saved.TemplateId != first.Id || saved.Description != "" {
		t.Fatalf("a refused update changed the space: %+v", saved)
	}

	rr = putSpace(t, owner, space, map[string]any{"name": space.Name, "template_id": first.Id, "shell": "bash", "description": "same template"})
	if rr.Code != http.StatusOK {
		t.Fatalf("same template: got %d %s", rr.Code, rr.Body.String())
	}
	if saved, _ := db.GetSpace(space.Id); saved.TemplateId != first.Id || saved.Description != "same template" {
		t.Fatalf("same template: stored %+v", saved)
	}
}

// An update with no template_id keeps the space's template: the stack deploy
// wires dependencies this way.
func TestUpdateSpaceWithoutTemplateSetsDependsOn(t *testing.T) {
	owner, space, first, _ := templateFixedFixture(t)
	db := database.GetInstance()
	dep := &model.Space{Id: uuid.NewString(), Name: "tf-dep-" + uuid.NewString()[:8], UserId: owner.Id, TemplateId: first.Id, Shell: "bash"}
	if err := db.SaveSpace(dep, nil); err != nil {
		t.Fatal(err)
	}

	rr := putSpace(t, owner, space, map[string]any{"name": space.Name, "shell": "bash", "depends_on": []string{dep.Id}})
	if rr.Code != http.StatusOK {
		t.Fatalf("no template_id: got %d %s", rr.Code, rr.Body.String())
	}
	saved, err := db.GetSpace(space.Id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.TemplateId != first.Id || !slices.Equal(saved.DependsOn, []string{dep.Id}) {
		t.Fatalf("stored template %q depends_on %v, want %q [%s]", saved.TemplateId, saved.DependsOn, first.Id, dep.Id)
	}
}

// PUT /api/pools/{id} refuses another template with 400; the pool's own,
// or a blank one, is accepted.
func TestUpdatePoolTemplateFixed(t *testing.T) {
	owner, _, first, second := templateFixedFixture(t)
	db := database.GetInstance()
	pool := model.NewPoolDefinition("tf-pool-"+uuid.NewString()[:6], first.Id, "", 0, owner.Id)
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatal(err)
	}
	put := func(body string) *httptest.ResponseRecorder {
		req := filesRequest("PUT", "/api/pools/"+pool.Id, body, owner)
		req.SetPathValue("id_or_name", pool.Id)
		rr := httptest.NewRecorder()
		HandleUpdatePool(rr, req)
		return rr
	}

	if rr := put(`{"template_id": "` + second.Id + `"}`); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), service.PoolTemplateFixedMessage) {
		t.Fatalf("another template: got %d %s, want 400 with the fixed-template refusal", rr.Code, rr.Body.String())
	}
	if saved, _ := db.GetPoolDefinition(pool.Id); saved.TemplateId != first.Id {
		t.Fatalf("a refused update changed the pool's template to %q", saved.TemplateId)
	}
	for _, body := range []string{`{"template_id": "` + first.Id + `"}`, `{"template_id": ""}`, `{}`} {
		if rr := put(body); rr.Code != http.StatusOK {
			t.Fatalf("%s: got %d %s", body, rr.Code, rr.Body.String())
		}
	}
}

// Restore skips a space record that would give a live space of its id
// another template, and restores one over a deleted space, an absent one
// and one with the same template.
func TestRestoreSpaceTemplateFixed(t *testing.T) {
	owner, space, first, second := templateFixedFixture(t)
	db := database.GetInstance()

	switched := *space
	switched.TemplateId = second.Id
	same := *space
	same.Description = "restored"
	deleted := &model.Space{Id: uuid.NewString(), Name: "tf-del-" + uuid.NewString()[:6], UserId: owner.Id, TemplateId: first.Id, Shell: "bash", IsDeleted: true}
	if err := db.SaveSpace(deleted, nil); err != nil {
		t.Fatal(err)
	}
	overDeleted := *deleted
	overDeleted.IsDeleted = false
	overDeleted.TemplateId = second.Id
	absent := model.Space{Id: uuid.NewString(), Name: "tf-new-" + uuid.NewString()[:6], UserId: owner.Id, TemplateId: second.Id, Shell: "bash"}

	restored, skipped, errs := restoreRecords(t, "spaces", &switched, &same, &overDeleted, &absent)
	if restored != 3 || skipped != 1 || len(errs) != 1 {
		t.Fatalf("restore: restored %d skipped %d %v", restored, skipped, errs)
	}
	if !strings.Contains(errs[0], space.Name) || !strings.Contains(errs[0], service.SpaceTemplateFixedMessage) {
		t.Errorf("restore error: %q", errs[0])
	}
	if s, _ := db.GetSpace(space.Id); s.TemplateId != first.Id || s.Description != "restored" {
		t.Errorf("live space: %+v", s)
	}
	if s, _ := db.GetSpace(overDeleted.Id); s == nil || s.IsDeleted || s.TemplateId != second.Id {
		t.Errorf("over a deleted space: %+v", s)
	}
	if s, _ := db.GetSpace(absent.Id); s == nil || s.TemplateId != second.Id {
		t.Errorf("absent space: %+v", s)
	}
}

// A restore record whose live record can't be looked up, for any reason but
// its absence, is skipped: the fixed-at-create check can't be made.
func TestRestoreSkipsRecordWhenLookupFails(t *testing.T) {
	owner, space, first, _ := templateFixedFixture(t)
	prevT, prevS := restoreLookupTemplate, restoreLookupSpace
	t.Cleanup(func() { restoreLookupTemplate, restoreLookupSpace = prevT, prevS })
	failure := errors.New("connection refused")
	restoreLookupTemplate = func(string) (*model.Template, error) { return nil, failure }
	restoreLookupSpace = func(string) (*model.Space, error) { return nil, failure }

	restored, skipped, errs := restoreRecords(t, "templates", first)
	if restored != 0 || skipped != 1 || len(errs) != 1 || !strings.Contains(errs[0], "connection refused") {
		t.Fatalf("templates: restored %d skipped %d %v", restored, skipped, errs)
	}
	restored, skipped, errs = restoreRecords(t, "spaces", space)
	if restored != 0 || skipped != 1 || len(errs) != 1 || !strings.Contains(errs[0], "connection refused") {
		t.Fatalf("spaces: restored %d skipped %d %v", restored, skipped, errs)
	}

	// Not found is not a failure: the record is created as restored.
	notFound := errors.New("space not found")
	restoreLookupSpace = func(string) (*model.Space, error) { return nil, notFound }
	fresh := model.Space{Id: uuid.NewString(), Name: "tf-nf-" + uuid.NewString()[:6], UserId: owner.Id, TemplateId: first.Id, Shell: "bash"}
	if restored, skipped, errs := restoreRecords(t, "spaces", &fresh); restored != 1 || skipped != 0 {
		t.Fatalf("not found: restored %d skipped %d %v", restored, skipped, errs)
	}
}
