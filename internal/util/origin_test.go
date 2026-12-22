package util

import (
	"net/http/httptest"
	"testing"

	"github.com/paularlott/knot/internal/config"
)

func TestSameOrigin(t *testing.T) {
	prev := config.GetServerConfig()
	t.Cleanup(func() { config.SetServerConfig(prev) })
	config.SetServerConfig(&config.ServerConfig{URL: "https://knot.example.com:8443", Cluster: config.ClusterConfig{Key: "ck"}})

	const evil = "https://mallory--web--80.knot.example.com"
	for name, tc := range map[string]struct {
		host    string
		headers map[string]string
		http    bool // for a request
		ws      bool // for a websocket
	}{
		"no headers":                    {"knot.lan", nil, true, true},
		"same-origin":                   {"knot.lan", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://knot.lan"}, true, true},
		"typed address":                 {"knot.lan", map[string]string{"Sec-Fetch-Site": "none"}, true, true},
		"same-origin, proxy hides host": {"127.0.0.1:3000", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://other.name"}, true, false},
		"space page":                    {"knot.example.com", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": evil}, false, false},
		"cross-site":                    {"knot.example.com", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.test"}, false, false},
		"cross-site, no Origin":         {"knot.example.com", map[string]string{"Sec-Fetch-Site": "cross-site"}, false, true},
		"space page, no fetch metadata": {"knot.example.com", map[string]string{"Origin": evil}, false, false},
		"sandboxed page":                {"knot.example.com", map[string]string{"Origin": "null"}, false, false},
		"any name knot is asked for":    {"knot.lan:3000", map[string]string{"Origin": "http://knot.lan:3000"}, true, true},
		"another port of the host":      {"localhost:3000", map[string]string{"Origin": "http://localhost:8080"}, false, false},
		"default port":                  {"Knot.lan:443", map[string]string{"Origin": "https://knot.lan"}, true, true},
		"IPv6":                          {"[::1]:80", map[string]string{"Origin": "http://[::1]"}, true, true},
		"TLS ends at the proxy":         {"knot.lan", map[string]string{"Origin": "https://knot.lan"}, true, true},
		"X-Forwarded-Host":              {"10.0.0.5:3000", map[string]string{"X-Forwarded-Host": "www.knot.lan, inner", "Origin": "https://www.knot.lan"}, true, true},
		"server.url":                    {"10.0.0.5:3000", map[string]string{"Origin": "https://knot.example.com:8443"}, true, true},
		"bearer token":                  {"knot.example.com", map[string]string{"Authorization": "Bearer t", "Origin": evil}, false, true},
		"another node":                  {"10.0.0.6:3000", map[string]string{"X-Cluster-Key": "ck", "Origin": evil}, false, true},
		"wrong cluster key":             {"10.0.0.6:3000", map[string]string{"X-Cluster-Key": "no", "Origin": evil}, false, false},
	} {
		r := httptest.NewRequest("POST", "/x", nil)
		r.Host = tc.host
		for k, v := range tc.headers {
			r.Header.Set(k, v)
		}
		if got := SameOrigin(r); got != tc.http {
			t.Errorf("%s: SameOrigin = %v", name, got)
		}
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		if got := CheckWSOrigin(r); got != tc.ws {
			t.Errorf("%s: CheckWSOrigin = %v", name, got)
		}
	}
}
