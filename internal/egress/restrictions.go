package egress

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"

	"github.com/paularlott/knot/internal/database/model"
	"go.yaml.in/yaml/v4"
)

// BlockName is the top-level spec key that makes a space restricted.
const BlockName = "restrictions"

// Restrictions is a template's restrictions block. Its presence makes the
// template's spaces restricted; every option defaults to off, so
// `restrictions: {}` gives no network but the knot server, no SSH private
// key, no personal secrets, no events and no custom fields the space may
// update.
type Restrictions struct {
	Network NetworkRestrictions `yaml:"network"`
	// UserSecrets lets the space read its owner's personal secrets (Knot Pro).
	UserSecrets bool `yaml:"user_secrets"`
	// SSHKey delivers the owner's SSH private key into the space.
	SSHKey bool `yaml:"ssh_key"`
	// Events lets the space raise custom events (knot event, knot.event),
	// which can run the owner's event scripts on the server.
	Events bool `yaml:"events"`
	// UpdateCustomFields are the custom fields the space itself may read
	// and update.
	UpdateCustomFields []string `yaml:"update_custom_fields"`
}

// NetworkRestrictions is the block's network entry.
type NetworkRestrictions struct {
	// Allow is the allowlist of host:port entries the space may reach
	// through the egress proxy; empty means nothing but the knot server.
	Allow []string `yaml:"allow"`
}

// restrictionsKey matches the top-level restrictions key at the start of a
// line, in a spec whose template variables are not resolved.
var restrictionsKey = regexp.MustCompile(`(?m)^["']?restrictions["']?[ \t]*:`)

// SpecRestricted reports whether job has a top-level restrictions key.
func SpecRestricted(job string) bool { return restrictionsKey.MatchString(job) }

// PlatformSupportsNetRestriction reports whether templates on platform can
// be restricted: docker and podman on Linux (a unix socket into the
// container), Apple containers on macOS (a socket the container publishes
// to the host), KVM (vsock into a VM without a NIC), and the generic
// "container" platform, which placement only puts on a node that can run
// one of those runtimes that way.
func PlatformSupportsNetRestriction(platform string) bool {
	switch platform {
	case model.PlatformDocker, model.PlatformPodman, model.PlatformContainer, model.PlatformApple, model.PlatformKvm:
		return true
	}
	return false
}

// TemplateRestricted reports whether the template's spaces are restricted:
// its spec has a top-level restrictions key written at the start of a line.
// This plain check decides restriction everywhere; the options are read
// from the space's resolved spec (ParseRestrictions).
func TemplateRestricted(t *model.Template) bool {
	return t != nil && PlatformSupportsNetRestriction(t.Platform) && restrictionsKey.MatchString(t.Job)
}

// ParseRestrictions reads the restrictions block of a resolved container or
// KVM spec. present is false when the spec has none. Unknown keys,
// non-boolean switches and malformed allow entries are errors.
func ParseRestrictions(job string) (r *Restrictions, present bool, err error) {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(job), &root); err != nil {
		return nil, false, err
	}
	m := &root
	if m.Kind == yaml.DocumentNode && len(m.Content) > 0 {
		m = m.Content[0]
	}
	if m.Kind != yaml.MappingNode {
		return nil, false, nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == BlockName {
			r, err := decodeRestrictions(m.Content[i+1])
			return r, true, err
		}
	}
	return nil, false, nil
}

func decodeRestrictions(v *yaml.Node) (*Restrictions, error) {
	r := &Restrictions{}
	if v.Tag == "!!null" {
		return r, nil
	}
	if v.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("restrictions must be a mapping")
	}
	b, err := yaml.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(r); err != nil {
		return nil, fmt.Errorf("restrictions: %w", err)
	}
	if _, err := ParsePolicy(r.Network.Allow); err != nil {
		return nil, fmt.Errorf("restrictions network allow: %w", err)
	}
	return r, nil
}

// FieldListed reports whether the space may read and update the custom
// field name itself (update_custom_fields).
func (r *Restrictions) FieldListed(name string) bool {
	return r != nil && slices.Contains(r.UpdateCustomFields, name)
}

// Policy is the egress policy of the allow list. A nil block allows
// nothing but the knot server.
func (r *Restrictions) Policy() (*Policy, error) {
	if r == nil {
		return &Policy{}, nil
	}
	return ParsePolicy(r.Network.Allow)
}

// StartRestrictions decides, when a space starts, whether it runs
// restricted: when its template is (TemplateRestricted) or its resolved
// spec job has the block. A template that is restricted but whose resolved
// spec lost the block runs with everything off; a malformed block refuses
// the start. nil means an ordinary space.
func StartRestrictions(t *model.Template, job string) (*Restrictions, error) {
	r, present, err := ParseRestrictions(job)
	if err != nil {
		return nil, err
	}
	if !present {
		if TemplateRestricted(t) {
			return &Restrictions{}, nil
		}
		return nil, nil
	}
	return r, nil
}
