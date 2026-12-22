package agent_client

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// addAskTestServer adds a connected server to the client and returns the
// agent's side of its session.
func addAskTestServer(t *testing.T, c *AgentClient, address string) *yamux.Session {
	t.Helper()
	session, _ := newTestMuxPair(t)
	s := NewAgentServer(address, "space-1", c)
	s.muxSession = session

	c.serverListMutex.Lock()
	c.serverList[address] = s
	c.serverListMutex.Unlock()
	return session
}

// TestAskServersDoesNotHoldServerListLock checks the server list can be
// written while a server is taking its time to answer.
func TestAskServersDoesNotHoldServerListLock(t *testing.T) {
	c := NewAgentClient("one.example.com:443", "space-1")
	addAskTestServer(t, c, "one.example.com:443")

	asking := make(chan struct{})
	answer := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- c.AskServers(func(net.Conn) (bool, error) {
			close(asking)
			<-answer
			return true, nil
		})
	}()
	<-asking

	locked := make(chan struct{})
	go func() {
		c.serverListMutex.Lock()
		c.serverListMutex.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Error("serverListMutex is held while a server is being asked")
	}

	close(answer)
	if err := <-result; err != nil {
		t.Errorf("AskServers: %v", err)
	}
}

// TestAskServersErrorsNameTheAddress closes both sessions while the first
// server is asked, so one server fails in ask and the other as its stream is
// opened. Either may be first, as the server list is a map.
func TestAskServersErrorsNameTheAddress(t *testing.T) {
	const one, two = "one.example.com:443", "two.example.com:443"
	c := NewAgentClient(one, "space-1")
	sessions := []*yamux.Session{addAskTestServer(t, c, one), addAskTestServer(t, c, two)}

	asked := 0
	err := c.AskServers(func(net.Conn) (bool, error) {
		asked++
		for _, session := range sessions {
			session.Close()
		}
		return false, errors.New("no answer")
	})
	if err == nil {
		t.Fatal("expected an error when no server answers")
	}
	if asked != 1 {
		t.Errorf("asked %d servers, want 1", asked)
	}

	failures := func(asked, closed string) string {
		return strings.Join([]string{
			"request to " + asked + ": no answer",
			"open stream to " + closed + ": " + yamux.ErrSessionShutdown.Error(),
		}, "\n")
	}
	if got := err.Error(); got != failures(one, two) && got != failures(two, one) {
		t.Errorf("unexpected error: %s", got)
	}
}
