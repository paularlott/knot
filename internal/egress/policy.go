// Package egress holds what a restricted space's template allows: the
// restrictions block, the network allowlist declared under
// `restrictions.network.allow`, and the guard that keeps the server-side
// proxy from being a route into private networks.
//
// Everything here runs on the server. The agent inside the space only
// forwards requests; it is not trusted to decide anything.
package egress

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// Entry is one allowlist entry, "host:port".
type Entry struct {
	// Host is the lower-cased hostname without a "*." prefix, or the IP
	// literal's canonical text.
	Host string
	// Wildcard is set for "*.example.com": any subdomain of Host matches,
	// Host itself does not.
	Wildcard bool
	// IP is set when the entry names an address literal.
	IP   net.IP
	Port uint16
}

func (e Entry) String() string {
	h := e.Host
	if e.Wildcard {
		h = "*." + h
	}
	return net.JoinHostPort(h, strconv.Itoa(int(e.Port)))
}

// ParseEntry parses "host:port", "*.domain:port", "1.2.3.4:port" or
// "[::1]:port". The port is required.
func ParseEntry(s string) (Entry, error) {
	s = strings.TrimSpace(s)
	host, portStr, err := net.SplitHostPort(s)
	if err != nil {
		return Entry{}, fmt.Errorf("allow entry %q must be host:port", s)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return Entry{}, fmt.Errorf("allow entry %q has an invalid port", s)
	}
	host = normaliseHost(host)
	if host == "" {
		return Entry{}, fmt.Errorf("allow entry %q has no host", s)
	}

	e := Entry{Port: uint16(port)}
	if ip := net.ParseIP(host); ip != nil {
		e.IP = ip
		e.Host = ip.String()
		return e, nil
	}
	if strings.HasPrefix(host, "*.") {
		e.Wildcard = true
		host = host[2:]
	}
	if host == "" || strings.ContainsAny(host, "*/ ") {
		return Entry{}, fmt.Errorf("allow entry %q: only a leading *. wildcard is allowed", s)
	}
	e.Host = host
	return e, nil
}

func normaliseHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	h = strings.TrimSuffix(h, ".")
	return h
}

// Policy is a restricted space's network allowlist.
type Policy struct {
	Entries []Entry
}

// Match returns the entry allowing host:port. host is the name the client
// asked for; an IP the client supplied matches only an entry naming that
// same IP literal.
func (p *Policy) Match(host string, port uint16) (Entry, bool) {
	if p == nil {
		return Entry{}, false
	}
	host = normaliseHost(host)
	ip := net.ParseIP(host)
	for _, e := range p.Entries {
		if e.Port != port {
			continue
		}
		if e.IP != nil {
			if ip != nil && ip.Equal(e.IP) {
				return e, true
			}
			continue
		}
		if ip != nil {
			continue
		}
		if e.Wildcard {
			if strings.HasSuffix(host, "."+e.Host) {
				return e, true
			}
			continue
		}
		if host == e.Host {
			return e, true
		}
	}
	return Entry{}, false
}

// ParsePolicy builds a policy from the allow list.
func ParsePolicy(entries []string) (*Policy, error) {
	p := &Policy{}
	for _, s := range entries {
		e, err := ParseEntry(s)
		if err != nil {
			return nil, err
		}
		p.Entries = append(p.Entries, e)
	}
	return p, nil
}
