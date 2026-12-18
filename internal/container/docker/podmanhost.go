package docker

import (
	"context"
	"net"
	"strconv"
	"strings"

	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/dns"
	"github.com/paularlott/knot/internal/util/hostalias"
)

// Rootless podman networks containers with pasta, which copies the host's
// primary address into the container: traffic to that address never leaves
// the container. A space handed the host's own IP or a name for it (knot's
// ${{ host_ip }} default) can't fetch its agent or reach the server, so podman
// spaces are pointed at podman's host-gateway address instead.
const (
	podmanHostGateway = "host-gateway"
	podmanHostAlias   = container.PodmanHostAlias
)

// podman 5.3 is the first to map host-gateway and host.containers.internal to
// an address pasta forwards to the host (--map-guest-addr). Before it both
// point at the host's IP, which is no better; podman 4 uses slirp4netns,
// where the host's IP works, so older podman keeps today's behaviour.
var podmanHostGatewayMin = [3]int{5, 3, 0}

// podmanNeedsHostGateway reports whether this podman is rootless and new
// enough for host-gateway. Rootful podman's bridge reaches the host's IP. Any
// error means no: the space is created as before.
func (c *DockerClient) podmanNeedsHostGateway(ctx context.Context) bool {
	var info struct {
		ServerVersion   string
		SecurityOptions []string
	}
	if _, err := c.httpClient.GetJSON(ctx, "/v1.41/info", &info); err != nil {
		c.Logger.Debug("podman info failed, leaving the server address as is", "error", err)
		return false
	}
	return contains(info.SecurityOptions, "name=rootless") && versionAtLeast(info.ServerVersion, podmanHostGatewayMin)
}

// reachServerFromPodman points a rootless podman space at the server through
// host-gateway where it would otherwise be handed this host's own address.
func (c *DockerClient) reachServerFromPodman(ctx context.Context, cfgURL, cfgAgentEndpoint string, spec *jobSpec) {
	switch {
	case spec.Network == "host", spec.Network == "none",
		strings.HasPrefix(spec.Network, "container:"), strings.HasPrefix(spec.Network, "ns:"):
		// On the host's network the host's IP works; with none there is no network.
		return
	}
	if !c.podmanNeedsHostGateway(ctx) {
		return
	}
	hosts, env := planServerReach(spec.Environment, cfgURL, cfgAgentEndpoint, ownAddress(), dns.LookupIP)
	spec.Environment = env
	spec.AddHost = mergeHosts(spec.AddHost, hosts)
}

// planServerReach decides how a podman space reaches the server at serverURL
// and agentEndpoint, given which addresses are this host's own (isOwn) and a
// resolver. A name that resolves to this host gets a "<name>:host-gateway"
// host entry, keeping the name for TLS. An own IP literal is replaced by
// host.containers.internal in env values that carry the URL or endpoint. The
// agent fetch's KNOT_SERVER_RESOLVE pin to an own IP is dropped (the name now
// resolves from /etc/hosts), KNOT_SERVER_DNS at an own IP moves to
// host.containers.internal, and the replaced IPs are passed to the agent
// (hostalias), which dials addresses the server reports later the same way.
// Addresses of other machines are left alone.
func planServerReach(env []string, serverURL, agentEndpoint string, isOwn func(net.IP) bool, lookup func(string) ([]string, error)) ([]string, []string) {
	serverURL = strings.TrimSuffix(serverURL, "/")
	var hosts []string
	replace := map[string]string{}
	for _, addr := range []string{serverURL, agentEndpoint} {
		if strings.HasPrefix(addr, "srv+") {
			continue
		}
		host, _ := hostPortOf(addr)
		if host == "" {
			continue
		}
		if ip := net.ParseIP(host); ip != nil {
			if isOwn(ip) {
				replace[host] = podmanHostAlias
			}
			continue
		}
		ips, err := lookup(host)
		if err != nil {
			continue
		}
		for _, s := range ips {
			if ip := net.ParseIP(s); ip != nil && isOwn(ip) {
				if entry := host + ":" + podmanHostGateway; !contains(hosts, entry) {
					hosts = append(hosts, entry)
				}
				break
			}
		}
	}

	newURL := hostalias.Rewrite(serverURL, replace)
	newEndpoint := hostalias.Rewrite(agentEndpoint, replace)
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key, value, _ := strings.Cut(kv, "=")
		switch {
		case key == container.AgentServerResolveEnv:
			// "<host>:<port>:<ip>"
			if i := strings.LastIndex(value, ":"); i >= 0 {
				if ip := net.ParseIP(value[i+1:]); ip != nil && isOwn(ip) {
					continue
				}
			}
		case key == container.AgentServerDNSEnv:
			// "<ip>:<port>"
			if h, p, err := net.SplitHostPort(value); err == nil {
				if ip := net.ParseIP(h); ip != nil && isOwn(ip) {
					kv = key + "=" + net.JoinHostPort(podmanHostAlias, p)
				}
			}
		case serverURL != "" && (value == serverURL || strings.HasPrefix(value, serverURL+"/")):
			kv = key + "=" + newURL + value[len(serverURL):]
		case agentEndpoint != "" && value == agentEndpoint:
			kv = key + "=" + newEndpoint
		}
		out = append(out, kv)
	}
	// The agent otherwise dials the server's own URL, reported at
	// registration (port forwards, tunnels, scripts), and the agent
	// endpoints of the zone's other servers as given.
	if len(replace) > 0 {
		out = append(out, hostalias.EnvVar+"="+hostalias.Encode(replace))
	}
	return hosts, out
}

// mergeHosts adds ours to the template's add_host entries; the template's
// entry wins when both name the same host.
func mergeHosts(template, ours []string) []string {
	names := map[string]bool{}
	for _, h := range template {
		name, _, _ := strings.Cut(h, ":")
		names[strings.ToLower(strings.TrimSpace(name))] = true
	}
	out := append([]string(nil), template...)
	for _, h := range ours {
		name, _, _ := strings.Cut(h, ":")
		if !names[strings.ToLower(name)] {
			out = append(out, h)
		}
	}
	return out
}

// hostPortOf returns the host and port of a URL or host:port.
func hostPortOf(addr string) (string, string) {
	if i := strings.Index(addr, "://"); i >= 0 {
		addr = addr[i+3:]
	}
	if i := strings.IndexAny(addr, "/?#"); i >= 0 {
		addr = addr[:i]
	}
	if h, p, err := net.SplitHostPort(addr); err == nil {
		return h, p
	}
	return strings.Trim(addr, "[]"), ""
}

// ownAddress reports whether an IP is one of this host's non-loopback
// interface addresses (loopback inside a container is the container itself).
func ownAddress() func(net.IP) bool {
	addrs, _ := net.InterfaceAddrs()
	var own []net.IP
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			own = append(own, ipnet.IP)
		}
	}
	return func(ip net.IP) bool {
		for _, o := range own {
			if o.Equal(ip) {
				return true
			}
		}
		return false
	}
}

// versionAtLeast compares a "5.7.0" style version (suffixes like -dev are
// ignored) against min.
func versionAtLeast(v string, min [3]int) bool {
	parts := strings.SplitN(v, ".", 3)
	for i := 0; i < 3; i++ {
		n := 0
		if i < len(parts) {
			digits := parts[i]
			if j := strings.IndexFunc(digits, func(r rune) bool { return r < '0' || r > '9' }); j >= 0 {
				digits = digits[:j]
			}
			var err error
			if n, err = strconv.Atoi(digits); err != nil {
				return false
			}
		}
		if n != min[i] {
			return n > min[i]
		}
	}
	return true
}
