package config

import (
	"strings"
	"testing"
)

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

func TestLeafOrClustered(t *testing.T) {
	others := ClusterConfig{Key: "key", Peers: []string{"10.0.0.2:3201"}, MinClusterSize: 2, ExpectedClusterSize: 3}
	clustered := others
	clustered.AdvertiseAddr = "10.0.0.1:3201"
	for _, tt := range []struct {
		name string
		cfg  ServerConfig
		ok   bool
	}{
		{"leaf with an address in a cluster", ServerConfig{LeafNode: true, Cluster: clustered}, false},
		{"leaf with only the other cluster settings", ServerConfig{LeafNode: true, Cluster: others}, true},
		{"leaf", ServerConfig{LeafNode: true}, true},
		{"clustered server", ServerConfig{Cluster: clustered}, true},
	} {
		err := tt.cfg.ValidateLeaf()
		if (err == nil) != tt.ok {
			t.Errorf("%s: %v", tt.name, err)
		}
		if err != nil && (!strings.Contains(err.Error(), "server.origin.server") || !strings.Contains(err.Error(), "server.cluster.advertise_addr")) {
			t.Errorf("%s: %q doesn't name both settings", tt.name, err)
		}
	}
}
