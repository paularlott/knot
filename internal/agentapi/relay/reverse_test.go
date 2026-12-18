package relay

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// markerEcho is a TCP echo server standing in for an agent listener: it
// checks the relay marker, then echoes. It counts connections.
func markerEcho(t *testing.T) (net.Listener, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			go func() {
				defer c.Close()
				if !readMarker(c) {
					return
				}
				io.Copy(c, c)
			}()
		}
	}()
	t.Cleanup(func() { l.Close() })
	return l, &n
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	// Unix socket paths are short-limited (104 bytes on macOS).
	dir, err := os.MkdirTemp("", "kr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func echoThrough(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	defer c.SetDeadline(time.Time{})
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != msg {
		t.Fatalf("echo = %q, %v", buf, err)
	}
}

func unixDialer(path string) func(ctx context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}
}

func TestParseListenDialSpec(t *testing.T) {
	s, err := ParseDialSpec("listen:/tmp/.knot-agent.sock")
	if err != nil || s.Network != "listen" || s.Address != "/tmp/.knot-agent.sock" {
		t.Fatalf("listen: %+v %v", s, err)
	}
	if got := ListenDialSpec(); got != "listen:"+netrestrictenv.ListenSocket {
		t.Errorf("ListenDialSpec = %q", got)
	}
	for _, bad := range []string{"listen:", "listen:relative.sock"} {
		if _, err := ParseDialSpec(bad); err == nil {
			t.Errorf("ParseDialSpec(%q) accepted", bad)
		}
	}
}

// TestReverseEndToEnd: the agent listens; the server dials it and relays
// two concurrent agent connections (one per knot server: its own endpoint
// and a cluster member's), each marked as relayed.
func TestReverseEndToEnd(t *testing.T) {
	own, ownCount := markerEcho(t)
	member, memberCount := markerEcho(t)
	path := filepath.Join(shortTempDir(t), "a.sock")
	t.Cleanup(closeAgentListeners)

	srv := &Server{
		OwnEndpoint:      own.Addr().String(),
		ClusterEndpoints: func() []string { return []string{member.Addr().String()} },
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	agent := &DialSpec{Network: "listen", Address: path}
	// Agent first: the server's dials fail until it listens, and back off.
	var wg sync.WaitGroup
	conns := make([]net.Conn, 2)
	errs := make([]error, 2)
	for i, target := range []string{own.Addr().String(), member.Addr().String()} {
		wg.Add(1)
		go func(i int, target string) {
			defer wg.Done()
			dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer dcancel()
			conns[i], errs[i] = agent.Dial(dctx, target)
		}(i, target)
	}
	time.Sleep(100 * time.Millisecond)
	go srv.ServeReverse(ctx, ReverseSourceKey("space-a"), unixDialer(path))
	wg.Wait()
	for i := range conns {
		if errs[i] != nil {
			t.Fatalf("agent dial %d: %v", i, errs[i])
		}
		defer conns[i].Close()
		echoThrough(t, conns[i], "ping")
	}
	if ownCount.Load() != 1 || memberCount.Load() != 1 {
		t.Errorf("upstream connections own=%d member=%d, want 1 each", ownCount.Load(), memberCount.Load())
	}

	// A refused target is answered as through the relay socket.
	dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dcancel()
	if _, err := agent.Dial(dctx, "127.0.0.1:22"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("relay to a non-agent endpoint: %v", err)
	}

	// The server keeps exactly one spare waiting, besides the two in use.
	time.Sleep(200 * time.Millisecond)
	srv.mu.Lock()
	got := srv.srcConns[ReverseSourceKey("space-a")]
	srv.mu.Unlock()
	if got != 3 {
		t.Errorf("connections from the space = %d, want 3 (two piping, one spare)", got)
	}
}

// TestReverseAgentRestartAndStaleSocket: the agent goes away and a stale
// socket file is left; the server keeps redialling and the restarted agent,
// which replaces the stale socket, gets a connection.
func TestReverseAgentRestartAndStaleSocket(t *testing.T) {
	own, _ := markerEcho(t)
	path := filepath.Join(shortTempDir(t), "b.sock")
	t.Cleanup(closeAgentListeners)

	// A stale socket: bound, then closed without being removed.
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("stale socket not left: %v %v", fi, err)
	}

	srv := &Server{OwnEndpoint: own.Addr().String()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.ServeReverse(ctx, ReverseSourceKey("space-b"), unixDialer(path))
	time.Sleep(300 * time.Millisecond) // dials refused by the stale socket

	agent := &DialSpec{Network: "listen", Address: path}
	dial := func() net.Conn {
		t.Helper()
		dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer dcancel()
		c, err := agent.Dial(dctx, own.Addr().String())
		if err != nil {
			t.Fatalf("agent dial: %v", err)
		}
		return c
	}
	c := dial()
	echoThrough(t, c, "one")
	c.Close()

	// Agent restart: its listener closes (the spare waiting in it fails),
	// then a new agent listens again.
	closeAgentListeners()
	time.Sleep(100 * time.Millisecond)
	c = dial()
	echoThrough(t, c, "two")
	c.Close()
}

// TestReverseServerRestart: the server's spare connection dies with the
// server; the agent's Dial on it fails and the next one, on the new
// server's connection, works.
func TestReverseServerRestart(t *testing.T) {
	own, _ := markerEcho(t)
	path := filepath.Join(shortTempDir(t), "c.sock")
	t.Cleanup(closeAgentListeners)
	agent := &DialSpec{Network: "listen", Address: path}

	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dcancel()
	// Start listening.
	go agent.Dial(dctx, own.Addr().String())
	time.Sleep(100 * time.Millisecond)

	srv1 := &Server{OwnEndpoint: own.Addr().String()}
	ctx1, cancel1 := context.WithCancel(context.Background())
	go srv1.ServeReverse(ctx1, ReverseSourceKey("space-c"), unixDialer(path))
	time.Sleep(300 * time.Millisecond)
	cancel1() // the "old server" stops, closing its spare

	srv2 := &Server{OwnEndpoint: own.Addr().String()}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go srv2.ServeReverse(ctx2, ReverseSourceKey("space-c"), unixDialer(path))

	var c net.Conn
	var err error
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c, err = agent.Dial(ctx, own.Addr().String())
		cancel()
		if err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("agent never reconnected: %v", err)
	}
	echoThrough(t, c, "back")
	c.Close()
}

// TestReversePerSpaceLimit: a space holding its connection limit stops the
// server from dialling it, without affecting another space.
func TestReversePerSpaceLimit(t *testing.T) {
	own, _ := markerEcho(t)
	dir := shortTempDir(t)
	pathA, pathB := filepath.Join(dir, "a.sock"), filepath.Join(dir, "b.sock")
	t.Cleanup(closeAgentListeners)

	srv := &Server{OwnEndpoint: own.Addr().String(), MaxConnsPerSource: 3}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agentA := &DialSpec{Network: "listen", Address: pathA}
	agentB := &DialSpec{Network: "listen", Address: pathB}

	dialFor := func(a *DialSpec, d time.Duration) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		return a.Dial(ctx, own.Addr().String())
	}
	// Listen first so the server's first dials land.
	go dialFor(agentA, 50*time.Millisecond)
	go dialFor(agentB, 50*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	go srv.ServeReverse(ctx, ReverseSourceKey("a"), unixDialer(pathA))
	go srv.ServeReverse(ctx, ReverseSourceKey("b"), unixDialer(pathB))

	var held []net.Conn
	defer func() {
		for _, c := range held {
			c.Close()
		}
	}()
	// Space A takes every connection it may (3, the last one a spare that
	// is never replaced); a fourth does not come.
	for i := 0; i < 3; i++ {
		c, err := dialFor(agentA, 5*time.Second)
		if err != nil {
			t.Fatalf("space a connection %d: %v", i, err)
		}
		held = append(held, c)
	}
	if c, err := dialFor(agentA, 700*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("space a got a connection over its limit")
	}
	// Space B is unaffected.
	c, err := dialFor(agentB, 5*time.Second)
	if err != nil {
		t.Fatalf("space b starved by space a: %v", err)
	}
	echoThrough(t, c, "b")
	c.Close()
	// A closes one; the server dials it again.
	held[0].Close()
	held = held[1:]
	c, err = dialFor(agentA, 10*time.Second)
	if err != nil {
		t.Fatalf("space a after closing one: %v", err)
	}
	held = append(held, c)
}

// TestReverseWatcher: sockets named <space>.sock in the directory are
// dialled while they exist.
func TestReverseWatcher(t *testing.T) {
	own, _ := markerEcho(t)
	dir := shortTempDir(t)
	t.Cleanup(closeAgentListeners)

	srv := &Server{Dir: dir, OwnEndpoint: own.Addr().String()}
	w, err := srv.StartReverse()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	fi, err := os.Stat(ReverseSocketDir(dir))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("socket directory mode = %v, %v", fi, err)
	}

	// Something that is not a socket, and a socket with another name, are
	// ignored.
	os.WriteFile(filepath.Join(ReverseSocketDir(dir), "x.sock"), nil, 0o600)

	path := ReverseSocketPath(dir, "space-w")
	agent := &DialSpec{Network: "listen", Address: path}
	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dcancel()
	type result struct {
		c   net.Conn
		err error
	}
	res := make(chan result, 1)
	go func() {
		c, err := agent.Dial(dctx, own.Addr().String())
		res <- result{c, err}
	}()
	time.Sleep(100 * time.Millisecond)
	KickReverse()
	r := <-res
	if r.err != nil {
		t.Fatalf("agent dial through the watcher: %v", r.err)
	}
	echoThrough(t, r.c, "watched")
	r.c.Close()
	if a := w.Active(); len(a) != 1 || a[0] != "space-w" {
		t.Errorf("active = %v, want [space-w]", a)
	}

	// The container stops: its socket goes away, and so does the dialler.
	closeAgentListeners()
	os.Remove(path)
	KickReverse()
	deadline := time.Now().Add(3 * time.Second)
	for len(w.Active()) != 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if a := w.Active(); len(a) != 0 {
		t.Errorf("active after removal = %v", a)
	}
}

func TestReverseSocketPath(t *testing.T) {
	got := ReverseSocketPath("/Users/someone/.knot/relay", "0b7e1b8e-9a43-4c47-8a40-3c4f6d2a7b11")
	if got != "/Users/someone/.knot/relay/apple/0b7e1b8e-9a43-4c47-8a40-3c4f6d2a7b11.sock" {
		t.Errorf("ReverseSocketPath = %q", got)
	}
	if len(got) > MaxUnixSocketPath {
		t.Errorf("default-style path too long: %d", len(got))
	}
}
