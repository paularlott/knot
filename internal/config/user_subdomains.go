package config

import (
	"fmt"
	"strings"
)

// The settings of UserSubdomains.
const (
	UserSubdomainsOff   = "off"
	UserSubdomainsOn    = "on"
	UserSubdomainsGroup = "group"
)

// NormalizeUserSubdomains checks the user_subdomains setting and its group,
// and returns the setting lowercased, off when empty. The group mode needs
// a group name.
func NormalizeUserSubdomains(mode, group string) (string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "", UserSubdomainsOff:
		return UserSubdomainsOff, nil
	case UserSubdomainsOn:
		return mode, nil
	case UserSubdomainsGroup:
		if strings.TrimSpace(group) == "" {
			return "", fmt.Errorf("user_subdomains is group but user_subdomain_group names no group")
		}
		return mode, nil
	}
	return "", fmt.Errorf("user_subdomains must be off, on or group, not %q", mode)
}

// UserSubdomainsEnabled says whether per-user web hosts may be served at
// all: a wildcard domain is set and user_subdomains is not off.
func (cfg *ServerConfig) UserSubdomainsEnabled() bool {
	return cfg != nil && cfg.WildcardDomain != "" && (cfg.UserSubdomains == UserSubdomainsOn || cfg.UserSubdomains == UserSubdomainsGroup)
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
