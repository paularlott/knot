package config

import "strings"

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
	d := strings.TrimPrefix(strings.TrimPrefix(cfg.WildcardDomain, "*"), ".")
	if i := strings.LastIndexByte(d, ':'); i >= 0 && !strings.Contains(d[i:], "]") {
		d = d[:i]
	}
	return strings.ToLower(d)
}
