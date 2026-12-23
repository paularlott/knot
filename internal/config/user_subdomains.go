package config

import (
	"net/url"
	"strings"
)

// The keywords of UserSubdomains; any other value names a group.
const (
	UserSubdomainsOff = "off"
	UserSubdomainsOn  = "on"
)

// NormalizeUserSubdomains reads the user_subdomains setting: off (also
// false or empty) and on (also true) in any case, else the name of the
// group whose members get per-user hosts, trimmed.
func NormalizeUserSubdomains(value string) string {
	value = strings.TrimSpace(value)
	switch strings.ToLower(value) {
	case "", UserSubdomainsOff, "false":
		return UserSubdomainsOff
	case UserSubdomainsOn, "true":
		return UserSubdomainsOn
	}
	return value
}

// UserSubdomainsEnabled says whether per-user web hosts may be served at
// all: a wildcard domain is set and user_subdomains is not off.
func (cfg *ServerConfig) UserSubdomainsEnabled() bool {
	return cfg != nil && cfg.WildcardDomain != "" && cfg.UserSubdomains != "" && cfg.UserSubdomains != UserSubdomainsOff
}

// UserSubdomainsGroup is the group whose members get per-user web hosts,
// empty when they are served to everyone or to nobody.
func (cfg *ServerConfig) UserSubdomainsGroup() string {
	if !cfg.UserSubdomainsEnabled() || cfg.UserSubdomains == UserSubdomainsOn {
		return ""
	}
	return cfg.UserSubdomains
}

// WildcardHostDomain is the wildcard domain as hosts end with it: without
// the leading "*." and any port, lowercased, e.g. "knot.example.com".
func (cfg *ServerConfig) WildcardHostDomain() string {
	if cfg == nil {
		return ""
	}
	return hostDomain(cfg.WildcardDomain)
}

// PerUserDomain is the domain per-user web hosts are under, as it was set:
// user_domain, or the wildcard domain when that is not set or is the same
// domain. Empty when there are no per-user hosts.
func (cfg *ServerConfig) PerUserDomain() string {
	if !cfg.UserSubdomainsEnabled() {
		return ""
	}
	if d := hostDomain(cfg.UserDomain); d == "" || d == cfg.WildcardHostDomain() {
		return cfg.WildcardDomain
	}
	return cfg.UserDomain
}

// SeparateUserDomain is the domain per-user web hosts are under, as hosts
// end with it, when it is not the wildcard domain. Else empty.
func (cfg *ServerConfig) SeparateUserDomain() string {
	d := hostDomain(cfg.PerUserDomain())
	if d == cfg.WildcardHostDomain() {
		return ""
	}
	return d
}

// UserDomainClash says whether a user can't have hosts under a user_domain
// of its own, as <user>.<user_domain> is, or is a parent of, the server's
// or tunnel server's host, or the tunnel or wildcard domain, which all come
// first. Those at or above user_domain don't clash: a tunnel's or space's
// flat host has one label before its domain, so never the per-user shape.
func (cfg *ServerConfig) UserDomainClash(username string) bool {
	domain := cfg.SeparateUserDomain()
	if domain == "" {
		return false
	}
	own := "." + strings.ToLower(username) + "." + domain
	for _, reserved := range []string{urlHost(cfg.URL), urlHost(cfg.TunnelServer), hostDomain(cfg.TunnelDomain), cfg.WildcardHostDomain()} {
		if strings.HasSuffix("."+reserved, own) {
			return true
		}
	}
	return false
}

// IsUserDomainHost says whether host, without a port, has the per-user
// shape under a user_domain of its own: exactly two labels before it, the
// second one not a username that clashes.
func (cfg *ServerConfig) IsUserDomainHost(host string) bool {
	domain := cfg.SeparateUserDomain()
	if domain == "" {
		return false
	}
	prefix, ok := strings.CutSuffix(strings.ToLower(host), "."+domain)
	name, user, _ := strings.Cut(prefix, ".")
	return ok && name != "" && user != "" && !strings.Contains(user, ".") && !cfg.UserDomainClash(user)
}

// urlHost is the host of a URL, lowercased and without its port.
func urlHost(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// hostDomain is a domain setting as hosts end with it.
func hostDomain(setting string) string {
	d := strings.TrimPrefix(strings.TrimPrefix(setting, "*"), ".")
	if i := strings.LastIndexByte(d, ':'); i >= 0 && !strings.Contains(d[i:], "]") {
		d = d[:i]
	}
	return strings.ToLower(d)
}
