package agent_server_test

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/agentapi/agent_client"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/methods"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/crypt"
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

// tokenUser returns who the API takes a request with the token to be from, ""
// if it is refused.
func tokenUser(token string) string {
	var userId string
	r := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	middleware.ApiAuth(func(_ http.ResponseWriter, r *http.Request) {
		userId = r.Context().Value("user").(*model.User).Id
	})(httptest.NewRecorder(), r)
	return userId
}

const (
	transferKey     = "0123456789abcdef0123456789abcdef"
	transferSpaceId = "01a29dfa-28f9-7c6f-b3af-7fef04b842de"
)

// Set once, as an agent goes on trying to connect after its test ends.
var setTransferAgentConfig = sync.OnceFunc(func() {
	config.SetAgentConfig(&config.AgentConfig{RegistrationKey: crypt.AgentRegistrationKey(transferKey, transferSpaceId)})
})

// The agent of a manual space stays connected while it is transferred. By
// itself it registers again as the new owner's, on whichever server it is
// connected to, and nothing it holds is the old owner's after.
func TestTransferredSpaceAgentRegistersAgain(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newKeysFixture(t)
	const key = transferKey
	cfg := config.GetServerConfig()
	cfg.EncryptionKey, cfg.Zone, cfg.URL = key, "zone", "http://127.0.0.1:1"
	prevHasUsers := middleware.HasUsers
	middleware.HasUsers = true
	f.space.Id, f.space.Name = transferSpaceId, "transferred"
	f.saveSpace(t)
	setTransferAgentConfig()

	cert, err := crypt.AgentTLSCert(key)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go agent_server.HandleAgentConnection(conn)
		}
	}()

	agent := agent_client.NewAgentClient(listener.Addr().String(), f.space.Id)
	agent.ConnectAndServe()
	t.Cleanup(func() {
		listener.Close()
		agent_server.RemoveSession(f.space.Id)
		time.Sleep(100 * time.Millisecond) // the session's goroutines end
		middleware.HasUsers = prevHasUsers
	})
	eventually(t, "the agent did not connect", agent.HasLiveServerConnection)

	before := agent_server.GetSession(f.space.Id)
	if before.UserId != f.owner.Id || before.Username != "owner" {
		t.Fatalf("session is of %s", before.Username)
	}
	oldTokens := []string{agent.GetAgentToken(), agent.GetAgentCliToken()}
	registration := &methods.Registration{Methods: []methods.MethodDefinition{{Name: "web.run", MCPTool: true}}}
	if err := methods.DefaultRegistry().Register(f.space, f.owner, registration); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { methods.DefaultRegistry().UnregisterSpace(f.space.Id) })
	service.GetEventDispatcher().RegisterSubscriptions(f.space.Id, f.owner.Id, registration.Methods)
	for _, token := range oldTokens {
		if got := tokenUser(token); got != f.owner.Id {
			t.Fatalf("token is of %q before the transfer, want the owner", got)
		}
	}

	// As saved by a transfer, on this server or another
	space, err := database.GetInstance().GetSpace(f.space.Id)
	if err != nil {
		t.Fatal(err)
	}
	space.UserId = f.ben.Id
	if err := database.GetInstance().SaveSpace(space, []string{"UserId"}); err != nil {
		t.Fatal(err)
	}
	for _, token := range oldTokens {
		if got := tokenUser(token); got != "" {
			t.Errorf("an old token still works after the transfer, as %s", got)
		}
	}

	eventually(t, "the agent did not register again as the new owner's", func() bool {
		session := agent_server.GetSession(f.space.Id)
		return session != nil && session != before && session.UserId == f.ben.Id && session.Username == "ben"
	})
	eventually(t, "the agent did not take the new owner's tokens", func() bool {
		return tokenUser(agent.GetAgentToken()) == f.ben.Id && tokenUser(agent.GetAgentCliToken()) == f.ben.Id
	})
	if listed := methods.DefaultRegistry().List(f.owner); len(listed) != 0 {
		t.Errorf("the old owner still has the space's methods: %v", listed)
	}
	after := agent_server.GetSession(f.space.Id)
	time.Sleep(2500 * time.Millisecond) // past the next report
	if agent_server.GetSession(f.space.Id) != after {
		t.Error("the agent was disconnected again")
	}
}
