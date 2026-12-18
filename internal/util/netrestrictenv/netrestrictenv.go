// Package netrestrictenv says whether the current process runs inside a
// restricted space, and where that space's egress proxy is. It has no
// dependencies so that low-level packages (the REST client) can use it.
package netrestrictenv

import (
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
)

const (
	// DialEnvVar selects the agent's local channel to the server; knot sets
	// it in restricted spaces.
	DialEnvVar = "KNOT_AGENT_DIAL"

	// ContainerDir is where the relay socket directory is mounted in a
	// restricted container.
	ContainerDir = "/run/knot"

	// SocketName is the relay socket's file name in that directory.
	SocketName = "agent.sock"

	// ListenSocket is where the agent of a restricted Apple container
	// listens (KNOT_AGENT_DIAL=listen:<path>). Apple publishes it to the
	// host with --publish-socket, and the knot server dials in. It lives in
	// /tmp because the socket must be on the container's root filesystem
	// (Apple does not reach a socket on a tmpfs or bind mount) in a
	// directory the agent, which runs as the space's user, can write.
	ListenSocket = "/tmp/.knot-agent.sock"

	// MarkerFile is written into restricted KVM virtual machines, which have
	// no relay socket to detect: it marks the machine as restricted for
	// processes whose environment was reset.
	MarkerFile = "/etc/knot/restricted"

	// EgressProxyPortEnvVar overrides the port of the agent's egress proxy.
	EgressProxyPortEnvVar = "KNOT_EGRESS_PROXY_PORT"

	// DefaultEgressProxyPort is the egress proxy port.
	DefaultEgressProxyPort = 3128
)

// EgressProxyPort returns the configured egress proxy port.
func EgressProxyPort() int {
	if p, err := strconv.Atoi(os.Getenv(EgressProxyPortEnvVar)); err == nil && p > 0 && p < 65536 {
		return p
	}
	return DefaultEgressProxyPort
}

// InNetworkRestrictedSpace reports whether this process runs in a restricted space:
// knot set the dial variable, the relay socket is mounted where knot mounts
// it into containers (or the agent of a restricted Apple container listens
// on its socket), or the marker knot writes into restricted VMs exists (the
// last ones still hold in a shell whose environment was reset).
func InNetworkRestrictedSpace() bool {
	if os.Getenv(DialEnvVar) != "" {
		return true
	}
	for _, path := range []string{ContainerDir + "/" + SocketName, ListenSocket} {
		if fi, err := os.Stat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return true
		}
	}
	_, err := os.Stat(MarkerFile)
	return err == nil
}

var (
	proxyOnce sync.Once
	proxyFunc func(*http.Request) (*url.URL, error)
)

// Proxy is an http.Transport Proxy function for knot's own clients. Outside
// a restricted space it returns no proxy, so server-side and desktop clients
// behave as they always have. Inside one it honours the proxy environment
// variables, and when they are missing (a shell with a reset environment)
// uses the agent's egress proxy on 127.0.0.1, since nothing else can
// leave the space.
func Proxy(req *http.Request) (*url.URL, error) {
	proxyOnce.Do(func() {
		if !InNetworkRestrictedSpace() {
			return
		}
		if os.Getenv("HTTPS_PROXY") != "" || os.Getenv("https_proxy") != "" ||
			os.Getenv("HTTP_PROXY") != "" || os.Getenv("http_proxy") != "" {
			proxyFunc = http.ProxyFromEnvironment
			return
		}
		fixed := &url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(EgressProxyPort())}
		proxyFunc = func(r *http.Request) (*url.URL, error) {
			if isLoopbackHost(r.URL.Hostname()) {
				return nil, nil
			}
			return fixed, nil
		}
	})
	if proxyFunc == nil {
		return nil, nil
	}
	return proxyFunc(req)
}

func isLoopbackHost(h string) bool {
	switch h {
	case "localhost", "127.0.0.1", "::1", "":
		return true
	}
	return false
}

// ForwardRefusal is what the knot CLI in a restricted space is told when it
// asks to set up, change or stop a port forward or tunnel: those are
// commanded from outside the space.
const ForwardRefusal = "this space is restricted: port forwards and tunnels are set up from outside it"

// APIRefusal is the knot API's answer to anything a restricted space asks
// that is not on its short allowlist. The knot CLI in a restricted space
// gives it for commands the server refuses there, rather than the failed
// connection the refusal would otherwise look like.
const APIRefusal = "this space is restricted: the knot API is not available from inside it"

// EventRefusal is the server's answer to an event raised in a restricted
// space whose template does not enable events; the agent passes it on to
// knot event and knot.event.
const EventRefusal = "this space is restricted: events are not enabled for it (events: true in its template's restrictions)"
