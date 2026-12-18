package agent_server

import (
	"bufio"
	"errors"
	"net"
	"time"

	"github.com/paularlott/knot/internal/agentapi/relay"
)

// Connections from the relay start with relay.RelayedMarker
// ahead of the agent's TLS. The marker is how this server knows, across its
// own restarts and on every cluster member, that an agent runs in a
// restricted space (Session.ViaRelay).

// relayedMarkerTimeout bounds reading the first bytes of a connection.
const relayedMarkerTimeout = 30 * time.Second

// peekedConn reads first from a reader that already holds bytes taken off
// the connection.
type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// readRelayedMarker reports whether conn starts with the relay's marker,
// consuming it, and returns the connection to run TLS over. A TLS
// ClientHello starts with a handshake record (0x16), never with the
// marker's first byte.
func readRelayedMarker(conn net.Conn) (net.Conn, bool, error) {
	conn.SetReadDeadline(time.Now().Add(relayedMarkerTimeout))
	defer conn.SetReadDeadline(time.Time{})

	br := bufio.NewReaderSize(conn, 4096)
	first, err := br.Peek(1)
	if err != nil {
		return nil, false, err
	}
	if first[0] != relay.RelayedMarker[0] {
		return &peekedConn{Conn: conn, r: br}, false, nil
	}
	head, err := br.Peek(len(relay.RelayedMarker))
	if err != nil {
		return nil, false, err
	}
	if string(head) != relay.RelayedMarker {
		return nil, false, errors.New("unexpected bytes before TLS")
	}
	br.Discard(len(relay.RelayedMarker))
	return &peekedConn{Conn: conn, r: br}, true, nil
}
