package service

import (
	"testing"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A refused start is skipped until the template, the space or the template
// variables change, is reported new once per version, and is dropped for
// spaces no longer kept.
func TestStartRefusalsSkipUntilChanged(t *testing.T) {
	var r StartRefusals
	tpl := &model.Template{Id: "t", UpdatedAt: hlc.Now()}
	space := &model.Space{Id: "s", UpdatedAt: hlc.Now()}
	other := &model.Space{Id: "o", UpdatedAt: hlc.Now()}
	vars := "1@1"

	if r.Skip(space, tpl, vars) {
		t.Fatal("skipped a space never refused")
	}
	if !r.Record(space, tpl, vars) {
		t.Fatal("a first refusal was not reported new")
	}
	if r.Record(space, tpl, vars) {
		t.Fatal("the same refusal was reported new again")
	}
	if !r.Skip(space, tpl, vars) {
		t.Fatal("a refused space was not skipped")
	}
	if r.Skip(other, tpl, vars) {
		t.Fatal("another space of the template was skipped")
	}

	// The template changes: tried again, and a new refusal is new.
	tpl.UpdatedAt = hlc.Now()
	if r.Skip(space, tpl, vars) {
		t.Fatal("skipped after the template changed")
	}
	if !r.Record(space, tpl, vars) {
		t.Fatal("a refusal of the changed template was not reported new")
	}

	// The space changes: tried again.
	space.UpdatedAt = hlc.Now()
	if r.Skip(space, tpl, vars) {
		t.Fatal("skipped after the space changed")
	}
	r.Record(space, tpl, vars)

	// The template variables change: tried again.
	if r.Skip(space, tpl, "2@2") {
		t.Fatal("skipped after the template variables changed")
	}
	r.Record(space, tpl, vars)

	// Forget drops one space's refusal.
	r.Forget(space.Id)
	if r.Skip(space, tpl, vars) {
		t.Fatal("skipped after Forget")
	}
	r.Record(space, tpl, vars)

	// Only the spaces kept stay refused.
	r.Record(other, tpl, vars)
	r.Retain(map[string]bool{other.Id: true})
	if r.Skip(space, tpl, vars) || !r.Skip(other, tpl, vars) {
		t.Fatal("Retain kept the wrong spaces")
	}
}

// TemplateVarsVersion changes when a variable is added, changed or
// removed.
func TestTemplateVarsVersion(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	db := database.GetInstance()

	before := TemplateVarsVersion()
	v := model.NewTemplateVar("refusal_test_var", nil, false, "a", false, false, "u")
	v.UpdatedAt = hlc.Now()
	if err := db.SaveTemplateVar(v); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteTemplateVar(v) })
	added := TemplateVarsVersion()
	if added == before {
		t.Fatal("adding a variable did not change the version")
	}
	v.Value = "b"
	v.UpdatedAt = hlc.Now()
	if err := db.SaveTemplateVar(v); err != nil {
		t.Fatal(err)
	}
	changed := TemplateVarsVersion()
	if changed == added {
		t.Fatal("changing a variable did not change the version")
	}
	if err := db.DeleteTemplateVar(v); err != nil {
		t.Fatal(err)
	}
	if TemplateVarsVersion() == changed {
		t.Fatal("removing a variable did not change the version")
	}
}

// A job spec can refer to a stack sibling's fields (.stack.<key>.*), so a
// stacked space's refusal is tried again when a sibling changes, is added
// or is removed; a space not in a stack is unaffected by those changes.
func TestStartRefusalsStackSiblings(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	db := database.GetInstance()
	user := newTestUser(t)

	save := func(s *model.Space) {
		t.Helper()
		if err := db.SaveSpace(s, nil); err != nil {
			t.Fatal(err)
		}
	}
	tpl := &model.Template{Id: "refusal-stack-tpl", UpdatedAt: hlc.Now()}
	app := &model.Space{Id: "refusal-stack-app", Name: "rs-app", UserId: user.Id, Stack: "refusal-stack", StackPrefix: "rs", UpdatedAt: hlc.Now()}
	sib := &model.Space{Id: "refusal-stack-db", Name: "rs-db", UserId: user.Id, Stack: "refusal-stack", StackPrefix: "rs", UpdatedAt: hlc.Now()}
	lone := &model.Space{Id: "refusal-lone", Name: "lone", UserId: user.Id, UpdatedAt: hlc.Now()}
	save(app)
	save(sib)
	save(lone)
	vars := "1@1"

	var r StartRefusals
	r.Record(app, tpl, vars)
	r.Record(lone, tpl, vars)
	if !r.Skip(app, tpl, vars) || !r.Skip(lone, tpl, vars) {
		t.Fatal("refused spaces were not skipped")
	}

	// A sibling's custom field is set (as SetSpaceCustomField does): the
	// stacked space is tried again, the unstacked one is still skipped.
	sib.CustomFields = []model.SpaceCustomField{{Name: "password", Value: "x"}}
	sib.UpdatedAt = hlc.Now()
	if err := db.SaveSpace(sib, []string{"CustomFields", "UpdatedAt"}); err != nil {
		t.Fatal(err)
	}
	if r.Skip(app, tpl, vars) {
		t.Fatal("skipped after a stack sibling's field changed")
	}
	if !r.Skip(lone, tpl, vars) {
		t.Fatal("an unstacked space was tried again after another space changed")
	}
	if !r.Record(app, tpl, vars) {
		t.Fatal("a refusal after the sibling changed was not reported new")
	}
	if !r.Skip(app, tpl, vars) {
		t.Fatal("a refused stacked space was not skipped")
	}

	// A space of another stack changes: still skipped.
	other := &model.Space{Id: "refusal-other", Name: "os-db", UserId: user.Id, Stack: "other-stack", UpdatedAt: hlc.Now()}
	save(other)
	if !r.Skip(app, tpl, vars) {
		t.Fatal("skipped no longer after a space of another stack changed")
	}

	// A sibling is added: tried again.
	added := &model.Space{Id: "refusal-stack-cache", Name: "rs-cache", UserId: user.Id, Stack: "refusal-stack", StackPrefix: "rs", UpdatedAt: hlc.Now()}
	save(added)
	if r.Skip(app, tpl, vars) {
		t.Fatal("skipped after a stack sibling was added")
	}
	r.Record(app, tpl, vars)

	// A sibling is removed: tried again.
	added.IsDeleted = true
	save(added)
	if r.Skip(app, tpl, vars) {
		t.Fatal("skipped after a stack sibling was removed")
	}
}

// A job spec can refer to the owner's details (.user.*), so a refusal is tried
// again when the owner changes, and one of another user's is not.
func TestStartRefusalsOwner(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	db := database.GetInstance()

	owner := &model.User{Id: "refusal-owner", Username: "refusal-owner", Email: "refusal-owner@test.local", UpdatedAt: hlc.Now()}
	other := &model.User{Id: "refusal-other-user", Username: "refusal-other-user", Email: "refusal-other-user@test.local", UpdatedAt: hlc.Now()}
	save := func(u *model.User) {
		t.Helper()
		if err := db.SaveUser(u, nil); err != nil {
			t.Fatal(err)
		}
	}
	save(owner)
	save(other)
	t.Cleanup(func() { db.DeleteUser(owner); db.DeleteUser(other) })

	tpl := &model.Template{
		Id: "refusal-owner-tpl", Platform: model.PlatformDocker, UpdatedAt: hlc.Now(),
		Job: "image: x\nrestrictions:\n  ssh_key: ${{ if .user.timezone }}true${{ else }}unset${{ end }}\n",
	}
	space := &model.Space{Id: "refusal-owner-space", UserId: owner.Id, UpdatedAt: hlc.Now()}

	var r StartRefusals
	if !IsStartRefused(CheckStartRestrictions(space, tpl, owner)) {
		t.Fatal("not refused")
	}
	r.Record(space, tpl, "1@1")

	other.UpdatedAt = hlc.Now()
	save(other)
	if !r.Skip(space, tpl, "1@1") {
		t.Fatal("tried again after another user changed")
	}

	owner.Timezone = "Europe/London"
	owner.UpdatedAt = hlc.Now()
	save(owner)
	if err := CheckStartRestrictions(space, tpl, owner); err != nil {
		t.Fatalf("still refused: %v", err)
	}
	if r.Skip(space, tpl, "1@1") {
		t.Fatal("skipped after the owner changed")
	}
}
