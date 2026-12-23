package config

import "testing"

func TestNormalizeUserSubdomains(t *testing.T) {
	for in, want := range map[string]string{
		"":          UserSubdomainsOff,
		"  ":        UserSubdomainsOff,
		"off":       UserSubdomainsOff,
		" OFF ":     UserSubdomainsOff,
		"False":     UserSubdomainsOff,
		"on":        UserSubdomainsOn,
		" On ":      UserSubdomainsOn,
		"true":      UserSubdomainsOn,
		" Web Devs": "Web Devs",
		"group":     "group",
		"online":    "online",
	} {
		if got := NormalizeUserSubdomains(in); got != want {
			t.Errorf("NormalizeUserSubdomains(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUserSubdomainsEnabled(t *testing.T) {
	var none *ServerConfig
	if none.UserSubdomainsEnabled() {
		t.Error("nil config enabled")
	}
	for _, c := range []struct {
		cfg   ServerConfig
		want  bool
		group string
	}{
		{ServerConfig{WildcardDomain: "*.k.example.com", UserSubdomains: UserSubdomainsOn}, true, ""},
		{ServerConfig{WildcardDomain: "*.k.example.com", UserSubdomains: "Web Devs"}, true, "Web Devs"},
		{ServerConfig{WildcardDomain: "*.k.example.com", UserSubdomains: UserSubdomainsOff}, false, ""},
		{ServerConfig{WildcardDomain: "*.k.example.com"}, false, ""},
		{ServerConfig{UserSubdomains: UserSubdomainsOn}, false, ""},
		{ServerConfig{UserSubdomains: "Web Devs"}, false, ""},
	} {
		if got := c.cfg.UserSubdomainsEnabled(); got != c.want {
			t.Errorf("%+v: UserSubdomainsEnabled = %v, want %v", c.cfg, got, c.want)
		}
		if got := c.cfg.UserSubdomainsGroup(); got != c.group {
			t.Errorf("%+v: UserSubdomainsGroup = %q, want %q", c.cfg, got, c.group)
		}
	}
}

func TestWildcardHostDomain(t *testing.T) {
	for in, want := range map[string]string{
		"*.Knot.Example.com":      "knot.example.com",
		"*.knot.example.com:8443": "knot.example.com",
		".knot.example.com":       "knot.example.com",
		"knot.example.com":        "knot.example.com",
		"":                        "",
	} {
		if got := (&ServerConfig{WildcardDomain: in}).WildcardHostDomain(); got != want {
			t.Errorf("WildcardHostDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPerUserDomain(t *testing.T) {
	for _, c := range []struct {
		wildcard, user, subdomains string
		want, separate             string
	}{
		{"*.k.example.com:8443", "", "on", "*.k.example.com:8443", ""},
		{"*.k.example.com", "*.Example.com:9443", "on", "*.Example.com:9443", "example.com"},
		{"*.k.example.com", ".example.com", "on", ".example.com", "example.com"},
		{"*.k.example.com", "example.com", "Web Devs", "example.com", "example.com"},
		{"*.example.com", "*.u.example.com", "on", "*.u.example.com", "u.example.com"},
		// The wildcard domain, however it is written, is as if not set.
		{"*.k.example.com:8443", "K.Example.com", "on", "*.k.example.com:8443", ""},
		{"*.k.example.com", "*", "on", "*.k.example.com", ""},
		// No per-user hosts.
		{"*.k.example.com", "*.example.com", "off", "", ""},
		{"", "*.example.com", "on", "", ""},
	} {
		cfg := &ServerConfig{WildcardDomain: c.wildcard, UserDomain: c.user, UserSubdomains: c.subdomains}
		if got := cfg.PerUserDomain(); got != c.want {
			t.Errorf("%+v: PerUserDomain = %q", c, got)
		}
		if got := cfg.SeparateUserDomain(); got != c.separate {
			t.Errorf("%+v: SeparateUserDomain = %q", c, got)
		}
	}
}

func TestUserDomainClash(t *testing.T) {
	base := ServerConfig{
		URL:            "https://Knot.example.com:3000",
		WildcardDomain: "*.apps.example.com",
		TunnelServer:   "https://tun.edge.example.com",
		TunnelDomain:   ".tunnel.example.com",
		UserSubdomains: UserSubdomainsOn,
		UserDomain:     "*.example.com",
	}
	for user, want := range map[string]bool{
		"alice":  false,
		"Knot":   true, // the server's host
		"edge":   true, // holds the tunnel server's host
		"tunnel": true, // the tunnel domain
		"Apps":   true, // the wildcard domain
		"app":    false,
		"tun":    false,
	} {
		if got := base.UserDomainClash(user); got != want {
			t.Errorf("UserDomainClash(%q) = %v, want %v", user, got, want)
		}
	}

	// Domains at or above user_domain take no user's hosts, but one user's
	// may still be the server's.
	above := ServerConfig{URL: "https://bob.u.example.com", TunnelDomain: ".u.example.com", WildcardDomain: "*.example.com", UserSubdomains: UserSubdomainsOn, UserDomain: "u.example.com"}
	if above.UserDomainClash("alice") || !above.UserDomainClash("bob") {
		t.Error("user_domain under the wildcard domain: alice clashes or bob does not")
	}

	unset := base
	unset.UserDomain = ""
	if unset.UserDomainClash("tunnel") {
		t.Error("clash without a user_domain")
	}
}

func TestIsUserDomainHost(t *testing.T) {
	cfg := &ServerConfig{URL: "https://knot.example.com", WildcardDomain: "*.knot.example.com", TunnelDomain: ".tunnel.example.com", UserSubdomains: UserSubdomainsOn, UserDomain: "*.Example.com:8443"}
	for host, want := range map[string]bool{
		"cms.alice.example.com":          true,
		"CMS--8080.Alice.EXAMPLE.com":    true,
		"uptime.example.com":             false,
		"example.com":                    false,
		"a.b.alice.example.com":          false,
		".alice.example.com":             false,
		"cms.alice.badexample.com":       false,
		"alice--cms.knot.example.com":    false, // the wildcard domain's
		"alice--cms.KNOT.example.com":    false,
		"web.alice.knot.example.com":     false,
		"alice--api.tunnel.example.com":  false, // the tunnel domain's
		"cms.alice.example.com.evil.com": false,
	} {
		if got := cfg.IsUserDomainHost(host); got != want {
			t.Errorf("IsUserDomainHost(%q) = %v, want %v", host, got, want)
		}
	}
	cfg.UserDomain = ""
	if cfg.IsUserDomainHost("web.alice.knot.example.com") {
		t.Error("a host of a user_domain that is not set")
	}
}
