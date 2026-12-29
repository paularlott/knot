//go:build linux

package vsock

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// cidLocal is VMADDR_CID_LOCAL, served by the vsock_loopback module.
const cidLocal = 1

func TestLoopback(t *testing.T) {
	l, err := Listen(0xFFFFFFFF) // VMADDR_PORT_ANY: the kernel picks one
	if err != nil {
		t.Skipf("vsock not available here: %v", err)
	}
	defer l.Close()
	port := l.Addr().(*Addr).Port

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- c
	}()

	c, err := Dial(ctx, cidLocal, port)
	if err != nil {
		t.Skipf("vsock loopback not available here: %v", err)
	}
	defer c.Close()

	s, ok := <-accepted
	if !ok {
		t.Fatal("accept failed")
	}
	defer s.Close()
	if got := s.RemoteAddr().(*Addr).CID; got != cidLocal {
		t.Fatalf("peer CID %d, want %d", got, cidLocal)
	}

	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	// Half-close: the server reads EOF but can still reply.
	if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(s)
	if err != nil || string(got) != "ping" {
		t.Fatalf("server read %q, %v", got, err)
	}
	if _, err := s.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	s.Close()
	got, err = io.ReadAll(c)
	if err != nil || string(got) != "pong" {
		t.Fatalf("client read %q, %v", got, err)
	}

	// Deadlines work through the runtime poller.
	c2, err := Dial(ctx, cidLocal, port)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	c2.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	buf := make([]byte, 1)
	_, err = c2.Read(buf)
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("expected a timeout, got %v", err)
	}

	// Close unblocks Accept.
	done := make(chan struct{})
	go func() {
		l.Accept()
		l.Accept()
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	l.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not return after Close")
	}
}

func TestDialRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := Dial(ctx, cidLocal, 0xFFFFFFF0); err == nil {
		t.Fatal("expected an error dialling a port nobody listens on")
	}
}

// Accept on a closed listener gives net.ErrClosed, whether it was waiting or is
// called afterwards: whoever serves the listener stops by it. A unix socket
// stands in for the vsock one, which may not be available.
func TestAcceptAfterClose(t *testing.T) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), "listener")
	defer f.Close()
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: t.TempDir() + "/s"}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Listen(fd, 1); err != nil {
		t.Fatal(err)
	}
	rc, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	l := &listener{f: f, rc: rc, addr: &Addr{}}

	waiting := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		waiting <- err
	}()
	time.Sleep(50 * time.Millisecond)
	l.Close()
	select {
	case err := <-waiting:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("the waiting Accept gave %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return after Close")
	}
	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after Close gave %v", err)
	}
}
