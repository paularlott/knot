package middleware

import (
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

func TestTokenScopeAllows(t *testing.T) {
	cases := []struct {
		name   string
		scopes []string
		path   string
		want   bool
	}{
		// Tunnels scope: the tunnel websockets and the tunnel API.
		{"tunnels web tunnel", []string{model.ScopeTunnels}, "/tunnel/server/myapp", true},
		{"tunnels port tunnel", []string{model.ScopeTunnels}, "/tunnel/spaces/web/8080", true},
		{"tunnels api list", []string{model.ScopeTunnels}, "/api/tunnels", true},
		{"tunnels api server info", []string{model.ScopeTunnels}, "/api/tunnels/server-info", true},
		{"tunnels api delete", []string{model.ScopeTunnels}, "/api/tunnels/myapp", true},
		{"tunnels denies spaces", []string{model.ScopeTunnels}, "/api/spaces", false},
		{"tunnels denies methods", []string{model.ScopeTunnels}, "/api/methods/call", false},
		{"tunnels denies mcp", []string{model.ScopeTunnels}, "/mcp", false},
		{"tunnels denies near-miss tunnel path", []string{model.ScopeTunnels}, "/api/tunnels-extra", false},
		{"tunnels denies users list", []string{model.ScopeTunnels}, "/api/users", false},

		// Files scope: the files API only.
		{"files buckets", []string{model.ScopeFiles}, "/api/files/buckets", true},
		{"files objects", []string{model.ScopeFiles}, "/api/files/objects/cfg/a/b.toml", true},
		{"files denies spaces", []string{model.ScopeFiles}, "/api/spaces", false},
		{"files denies near-miss path", []string{model.ScopeFiles}, "/api/filesystem", false},
		{"files events", []string{model.ScopeFiles}, "/api/events", true},
		{"files denies emitting events", []string{model.ScopeFiles}, "/api/events/emit", false},
		{"tunnels denies events", []string{model.ScopeTunnels}, "/api/events", false},
		{"tunnels denies files", []string{model.ScopeTunnels}, "/api/files/buckets", false},

		// Every scoped token can read its own identity: the tunnel client
		// needs the username to build tunnel URLs.
		{"tunnels allows whoami", []string{model.ScopeTunnels}, "/api/users/whoami", true},
		{"methods allows whoami", []string{model.ScopeMethods}, "/api/users/whoami", true},
		{"mcp allows whoami", []string{model.ScopeMCP}, "/api/users/whoami", true},
		// ...but the exact match must not open the credential writes or
		// reads beneath the whoami path.
		{"tunnels denies whoami ssh write", []string{model.ScopeTunnels}, "/api/users/whoami/ssh-public-key", false},
		{"tunnels denies whoami ssh private write", []string{model.ScopeTunnels}, "/api/users/whoami/ssh-private-key", false},

		// The pre-existing scopes keep their shape.
		{"methods allows", []string{model.ScopeMethods}, "/api/methods/list", true},
		{"methods denies tunnels", []string{model.ScopeMethods}, "/tunnel/server/myapp", false},
		{"mcp allows", []string{model.ScopeMCP}, "/mcp", true},
		{"mcp denies api", []string{model.ScopeMCP}, "/api/spaces", false},

		// Combined scopes union.
		{"combined tunnels and methods", []string{model.ScopeTunnels, model.ScopeMethods}, "/api/methods/call", true},
		{"combined still denies the rest", []string{model.ScopeTunnels, model.ScopeMethods}, "/api/spaces", false},

		// Unknown scopes cover nothing.
		{"unknown scope allows nothing", []string{"everything"}, "/api/spaces", false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := tokenScopeAllows(c.scopes, c.path); got != c.want {
				t.Fatalf("tokenScopeAllows(%v, %q) = %v, want %v", c.scopes, c.path, got, c.want)
			}
		})
	}
}

func TestTunnelsScopeIsKnown(t *testing.T) {
	if !model.IsKnownTokenScope(model.ScopeTunnels) {
		t.Fatal("tunnels must be a known token scope so the create/edit API accepts it")
	}
	// Every scope the middleware can enforce must be known to the model —
	// an enforced-but-unknowable scope could never be granted.
	for scope := range tokenScopeAllowedPaths {
		if !model.IsKnownTokenScope(scope) {
			t.Fatalf("middleware enforces unknown scope %q", scope)
		}
	}
}
