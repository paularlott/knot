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
