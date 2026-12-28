package command_stack

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/command/cmdutil"
	"github.com/paularlott/knot/internal/util/rest"
)

// The quota and the schedule are said in plain words, without a hint to look into the
// server logs, and other refusals with the server's own.
func TestStartError(t *testing.T) {
	for _, tt := range []struct {
		code       int
		body, want string
	}{
		{503, `space \"web\" cannot be started: outside of schedule`, `couldn't start stack "shop": space "web" cannot be started: outside of schedule`},
		{507, `compute unit quota exceeded`, `couldn't start stack "shop": it would exceed your resource quota; stop another space first`},
	} {
		if got := cmdutil.Describe(startError("start", "shop", rest.NewHTTPError(tt.code, "POST", "/", []byte(`{"error":"`+tt.body+`"}`)))); got != tt.want {
			t.Errorf("%d: %q, want %q", tt.code, got, tt.want)
		}
	}
	const locks = "the zone can't start spaces just now: a server was lost or restarted"
	if got := cmdutil.Describe(startError("restart", "shop", rest.NewHTTPError(503, "POST", "/", []byte(`{"error":"`+locks+`"}`)))); !strings.HasPrefix(got, `couldn't restart stack "shop": `+locks+` (503)`) {
		t.Errorf("no locks: %q", got)
	}
}
