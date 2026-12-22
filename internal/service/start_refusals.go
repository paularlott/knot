package service

import (
	"fmt"
	"sync"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// StartRefusals remembers the spaces whose automatic start was refused
// (IsStartRefused), so a loop that starts spaces (the schedule, the pool
// sweep, Knot Pro's failed-node migration) doesn't try them again every
// pass: a refusal comes from the template's restrictions block, resolved for
// the space with the template variables, its owner's details (.user.*) and,
// for a space in a stack, its siblings (.stack.*, BuildStackVariableData), and
// holds until the template, the space, the variables, the owner or a sibling
// change. The zero value is ready to use.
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

// stackVersion identifies the space's stack siblings, whose fields a job
// spec can refer to (${{ .stack.<key>.custom.<field> }} and the like, see
// BuildStackVariableData): the count and latest update time of the spaces
// of the same stack and owner, found as the resolver finds them, so a
// sibling added, removed or changed (a custom field set moves its
// UpdatedAt) changes it. "" for a space not in a stack.
func stackVersion(space *model.Space) string {
	if space.Stack == "" {
		return ""
	}
	spaces, err := database.GetInstance().GetSpacesForUser(space.UserId)
	if err != nil {
		return "error"
	}
	count := 0
	var latest hlc.Timestamp
	for _, s := range spaces {
		if s == nil || s.IsDeleted || s.Stack != space.Stack {
			continue
		}
		count++
		if s.UpdatedAt > latest {
			latest = s.UpdatedAt
		}
	}
	return fmt.Sprintf("%d@%v", count, latest)
}

// ownerVersion identifies the space's owner, whose details a job spec can
// refer to (${{ .user.email }} and the like, see model.ResolveVariables).
func ownerVersion(space *model.Space) string {
	owner, err := database.GetInstance().GetUser(space.UserId)
	if err != nil || owner == nil {
		return "error"
	}
	return fmt.Sprint(owner.UpdatedAt)
}

// refusalVersion identifies what a refusal was decided on: the template's
// and the space's update times, the template variables' version, the owner's
// (ownerVersion) and, for a space in a stack, its siblings' version
// (stackVersion). It reads the database, so it is only built for a space
// refused before (Skip) or being refused (Record), never for every space.
func refusalVersion(space *model.Space, template *model.Template, varsVersion string) string {
	return fmt.Sprintf("%v/%v/%s/%s/%s", template.UpdatedAt, space.UpdatedAt, varsVersion, ownerVersion(space), stackVersion(space))
}

// Skip reports whether the space's start was refused for this version of
// its template, the space, the template variables, its owner and its stack
// siblings.
func (r *StartRefusals) Skip(space *model.Space, template *model.Template, varsVersion string) bool {
	r.mu.Lock()
	v, ok := r.refused[space.Id]
	r.mu.Unlock()
	return ok && v == refusalVersion(space, template, varsVersion)
}

// Record remembers the space's start was refused for this version; it
// reports whether that is new, so the refusal is logged once per version.
func (r *StartRefusals) Record(space *model.Space, template *model.Template, varsVersion string) bool {
	v := refusalVersion(space, template, varsVersion)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refused == nil {
		r.refused = map[string]string{}
	}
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
