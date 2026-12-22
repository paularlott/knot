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
