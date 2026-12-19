package agent_server

import (
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/service"
)

// writeOversized writes cmd and then a message header announcing size bytes,
// followed by that many bytes of junk.
func writeOversized(t *testing.T, session *Session, cmd msg.CmdType, size uint32) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	go handleAgentSession(server, session)
	t.Cleanup(func() { client.Close() })
	client.SetDeadline(time.Now().Add(10 * time.Second))
	if err := msg.WriteCommand(client, cmd); err != nil {
		t.Fatal(err)
	}
	writeJunkMessage(t, client, size)
	return client
}

func writeJunkMessage(t *testing.T, c net.Conn, size uint32) {
	t.Helper()
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], size)
	if _, err := c.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(c, junkReader{}, int64(size)); err != nil {
		t.Fatalf("writing the oversized payload: %v", err)
	}
}

type junkReader struct{}

func (junkReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0xc1
	}
	return len(p), nil
}

func storedField(t *testing.T, spaceId, name string) string {
	t.Helper()
	space, err := database.GetInstance().GetSpace(spaceId)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range space.CustomFields {
		if f.Name == name {
			return f.Value
		}
	}
	return ""
}

// A custom field update from an agent is read at the custom field cap, not
// the general 1 GiB one: a message over it, or a value over
// service.MaxCustomFieldValueSize, is refused with a reason and nothing is
// stored or gossiped.
func TestUpdateSpaceVarCapped(t *testing.T) {
	restricted := restrictedFixture(t, "image: x\nrestrictions:\n  update_custom_fields: [status]\n")
	session := &Session{Id: restricted.Id}

	c := writeOversized(t, session, msg.CmdUpdateSpaceVar, maxSpaceVarMessageSize+1)
	var resp msg.SpaceVarResponse
	if err := msg.ReadMessage(c, &resp); err != nil {
		t.Fatalf("oversized message: no answer: %v", err)
	}
	if !strings.Contains(resp.Error, "too large") {
		t.Fatalf("oversized message: answer %q", resp.Error)
	}

	c = agentCall(t, session, msg.CmdUpdateSpaceVar, &msg.SpaceVar{Name: "status", Value: strings.Repeat("v", service.MaxCustomFieldValueSize+1)})
	resp = msg.SpaceVarResponse{}
	if err := msg.ReadMessage(c, &resp); err != nil {
		t.Fatalf("oversized value: no answer: %v", err)
	}
	if !strings.Contains(resp.Error, "the limit is") {
		t.Fatalf("oversized value: answer %q", resp.Error)
	}
	if got := storedField(t, restricted.Id, "status"); got != "s0" {
		t.Fatalf("status = %.20q after refused updates, want s0", got)
	}

	// A value at the limit is stored.
	c = agentCall(t, session, msg.CmdUpdateSpaceVar, &msg.SpaceVar{Name: "status", Value: strings.Repeat("v", service.MaxCustomFieldValueSize)})
	resp = msg.SpaceVarResponse{}
	if err := msg.ReadMessage(c, &resp); err != nil || resp.Error != "" {
		t.Fatalf("value at the limit: %v %q", err, resp.Error)
	}
	if got := storedField(t, restricted.Id, "status"); len(got) != service.MaxCustomFieldValueSize {
		t.Fatalf("status holds %d bytes, want %d", len(got), service.MaxCustomFieldValueSize)
	}
}

// An event from an agent over the event cap is refused with a reason.
func TestEventCapped(t *testing.T) {
	space := restrictedFixture(t, "image: x\nrestrictions:\n  events: true\n")
	c := writeOversized(t, &Session{Id: space.Id}, msg.CmdEvent, maxEventMessageSize+1)
	var reply msg.EventReply
	if err := msg.ReadMessage(c, &reply); err != nil {
		t.Fatalf("no answer: %v", err)
	}
	if !strings.Contains(reply.Error, "too large") {
		t.Fatalf("answer %q", reply.Error)
	}
}

// The warning for dropped oversized log messages is rate limited per
// session: after the first, the next ones within the interval are
// suppressed.
func TestOversizedLogWarningRateLimited(t *testing.T) {
	if config.GetServerConfig() == nil {
		config.SetServerConfig(&config.ServerConfig{})
		t.Cleanup(func() { config.SetServerConfig(nil) })
	}
	session := NewSession("oversized-log-test", "")
	client, server := net.Pipe()
	defer client.Close()
	go handleAgentSession(server, session)
	client.SetDeadline(time.Now().Add(20 * time.Second))
	for i := 0; i < 3; i++ {
		if err := msg.WriteCommand(client, msg.CmdLogMessage); err != nil {
			t.Fatal(err)
		}
		writeJunkMessage(t, client, maxLogMessageSize+1)
	}
	// A message after them proves the three were read and dropped.
	if err := msg.SendLogMessage(client, &msg.LogMessage{Service: "svc", Message: "after"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		session.LogHistoryMutex.RLock()
		n := len(session.LogHistory)
		session.LogHistoryMutex.RUnlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the message after the oversized ones did not arrive")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ok, _, _ := oversizedLimit.Allow("oversized log message", session.Id); ok {
		t.Fatal("the warning for this session is not being rate limited")
	}
	// Another session has its own limit.
	if ok, _, _ := oversizedLimit.Allow("oversized log message", session.Id+"-other"); !ok {
		t.Fatal("another session's first warning was suppressed")
	}
}
