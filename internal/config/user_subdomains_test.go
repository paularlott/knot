package config

import "testing"

func TestNormalizeUserSubdomains(t *testing.T) {
	cases := []struct {
		mode, group, want string
		ok                bool
	}{
		{"", "", UserSubdomainsOff, true},
		{"off", "", UserSubdomainsOff, true},
		{"ON", "", UserSubdomainsOn, true},
		{" group ", "devs", UserSubdomainsGroup, true},
		{"group", "", "", false},
		{"group", "  ", "", false},
		{"yes", "", "", false},
	}
	for _, c := range cases {
		got, err := NormalizeUserSubdomains(c.mode, c.group)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("NormalizeUserSubdomains(%q, %q) = %q, %v; want %q, ok %v", c.mode, c.group, got, err, c.want, c.ok)
		}
	}
}

func TestUserSubdomainsEnabled(t *testing.T) {
	var none *ServerConfig
	if none.UserSubdomainsEnabled() {
		t.Error("nil config enabled")
	}
	for _, c := range []struct {
		cfg  ServerConfig
		want bool
	}{
		{ServerConfig{WildcardDomain: "*.k.example.com", UserSubdomains: UserSubdomainsOn}, true},
		{ServerConfig{WildcardDomain: "*.k.example.com", UserSubdomains: UserSubdomainsGroup}, true},
		{ServerConfig{WildcardDomain: "*.k.example.com", UserSubdomains: UserSubdomainsOff}, false},
		{ServerConfig{UserSubdomains: UserSubdomainsOn}, false},
	} {
		if got := c.cfg.UserSubdomainsEnabled(); got != c.want {
			t.Errorf("%+v: UserSubdomainsEnabled = %v, want %v", c.cfg, got, c.want)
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
