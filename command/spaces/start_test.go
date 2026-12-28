package command_spaces

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/command/cmdutil"
	"github.com/paularlott/knot/internal/util/rest"
)

// Only the server's text for it is said to be the schedule: a 503 is also what
// a zone that can't give locks answers, and a server that is overloaded.
func TestStartError(t *testing.T) {
	const locks = "the zone can't start spaces just now: a server was lost or restarted"
	for _, tt := range []struct {
		code       int
		body, want string
	}{
		{503, `{"error":"outside of schedule"}`, `couldn't start space "web": it is outside its schedule`},
		{503, `{"error":"` + locks + `"}`, `couldn't start space "web": ` + locks + ` (503)`},
		{503, ``, `couldn't start space "web": the server is unavailable (503)`},
		{507, `{"error":"compute unit quota exceeded"}`, `couldn't start space "web": it would exceed your resource quota; stop another space first`},
		{500, `{"error":"Failed to lock space"}`, `couldn't start space "web": failed to lock space (500)`},
	} {
		got := cmdutil.Describe(startError("web", tt.code, rest.NewHTTPError(tt.code, "POST", "/api/spaces/web/start", []byte(tt.body))))
		if !strings.HasPrefix(got, tt.want) { // a hint may follow
			t.Errorf("%d %s: %q, want %q", tt.code, tt.body, got, tt.want)
		}
	}
}
