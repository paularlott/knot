package agent_server_test

import (
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/crypt"
)

// registeringAgent is an agent whose register response the server is part way
// through writing.
type registeringAgent struct {
	net.Conn
	first  io.Reader     // the start of the response
	served chan struct{} // closed when the server is done with the connection
}

func (a *registeringAgent) Read(b []byte) (int, error) {
	if n, err := a.first.Read(b); err == nil {
		return n, nil
	}
	return a.Conn.Read(b)
}

func startRegistering(t *testing.T, space *model.Space) *registeringAgent {
	t.Helper()
	server, conn := net.Pipe() // unbuffered: a write waits for its read
	a := &registeringAgent{Conn: conn, served: make(chan struct{})}
	go func() {
		defer close(a.served)
		agent_server.HandleAgentConnection(server)
	}()
	t.Cleanup(func() {
		conn.Close()
		<-a.served
	})

	register := msg.Register{SpaceId: space.Id, Version: build.Version, Nonce: "nonce"}
	if err := msg.WriteMessage(conn, &register); err != nil {
		t.Fatal(err)
	}
	var challenge msg.RegisterChallenge
	if err := msg.ReadMessage(conn, &challenge); err != nil {
		t.Fatal(err)
	}
	key := crypt.AgentRegistrationKey(config.GetServerConfig().EncryptionKey, space.Id)
	register.Proof = crypt.AgentRegistrationProof(key, space.Id, register.Nonce, challenge.ServerNonce)
	if err := msg.WriteMessage(conn, &register); err != nil {
		t.Fatal(err)
	}
	first := make([]byte, 4) // the size
	if _, err := io.ReadFull(conn, first); err != nil {
		t.Fatal(err)
	}
	a.first = &onceReader{first}
	return a
}

type onceReader struct{ b []byte }

func (r *onceReader) Read(b []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(b, r.b)
	r.b = r.b[n:]
	return n, nil
}

func (a *registeringAgent) finish(t *testing.T) *msg.RegisterResponse {
	t.Helper()
	var response msg.RegisterResponse
	if err := msg.ReadMessage(a, &response); err != nil {
		t.Fatal(err)
	}
	if !response.Success {
		t.Fatalf("registration refused: %s", response.Error)
	}
	return &response
}

func newRegisteringFixture(t *testing.T) *keysFixture {
	t.Helper()
	f := newKeysFixture(t)
	cfg := config.GetServerConfig()
	cfg.EncryptionKey, cfg.Zone = transferKey, "zone"
	return f
}

// What changes while an agent registers, after its register response was made,
// is sent to it once it has registered.
func TestChangesWhileAgentRegisters(t *testing.T) {
	f := newRegisteringFixture(t)
	db := database.GetInstance()
	a := startRegistering(t, f.space)

	f.space.Shell, f.space.Shares = "zsh", nil
	f.space.Jobs, f.space.JobsEnabled = []model.SpaceJob{{Name: "job", Command: "true"}}, true
	f.space.Restrictions.Active, f.space.Restrictions.Locked = true, true
	f.saveSpace(t)
	template, err := db.GetTemplate(f.space.TemplateId)
	if err != nil {
		t.Fatal(err)
	}
	template.HealthCheckType, template.HealthCheckConfig = model.HealthCheckTCP, "80"
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}

	// Each used the session's missing mux
	agent_server.PushRestrictions(f.space)
	agent_server.NotifyScriptLibsChanged("")
	f.users.UpdateSpaceSSHKeys(f.space, f.owner)
	if session := agent_server.GetSession(f.space.Id); session != nil {
		t.Fatal("an agent still registering is given as connected")
	}

	if response := a.finish(t); response.Locked || len(response.Jobs) != 0 {
		t.Fatal("the changes were made before the register response")
	}
	mux, err := yamux.Client(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	updates := make(chan any, 20)
	go func() {
		for {
			stream, err := mux.Accept()
			if err != nil {
				return
			}
			cmd, err := msg.ReadCommand(stream)
			var update any
			switch msg.CmdType(cmd) {
			case msg.CmdUpdateRestrictions:
				update = &msg.UpdateRestrictionsMessage{}
			case msg.CmdUpdateJobs:
				update = &msg.UpdateJobsMessage{}
			case msg.CmdUpdateShell:
				update = &msg.UpdateShell{}
			case msg.CmdUpdateHealthConfig:
				update = &msg.HealthConfig{}
			case msg.CmdScriptLibsChanged:
				update = &msg.ScriptLibsChanged{}
			case msg.CmdUpdateAuthorizedKeys:
				update = &msg.UpdateAuthorizedKeys{}
			}
			if err == nil && update != nil && msg.ReadMessage(stream, update) == nil {
				updates <- update
			}
			stream.Close()
		}
	}()
	(&keysAgent{t: t, mux: mux}).report(22)

	got := map[string]int{}
	timeout := time.After(5 * time.Second)
	for range 6 {
		select {
		case update := <-updates:
			switch u := update.(type) {
			case *msg.UpdateRestrictionsMessage:
				got["lock"]++
				if !u.Locked {
					t.Error("sent as not locked")
				}
			case *msg.UpdateJobsMessage:
				got["jobs"]++
				if !u.Enabled || !slices.Equal(u.Jobs, f.space.Jobs) {
					t.Errorf("sent jobs %+v", u)
				}
			case *msg.UpdateShell:
				got["shell"]++
				if u.Shell != "zsh" {
					t.Errorf("sent shell %q", u.Shell)
				}
			case *msg.HealthConfig:
				got["health"]++
				if u.HealthCheckType != model.HealthCheckTCP || u.HealthCheckConfig != "80" {
					t.Errorf("sent health check %+v", u)
				}
			case *msg.ScriptLibsChanged:
				got["libs"]++
			case *msg.UpdateAuthorizedKeys:
				got["keys"]++
				if !slices.Equal(u.SSHKeys, []string{"ssh-ed25519 owner"}) {
					t.Errorf("sent keys %v", u.SSHKeys)
				}
			}
		case <-timeout:
			t.Fatalf("the agent was sent only %v", got)
		}
	}
	if len(got) != 6 {
		t.Errorf("the agent was sent %v, want each change once", got)
	}
	select {
	case update := <-updates:
		t.Errorf("the agent was also sent %T", update)
	case <-time.After(100 * time.Millisecond):
	}
}

// A session removed while its agent registers, as when its space is deleted,
// stays removed and its connection is closed.
func TestSessionRemovedWhileAgentRegisters(t *testing.T) {
	f := newRegisteringFixture(t)
	a := startRegistering(t, f.space)
	agent_server.RemoveSession(f.space.Id)
	a.finish(t)
	a.wantClosed(t)
	if agent_server.GetSession(f.space.Id) != nil {
		t.Error("the removed session is back")
	}
}

// An agent that connects again while its last connection registers takes over.
func TestAgentRegistersTwiceAtOnce(t *testing.T) {
	f := newRegisteringFixture(t)
	first := startRegistering(t, f.space)
	second := startRegistering(t, f.space)
	first.finish(t)
	first.wantClosed(t)
	second.finish(t)
	eventually(t, "the second connection did not register", func() bool { return agent_server.GetSession(f.space.Id) != nil })
}

func (a *registeringAgent) wantClosed(t *testing.T) {
	t.Helper()
	go io.Copy(io.Discard, a.Conn)
	select {
	case <-a.served:
	case <-time.After(5 * time.Second):
		t.Error("the connection was left open")
	}
}
