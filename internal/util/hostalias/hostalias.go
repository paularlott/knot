// Package hostalias rewrites server addresses that a space reaches under
// another name. Rootless podman spaces can't reach the host's own IP and use
// host.containers.internal instead (internal/container/docker/podmanhost.go);
// the server tells the agent in EnvVar, so that addresses the server reports
// later (its URL, other servers' agent endpoints) are dialled the same way.
package hostalias

import (
	"os"
	"sort"
	"strings"
	"sync"
)

// EnvVar holds the mapping as "<ip>=<name>[,<ip>=<name>...]".
const EnvVar = "KNOT_SPACE_HOST_MAP"

// FromEnv returns this process's mapping, read once.
var FromEnv = sync.OnceValue(func() map[string]string { return Parse(os.Getenv(EnvVar)) })

// Encode formats a mapping for EnvVar, in a stable order.
func Encode(m map[string]string) string {
	pairs := make([]string, 0, len(m))
	for from, to := range m {
		pairs = append(pairs, from+"="+to)
	}
	sort.Strings(pairs)
	return strings.Join(pairs, ",")
}

// Parse reads an EnvVar value; malformed pairs are skipped.
func Parse(s string) map[string]string {
	m := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		from, to, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && from != "" && to != "" {
			m[from] = to
		}
	}
	return m
}

// Rewrite replaces the host of a URL or host:port when m maps it, keeping
// the scheme, port and path.
func Rewrite(addr string, m map[string]string) string {
	if len(m) == 0 {
		return addr
	}
	prefix, rest := "", addr
	if i := strings.Index(addr, "://"); i >= 0 {
		prefix, rest = addr[:i+3], addr[i+3:]
	}
	hostport, suffix := rest, ""
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		hostport, suffix = rest[:i], rest[i:]
	}
	host, port := hostport, ""
	if strings.HasPrefix(hostport, "[") {
		// [v6] or [v6]:port
		if i := strings.Index(hostport, "]"); i >= 0 {
			host, port = hostport[1:i], strings.TrimPrefix(hostport[i+1:], ":")
		}
	} else if i := strings.LastIndex(hostport, ":"); i >= 0 && strings.Count(hostport, ":") == 1 {
		host, port = hostport[:i], hostport[i+1:]
	}
	to, ok := m[host]
	if !ok {
		return addr
	}
	if port != "" {
		to += ":" + port
	}
	return prefix + to + suffix
}
