package command_restrict

import (
	"testing"

	"github.com/paularlott/knot/apiclient"
)

func TestFormatTemplateRestrictions(t *testing.T) {
	if got := formatTemplateRestrictions(nil, true); got != "" {
		t.Errorf("unrestricted template: %q", got)
	}

	full := &apiclient.SpaceTemplateRestrictions{
		Allow:              []string{"github.com:443", "*.npmjs.org:443"},
		SSHKey:             true,
		UserSecrets:        true,
		Events:             true,
		UpdateCustomFields: []string{"status", "branch"},
	}
	want := `Template:    restricted, no knot API from inside
  Network:   the knot server and:
    github.com:443
    *.npmjs.org:443
  SSH key:   allowed
  Secrets:   allowed
  Events:    allowed
  Fields:    may update status, branch
`
	if got := formatTemplateRestrictions(full, true); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	want = `Template:    restricted, no knot API from inside
  Network:   the knot server only
  SSH key:   off
  Events:    off
  Fields:    none it may update
`
	if got := formatTemplateRestrictions(&apiclient.SpaceTemplateRestrictions{}, false); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
