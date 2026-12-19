//go:build !windows

package relay

import "syscall"

// errConnRefusedOS is the error the OS gives for a refused connection;
// see connrefused_windows.go for why it is not always ECONNREFUSED.
const errConnRefusedOS = syscall.ECONNREFUSED
