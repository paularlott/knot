package agentlink

import (
	"net"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// In a restricted space the agent answers the port forward and tunnel
// commands with the refusal, and the CLI reports it.
func TestRestrictedForwardCommandsRefused(t *testing.T) {
	t.Setenv(netrestrictenv.DialEnvVar, "unix:/run/knot/agent.sock")
	for _, cmd := range []CommandType{CommandForwardPort, CommandStopPortForward, CommandThrottlePort, CommandStartTunnel, CommandStopTunnel} {
		client, server := net.Pipe()
		go handleCommandConnection(server)
		client.SetDeadline(time.Now().Add(5 * time.Second))
		if err := sendMsg(client, cmd, nil); err != nil {
			t.Fatal(err)
		}
		reply, err := receiveMsg(client)
		client.Close()
		if err != nil {
			t.Fatalf("command %d: %v", cmd, err)
		}
		if reply.Command != CommandLocked {
			t.Fatalf("command %d answered %d, want CommandLocked", cmd, reply.Command)
		}
		if err := lockedError(reply); err == nil || err.Error() != netrestrictenv.ForwardRefusal {
			t.Errorf("command %d: %v", cmd, err)
		}
	}
	// The note, stop, restart and methods commands, which the server
	// refuses a restricted space, get the API refusal.
	for _, cmd := range []CommandType{CommandSpaceNote, CommandSpaceStop, CommandSpaceRestart,
		CommandRegisterMethods, CommandRegisterMethodsTOML, CommandRegisterMethodsScript, CommandUnregisterMethods} {
		client, server := net.Pipe()
		go handleCommandConnection(server)
		client.SetDeadline(time.Now().Add(5 * time.Second))
		if err := sendMsg(client, cmd, nil); err != nil {
			t.Fatal(err)
		}
		reply, err := receiveMsg(client)
		client.Close()
		if err != nil {
			t.Fatalf("command %d: %v", cmd, err)
		}
		if err := lockedError(reply); reply.Command != CommandLocked || err == nil || err.Error() != netrestrictenv.APIRefusal {
			t.Errorf("command %d: answered %d, %v", cmd, reply.Command, err)
		}
	}
	// A plain locked reply is still ErrSpaceLocked.
	if err := lockedError(&CommandMsg{Command: CommandLocked, Payload: []byte{0xc0}}); err != ErrSpaceLocked {
		t.Errorf("locked reply: %v", err)
	}
}
