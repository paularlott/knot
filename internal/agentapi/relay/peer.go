package relay

import (
	"net"
	"regexp"
	"strconv"
	"strings"

	"github.com/paularlott/knot/internal/util/vsock"
)

// Relay connections are limited per source as well as in total, so one
// space cannot hold the relay's slots and keep other spaces' agents from
// reconnecting. A source is:
//
//   - for vsock, the peer's CID: the host assigns it to the VM, the guest
//     cannot choose it;
//   - for the unix socket, the container the connecting process runs in,
//     read from its cgroup (peerSourceKey, Linux only). SO_PEERCRED gives
//     the process id, as seen from the knot server's PID namespace, of the
//     process that called connect; /proc/<pid>/cgroup (world-readable)
//     names the container's scope (docker-<id>.scope, libpod-<id>.scope,
//     /docker/<id>, crio-<id>.scope). uid and gid do not tell containers
//     apart: rootless podman maps every container's root to the same host
//     user, and docker containers share host uids. The outermost path
//     segment holding a container id is used, so cgroups a space creates
//     beneath its own do not count as new sources.
//
// sourceUnidentified is the shared bucket for unix peers whose process is
// gone by the time it is looked up (a space can connect from a process
// that exits at once) or whose cgroup cannot be read. Agents are
// long-lived processes and always identify. An empty key (no per-source
// limit, only the global ones) is used when the server cannot see the
// peer's process at all: SO_PEERCRED reports pid 0 when the peer is outside
// the server's PID namespace, as when the knot server itself runs in a
// container.
const sourceUnidentified = "unix:unidentified"

// containerIdSegment matches a cgroup path segment that names a container:
// a 64-hex id, optionally with a runtime prefix and a .scope suffix.
var containerIdSegment = regexp.MustCompile(`^(?:[a-z0-9_]+-)?([0-9a-f]{64})(?:\.scope)?$`)

// containerKeyFromCgroup returns the source key for a process from the
// contents of its /proc/<pid>/cgroup: the outermost container id on its
// unified (or first) hierarchy, else the cgroup path itself.
func containerKeyFromCgroup(content string) string {
	var unified, first string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if first == "" {
			first = parts[2]
		}
		if parts[0] == "0" && parts[1] == "" {
			unified = parts[2]
		}
	}
	path := unified
	if path == "" {
		path = first
	}
	if path == "" {
		return ""
	}
	for _, seg := range strings.Split(path, "/") {
		if m := containerIdSegment.FindStringSubmatch(seg); m != nil {
			return "ctr:" + m[1]
		}
	}
	return "cgroup:" + path
}

// defaultSourceKey identifies the source of a relay connection.
func defaultSourceKey(conn net.Conn) string {
	if peer, ok := conn.RemoteAddr().(*vsock.Addr); ok {
		return "vsock:" + strconv.FormatUint(uint64(peer.CID), 10)
	}
	if uc, ok := conn.(*net.UnixConn); ok {
		return peerSourceKey(uc)
	}
	return ""
}
