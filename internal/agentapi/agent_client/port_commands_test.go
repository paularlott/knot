package agent_client

import (
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/portforward"
)

// A forward whose local port can't be opened is reported as failed and
// left out of the agent's forwards (the server records a restricted space's
// forward as a grant only on success); one that opens is reported running.
func TestPortForwardReportsListenFailure(t *testing.T) {
	prev := config.GetAgentConfig()
	config.SetAgentConfig(&config.AgentConfig{})
	t.Cleanup(func() { config.SetAgentConfig(prev) })
	ac := &AgentClient{serverURL: "http://127.0.0.1:1", agentToken: "t"}

	forward := func(port uint16) msg.PortForwardResponse {
		client, server := net.Pipe()
		defer client.Close()
		client.SetDeadline(time.Now().Add(5 * time.Second))
		go handlePortForwardExecution(server, msg.PortForwardRequest{LocalPort: port, RemotePort: 80, Space: "other", Force: true}, ac)
		var resp msg.PortForwardResponse
		if err := msg.ReadMessage(client, &resp); err != nil {
			t.Fatalf("no answer: %v", err)
		}
		return resp
	}

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	_, p, _ := net.SplitHostPort(busy.Addr().String())
	port, _ := strconv.Atoi(p)
	if resp := forward(uint16(port)); resp.Success || resp.Error == "" {
		t.Errorf("forward on a busy port: %+v", resp)
	}
	if portforward.IsPortForwarded(uint16(port)) {
		t.Error("failed forward left in the agent's forwards")
	}

	busy.Close()
	if resp := forward(uint16(port)); !resp.Success {
		t.Errorf("forward on a free port: %+v", resp)
	}
	if !portforward.IsPortForwarded(uint16(port)) {
		t.Error("running forward missing")
	}
	portforward.StopForward(uint16(port))
}
