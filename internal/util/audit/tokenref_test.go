package audit

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

// The audit log names a token by the start of its id, never the whole
// bearer secret.
func TestTokenRef(t *testing.T) {
	id := model.TokenPrefix + "abcdef0123456789secret"
	got := TokenRef(id)
	if got != model.TokenPrefix+"abcdef…" {
		t.Fatalf("TokenRef = %q", got)
	}
	if strings.Contains(got, "secret") {
		t.Fatalf("TokenRef leaks the secret: %q", got)
	}
	if got := TokenRef(model.TokenPrefix + "abc"); got != "…" {
		t.Fatalf("short id: TokenRef = %q, want …", got)
	}
}
