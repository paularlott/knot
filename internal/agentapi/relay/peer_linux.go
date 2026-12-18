//go:build linux

package relay

import (
	"net"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// peerSourceKey reads the connecting process's credentials and returns
// the container it runs in (see defaultSourceKey).
func peerSourceKey(conn *net.UnixConn) string {
	raw, err := conn.SyscallConn()
	if err != nil {
		return sourceUnidentified
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil || credErr != nil || cred == nil {
		return sourceUnidentified
	}
	if cred.Pid == 0 {
		// The peer is outside this server's PID namespace: nothing tells
		// sources apart, so only the global limits apply.
		return ""
	}
	return sourceKeyForPid(int(cred.Pid))
}

func sourceKeyForPid(pid int) string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
	if err != nil {
		return sourceUnidentified
	}
	if key := containerKeyFromCgroup(string(b)); key != "" {
		return key
	}
	return sourceUnidentified
}
