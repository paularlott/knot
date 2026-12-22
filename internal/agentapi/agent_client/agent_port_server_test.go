package agent_client

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
)

// A connection to a tunnelled port while the server is away is closed, and
// those after it work once the server is back.
func TestAgentPortWithoutServerConnection(t *testing.T) {
	c := NewAgentClient("test.example.com:443", "space-1")
	s := NewAgentServer("test.example.com:443", "space-1", c)
	muxClient, muxServer := newTestMuxPair(t)

	free, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()

	control, stream := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.agentPortListenAndServe(stream, uint16(port))
	}()
	t.Cleanup(func() {
		control.Close()
		<-done
	})

	dial := func() net.Conn {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			conn, err := net.DialTCP("tcp", nil, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
			if err == nil {
				conn.SetDeadline(time.Now().Add(5 * time.Second))
				t.Cleanup(func() { conn.Close() })
				return conn
			}
			if time.Now().After(end) {
				t.Fatal(err)
			}
		}
	}

	if _, err := dial().Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("connection without a server: %v, want it closed", err)
	}

	s.setMux(muxClient)
	dial()
	tunnel, err := muxServer.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	var to msg.TcpPort
	if cmd, err := msg.ReadCommand(tunnel); err != nil || cmd != byte(msg.CmdTunnelPortConnection) {
		t.Fatalf("command %d (%v)", cmd, err)
	}
	if err := msg.ReadMessage(tunnel, &to); err != nil || to.Port != uint16(port) {
		t.Fatalf("tunnel to port %d (%v), want %d", to.Port, err, port)
	}
}
