package runtime

import (
	"fmt"
	"os"
	goruntime "runtime"
	"strings"
	"sync/atomic"

	"github.com/paularlott/knot/internal/agentapi/relay"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/rest"
)

// Restricted spaces need the knot server and the container runtime on the
// same Linux kernel: the space's agent reaches the server through a unix
// socket bind-mounted from the server's filesystem. That fails when the
// runtime is reached over TCP (it runs elsewhere) or the server is not on
// Linux (macOS and Windows run containers in a VM, and unix sockets do not
// cross into it: on macOS the mounted socket is visible but connect is
// refused). Docker Desktop runs a VM on Linux too.

// Apple containers each run in their own VM, so no host socket reaches
// them either; but Apple can publish a socket the container listens on to
// the host. A restricted Apple container's agent listens on it and the knot
// server dials in (relay.ServeReverse). That needs a macOS server with the
// container CLI, and the relay dialling the published sockets.

// KVM virtual machines have no NIC when restricted; their agent reaches the
// server's relay over vsock. That needs a Linux server, the host's vsock
// device (/dev/vhost-vsock, opened by QEMU) and the relay's vsock listener.

var (
	netRestrictionRelayReady      atomic.Bool
	kvmNetRestrictionRelayReady   atomic.Bool
	appleNetRestrictionRelayReady atomic.Bool
)

// SetAppleNetRestrictionRelayReady records whether the relay is dialling the
// published sockets of restricted Apple containers.
func SetAppleNetRestrictionRelayReady(ready bool) {
	appleNetRestrictionRelayReady.Store(ready)
}

// SetNetRestrictionRelayReady records whether this server's relay socket is up.
func SetNetRestrictionRelayReady(ready bool) {
	netRestrictionRelayReady.Store(ready)
}

// SetKVMNetRestrictionRelayReady records whether the relay's vsock listener,
// which restricted KVM spaces' agents dial, is up.
func SetKVMNetRestrictionRelayReady(ready bool) {
	kvmNetRestrictionRelayReady.Store(ready)
}

// vhostVsockDevice is the host device QEMU opens for a guest's vsock.
const vhostVsockDevice = "/dev/vhost-vsock"

// runtimeHost is the configured host string of a container runtime.
func runtimeHost(rt string) string {
	cfg := config.GetServerConfig()
	if cfg == nil {
		return ""
	}
	switch rt {
	case model.PlatformDocker:
		return cfg.Docker.Host
	case model.PlatformPodman:
		return cfg.Podman.Host
	}
	return ""
}

// NetRestrictionUnavailableReason says why this server cannot run restricted
// spaces on rt ("docker", "podman", "apple" or "kvm"), or "" when it can as
// far as can be told without asking the runtime; the docker driver also
// checks the runtime itself (Docker Desktop) when a space starts.
func NetRestrictionUnavailableReason(rt string) string {
	switch rt {
	case model.PlatformKvm:
		_, err := os.Stat(vhostVsockDevice)
		return kvmNetRestrictionUnavailableReason(goruntime.GOOS, err == nil, kvmNetRestrictionRelayReady.Load())
	case model.PlatformApple:
		socketDir := ""
		if cfg := config.GetServerConfig(); cfg != nil {
			socketDir = cfg.RestrictedSocketDir
		}
		return appleNetRestrictionUnavailableReason(goruntime.GOOS, socketDir, appleNetRestrictionRelayReady.Load())
	}
	return netRestrictionUnavailableReason(rt, goruntime.GOOS, runtimeHost(rt), netRestrictionRelayReady.Load())
}

// exampleSpaceId has the length of every space id, for the socket path
// check.
const exampleSpaceId = "00000000-0000-0000-0000-000000000000"

func appleNetRestrictionUnavailableReason(goos, socketDir string, relayReady bool) string {
	if goos != "darwin" {
		return fmt.Sprintf("restricted Apple container spaces need a knot server on macOS, not %s", goos)
	}
	if path := relay.ReverseSocketPath(socketDir, exampleSpaceId); len(path) > relay.MaxUnixSocketPath {
		return fmt.Sprintf("restricted Apple container spaces are not available: their socket paths under server.restricted.socket_dir would be %d bytes, over the %d macOS allows; set a shorter directory", len(path), relay.MaxUnixSocketPath)
	}
	if !relayReady {
		return "restricted Apple container spaces are not available: the relay for Apple containers did not start (see the server log)"
	}
	return ""
}

func kvmNetRestrictionUnavailableReason(goos string, vhostVsock, relayReady bool) string {
	if goos != "linux" {
		return fmt.Sprintf("restricted KVM spaces need a knot server on Linux, not %s", goos)
	}
	if !vhostVsock {
		return "restricted KVM spaces need vsock on the host: " + vhostVsockDevice + " is missing (load the vhost_vsock kernel module)"
	}
	if !relayReady {
		return "restricted KVM spaces are not available: the relay's vsock listener is not running (server.restricted.vsock_port is 0, or it failed to start: see the server log)"
	}
	return ""
}

func netRestrictionUnavailableReason(rt, goos, host string, relayReady bool) string {
	if rt != model.PlatformDocker && rt != model.PlatformPodman {
		return fmt.Sprintf("restricted spaces run on docker, podman, apple or kvm, not %s", rt)
	}
	if goos != "linux" {
		return fmt.Sprintf("restricted spaces need a knot server on Linux: on %s containers run in a virtual machine the relay socket cannot reach", goos)
	}
	if !rest.IsUnixSocketHost(host) {
		return fmt.Sprintf("restricted spaces need the %s runtime on a local unix socket, not %s", rt, host)
	}
	if IsDesktopVMSocket(host) {
		return fmt.Sprintf("restricted spaces cannot run on %s Desktop, which runs containers in a virtual machine", rt)
	}
	if !relayReady {
		return "restricted spaces are not available: the relay socket did not start (see the server log)"
	}
	return ""
}

// IsDesktopVMSocket reports whether a runtime socket path belongs to a
// desktop product that runs containers in a VM.
func IsDesktopVMSocket(host string) bool {
	h := strings.ToLower(host)
	for _, marker := range []string{"/.docker/desktop/", "/.orbstack/", "/.colima/", "/.rd/", "/podman-machine"} {
		if strings.Contains(h, marker) {
			return true
		}
	}
	return false
}

// DetectNetRestrictionRuntimes returns the available runtimes on this node
// that can host restricted spaces: docker and podman on Linux, apple on
// macOS, and "kvm" when the node runs KVM and has vsock with the relay
// listening on it. Nodes gossip
// it as their restriction metadata, and placement only puts restricted spaces
// on nodes listing the template's runtime.
func DetectNetRestrictionRuntimes() []string {
	var out []string
	for _, rt := range DetectAllAvailableRuntimesWithKVM() {
		if NetRestrictionUnavailableReason(rt) == "" {
			out = append(out, rt)
		}
	}
	return out
}

// ContainerRuntimeFor returns the runtime that runs a space of the generic
// "container" platform on this node: the first available in preference
// order. For a restricted space it is the first that can restrict here, else
// the first that could (so a space can still be stopped and removed while,
// say, the relay is down; starting it is refused by the driver). On macOS
// that is always Apple containers, never docker or podman, which cannot
// restrict there (their containers run in a shared VM the relay socket
// cannot reach). "" when there is none.
func ContainerRuntimeFor(netRestricted bool) string {
	if !netRestricted {
		return DetectLocalContainerRuntime()
	}
	return netRestrictedContainerRuntime(goruntime.GOOS, DetectAllAvailableRuntimes(), NetRestrictionUnavailableReason)
}

func netRestrictedContainerRuntime(goos string, available []string, unavailable func(rt string) string) string {
	var candidates []string
	for _, rt := range available {
		switch {
		case rt == model.PlatformKvm:
		case goos == "darwin":
			if rt == model.PlatformApple {
				candidates = append(candidates, rt)
			}
		case rt == model.PlatformDocker || rt == model.PlatformPodman:
			candidates = append(candidates, rt)
		}
	}
	for _, rt := range candidates {
		if unavailable(rt) == "" {
			return rt
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return ""
}
