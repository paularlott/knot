package agent_server

import (
	"net"
	"testing"
	"time"

	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/crypt"
)

// quietTransport gossips nothing and raises no events.
type quietTransport struct{ nopGossip }

func (quietTransport) BroadcastEvent(*service.EventEnvelope) {}
func (quietTransport) IsLeader() bool                        { return false }

// register runs an agent registration for space against the server, and
// returns the register response.
func register(t *testing.T, space *model.Space, first bool) *msg.RegisterResponse {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() { handleAgentConnection(server, false); close(done) }()
	t.Cleanup(func() {
		client.Close()
		<-done
		RemoveSession(space.Id)
	})
	client.SetDeadline(time.Now().Add(5 * time.Second))

	nonce, _ := crypt.NewAgentNonce()
	reg := msg.Register{SpaceId: space.Id, Version: build.Version, Nonce: nonce, FirstRegistration: first}
	if err := msg.WriteMessage(client, &reg); err != nil {
		t.Fatal(err)
	}
	challenge, response, err := msg.ReadRegistrationReply(client)
	if err != nil || challenge == nil {
		t.Fatalf("challenge: %v %+v", err, response)
	}
	key := crypt.AgentRegistrationKey(config.GetServerConfig().EncryptionKey, space.Id)
	reg.Proof = crypt.AgentRegistrationProof(key, space.Id, nonce, challenge.ServerNonce)
	if err := msg.WriteMessage(client, &reg); err != nil {
		t.Fatal(err)
	}
	response = &msg.RegisterResponse{}
	if err := msg.ReadMessage(client, response); err != nil {
		t.Fatal(err)
	}
	if !response.Success {
		t.Fatalf("registration refused: %q", response.Error)
	}
	return response
}

// A temporary forward ends with the agent that ran it: an agent's first
// registration since it started drops it from the space, and no agent is
// ever asked to restore one; a reconnect keeps it, since the agent still
// runs it.
func TestRegisterTemporaryForwards(t *testing.T) {
	space := restrictedFixture(t, "image: x\nrestrictions: {}\n")
	service.SetTransport(quietTransport{}) // restored by the fixture
	cfg := config.GetServerConfig()
	prevKey, prevZone := cfg.EncryptionKey, cfg.Zone
	if cfg.EncryptionKey == "" {
		cfg.EncryptionKey = "temporary-forward-test-key"
	}
	if cfg.Zone == "" {
		cfg.Zone = "temporary-forward-test"
	}
	t.Cleanup(func() { cfg.EncryptionKey, cfg.Zone = prevKey, prevZone })

	db := database.GetInstance()
	space.PortForwards = []model.PortForwardEntry{
		{LocalPort: 9000, Space: "kept", RemotePort: 80},
		{LocalPort: 9001, Space: "temp", RemotePort: 81, Temporary: true},
	}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}

	ports := func(entries []model.PortForwardEntry) []uint16 {
		var out []uint16
		for _, e := range entries {
			out = append(out, e.LocalPort)
		}
		return out
	}
	stored := func() []model.PortForwardEntry {
		s, err := db.GetSpace(space.Id)
		if err != nil {
			t.Fatal(err)
		}
		return s.PortForwards
	}

	t.Run("reconnect", func(t *testing.T) {
		resp := register(t, space, false)
		if got := ports(resp.PortForwards); len(got) != 1 || got[0] != 9000 {
			t.Errorf("agent asked to restore %v, want [9000]", got)
		}
		if got := stored(); len(got) != 2 || !got[1].Temporary {
			t.Errorf("stored %+v, want both kept", got)
		}
	})

	t.Run("first registration", func(t *testing.T) {
		resp := register(t, space, true)
		if got := ports(resp.PortForwards); len(got) != 1 || got[0] != 9000 {
			t.Errorf("agent asked to restore %v, want [9000]", got)
		}
		if got := stored(); len(got) != 1 || got[0].LocalPort != 9000 || got[0].Temporary {
			t.Errorf("stored %+v, want only the kept forward", got)
		}
	})
}
