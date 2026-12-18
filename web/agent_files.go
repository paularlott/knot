package web

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/paularlott/knot/internal/config"
)

// AgentZip returns the agent archive served at /agents/<name>, from the
// configured agent path when set, else the copy embedded in the server.
// Restricted spaces cannot download the agent, so the container drivers copy
// it in from here.
func AgentZip(name string) ([]byte, error) {
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return nil, fmt.Errorf("invalid agent file name %q", name)
	}
	if cfg := config.GetServerConfig(); cfg != nil && cfg.AgentPath != "" {
		return os.ReadFile(filepath.Join(cfg.AgentPath, name))
	}
	return agentFiles.ReadFile("agents/" + name)
}
