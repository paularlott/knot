package service

import (
	"fmt"
	"sync"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// StartRefusals remembers the spaces whose automatic start was refused
// (IsStartRefused), so a loop that starts spaces (the schedule, Knot Pro's
// failed-node migration) doesn't try them again every pass: a refusal comes
// from the template's restrictions block, resolved for the space with the
// template variables, and holds until the template, the space or the
// variables change. The zero value is ready to use.
type StartRefusals struct {
	mu      sync.Mutex
	refused map[string]string // space id to the version refused
}

// TemplateVarsVersion identifies the current template variables, which a
// restrictions block can refer to: their count and latest update time, so
// an added, changed or removed variable changes it. Call it once per pass
// and give the result to Skip and Record.
func TemplateVarsVersion() string {
	vars, err := database.GetInstance().GetTemplateVars()
	if err != nil {
		return "error"
	}
	var latest hlc.Timestamp
	for _, v := range vars {
		if v.UpdatedAt > latest {
			latest = v.UpdatedAt
		}
	}
	return fmt.Sprintf("%d@%v", len(vars), latest)
}

// refusalVersion identifies what a refusal was decided on: the template's
// and the space's update times and the template variables' version.
func refusalVersion(space *model.Space, template *model.Template, varsVersion string) string {
	return fmt.Sprintf("%v/%v/%s", template.UpdatedAt, space.UpdatedAt, varsVersion)
}

// Skip reports whether the space's start was refused for this version of
// its template, the space and the template variables.
func (r *StartRefusals) Skip(space *model.Space, template *model.Template, varsVersion string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.refused[space.Id]
	return ok && v == refusalVersion(space, template, varsVersion)
}

// Record remembers the space's start was refused for this version; it
// reports whether that is new, so the refusal is logged once per version.
func (r *StartRefusals) Record(space *model.Space, template *model.Template, varsVersion string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refused == nil {
		r.refused = map[string]string{}
	}
	v := refusalVersion(space, template, varsVersion)
	if r.refused[space.Id] == v {
		return false
	}
	r.refused[space.Id] = v
	return true
}

// Forget drops the space's refusal, as when it was started some other way.
func (r *StartRefusals) Forget(spaceId string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.refused, spaceId)
}

// Retain drops the refusals of spaces not in keep: a loop keeps the spaces
// it may still start, so one started some other way or deleted is
// forgotten.
func (r *StartRefusals) Retain(keep map[string]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id := range r.refused {
		if !keep[id] {
			delete(r.refused, id)
		}
	}
}
