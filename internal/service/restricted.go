package service

import (
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
)

// Restricted spaces. Whether a space is restricted, and what its template
// allows it, is decided here and nowhere else, and re-derived on every
// call: there is no stored flag. A space is restricted when its template
// has a top-level restrictions key (egress.TemplateRestricted); its options
// are read from the block in its resolved spec, so they may use template
// variables and custom fields. Callers that know a request or session
// arrived through the space's own channel or relay treat it as restricted
// whatever the template says now (see RestrictedOrNone).

// SpaceRestrictions returns the restrictions of the space, or nil when it
// is not restricted. A space whose template cannot be read is restricted
// with everything off.
func SpaceRestrictions(space *model.Space) *egress.Restrictions {
	if space == nil {
		return nil
	}
	template, err := database.GetInstance().GetTemplate(space.TemplateId)
	if err != nil || template == nil {
		return &egress.Restrictions{}
	}
	return RestrictionsFor(space, template)
}

// RestrictionsFor is SpaceRestrictions with the space's template already
// read.
func RestrictionsFor(space *model.Space, template *model.Template) *egress.Restrictions {
	if !egress.TemplateRestricted(template) {
		return nil
	}
	return resolvedRestrictions(space, template)
}

// RestrictedOrNone returns the space's restrictions for a request or
// session known to come from inside it through its relay or channel: the
// template's, or everything off when the template no longer restricts it
// (it was edited while the space runs; the space has no network until it
// restarts).
func RestrictedOrNone(space *model.Space) *egress.Restrictions {
	if r := SpaceRestrictions(space); r != nil {
		return r
	}
	return &egress.Restrictions{}
}

// resolvedRestrictions reads the block from the space's resolved spec; a
// block that is missing there or cannot be read gives everything off.
func resolvedRestrictions(space *model.Space, template *model.Template) *egress.Restrictions {
	db := database.GetInstance()
	user, err := db.GetUser(space.UserId)
	if err != nil || user == nil {
		return &egress.Restrictions{}
	}
	vars, _ := db.GetTemplateVars()
	job, err := model.ResolveVariables(template.Job, template, space, user, model.FilterVars(vars))
	if err != nil {
		return &egress.Restrictions{}
	}
	r, present, err := egress.ParseRestrictions(job)
	if err != nil || !present {
		return &egress.Restrictions{}
	}
	return r
}

// GivesSSHKey reports whether the owner's SSH private key may be delivered
// into the space: always for an ordinary space, only with ssh_key: true for
// a restricted one. relayed is set when the space's agent came through the
// relay, which only a restricted space's does.
func GivesSSHKey(space *model.Space, template *model.Template, relayed bool) bool {
	r := RestrictionsFor(space, template)
	if r == nil {
		return !relayed
	}
	return r.SSHKey
}
