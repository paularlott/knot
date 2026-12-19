package agent_server

import (
	"fmt"
	"sync"

	"github.com/paularlott/knot/internal/database/model"
)

// startRefusals remembers the spaces whose scheduled start was refused
// (service.IsStartRefused), so the schedule doesn't try them again every
// minute: a refusal comes from the template's restrictions block, resolved
// for the space, and holds until the template or the space changes.
type startRefusals struct {
	mu      sync.Mutex
	refused map[string]string // space id to the version refused
}

// refusalVersion identifies what a refusal was decided on: the template's
// and the space's update times.
func refusalVersion(space *model.Space, template *model.Template) string {
	return fmt.Sprintf("%v/%v", template.UpdatedAt, space.UpdatedAt)
}

// skip reports whether the space's start was refused for this version of
// its template and space.
func (r *startRefusals) skip(space *model.Space, template *model.Template) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.refused[space.Id]
	return ok && v == refusalVersion(space, template)
}

// record remembers the space's start was refused for this version; it
// reports whether that is new, so the refusal is logged once per version.
func (r *startRefusals) record(space *model.Space, template *model.Template) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refused == nil {
		r.refused = map[string]string{}
	}
	v := refusalVersion(space, template)
	if r.refused[space.Id] == v {
		return false
	}
	r.refused[space.Id] = v
	return true
}

// retain drops the refusals of spaces not in keep: the schedule keeps the
// stopped spaces, so one started some other way or deleted is forgotten.
func (r *startRefusals) retain(keep map[string]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id := range r.refused {
		if !keep[id] {
			delete(r.refused, id)
		}
	}
}

// scheduledStartRefusals is the schedule's memory of refused starts.
var scheduledStartRefusals startRefusals
