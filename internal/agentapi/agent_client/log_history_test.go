package agent_client

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/agentapi/msg"
)

// newLogClient returns a client whose log goes to the servers added to it.
func newLogClient(t *testing.T) *AgentClient {
	c := NewAgentClient("first.example.com:443", "space-1")
	go c.initLogMessages()
	t.Cleanup(c.Shutdown)
	return c
}

// addLogServer adds a server as reportState does when it finds one, and
// connects it. It returns the server's end.
func addLogServer(t *testing.T, c *AgentClient, address string) (*agentServer, *yamux.Session) {
	t.Helper()
	c.serverListMutex.Lock()
	s := NewAgentServer(address, "space-1", c)
	c.serverList[address] = s
	c.serverListMutex.Unlock()
	return s, connectLogServer(t, s)
}

func connectLogServer(t *testing.T, s *agentServer) *yamux.Session {
	t.Helper()
	muxClient, muxServer := newTestMuxPair(t)
	s.setMux(muxClient)
	return muxServer
}

// readLog reads the log a server is sent, up to the line last.
func readLog(t *testing.T, mux *yamux.Session, last string) []string {
	t.Helper()
	type accepted struct {
		stream *yamux.Stream
		err    error
	}
	streams := make(chan accepted, 1)
	go func() {
		stream, err := mux.AcceptStream()
		streams <- accepted{stream, err}
	}()
	var a accepted
	select {
	case a = <-streams:
	case <-time.After(10 * time.Second):
		t.Fatalf("no log came, want it up to %q", last)
	}
	if a.err != nil {
		t.Fatal(a.err)
	}
	var lines []string
	for {
		a.stream.SetReadDeadline(time.Now().Add(10 * time.Second))
		if cmd, err := msg.ReadCommand(a.stream); err != nil || cmd != byte(msg.CmdLogMessage) {
			t.Fatalf("waiting for %q after %d lines: command %d, %v", last, len(lines), cmd, err)
		}
		var m msg.LogMessage
		if err := msg.ReadMessage(a.stream, &m); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, m.Message)
		if m.Message == last {
			return lines
		}
	}
}

func wantLog(t *testing.T, what string, got []string, from, to int) {
	t.Helper()
	var want []string
	for i := from; i <= to; i++ {
		want = append(want, fmt.Sprintf("line-%d", i))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s got %d lines, want line-%d to line-%d once and in order:\n%s", what, len(got), from, to, strings.Join(got, "\n"))
	}
}

func logLines(c *AgentClient, from, to int) {
	for i := from; i <= to; i++ {
		c.SendLogMessage("test", msg.LogLevelInfo, fmt.Sprintf("line-%d", i))
	}
}

// A server found while the space is writing its log has all of it, as the first
// server has: each line once and in order.
func TestServerAddedLateGetsWholeLog(t *testing.T) {
	c := newLogClient(t)
	_, first := addLogServer(t, c, "first.example.com:443")

	const total = 600
	go func() {
		for i := 1; i <= total; i++ {
			logLines(c, i, i)
			time.Sleep(200 * time.Microsecond)
		}
	}()

	late := map[string]*yamux.Session{}
	for i := range 5 {
		time.Sleep(15 * time.Millisecond)
		address := fmt.Sprintf("late-%d.example.com:443", i)
		_, late[address] = addLogServer(t, c, address)
	}
	last := fmt.Sprintf("line-%d", total)
	wantLog(t, "the first server", readLog(t, first, last), 1, total)
	for address, mux := range late {
		wantLog(t, address, readLog(t, mux, last), 1, total)
	}
}

// A server that had lines of the log isn't sent them again, whether the agent
// connects to it again or gives up on it and finds it later. One that never
// had any gets them however often the agent gave up on it.
func TestLogIsNotSentTwice(t *testing.T) {
	c := newLogClient(t)
	s, mux := addLogServer(t, c, "first.example.com:443")
	s.aliases["alias.example.com:443"] = true
	logLines(c, 1, 3)
	wantLog(t, "the server", readLog(t, mux, "line-3"), 1, 3)

	s.teardownConnections()
	logLines(c, 4, 5)
	wantLog(t, "the server, connected again,", readLog(t, connectLogServer(t, s), "line-5"), 4, 5)

	giveUp := func(s *agentServer) {
		c.serverListMutex.Lock()
		s.teardownConnectionsLocked()
		s.abandonLocked()
		c.serverListMutex.Unlock()
	}
	giveUp(s)
	for i, address := range []string{"first.example.com:443", "alias.example.com:443"} {
		s, mux := addLogServer(t, c, address)
		logLines(c, 6+i, 6+i)
		wantLog(t, "the server, found again as "+address+",", readLog(t, mux, fmt.Sprintf("line-%d", 6+i)), 6+i, 6+i)
		giveUp(s)
	}

	c.serverListMutex.Lock()
	never := NewAgentServer("never.example.com:443", "space-1", c)
	c.serverList[never.address] = never
	c.serverListMutex.Unlock()
	giveUp(never)
	_, mux = addLogServer(t, c, never.address)
	wantLog(t, "a server first reached at the second try", readLog(t, mux, "line-7"), 1, 7)
}

func TestLogHistoryIsBounded(t *testing.T) {
	c := NewAgentClient("first.example.com:443", "space-1")
	keep := func(m *msg.LogMessage) {
		c.keepLogMessage(m)
		size := 0
		for _, m := range c.logHistory {
			size += logMessageBytes(m)
		}
		if size != c.logHistoryBytes {
			t.Fatalf("%d bytes are counted, want %d", c.logHistoryBytes, size)
		}
	}
	newest := func() string { return c.logHistory[len(c.logHistory)-1].Message }

	for i := 1; i <= logHistoryLimit+10; i++ {
		keep(&msg.LogMessage{Message: fmt.Sprintf("line-%d", i)})
	}
	if n, first := len(c.logHistory), c.logHistory[0].Message; n != logHistoryLimit || first != "line-11" {
		t.Errorf("%d lines are kept from %s, want %d from line-11", n, first, logHistoryLimit)
	}

	for i := range 50 {
		keep(&msg.LogMessage{Message: strings.Repeat("x", 100<<10), Fields: map[string]string{"n": fmt.Sprint(i)}})
	}
	if n := len(c.logHistory); n != 10 || c.logHistoryBytes > logHistoryMaxBytes {
		t.Errorf("%d lines of 100 KiB are kept, want 10", n)
	}

	keep(&msg.LogMessage{Message: strings.Repeat("y", msg.MaxLogText)})
	if len(c.logHistory) != 1 {
		t.Errorf("%d lines are kept with one as large as the limit, want only that", len(c.logHistory))
	}
	keep(&msg.LogMessage{Message: "after"})
	if len(c.logHistory) != 1 || newest() != "after" {
		t.Errorf("%d lines are kept after it, want the newest only", len(c.logHistory))
	}
}

// A server that takes no more of its log, and one that can't be reached, hold up
// neither the others' log nor the agent.
func TestStuckServerDoesNotHoldUpLog(t *testing.T) {
	c := newLogClient(t)
	_, first := addLogServer(t, c, "first.example.com:443")
	// More than a stream takes before the other end reads
	for range 8 {
		c.SendLogMessage("test", msg.LogLevelInfo, strings.Repeat("x", 100<<10))
	}
	logLines(c, 1, 1)
	readLog(t, first, "line-1")

	_, stuckMux := addLogServer(t, c, "stuck.example.com:443")
	c.serverListMutex.Lock()
	dead := NewAgentServer("dead.example.com:443", "space-1", c)
	c.serverList[dead.address] = dead
	c.serverListMutex.Unlock()
	time.Sleep(2 * logRetryInterval) // it is now being sent the history

	free := make(chan struct{})
	go func() {
		c.serverListMutex.Lock()
		c.serverListMutex.Unlock()
		close(free)
	}()
	select {
	case <-free:
	case <-time.After(5 * time.Second):
		stuckMux.Close() // or the clean-up waits too
		t.Fatal("the agent waits for a server that takes no more of its log")
	}
	_, late := addLogServer(t, c, "late.example.com:443")
	logLines(c, 2, 2)
	if got := readLog(t, late, "line-2"); len(got) != 10 {
		t.Errorf("the server added after them got %d lines, want 10", len(got))
	}
}
