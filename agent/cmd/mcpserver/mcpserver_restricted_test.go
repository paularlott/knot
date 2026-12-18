package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// In a restricted space knot mcp is refused with the API refusal before any
// server is resolved or asked.
func TestServeMCPRefusedInRestrictedSpace(t *testing.T) {
	t.Setenv(netrestrictenv.DialEnvVar, "unix:/run/knot/agent.sock")
	err := serveMCP(context.Background(), nil)
	if err == nil || err.Error() != netrestrictenv.APIRefusal {
		t.Fatalf("got %v, want the API refusal", err)
	}
}

// The refusal goes to stderr with a non-zero exit, and nothing reaches
// stdout, the MCP protocol stream of whoever started it.
func TestMcpCmdRefusalOnStderr(t *testing.T) {
	if os.Getenv("KNOT_TEST_MCP_REFUSAL_CHILD") == "1" {
		McpCmd.Run(context.Background(), McpCmd)
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMcpCmdRefusalOnStderr$")
	cmd.Env = append(os.Environ(), "KNOT_TEST_MCP_REFUSAL_CHILD=1", netrestrictenv.DialEnvVar+"=unix:/run/knot/agent.sock")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("exit: %v, want status 1", err)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout: %q, want nothing", stdout.String())
	}
	if got := strings.TrimSpace(stderr.String()); got != "Error: "+netrestrictenv.APIRefusal {
		t.Errorf("stderr: %q", got)
	}
}
