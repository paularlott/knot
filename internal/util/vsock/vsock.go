// Package vsock is a minimal AF_VSOCK stream transport: a listener on the
// host side and a dialer in a guest, as net.Listener and net.Conn. It is
// built on golang.org/x/sys/unix and works on Linux only; elsewhere Listen
// and Dial return ErrUnsupported, so callers compile on every platform.
//
// Restricted KVM spaces use it: the VM has no network device, only a vsock
// device, and its agent reaches the knot server's relay on the host (CID 2).
package vsock

import (
	"errors"
	"fmt"
)

const (
	// CIDHost is the context ID of the host, as seen from a guest.
	CIDHost = 2
)

// ErrUnsupported is returned on platforms without AF_VSOCK.
var ErrUnsupported = errors.New("vsock is only supported on Linux")

// Addr is a vsock address.
type Addr struct {
	CID  uint32
	Port uint32
}

// Network returns "vsock".
func (a *Addr) Network() string { return "vsock" }

// String returns "vsock:<cid>:<port>".
func (a *Addr) String() string { return fmt.Sprintf("vsock:%d:%d", a.CID, a.Port) }
