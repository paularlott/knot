//go:build !linux

package relay

import "net"

// peerSourceKey has nothing to go on off Linux, where the relay does not
// run in production; only the global limits apply.
func peerSourceKey(conn *net.UnixConn) string { return "" }
