package agent_client

import (
	"testing"

	"github.com/paularlott/scriptling"
)

// Scripts run after a space is transferred don't use an environment that calls
// the server with the old owner's token, whether idle or in use at the time.
func TestScriptPoolNewOwner(t *testing.T) {
	prev := agentClient
	agentClient = NewAgentClient("127.0.0.1:1", "space-1")
	t.Cleanup(func() { agentClient = prev })
	agentClient.serverURL, agentClient.agentToken = "http://127.0.0.1:1", "old"
	pool := &envPool{maxIdle: 5, inUse: make(map[*scriptling.Scriptling]string)}

	acquire := func() (*scriptling.Scriptling, func()) {
		t.Helper()
		env, cleanup, err := pool.Acquire()
		if err != nil {
			t.Fatal(err)
		}
		return env, cleanup
	}
	idle, idleCleanup := acquire()
	inUse, inUseCleanup := acquire()
	pool.Release(idle, idleCleanup)
	if env, cleanup := acquire(); env != idle {
		t.Error("an environment isn't used again")
	} else {
		pool.Release(env, cleanup)
	}

	agentClient.agentToken = "new"
	pool.Release(inUse, inUseCleanup)
	if env, _ := acquire(); env == idle || env == inUse {
		t.Error("the old owner's environment is used again")
	}
}
