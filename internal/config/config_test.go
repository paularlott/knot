package config

import "testing"

func TestLegacySessionCookieDomain(t *testing.T) {
	cases := []struct {
		name           string
		wildcardDomain string
		serverURL      string
		want           string
	}{
		{"no wildcard", "", "https://knot.example.com", ""},
		{"wildcard parent of server", "*.example.com", "https://knot.example.com", "example.com"},
		{"wildcard nested parent of server", "*.knot.example.com", "https://knot.example.com", "knot.example.com"},
		{"server equals wildcard parent", "*.example.com", "https://example.com", "example.com"},
		{"server not under wildcard (reject)", "*.other.com", "https://knot.example.com", ""},
		{"star without leading dot", "example.com", "https://knot.example.com", "example.com"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &ServerConfig{WildcardDomain: c.wildcardDomain, URL: c.serverURL}
			got := cfg.LegacySessionCookieDomain()
			if got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestClusterSizes(t *testing.T) {
	for _, tt := range []struct {
		min, expected int
		ok            bool
	}{
		{1, 0, true},
		{3, 0, true},
		{3, 4, true},
		{3, 3, true},
		{0, 0, true},
		{-1, 0, false},
		{1, -1, false},
		{3, 2, false},
	} {
		c := ClusterConfig{MinClusterSize: tt.min, ExpectedClusterSize: tt.expected}
		if err := c.ValidateSizes(); (err == nil) != tt.ok {
			t.Errorf("min %d, expected %d: %v", tt.min, tt.expected, err)
		}
	}
}
