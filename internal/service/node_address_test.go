package service

import (
	"testing"

	"github.com/paularlott/knot/internal/config"
)

func TestDirectURL(t *testing.T) {
	for name, tc := range map[string]struct {
		listen, advertise, direct string
		tls                       bool
		want                      string // "" for none
	}{
		"address":                    {":3000", "10.0.0.5:7000", "", true, "https://10.0.0.5:3000"},
		"without TLS":                {"0.0.0.0:3000", "10.0.0.5:7000", "", false, "http://10.0.0.5:3000"},
		"port only listen":           {"3000", "10.0.0.5:7000", "", true, "https://10.0.0.5:3000"},
		"name":                       {":3000", "node1.internal:7000", "", true, "https://node1.internal:3000"},
		"IPv6":                       {"[::]:3000", "[fd00::5]:7000", "", true, "https://[fd00::5]:3000"},
		"IPv6, IPv4 only listen":     {"0.0.0.0:3000", "[fd00::5]:7000", "", true, ""},
		"SRV name":                   {":3000", "srv+knot.service.consul", "", true, ""},
		"no port":                    {":3000", "10.0.0.5", "", true, ""},
		"every address":              {":3000", "0.0.0.0:7000", "", true, ""},
		"loopback listen":            {"127.0.0.1:3000", "10.0.0.5:7000", "", true, ""},
		"localhost listen":           {"localhost:3000", "node1.internal:7000", "", true, ""},
		"IPv6 loopback listen":       {"[::1]:3000", "10.0.0.5:7000", "", true, ""},
		"all on one machine":         {"127.0.0.1:3000", "127.0.0.1:7000", "", false, "http://127.0.0.1:3000"},
		"listen on one address":      {"192.168.1.5:3000", "10.0.0.5:7000", "", true, "https://192.168.1.5:3000"},
		"HTTP gossip":                {"127.0.0.1:3000", "https://node1.internal:8443", "", false, "https://node1.internal:8443"},
		"HTTP gossip with a path":    {":3000", "http://10.0.0.5:3000/cluster", "", true, "http://10.0.0.5:3000"},
		"set":                        {"127.0.0.1:3000", "10.0.0.5:7000", "https://10.1.0.5:8443/", false, "https://10.1.0.5:8443"},
		"set, over HTTP gossip":      {":3000", "https://node1.internal", "http://10.1.0.5:3000", true, "http://10.1.0.5:3000"},
		"set without a scheme":       {":3000", "10.0.0.5:7000", "10.1.0.5:8443", true, ""},
		"set with a path":            {":3000", "10.0.0.5:7000", "https://10.1.0.5/knot", true, ""},
		"set with an unknown scheme": {":3000", "10.0.0.5:7000", "ws://10.1.0.5", true, ""},
	} {
		got, err := DirectURL(&config.ServerConfig{
			Listen:  tc.listen,
			TLS:     config.TLSConfig{UseTLS: tc.tls},
			Cluster: config.ClusterConfig{AdvertiseAddr: tc.advertise, DirectURL: tc.direct},
		})
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: got %q (%v), want %q", name, got, err, tc.want)
		}
	}
}
