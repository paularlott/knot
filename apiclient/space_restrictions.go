package apiclient

import (
	"context"
	"net/url"
)

// SpaceRestrictBucket is one bucket a restricted space may still reach.
// Name is as the space's owner sees it: the short name for their own
// buckets, owner--name for buckets shared with them.
type SpaceRestrictBucket struct {
	Name     string `json:"name" msgpack:"name"`
	ReadOnly bool   `json:"read_only" msgpack:"read_only"`
}

// SpaceRestrictRequest adds restrictions to a space. Restrictions only ever
// tighten: anything already restricted stays restricted. Buckets, when
// given, is an allowlist: every other bucket is dropped.
type SpaceRestrictRequest struct {
	NoSecrets bool                  `json:"no_secrets" msgpack:"no_secrets"`
	Files     string                `json:"files" msgpack:"files"` // "", "ro" or "none"
	Buckets   []SpaceRestrictBucket `json:"buckets,omitempty" msgpack:"buckets,omitempty"`
	// SetBuckets replaces the space's bucket list with Buckets (none given:
	// no buckets) rather than narrowing it. Only from outside the space.
	SetBuckets bool `json:"set_buckets,omitempty" msgpack:"set_buckets,omitempty"`
	// Lock locks the space's processes out of everything but file storage
	// and personal secrets, which their own restrictions govern, and
	// restarting or shutting the space down.
	Lock bool `json:"lock" msgpack:"lock"`
	// SecretsAllow, when given, lets the space read only personal secret
	// references under these prefixes; SecretsDeny refuses those under
	// these. Each prefix carries its source's scheme, such as op://vault/.
	// Knot Pro.
	SecretsAllow []string `json:"secrets_allow,omitempty" msgpack:"secrets_allow,omitempty"`
	SecretsDeny  []string `json:"secrets_deny,omitempty" msgpack:"secrets_deny,omitempty"`
}

// SpaceRestrictions reports what a space's own credential is restricted
// to, including what its template switches off.
type SpaceRestrictions struct {
	SpaceId    string `json:"space_id" msgpack:"space_id"`
	SpaceName  string `json:"space_name" msgpack:"space_name"`
	Restricted bool   `json:"restricted" msgpack:"restricted"`
	NoSecrets  bool   `json:"no_secrets" msgpack:"no_secrets"`
	Locked     bool   `json:"locked" msgpack:"locked"`
	Files      string `json:"files" msgpack:"files"` // "", "ro" or "none"
	// LimitBuckets is set when only the listed buckets may be reached.
	LimitBuckets      bool                  `json:"limit_buckets" msgpack:"limit_buckets"`
	Buckets           []SpaceRestrictBucket `json:"buckets" msgpack:"buckets"`
	TemplateNoFiles   bool                  `json:"template_no_files" msgpack:"template_no_files"`
	TemplateNoSecrets bool                  `json:"template_no_secrets" msgpack:"template_no_secrets"`
	// LimitSecrets is set when only references under SecretsAllow may be
	// read; references under SecretsDeny never may.
	LimitSecrets bool     `json:"limit_secrets" msgpack:"limit_secrets"`
	SecretsAllow []string `json:"secrets_allow" msgpack:"secrets_allow"`
	SecretsDeny  []string `json:"secrets_deny" msgpack:"secrets_deny"`
	// TemplateRestrictions is what the space's template allows it when the
	// template restricts it (a restrictions block), nil otherwise. It is
	// changed only by editing the template; lifting the restrictions above
	// leaves it as it is. A restricted space reaches no bucket the
	// restrictions above do not grant.
	TemplateRestrictions *SpaceTemplateRestrictions `json:"template_restrictions,omitempty" msgpack:"template_restrictions,omitempty"`
}

// SpaceTemplateRestrictions is what a restricted space's template allows it.
type SpaceTemplateRestrictions struct {
	// Allow is the network allowlist as resolved for the space; empty
	// means nothing but the knot server.
	Allow              []string `json:"allow" msgpack:"allow"`
	UserSecrets        bool     `json:"user_secrets" msgpack:"user_secrets"`
	SSHKey             bool     `json:"ssh_key" msgpack:"ssh_key"`
	Events             bool     `json:"events" msgpack:"events"`
	UpdateCustomFields []string `json:"update_custom_fields" msgpack:"update_custom_fields"`
}

// RestrictSpace adds restrictions to a space and returns them all.
func (c *ApiClient) RestrictSpace(ctx context.Context, spaceId string, request *SpaceRestrictRequest) (*SpaceRestrictions, int, error) {
	response := &SpaceRestrictions{}
	ctx, cancel := lockWork(ctx)
	defer cancel()
	code, err := c.httpClient.Post(ctx, "/api/spaces/"+url.PathEscape(spaceId)+"/restrict", request, response, 200)
	if err != nil {
		return nil, code, err
	}
	return response, code, nil
}

// GetSpaceRestrictions returns a space's restrictions.
func (c *ApiClient) GetSpaceRestrictions(ctx context.Context, spaceId string) (*SpaceRestrictions, int, error) {
	response := &SpaceRestrictions{}
	code, err := c.httpClient.Get(ctx, "/api/spaces/"+url.PathEscape(spaceId)+"/restrictions", response)
	if err != nil {
		return nil, code, err
	}
	return response, code, nil
}

// ClearSpaceRestrictions lifts all of a space's restrictions. It is refused
// from inside a space: they're lifted only from outside it.
func (c *ApiClient) ClearSpaceRestrictions(ctx context.Context, spaceId string) (*SpaceRestrictions, int, error) {
	response := &SpaceRestrictions{}
	ctx, cancel := lockWork(ctx)
	defer cancel()
	code, err := c.httpClient.Delete(ctx, "/api/spaces/"+url.PathEscape(spaceId)+"/restrictions", nil, response, 200)
	if err != nil {
		return nil, code, err
	}
	return response, code, nil
}
