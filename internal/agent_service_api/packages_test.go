package agent_service_api

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/paularlott/knot/internal/agentapi/agent_client"
)

// A process in a space learns from the agent which space it is in.
func TestConnectGivesSpaceId(t *testing.T) {
	prev := agentClient
	t.Cleanup(func() { agentClient = prev })
	agentClient = agent_client.NewAgentClient("", "space-1")

	rec := httptest.NewRecorder()
	handleConnect(rec, httptest.NewRequest("GET", "/connect", nil))
	var info map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("%s: %v", rec.Body, err)
	}
	if info["space_id"] != "space-1" {
		t.Errorf("connect gave %v", info)
	}
	for _, key := range []string{"server", "token"} {
		if _, ok := info[key]; !ok {
			t.Errorf("connect gave no %s: %v", key, info)
		}
	}
}
