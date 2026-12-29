package agent_server

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
)

// A log message over the limit is thrown away and the session goes on: the
// next log message on the same stream still arrives. Before, the server
// closed the stream, the agent resent the message from its backlog after
// every reconnect, and no later message got through.
func TestOversizedLogMessageKeepsSession(t *testing.T) {
	if config.GetServerConfig() == nil {
		config.SetServerConfig(&config.ServerConfig{})
		t.Cleanup(func() { config.SetServerConfig(nil) })
	}
	session := NewSession("log-test", "")
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		handleAgentSession(server, session)
		close(done)
	}()
	defer func() { // before the config is put back, which the session reads
		client.Close()
		<-done
	}()

	client.SetDeadline(time.Now().Add(10 * time.Second))
	if err := msg.WriteCommand(client, msg.CmdLogMessage); err != nil {
		t.Fatal(err)
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], maxLogMessageSize+1)
	if _, err := client.Write(size[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(bytes.Repeat([]byte{0xc1}, maxLogMessageSize+1)); err != nil {
		t.Fatalf("writing the oversized payload: %v", err)
	}

	if err := msg.SendLogMessage(client, &msg.LogMessage{Service: "svc", Message: "after"}); err != nil {
		t.Fatalf("sending the next message: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		session.LogHistoryMutex.RLock()
		n := len(session.LogHistory)
		var got string
		if n > 0 {
			got = session.LogHistory[n-1].Message
		}
		session.LogHistoryMutex.RUnlock()
		if n > 0 {
			if n != 1 || got != "after" {
				t.Fatalf("log history: %d messages, last %q", n, got)
			}
			select {
			case <-done:
				t.Fatal("the session stream was closed")
			default:
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the message after the oversized one did not arrive")
}

// A log opened as a line arrives has it once: the line isn't seen in the history
// before the logs that are open have been given it, or one that registers in
// between would have it from both.
func TestLogLineReachesHistoryAndListenersTogether(t *testing.T) {
	if config.GetServerConfig() == nil {
		config.SetServerConfig(&config.ServerConfig{})
		t.Cleanup(func() { config.SetServerConfig(nil) })
	}
	session := NewSession("log-open-test", "")
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		handleAgentSession(server, session)
		close(done)
	}()
	defer func() {
		client.Close()
		<-done
	}()

	session.LogListenersMutex.Lock() // holds up the giving
	if err := msg.SendLogMessage(client, &msg.LogMessage{Message: "line"}); err != nil {
		t.Fatal(err)
	}
	early := false
	for until := time.Now().Add(300 * time.Millisecond); !early && time.Now().Before(until); time.Sleep(time.Millisecond) {
		if session.LogHistoryMutex.TryRLock() {
			early = len(session.LogHistory) > 0
			session.LogHistoryMutex.RUnlock()
		}
	}
	session.LogListenersMutex.Unlock()
	if early {
		t.Error("the line is in the history before the open logs have it")
	}
}
