package agent_server

import (
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/log"
)

// headerAgentSession is a session to a fake agent that answers every
// request with a message header announcing size bytes, and sends nothing
// more, or, with size 0, with reply.
func headerAgentSession(t *testing.T, size uint32, reply any) *Session {
	t.Helper()
	c1, c2 := net.Pipe()
	agent, err := yamux.Server(c2, nil)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Client(c1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Close()
		agent.Close()
	})
	go func() {
		for {
			stream, err := agent.Accept()
			if err != nil {
				return
			}
			go func() {
				defer stream.Close()
				cmd, err := msg.ReadCommand(stream)
				if err != nil {
					return
				}
				if cmd != byte(msg.CmdPing) {
					var req map[string]any
					msg.ReadMessage(stream, &req)
				}
				if size == 0 {
					msg.WriteMessage(stream, reply)
					return
				}
				var hdr [4]byte
				binary.BigEndian.PutUint32(hdr[:], size)
				stream.Write(hdr[:])
				time.Sleep(2 * time.Second)
			}()
		}
	}()
	return &Session{Id: "space-reply", MuxSession: server, logger: log.WithGroup("test")}
}

// A Ping reply is read at the small message cap: an agent announcing a
// larger one fails the ping at once rather than having it read.
func TestPingReplyCapped(t *testing.T) {
	s := headerAgentSession(t, msg.MaxSmallMessageSize+1, nil)
	start := time.Now()
	if s.Ping() {
		t.Fatal("a ping with an oversized reply succeeded")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("the oversized reply was waited for rather than refused")
	}
	if !headerAgentSession(t, 0, &msg.Pong{Payload: "pong"}).Ping() {
		t.Fatal("an honest ping failed")
	}
}

// A restricted space's command output is read at maxRestrictedReplySize,
// and a larger reply is answered with the limit; an honest reply within it,
// and an ordinary space's limit, are unchanged.
func TestRunCommandReplyCappedForRestricted(t *testing.T) {
	s := headerAgentSession(t, maxRestrictedReplySize+1, nil)
	s.Restricted = true
	ch, err := s.SendRunCommand(&msg.RunCommandMessage{Command: "true", Timeout: 1})
	if err != nil {
		t.Fatal(err)
	}
	resp := <-ch
	if resp == nil || resp.Success || !strings.Contains(resp.Error, "byte limit") {
		t.Fatalf("got %+v, want the limit refusal", resp)
	}

	honest := headerAgentSession(t, 0, &msg.RunCommandResponse{Success: true, Output: []byte(strings.Repeat("x", 2<<20))})
	honest.Restricted = true
	ch, err = honest.SendRunCommand(&msg.RunCommandMessage{Command: "true", Timeout: 1})
	if err != nil {
		t.Fatal(err)
	}
	if resp := <-ch; resp == nil || !resp.Success || len(resp.Output) != 2<<20 {
		t.Fatal("an honest 2 MiB output from a restricted space failed")
	}

	if (&Session{}).replyLimit() != msg.MaxMessageSize || (&Session{ViaRelay: true}).replyLimit() != maxRestrictedReplySize {
		t.Fatal("replyLimit is wrong")
	}
}
