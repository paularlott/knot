//go:build windows

package relay

import "syscall"

// errConnRefusedOS is the error Windows gives for a refused connection,
// WSAECONNREFUSED, which does not match syscall.ECONNREFUSED there.
const errConnRefusedOS = syscall.Errno(10061)
