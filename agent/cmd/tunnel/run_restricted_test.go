package command_tunnel

import (
	"context"
	"testing"

	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// In a restricted space a foreground tunnel is refused with the forward
// refusal before any server is asked.
func TestForegroundTunnelRefusedInRestrictedSpace(t *testing.T) {
	t.Setenv(netrestrictenv.DialEnvVar, "unix:/run/knot/agent.sock")
	err := runForegroundTunnel(context.Background(), nil, "http", 8080, "x")
	if err == nil || err.Error() != netrestrictenv.ForwardRefusal {
		t.Fatalf("got %v, want the forward refusal", err)
	}
}
