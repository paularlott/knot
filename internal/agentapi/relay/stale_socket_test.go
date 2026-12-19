package relay

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestStaleSocketDialError(t *testing.T) {
	op := func(err error) error {
		return &net.OpError{Op: "dial", Net: "unix", Err: &os.SyscallError{Syscall: "connect", Err: err}}
	}
	cases := []struct {
		err   error
		stale bool
	}{
		{op(syscall.ECONNREFUSED), true},
		{op(errConnRefusedOS), true},
		{op(syscall.ENOENT), true},
		{op(syscall.EAGAIN), false},
		{op(syscall.EACCES), false},
		{fmt.Errorf("dial unix: i/o timeout"), false},
	}
	for _, c := range cases {
		if got := staleSocketDialError(c.err); got != c.stale {
			t.Errorf("%v: stale = %v, want %v", c.err, got, c.stale)
		}
	}
}

// A dial error that does not show the socket is unserved, such as EAGAIN
// from a live server's full backlog, makes Start refuse and leave the
// socket in place rather than take it over.
func TestRelayStartRefusesOnUnclearDialError(t *testing.T) {
	dir := filepath.Join(shortTempDir(t), "d")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	srv := &Server{Dir: dir, OwnEndpoint: "127.0.0.1:1"}
	l, err := net.Listen("unix", srv.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	prev := dialLiveSocket
	dialLiveSocket = func(path string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "unix", Err: &os.SyscallError{Syscall: "connect", Err: syscall.EAGAIN}}
	}
	t.Cleanup(func() { dialLiveSocket = prev })

	err = srv.Start()
	if err == nil {
		srv.Close()
		t.Fatal("Start took over a socket it could not check")
	}
	if !strings.Contains(err.Error(), "cannot tell whether another knot server is using the relay socket at "+srv.SocketPath()) {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := os.Lstat(srv.SocketPath()); err != nil {
		t.Fatalf("socket removed: %v", err)
	}
}
