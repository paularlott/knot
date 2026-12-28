package service

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"go.yaml.in/yaml/v4"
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

// StartRefusedError is a space start refused for what the space's template
// says, not a failure of the platform: the request's fault, to report as
// such.
type StartRefusedError struct{ Reason string }

func (e *StartRefusedError) Error() string { return e.Reason }

// IsStartRefused reports whether err is, or wraps, a StartRefusedError.
func IsStartRefused(err error) bool {
	var refused *StartRefusedError
	return errors.As(err, &refused)
}

// CheckStartRestrictions refuses to start a space whose template has a
// restrictions block the space can't run with: on a platform that can't
// restrict, where it would otherwise run as an ordinary space with a
// network, or a block that, resolved for the space, is malformed. Template
// saves refuse both, but a template can also arrive by restore, cluster
// gossip, leaf sync or from a server that doesn't check, so every start is
// checked. A spec that can't be resolved or read is left to the platform,
// which fails it.
func CheckStartRestrictions(space *model.Space, template *model.Template, user *model.User) error {
	if template == nil || !egress.SpecRestricted(template.Job) {
		return nil
	}
	if !egress.PlatformSupportsNetRestriction(template.Platform) {
		return &StartRefusedError{Reason: fmt.Sprintf("the template %q has a restrictions block, but its platform (%s) cannot run restricted spaces; remove the block or use a platform that can", template.Name, template.Platform)}
	}
	if space == nil || user == nil {
		return nil
	}
	vars, _ := database.GetInstance().GetTemplateVars()
	job, err := model.ResolveVariables(template.Job, template, space, user, model.FilterVars(vars))
	if err != nil {
		return nil
	}
	var root yaml.Node
	if yaml.Unmarshal([]byte(job), &root) != nil {
		return nil
	}
	if _, _, err := egress.ParseRestrictions(job); err != nil {
		return &StartRefusedError{Reason: fmt.Sprintf("the template %q has an invalid restrictions block: %v", template.Name, err)}
	}
	return nil
}

// CheckStartAddress refuses to start a bridged KVM space that has no IP address:
// its network configuration is generated from the address at start time.
func CheckStartAddress(space *model.Space, template *model.Template) error {
	if template.IsKvmBridged() && strings.TrimSpace(space.IPAddress) == "" {
		return &StartRuleError{http.StatusLocked, "this virtual machine has no IP address set — edit the space to choose one from the template's network range before starting it", space.Name}
	}
	return nil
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
