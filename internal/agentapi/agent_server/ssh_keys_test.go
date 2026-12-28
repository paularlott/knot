package agent_server_test

import (
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type keysTransport struct{ service.Transport }

func (keysTransport) GetAgentEndpoints() []string                    { return nil }
func (keysTransport) GossipSpace(*model.Space)                       {}
func (keysTransport) GossipUser(*model.User)                         {}
func (keysTransport) GossipSession(*model.Session)                   {}
func (keysTransport) IsLeader() bool                                 { return false }
func (keysTransport) BroadcastEvent(*service.EventEnvelope)          {}
func (keysTransport) GossipSpaceUsageSample(*model.SpaceUsageSample) {}

// keysAgent is a connected agent that keeps the SSH keys it was last sent.
type keysAgent struct {
	t      *testing.T
	mux    *yamux.Session
	keys   chan []string
	server *agent_server.Session
}

// newKeysAgent connects an agent for the space, given the keys it has at
// registration. It has yet to report that its SSH server is up.
func newKeysAgent(t *testing.T, space *model.Space) *keysAgent {
	t.Helper()
	c1, c2 := net.Pipe()
	agent, err := yamux.Client(c2, nil)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(c1, nil)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	t.Cleanup(func() {
		server.Close()
		agent.Close()
		agent_server.WaitDone(t, "the handlers of an agent's streams", served)
	})

	a := &keysAgent{t: t, mux: agent, keys: make(chan []string, 10), server: agent_server.NewSession(space.Id, "")}
	a.server.MuxSession = server
	a.server.UserId = space.UserId
	a.server.SSHKeySources = agent_server.SSHKeySources(space)
	agent_server.AddSession(t, a.server)
	go func() {
		defer close(served)
		var handlers sync.WaitGroup
		defer handlers.Wait()
		for {
			stream, err := server.Accept()
			if err != nil {
				return
			}
			handlers.Go(func() { agent_server.HandleAgentSession(stream, a.server) })
		}
	}()
	go func() {
		for {
			stream, err := agent.Accept()
			if err != nil {
				return
			}
			var update msg.UpdateAuthorizedKeys
			if cmd, err := msg.ReadCommand(stream); err == nil && cmd == byte(msg.CmdUpdateAuthorizedKeys) && msg.ReadMessage(stream, &update) == nil {
				a.keys <- update.SSHKeys
			}
			stream.Close()
		}
	}()
	return a
}

// report sends the agent's state, as it does every two seconds.
func (a *keysAgent) report(sshPort int) {
	a.t.Helper()
	stream, err := a.mux.Open()
	if err != nil {
		a.t.Fatal(err)
	}
	defer stream.Close()
	if err := msg.WriteCommand(stream, msg.CmdUpdateState); err != nil {
		a.t.Fatal(err)
	}
	if err := msg.WriteMessage(stream, &msg.AgentState{SSHPort: sshPort, Healthy: true}); err != nil {
		a.t.Fatal(err)
	}
	var reply msg.AgentStateReply
	if err := msg.ReadMessage(stream, &reply); err != nil {
		a.t.Fatal(err)
	}
}

func (a *keysAgent) wantKeys(want ...string) {
	a.t.Helper()
	select {
	case keys := <-a.keys:
		if !slices.Equal(keys, want) {
			a.t.Errorf("agent sent %v, want %v", keys, want)
		}
	case <-time.After(2 * time.Second):
		a.t.Errorf("agent sent no keys, want %v", want)
	}
}

func (a *keysAgent) wantNone() {
	a.t.Helper()
	select {
	case keys := <-a.keys:
		a.t.Errorf("agent sent %v again", keys)
	case <-time.After(50 * time.Millisecond):
	}
}

type keysFixture struct {
	owner, ann, ben *model.User
	space           *model.Space
	users           *api_utils.ApiUtilsUsers
}

func newKeysFixture(t *testing.T) *keysFixture {
	t.Helper()
	prevConfig, prevTransport, prevUsers := config.GetServerConfig(), service.GetTransport(), service.GetUserService()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	service.SetTransport(keysTransport{})
	f := &keysFixture{users: api_utils.NewApiUtilsUsers()}
	service.SetUserService(f.users)
	t.Cleanup(func() {
		config.SetServerConfig(prevConfig)
		service.SetTransport(prevTransport)
		service.SetUserService(prevUsers)
	})

	db := database.GetInstance()
	user := func(name string) *model.User {
		u := model.NewUser(name, name+"@example.com", "password", nil, nil, "ssh-ed25519 "+name, "bash", "UTC", 0, "", 0, 0, 0)
		if err := db.SaveUser(u, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteUser(u) })
		return u
	}
	f.owner, f.ann, f.ben = user("owner"), user("ann"), user("ben")

	template := &model.Template{Id: model.NewResponse("", "", 0).Id, Name: "manual", Platform: model.PlatformManual}
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	f.space = &model.Space{Id: model.NewResponse("", "", 0).Id, Name: "web", UserId: f.owner.Id, TemplateId: template.Id, Shares: []string{f.ann.Id}, UpdatedAt: hlc.Now()}
	f.saveSpace(t)
	t.Cleanup(func() { db.DeleteSpace(f.space) })
	return f
}

func (f *keysFixture) saveSpace(t *testing.T) {
	t.Helper()
	space := *f.space
	space.SharedWithUserId = ""
	if err := database.GetInstance().SaveSpace(&space, nil); err != nil {
		t.Fatal(err)
	}
}

// Whatever changed who may use a space, and wherever, its agent has the keys
// of its owner and the people it is shared with now once it next reports.
func TestAgentSSHKeysFollowSpace(t *testing.T) {
	const owner, ann, ben = "ssh-ed25519 owner", "ssh-ed25519 ann", "ssh-ed25519 ben"
	for name, c := range map[string]struct {
		change func(f *keysFixture)
		want   []string
	}{
		"last share removed":   {func(f *keysFixture) { f.space.Shares = nil }, []string{owner}},
		"second share added":   {func(f *keysFixture) { f.space.Shares = []string{f.ann.Id, f.ben.Id} }, []string{owner, ann, ben}},
		"share swapped":        {func(f *keysFixture) { f.space.Shares = []string{f.ben.Id} }, []string{owner, ben}},
		"owner deactivated":    {func(f *keysFixture) { f.owner.Active = false }, []string{ann}},
		"person deactivated":   {func(f *keysFixture) { f.ann.Active = false }, []string{owner}},
		"person deleted":       {func(f *keysFixture) { f.ann.IsDeleted = true }, []string{owner}},
		"person's key changed": {func(f *keysFixture) { f.ann.SSHPublicKey = "ssh-ed25519 new" }, []string{owner, "ssh-ed25519 new"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeysFixture(t)
			agent := newKeysAgent(t, f.space)
			agent.report(22)
			agent.wantNone()

			c.change(f)
			f.saveSpace(t)
			for _, user := range []*model.User{f.owner, f.ann} {
				if err := database.GetInstance().SaveUser(user, nil); err != nil {
					t.Fatal(err)
				}
			}
			agent.report(22)
			agent.wantKeys(c.want...)
			agent.report(22)
			agent.wantNone()
			if agent.server.MuxSession.IsClosed() {
				t.Error("the agent's session was closed though the space has the same owner")
			}
		})
	}
}

// A share removed before the agent has said its SSH server is up, when keys
// aren't sent, isn't forgotten.
func TestAgentSSHKeysChangedBeforeFirstReport(t *testing.T) {
	f := newKeysFixture(t)
	agent := newKeysAgent(t, f.space)
	f.space.Shares = nil
	f.saveSpace(t)
	f.users.UpdateSpaceSSHKeys(f.space, f.owner)
	agent.wantNone()
	agent.report(22)
	agent.wantKeys("ssh-ed25519 owner")
}

// An update that began before a share was removed doesn't give it back.
func TestUpdateSpaceSSHKeysOlderCopy(t *testing.T) {
	f := newKeysFixture(t)
	agent := newKeysAgent(t, f.space)
	agent.server.SSHPort = 22
	older := *f.space
	f.space.Shares = nil
	f.saveSpace(t)
	f.users.UpdateSpaceSSHKeys(&older, f.ann)
	agent.wantKeys("ssh-ed25519 owner")
}
