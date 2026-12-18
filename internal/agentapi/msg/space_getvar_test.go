package msg

import (
	"errors"
	"net"
	"testing"
	"time"
)

// A refused read comes back to the agent as a ServerRefusal carrying the
// server's reason; a reply without one gives the value.
func TestSendSpaceGetVarRefusal(t *testing.T) {
	for _, c := range []struct {
		reply   SpaceGetVarResponse
		value   string
		refusal string
	}{
		{SpaceGetVarResponse{Value: "v"}, "v", ""},
		{SpaceGetVarResponse{Error: "no"}, "", "no"},
	} {
		client, server := net.Pipe()
		client.SetDeadline(time.Now().Add(5 * time.Second))
		server.SetDeadline(time.Now().Add(5 * time.Second))
		go func() {
			defer server.Close()
			if _, err := ReadCommand(server); err != nil {
				return
			}
			var req SpaceGetVar
			if ReadMessage(server, &req) != nil {
				return
			}
			WriteMessage(server, &c.reply)
		}()
		value, err := SendSpaceGetVar(client, "f")
		client.Close()
		var refusal *ServerRefusal
		if c.refusal != "" {
			if !errors.As(err, &refusal) || refusal.Message != c.refusal {
				t.Errorf("want refusal %q, got %v", c.refusal, err)
			}
		} else if err != nil || value != c.value {
			t.Errorf("got %q, %v", value, err)
		}
	}
}
