package agent_client

import (
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
)

// A huge log record posted by a process in the space is cut down before it
// is queued, so the server never refuses it.
func TestLargeLogMessageIsTruncated(t *testing.T) {
	c := NewAgentClient("test.example.com:443", "space-1")
	big := strings.Repeat("x", 5<<20)
	if err := c.SendStructuredLogMessage("svc", msg.LogLevelInfo, big, map[string]string{"f": big}); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-c.logChannel:
		if len(m.Message) > msg.MaxLogText+64 || !strings.Contains(m.Message, "[truncated ") {
			t.Fatalf("message not truncated: %d bytes", len(m.Message))
		}
		if len(m.Fields["f"]) >= len(big) {
			t.Fatalf("field not truncated: %d bytes", len(m.Fields["f"]))
		}
	case <-time.After(time.Second):
		t.Fatal("no message queued")
	}
}

// A message too large to send is dropped from the backlog rather than held
// at its head, and the messages after it are delivered.
func TestOversizedLogMessageDoesNotBlockBacklog(t *testing.T) {
	c := NewAgentClient("test.example.com:443", "space-1")
	s := NewAgentServer("test.example.com:443", "space-1", c)
	t.Cleanup(s.cancel)

	muxClient, muxServer := newTestMuxPair(t)
	c.serverListMutex.Lock()
	s.muxSession = muxClient
	c.serverListMutex.Unlock()

	// Queued directly, bypassing the trim in SendStructuredLogMessage.
	s.logChannel <- &msg.LogMessage{Message: strings.Repeat("x", msg.MaxLogMessageSize)}
	s.logChannel <- &msg.LogMessage{Message: "after"}

	stream, err := muxServer.Accept()
	if err != nil {
		t.Fatalf("accept log stream: %v", err)
	}
	defer stream.Close()

	stream.SetReadDeadline(time.Now().Add(5 * time.Second))
	cmd, err := msg.ReadCommand(stream)
	if err != nil || cmd != byte(msg.CmdLogMessage) {
		t.Fatalf("command %d, %v", cmd, err)
	}
	var got msg.LogMessage
	if err := msg.ReadMessage(stream, &got); err != nil {
		t.Fatal(err)
	}
	if got.Message != "after" {
		t.Fatalf("got a %d-byte message, want \"after\"", len(got.Message))
	}
}
