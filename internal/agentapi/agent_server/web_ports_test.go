package agent_server_test

import (
	"maps"
	"testing"

	"github.com/paularlott/knot/internal/agentapi/msg"
)

// The agent's web ports become host names, so one that isn't a port number,
// which could name another host, is dropped.
func TestWebPortsThatAreNotPortsAreDropped(t *testing.T) {
	agent := newKeysAgent(t, newKeysFixture(t).space)
	stream, err := agent.mux.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := msg.WriteCommand(stream, msg.CmdUpdateState); err != nil {
		t.Fatal(err)
	}
	if err := msg.WriteMessage(stream, &msg.AgentState{Healthy: true, HttpPorts: map[string]string{
		"8080": "web", "65535": "last",
		"x.evil.example/": "a", "80@evil.example": "b", "": "c", "0": "d", "65536": "e", "+80": "f", "80 ": "g",
	}}); err != nil {
		t.Fatal(err)
	}
	var reply msg.AgentStateReply
	if err := msg.ReadMessage(stream, &reply); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"8080": "web", "65535": "last"}; !maps.Equal(agent.server.HttpPorts, want) {
		t.Errorf("web ports = %v, want %v", agent.server.HttpPorts, want)
	}
}
