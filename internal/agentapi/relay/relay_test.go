package relay

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

func TestAllowedTarget(t *testing.T) {
	own := "10.0.0.1:3010"
	members := []string{"10.0.0.2:3010", "", "srv+knot-agent.service.consul"}
	cases := []struct {
		target string
		want   bool
	}{
		{"10.0.0.1:3010", true},
		{"10.0.0.2:3010", true},
		{"SRV+knot-agent.service.consul", true},
		{"10.0.0.1:22", false},
		{"10.0.0.3:3010", false},
		{"169.254.169.254:80", false},
		{"", false},
		{" ", false},
	}
	for _, c := range cases {
		if got := AllowedTarget(c.target, own, members); got != c.want {
			t.Errorf("AllowedTarget(%q) = %v, want %v", c.target, got, c.want)
		}
	}
	if AllowedTarget("", "", []string{""}) {
		t.Error("empty target allowed with empty endpoints")
	}
}

func TestPreambleRoundTrip(t *testing.T) {
	var b bytes.Buffer
	if err := WritePreamble(&b, "10.0.0.1:3010"); err != nil {
		t.Fatal(err)
	}
	b.WriteString("trailing-bytes")
	target, err := ReadPreamble(&b)
	if err != nil || target != "10.0.0.1:3010" {
		t.Fatalf("ReadPreamble = %q, %v", target, err)
	}
	if b.String() != "trailing-bytes" {
		t.Errorf("preamble read consumed stream bytes, left %q", b.String())
	}

	for _, bad := range []string{"", "a b", "x\ny"} {
		if err := WritePreamble(io.Discard, bad); err == nil {
			t.Errorf("WritePreamble(%q) accepted", bad)
		}
	}
	for _, bad := range []string{"GET / HTTP/1.1\n", "KNOT-RELAY/1\n", "KNOT-RELAY/2 x:1\n", strings.Repeat("a", 2000)} {
		if _, err := ReadPreamble(strings.NewReader(bad)); err == nil {
			t.Errorf("ReadPreamble(%q) accepted", bad)
		}
	}
}

func TestParseDialSpec(t *testing.T) {
	if s, err := ParseDialSpec(""); s != nil || err != nil {
		t.Errorf("empty: %v %v", s, err)
	}
	s, err := ParseDialSpec("unix:/run/knot/agent.sock")
	if err != nil || s.Network != "unix" || s.Address != "/run/knot/agent.sock" {
		t.Errorf("unix: %+v %v", s, err)
	}
	s, err = ParseDialSpec("vsock:2:3011")
	if err != nil || s.Network != "vsock" || s.CID != 2 || s.Port != 3011 {
		t.Errorf("vsock: %+v %v", s, err)
	}
	if got := VsockDialSpec(3011); got != "vsock:2:3011" {
		t.Errorf("VsockDialSpec = %q", got)
	}
	for _, bad := range []string{"tcp:1.2.3.4:1", "unix:", "/run/knot/agent.sock", "vsock:", "vsock:2", "vsock:2:", "vsock:x:5000", "vsock:2:0", "vsock:2:99999999999", "vsock:-1:5000"} {
		if _, err := ParseDialSpec(bad); err == nil {
			t.Errorf("ParseDialSpec(%q) accepted", bad)
		}
	}
}

// TestRelayEndToEnd runs the relay on a unix socket in front of a TCP echo
// server standing in for an agent listener.
func TestRelayEndToEnd(t *testing.T) {
	var markerMissing atomic.Bool
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				// The relay announces itself to the agent listener first.
				if !readMarker(c) {
					markerMissing.Store(true)
					return
				}
				io.Copy(c, c)
			}()
		}
	}()

	// Unix socket paths are short-limited; keep the directory short.
	dir, err := os.MkdirTemp("", "kr")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	srv := &Server{Dir: filepath.Join(dir, "d"), OwnEndpoint: echo.Addr().String()}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	fi, err := os.Stat(srv.SocketPath())
	if err != nil || fi.Mode().Perm() != 0o666 {
		t.Fatalf("socket mode = %v, %v", fi, err)
	}

	spec := &DialSpec{Network: "unix", Address: srv.SocketPath()}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := spec.Dial(ctx, echo.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo through relay = %q, %v", buf, err)
	}
	conn.Close()
	if markerMissing.Load() {
		t.Fatal("the relay did not send its marker to the agent listener")
	}

	if _, err := spec.Dial(ctx, "127.0.0.1:22"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("relay to a non-agent endpoint: %v", err)
	}
}

// readMarker reads the relay's marker off an upstream connection.
func readMarker(c net.Conn) bool {
	buf := make([]byte, len(RelayedMarker))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer c.SetReadDeadline(time.Time{})
	_, err := io.ReadFull(c, buf)
	return err == nil && string(buf) == RelayedMarker
}

// halfCloseServer reads everything until EOF, then replies with the byte
// count and closes: a protocol that needs the client's half close.
func halfCloseServer(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				// Connections through the relay start with its marker;
				// the yamux path in TestPipeHalfCloseYamux has none.
				br := bufio.NewReader(c)
				if head, err := br.Peek(len(RelayedMarker)); err == nil && string(head) == RelayedMarker {
					br.Discard(len(RelayedMarker))
				}
				b, _ := io.ReadAll(br)
				io.WriteString(c, "got "+strconv.Itoa(len(b)))
			}()
		}
	}()
	return l
}

func TestRelayHalfClose(t *testing.T) {
	srvL := halfCloseServer(t)
	defer srvL.Close()

	dir, err := os.MkdirTemp("", "kr")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	srv := &Server{Dir: filepath.Join(dir, "d"), OwnEndpoint: srvL.Addr().String()}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	spec := &DialSpec{Network: "unix", Address: srv.SocketPath()}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := spec.Dial(ctx, srvL.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte("hello world"))
	conn.(*net.UnixConn).CloseWrite()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	reply, err := io.ReadAll(conn)
	if err != nil || string(reply) != "got 11" {
		t.Fatalf("reply after half close = %q, %v", reply, err)
	}
}

func TestPipeHalfCloseYamux(t *testing.T) {
	// client <-> [a | yamux | b] <-> half-close server, as the egress path is.
	srvL := halfCloseServer(t)
	defer srvL.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		accepted <- c
	}()
	rawClient, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	rawServer := <-accepted
	cs, _ := yamux.Client(rawClient, nil)
	ss, _ := yamux.Server(rawServer, nil)
	defer cs.Close()
	defer ss.Close()

	// Server side of the mux: pipe each stream to the half-close server.
	go func() {
		st, err := ss.Accept()
		if err != nil {
			return
		}
		up, err := net.Dial("tcp", srvL.Addr().String())
		if err != nil {
			return
		}
		Pipe(st, up, time.Minute)
	}()

	// Agent side: a local listener piped into a stream.
	local, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	go func() {
		c, err := local.Accept()
		if err != nil {
			return
		}
		st, err := cs.Open()
		if err != nil {
			return
		}
		Pipe(c, st, time.Minute)
	}()

	client, err := net.Dial("tcp", local.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.Write([]byte("abcdef"))
	client.(*net.TCPConn).CloseWrite()
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	reply, err := io.ReadAll(client)
	if err != nil || string(reply) != "got 6" {
		t.Fatalf("reply through yamux after half close = %q, %v", reply, err)
	}
}

func TestPipeIdleTimeout(t *testing.T) {
	a1, a2 := net.Pipe()
	b1, b2 := net.Pipe()
	done := make(chan struct{})
	go func() {
		Pipe(a2, b1, 50*time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("idle pipe not closed")
	}
	if _, err := a1.Write([]byte("x")); err == nil {
		t.Error("write after idle close succeeded")
	}
	b2.Close()
}

func TestRelayLimits(t *testing.T) {
	dir, err := os.MkdirTemp("", "kr")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	srv := &Server{Dir: filepath.Join(dir, "d"), OwnEndpoint: "127.0.0.1:1",
		MaxPending: 2, PreambleTimeout: 300 * time.Millisecond}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Two silent connections fill the pending slots.
	var silent []net.Conn
	for i := 0; i < 2; i++ {
		c, err := net.Dial("unix", srv.SocketPath())
		if err != nil {
			t.Fatal(err)
		}
		silent = append(silent, c)
	}
	time.Sleep(50 * time.Millisecond)

	// A third is closed at once.
	c, err := net.Dial("unix", srv.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("connection over the pending limit was served")
	}
	c.Close()

	// The silent ones are dropped after the preamble timeout.
	for _, s := range silent {
		s.SetReadDeadline(time.Now().Add(3 * time.Second))
		b, _ := io.ReadAll(s)
		if !strings.HasPrefix(string(b), "ERR") {
			t.Errorf("silent connection got %q", b)
		}
		s.Close()
	}

	// Slots are free again.
	time.Sleep(50 * time.Millisecond)
	srv.mu.Lock()
	conns, pending := srv.conns, srv.pending
	srv.mu.Unlock()
	if conns != 0 || pending != 0 {
		t.Errorf("after close conns=%d pending=%d", conns, pending)
	}
}

func TestRelayDialsOwnListenerLocally(t *testing.T) {
	cases := []struct {
		name, ownListen, target, want string
	}{
		{"own endpoint, unspecified host", ":3010", "KNOT.example:3010", "127.0.0.1:3010"},
		{"own endpoint, ipv4 any", "0.0.0.0:3010", "knot.example:3010", "127.0.0.1:3010"},
		{"own endpoint, ipv6 any", "[::]:3010", "knot.example:3010", "[::1]:3010"},
		{"own endpoint, bound address", "10.1.2.3:3010", "knot.example:3010", "10.1.2.3:3010"},
		{"member endpoint", ":3010", "member.example:3010", "member.example:3010"},
		{"no own listen", "", "knot.example:3010", "knot.example:3010"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dialled := make(chan string, 1)
			srv := &Server{
				OwnEndpoint:      "knot.example:3010",
				OwnListen:        c.ownListen,
				ClusterEndpoints: func() []string { return []string{"member.example:3010"} },
				dial: func(ctx context.Context, addr string) (net.Conn, error) {
					dialled <- addr
					return nil, io.ErrClosedPipe
				},
			}
			client, server := net.Pipe()
			defer client.Close()
			go srv.handle(server, "", handleOptions{})
			if err := WritePreamble(client, c.target); err != nil {
				t.Fatal(err)
			}
			client.SetReadDeadline(time.Now().Add(5 * time.Second))
			reply, _ := io.ReadAll(client)
			if !strings.HasPrefix(string(reply), "ERR cannot reach target") {
				t.Fatalf("reply = %q", reply)
			}
			if got := <-dialled; got != c.want {
				t.Errorf("dialled %q, want %q", got, c.want)
			}
		})
	}
}

// A second server configured with the same socket directory refuses a
// socket another server still serves, and leaves it working; a stale
// socket nothing answers on is replaced.
func TestRelayStartRefusesLiveSocket(t *testing.T) {
	dir := filepath.Join(shortTempDir(t), "d")

	first := &Server{Dir: dir, OwnEndpoint: "127.0.0.1:1"}
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	second := &Server{Dir: dir, OwnEndpoint: "127.0.0.1:1"}
	err := second.Start()
	if err == nil {
		second.Close()
		t.Fatal("second server took over a live relay socket")
	}
	if !strings.Contains(err.Error(), "another knot server is using the relay socket at "+first.SocketPath()) {
		t.Fatalf("unexpected error: %v", err)
	}
	// The failed server's Close must not remove the other's socket.
	second.Close()
	c, err := net.DialTimeout("unix", first.SocketPath(), time.Second)
	if err != nil {
		t.Fatalf("first server's socket no longer answers: %v", err)
	}
	c.Close()
	first.Close()

	// A socket left behind with nothing serving it is stale.
	l, err := net.Listen("unix", first.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if fi, err := os.Lstat(first.SocketPath()); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("stale socket not left in place: %v", err)
	}
	third := &Server{Dir: dir, OwnEndpoint: "127.0.0.1:1"}
	if err := third.Start(); err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	defer third.Close()
	c, err = net.DialTimeout("unix", third.SocketPath(), time.Second)
	if err != nil {
		t.Fatalf("new socket does not answer: %v", err)
	}
	c.Close()
}
