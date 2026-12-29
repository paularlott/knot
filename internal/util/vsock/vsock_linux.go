//go:build linux

package vsock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Listen listens on port for connections from any CID. On a host, guests
// reach it at CID 2. Binding a port below 1024 needs CAP_NET_BIND_SERVICE.
func Listen(port uint32) (net.Listener, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("vsock socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock bind port %d: %w", port, err)
	}
	if err := unix.Listen(fd, 128); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock listen port %d: %w", port, err)
	}
	local := &Addr{CID: unix.VMADDR_CID_ANY, Port: port}
	if sa, err := unix.Getsockname(fd); err == nil {
		if vm, ok := sa.(*unix.SockaddrVM); ok {
			local = &Addr{CID: vm.CID, Port: vm.Port}
		}
	}
	// A non-blocking fd handed to os.NewFile is registered with the
	// runtime poller, so Accept parks instead of blocking a thread and
	// Close unblocks it.
	f := os.NewFile(uintptr(fd), "vsock-listener")
	rc, err := f.SyscallConn()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &listener{f: f, rc: rc, addr: local}, nil
}

type listener struct {
	f  *os.File
	rc interface {
		Read(func(uintptr) bool) error
	}
	addr *Addr
	// closed is set by Close. The raw connection of a closed file fails with
	// an error of the runtime's own ("use of closed file"), which is neither
	// os.ErrClosed nor net.ErrClosed, so Accept can't tell by the error.
	closed atomic.Bool
}

// Accept returns net.ErrClosed once the listener is closed.
func (l *listener) Accept() (net.Conn, error) {
	var (
		nfd  int
		sa   unix.Sockaddr
		aerr error
	)
	err := l.rc.Read(func(fd uintptr) bool {
		nfd, sa, aerr = unix.Accept4(int(fd), unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
		return !errors.Is(aerr, unix.EAGAIN)
	})
	if err != nil {
		if l.closed.Load() {
			return nil, net.ErrClosed
		}
		return nil, netError(err)
	}
	if aerr != nil {
		return nil, aerr
	}
	remote := &Addr{}
	if vm, ok := sa.(*unix.SockaddrVM); ok {
		remote = &Addr{CID: vm.CID, Port: vm.Port}
	}
	return newConn(nfd, l.addr, remote)
}

func (l *listener) Close() error {
	l.closed.Store(true)
	return l.f.Close()
}

func (l *listener) Addr() net.Addr { return l.addr }

// DefaultDialTimeout bounds a connect when ctx has no deadline.
const DefaultDialTimeout = 10 * time.Second

// Dial connects to port on cid (CIDHost from a guest).
func Dial(ctx context.Context, cid, port uint32) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("vsock socket: %w", err)
	}
	// The connect is blocking; vsock bounds it with its own connect
	// timeout, which is set from ctx here.
	timeout := DefaultDialTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
		if timeout <= 0 {
			unix.Close(fd)
			return nil, context.DeadlineExceeded
		}
	}
	tv := unix.NsecToTimeval(timeout.Nanoseconds())
	_ = unix.SetsockoptTimeval(fd, unix.AF_VSOCK, unix.SO_VM_SOCKETS_CONNECT_TIMEOUT, &tv)

	for {
		err = unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: port})
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock connect %d:%d: %w", cid, port, err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	local := &Addr{}
	if sa, err := unix.Getsockname(fd); err == nil {
		if vm, ok := sa.(*unix.SockaddrVM); ok {
			local = &Addr{CID: vm.CID, Port: vm.Port}
		}
	}
	return newConn(fd, local, &Addr{CID: cid, Port: port})
}

// conn is a connected vsock stream.
type conn struct {
	*os.File
	local, remote *Addr
}

func newConn(fd int, local, remote *Addr) (*conn, error) {
	f := os.NewFile(uintptr(fd), "vsock:"+remote.String())
	if f == nil {
		unix.Close(fd)
		return nil, errors.New("vsock: invalid file descriptor")
	}
	return &conn{File: f, local: local, remote: remote}, nil
}

// Read and Write report errors the way a net.Conn does: a deadline as an
// error with Timeout() true, a closed connection as net.ErrClosed.
func (c *conn) Read(b []byte) (int, error) {
	n, err := c.File.Read(b)
	return n, netError(err)
}

func (c *conn) Write(b []byte) (int, error) {
	n, err := c.File.Write(b)
	return n, netError(err)
}

func netError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrClosed) {
		return net.ErrClosed
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func (c *conn) LocalAddr() net.Addr  { return c.local }
func (c *conn) RemoteAddr() net.Addr { return c.remote }

// CloseWrite shuts down the sending side, so the peer reads EOF.
func (c *conn) CloseWrite() error {
	rc, err := c.File.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = unix.Shutdown(int(fd), unix.SHUT_WR)
	}); err != nil {
		return err
	}
	return serr
}
