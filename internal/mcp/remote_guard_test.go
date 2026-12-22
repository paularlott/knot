package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/netguard"
)

// A user's MCP server, and where its tokens come from, can be anywhere but a
// cloud provider's metadata service, and the user is told so.
func TestUserServerRefusesMetadataServices(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{})
	t.Cleanup(func() { config.SetServerConfig(prev) })

	const metadata = "http://169.254.169.254/latest/meta-data/"
	tokens := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, metadata, http.StatusTemporaryRedirect)
		case "/token":
			tokens++
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"access_token":"new","token_type":"Bearer"}`))
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer srv.Close()

	list := func(url, tokenURL string) string {
		server := model.NewMCPServer("guarded", "someone", "someone")
		server.Id, server.URL = uuid.NewString(), url
		if tokenURL != "" {
			server.AuthType, server.OAuthTokenURL, server.OAuthRefreshToken = "oauth2", tokenURL, "refresh"
		}
		_, err := ListRemoteServerTools(server)
		remoteManager.mu.Lock()
		remoteManager.drop(server.Id)
		remoteManager.mu.Unlock()
		if err == nil {
			t.Fatalf("%s: no error", url)
		}
		return err.Error()
	}

	for name, got := range map[string]string{
		"the server":            list(metadata, ""),
		"a redirect":            list(srv.URL+"/redirect", ""),
		"the token URL":         list(srv.URL, metadata),
		"a token URL redirects": list(srv.URL, srv.URL+"/redirect"),
	} {
		if !strings.Contains(got, netguard.ErrNotAllowed.Error()) {
			t.Errorf("%s: %s", name, got)
		}
	}
	if got := list(srv.URL, srv.URL+"/token"); !strings.Contains(got, "418") || tokens == 0 {
		t.Errorf("a private address: %s, after %d tokens", got, tokens)
	}
}
