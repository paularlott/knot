package command

import (
	"net/http/httptest"
	"testing"
)

// HTTP gossip reaches a server at the address it advertises, whatever
// server.url is; nothing else is served there.
func TestIsClusterGossip(t *testing.T) {
	for _, tc := range []struct {
		advertise, host, path string
		want                  bool
	}{
		{"http://10.0.0.5:3000", "10.0.0.5:3000", "/cluster", true},
		{"https://Node1.example.com", "node1.example.com", "/cluster", true},
		{"https://[fd00::5]:3000", "[fd00::5]:3000", "/cluster", true},
		{"https://[fd00::5]", "[fd00::5]", "/cluster", true},
		{"http://10.0.0.5:3000", "10.0.0.5:3000", "/api/spaces", false},
		{"http://10.0.0.5:3000", "10.0.0.6:3000", "/cluster", false},
		{"10.0.0.5:7000", "10.0.0.5:3000", "/cluster", false},
		{"", "10.0.0.5:3000", "/cluster", false},
	} {
		r := httptest.NewRequest("POST", tc.path, nil)
		r.Host = tc.host
		if got := isClusterGossip(r, tc.advertise); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}
