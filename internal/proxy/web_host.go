package proxy

import (
	"net"
	"strings"

	"github.com/paularlott/knot/internal/config"
)

// webHost is what a host under the wildcard or user domain names.
type webHost struct {
	User    string // the space's owner, by username or its form without a dot
	Name    string // the space, alt name or pool, possibly shortened
	Port    string // a port number, "vnc", "code", or empty for the default web port
	PerUser bool   // the per-user form, <name>[--<port>].<user>.<domain>
}

// readWebHost reads a host of a space's web port, under the server's
// wildcard domain or its user_domain. Once user_domain is set per-user hosts
// are read under it alone, and nothing else is.
func readWebHost(host string, cfg *config.ServerConfig) (webHost, bool) {
	if cfg.SeparateUserDomain() == "" {
		return parseWebHost(host, cfg.WildcardHostDomain(), cfg.UserSubdomainsEnabled())
	}
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	if cfg.IsUserDomainHost(name) {
		return parseWebHost(host, cfg.SeparateUserDomain(), true)
	}
	return parseWebHost(host, cfg.WildcardHostDomain(), false)
}

// parseWebHost reads a host under the wildcard domain, domain as hosts end
// with it ("knot.example.com"). The flat forms are one label before the
// domain: <user>--<name>--<port>, <user>--<name>--vnc, <user>--<name>--code
// for code-server, and <user>--<name> for the default web port. With
// perUser, two labels are also read: <name>.<user> for the default web port
// and <name>--<port>.<user>. Web VNC and code-server have no per-user form.
// With no domain only the first label is read, as a flat form.
func parseWebHost(host, domain string, perUser bool) (webHost, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	domain = strings.ToLower(domain)

	var labels []string
	if domain == "" {
		labels = []string{strings.SplitN(host, ".", 2)[0]}
	} else {
		prefix, ok := strings.CutSuffix(host, "."+domain)
		if !ok || prefix == "" {
			return webHost{}, false
		}
		labels = strings.Split(prefix, ".")
	}

	switch {
	case len(labels) == 1:
		parts := strings.Split(labels[0], "--")
		if (len(parts) != 2 && len(parts) != 3) || !nonEmpty(parts) {
			return webHost{}, false
		}
		h := webHost{User: parts[0], Name: parts[1]}
		if len(parts) == 3 {
			if parts[2] != "vnc" && parts[2] != "code" && !isPortNumber(parts[2]) {
				return webHost{}, false
			}
			h.Port = parts[2]
		}
		return h, true

	case len(labels) == 2 && perUser:
		parts := strings.Split(labels[0], "--")
		if len(parts) > 2 || !nonEmpty(parts) || labels[1] == "" {
			return webHost{}, false
		}
		h := webHost{User: labels[1], Name: parts[0], PerUser: true}
		if len(parts) == 2 {
			if !isPortNumber(parts[1]) {
				return webHost{}, false
			}
			h.Port = parts[1]
		}
		return h, true
	}
	return webHost{}, false
}

func nonEmpty(parts []string) bool {
	for _, p := range parts {
		if p == "" {
			return false
		}
	}
	return true
}

// isPortNumber says whether s is a port number, 1 to 65535.
func isPortNumber(s string) bool {
	if s == "" || len(s) > 5 {
		return false
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= 1 && n <= 65535
}
