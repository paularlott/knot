// Package relay carries a restricted space's agent connections to the knot
// servers over a host-local channel instead of the network.
//
// A restricted space has no network device. Its agent dials a unix socket
// bind-mounted into the container (KNOT_AGENT_DIAL=unix:/run/knot/agent.sock)
// or, in a KVM virtual machine, the host over vsock
// (KNOT_AGENT_DIAL=vsock:2:<port>), sends a one-line preamble naming the
// agent endpoint it wants, and the server holding the socket pipes the
// connection to that endpoint. In an Apple container, where no host socket
// can be reached from inside, the direction is reversed: the agent listens
// (KNOT_AGENT_DIAL=listen:/tmp/.knot-agent.sock), Apple publishes that
// socket on the host, and the server dials it (see ServeReverse); each
// connection the agent accepts then carries the same preamble and is
// handled exactly like one it dialled. The
// agent's TLS, certificate pinning and registration run end to end through
// the relay, so the relay adds no trust: it only refuses targets that are not
// a knot agent listener of this cluster.
//
// Preamble, agent to relay: "KNOT-RELAY/1 <endpoint>\n".
// Reply, relay to agent:     "OK\n" or "ERR <reason>\n".
// After "OK" the stream carries the agent connection's bytes unchanged.
// Towards the agent listener the relay first sends RelayedMarker, so the
// server knows the agent runs in a restricted space.
package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/paularlott/knot/internal/util/netrestrictenv"
	"github.com/paularlott/knot/internal/util/vsock"
)

const (
	// DefaultVsockPort is the vsock port the relay listens on for
	// restricted KVM spaces.
	DefaultVsockPort = 3011

	preambleMagic = "KNOT-RELAY/1"
	maxLineLen    = 512

	// RelayedMarker is the line the relay sends to the agent listener
	// before the agent's own bytes. The agent listener takes a connection
	// that starts with it as coming from a restricted space: a space without
	// a network device can only reach the listener through the relay, and
	// cannot remove what the relay sends ahead of it. A space that has a
	// network and sends the marker itself only gates itself.
	RelayedMarker = "KNOT-RELAYED/1\n"
)

// DialSpec is a parsed KNOT_AGENT_DIAL value.
type DialSpec struct {
	Network string // "unix", "vsock" or "listen"
	Address string // socket path, or "<cid>:<port>" for vsock
	CID     uint32 // vsock only
	Port    uint32 // vsock only
}

// ParseDialSpec parses "unix:/path" (docker and podman containers),
// "vsock:<cid>:<port>" (KVM virtual machines; the host is CID 2) or
// "listen:/path" (Apple containers: the agent listens on the socket and the
// server connects to it).
func ParseDialSpec(v string) (*DialSpec, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	scheme, addr, ok := strings.Cut(v, ":")
	if !ok || addr == "" {
		return nil, fmt.Errorf("invalid %s value %q, expected unix:/path, vsock:<cid>:<port> or listen:/path", netrestrictenv.DialEnvVar, v)
	}
	switch scheme {
	case "unix":
		return &DialSpec{Network: "unix", Address: addr}, nil
	case "listen":
		if !strings.HasPrefix(addr, "/") {
			return nil, fmt.Errorf("invalid %s value %q, expected listen:/path", netrestrictenv.DialEnvVar, v)
		}
		return &DialSpec{Network: "listen", Address: addr}, nil
	case "vsock":
		cidStr, portStr, ok := strings.Cut(addr, ":")
		cid, cidErr := strconv.ParseUint(cidStr, 10, 32)
		port, portErr := strconv.ParseUint(portStr, 10, 32)
		if !ok || cidErr != nil || portErr != nil || port == 0 {
			return nil, fmt.Errorf("invalid %s value %q, expected vsock:<cid>:<port>", netrestrictenv.DialEnvVar, v)
		}
		return &DialSpec{Network: "vsock", Address: addr, CID: uint32(cid), Port: uint32(port)}, nil
	default:
		return nil, fmt.Errorf("unsupported %s scheme %q", netrestrictenv.DialEnvVar, scheme)
	}
}

// ListenDialSpec is the KNOT_AGENT_DIAL value for a restricted Apple
// container's agent, which listens on netrestrictenv.ListenSocket.
func ListenDialSpec() string {
	return "listen:" + netrestrictenv.ListenSocket
}

// VsockDialSpec is the KNOT_AGENT_DIAL value for a restricted VM reaching
// the relay on the host at port.
func VsockDialSpec(port int) string {
	return "vsock:" + strconv.Itoa(vsock.CIDHost) + ":" + strconv.Itoa(port)
}

// DialSpecFromEnv returns the agent's local channel, or nil to dial TCP.
func DialSpecFromEnv() (*DialSpec, error) {
	return ParseDialSpec(os.Getenv(netrestrictenv.DialEnvVar))
}

// Dial opens a connection to target (an agent endpoint, host:port or
// srv+name) through the relay. The returned connection carries the agent
// protocol exactly as a TCP connection to target would. In listen mode the
// connection is the next one the server opened to the agent's socket.
func (d *DialSpec) Dial(ctx context.Context, target string) (net.Conn, error) {
	var (
		conn net.Conn
		err  error
	)
	switch d.Network {
	case "vsock":
		conn, err = vsock.Dial(ctx, d.CID, d.Port)
	case "listen":
		conn, err = acceptServerConn(ctx, d.Address)
		if err != nil {
			return nil, err
		}
	default:
		var nd net.Dialer
		conn, err = nd.DialContext(ctx, d.Network, d.Address)
	}
	if err != nil {
		return nil, fmt.Errorf("dial relay %s: %w", d.Address, err)
	}

	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	} else {
		conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	if err := WritePreamble(conn, target); err != nil {
		conn.Close()
		return nil, err
	}

	// Read the reply a byte at a time so no bytes of the stream that
	// follows are consumed into a buffer.
	line, err := readLine(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("relay reply: %w", err)
	}
	if line != "OK" {
		conn.Close()
		return nil, fmt.Errorf("relay refused %s: %s", target, strings.TrimPrefix(line, "ERR "))
	}

	conn.SetDeadline(time.Time{})
	return conn, nil
}

// WritePreamble sends the request for target.
func WritePreamble(w io.Writer, target string) error {
	if target == "" || strings.ContainsAny(target, " \r\n") {
		return fmt.Errorf("invalid relay target %q", target)
	}
	_, err := io.WriteString(w, preambleMagic+" "+target+"\n")
	return err
}

// ReadPreamble reads the request and returns the target.
func ReadPreamble(r io.Reader) (string, error) {
	line, err := readLine(r)
	if err != nil {
		return "", err
	}
	magic, target, ok := strings.Cut(line, " ")
	if !ok || magic != preambleMagic {
		return "", errors.New("bad relay preamble")
	}
	target = strings.TrimSpace(target)
	if target == "" || strings.ContainsAny(target, " \t") {
		return "", errors.New("bad relay target")
	}
	return target, nil
}

func readLine(r io.Reader) (string, error) {
	var b strings.Builder
	buf := make([]byte, 1)
	for b.Len() <= maxLineLen {
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", err
		}
		if buf[0] == '\n' {
			return strings.TrimRight(b.String(), "\r"), nil
		}
		b.WriteByte(buf[0])
	}
	return "", errors.New("relay line too long")
}
