package msg

import (
	"net"

	"github.com/paularlott/knot/internal/log"
	"github.com/shamaton/msgpack/v3"
)

// MaxEventMessageSize caps an encoded Event a server reads from an agent.
// The agent's local event endpoint takes a request body of at most 8 MiB and
// sends the payload from it, so an honest event fits; the rest is the
// event's type, id and the encoding.
const MaxEventMessageSize = 8<<20 + MaxSmallMessageSize

// EventSize is the encoded size of event as WriteMessage sends it. The
// agent re-encodes the payload it was given, which can come out larger
// than the request body (a number such as 1e20 is written out in full,
// invalid UTF-8 becomes U+FFFD), so it checks this against
// MaxEventMessageSize before sending.
func EventSize(event *Event) (int, error) {
	encoded, err := msgpack.Marshal(event)
	if err != nil {
		return 0, err
	}
	return len(encoded), nil
}

type Event struct {
	EventId   string
	EventType string
	SpaceId   string
	UserId    string
	Payload   []byte
}

// EventReply answers an Event: Error is empty when the server raised it.
type EventReply struct {
	Error string
}

// SendEvent sends event and reads the server's answer: nil when the server
// raised it, a *ServerRefusal when it refused it.
func SendEvent(conn net.Conn, event *Event) error {
	logger := log.WithGroup("agent")

	err := WriteCommand(conn, CmdEvent)
	if err != nil {
		logger.WithError(err).Error("writing event command")
		return err
	}

	err = WriteMessage(conn, event)
	if err != nil {
		logger.WithError(err).Error("writing event message")
		return err
	}

	var reply EventReply
	if err := ReadMessage(conn, &reply); err != nil {
		logger.WithError(err).Error("reading event reply")
		return err
	}
	if reply.Error != "" {
		return &ServerRefusal{Message: reply.Error}
	}

	return nil
}
