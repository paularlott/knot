//go:build !linux

package vsock

import (
	"context"
	"net"
)

// Listen is not supported on this platform.
func Listen(port uint32) (net.Listener, error) { return nil, ErrUnsupported }

// Dial is not supported on this platform.
func Dial(ctx context.Context, cid, port uint32) (net.Conn, error) { return nil, ErrUnsupported }
