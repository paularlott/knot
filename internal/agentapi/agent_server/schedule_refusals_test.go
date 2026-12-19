package agent_server

import (
	"testing"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database/model"
)

// A refused scheduled start is skipped until the template or the space
// changes, is reported new once per version, and is dropped for spaces
// no longer refused.
func TestStartRefusalsSkipUntilChanged(t *testing.T) {
	var r startRefusals
	tpl := &model.Template{Id: "t", UpdatedAt: hlc.Now()}
	space := &model.Space{Id: "s", UpdatedAt: hlc.Now()}
	other := &model.Space{Id: "o", UpdatedAt: hlc.Now()}

	if r.skip(space, tpl) {
		t.Fatal("skipped a space never refused")
	}
	if !r.record(space, tpl) {
		t.Fatal("a first refusal was not reported new")
	}
	if r.record(space, tpl) {
		t.Fatal("the same refusal was reported new again")
	}
	if !r.skip(space, tpl) {
		t.Fatal("a refused space was not skipped")
	}
	if r.skip(other, tpl) {
		t.Fatal("another space of the template was skipped")
	}

	// The template changes: tried again, and a new refusal is new.
	tpl.UpdatedAt = hlc.Now()
	if r.skip(space, tpl) {
		t.Fatal("skipped after the template changed")
	}
	if !r.record(space, tpl) {
		t.Fatal("a refusal of the changed template was not reported new")
	}

	// The space changes: tried again.
	space.UpdatedAt = hlc.Now()
	if r.skip(space, tpl) {
		t.Fatal("skipped after the space changed")
	}
	r.record(space, tpl)

	// Only the spaces kept (the stopped ones) stay refused: one started
	// some other way or deleted is tried again if it comes back.
	r.record(other, tpl)
	r.retain(map[string]bool{other.Id: true})
	if r.skip(space, tpl) || !r.skip(other, tpl) {
		t.Fatal("retain kept the wrong spaces")
	}
}
