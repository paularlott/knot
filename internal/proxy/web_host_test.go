package proxy

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/util/hostlabel"
)

func TestParseWebHost(t *testing.T) {
	const domain = "knot.example.com"
	long := "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan"
	cases := []struct {
		host    string
		perUser bool
		want    webHost
		ok      bool
	}{
		// Flat forms, whether or not per-user hosts are on.
		{"alice--web--8080.knot.example.com", false, webHost{User: "alice", Name: "web", Port: "8080"}, true},
		{"Alice--Web--8080.Knot.Example.com:8443", true, webHost{User: "alice", Name: "web", Port: "8080"}, true},
		{"alice--web--vnc.knot.example.com", true, webHost{User: "alice", Name: "web", Port: "vnc"}, true},
		{"alice--web--code.knot.example.com", true, webHost{User: "alice", Name: "web", Port: "code"}, true},
		{"alice--web.knot.example.com", false, webHost{User: "alice", Name: "web"}, true},
		{"alice--web.knot.example.com", true, webHost{User: "alice", Name: "web"}, true},
		{hostlabel.DefaultLabel("bob", long) + ".knot.example.com", false, webHost{User: "bob", Name: strings.TrimPrefix(hostlabel.DefaultLabel("bob", long), "bob--")}, true},

		// Per-user forms.
		{"web.alice.knot.example.com", true, webHost{User: "alice", Name: "web", PerUser: true}, true},
		{"web--8080.Alice.knot.example.com", true, webHost{User: "alice", Name: "web", Port: "8080", PerUser: true}, true},
		{hostlabel.UserLabel(long, "8080") + ".bob.knot.example.com", true, webHost{User: "bob", Name: strings.TrimSuffix(hostlabel.UserLabel(long, "8080"), "--8080"), Port: "8080", PerUser: true}, true},

		// Per-user forms when they are off.
		{"web.alice.knot.example.com", false, webHost{}, false},
		{"web--8080.alice.knot.example.com", false, webHost{}, false},

		// Not web hosts.
		{"web--vnc.alice.knot.example.com", true, webHost{}, false},
		{"web--code.alice.knot.example.com", true, webHost{}, false},
		{"web--8080--1.alice.knot.example.com", true, webHost{}, false},
		{"a.web.alice.knot.example.com", true, webHost{}, false},
		{"alice.knot.example.com", false, webHost{}, false},
		{"alice--web--x80.knot.example.com", false, webHost{}, false},
		{"alice--web--0.knot.example.com", false, webHost{}, false},
		{"alice--web--65536.knot.example.com", false, webHost{}, false},
		{"alice----8080.knot.example.com", false, webHost{}, false},
		{"alice--web--8080--x.knot.example.com", false, webHost{}, false},
		{"alice--web--8080.evil.example.com", true, webHost{}, false},
		{"knot.example.com", true, webHost{}, false},
		{"", true, webHost{}, false},
	}
	for _, c := range cases {
		got, ok := parseWebHost(c.host, domain, c.perUser)
		if ok != c.ok || got != c.want {
			t.Errorf("parseWebHost(%q, perUser %v) = %+v, %v; want %+v, %v", c.host, c.perUser, got, ok, c.want, c.ok)
		}
	}

	// Without a domain only the first label is read.
	if got, ok := parseWebHost("alice--web--8080.anything", "", true); !ok || got != (webHost{User: "alice", Name: "web", Port: "8080"}) {
		t.Errorf("no domain: %+v, %v", got, ok)
	}
}

// With per-user hosts on, a three-part first label under a user's
// subdomain is not taken for web VNC.
func TestIsSignInSubdomainPerUser(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{WildcardDomain: "*.knot.example.com", UserSubdomains: config.UserSubdomainsOn})
	t.Cleanup(func() { config.SetServerConfig(prev) })

	if !isSignInSubdomain("alice--box--vnc.knot.example.com") {
		t.Error("the flat VNC host was not taken for VNC")
	}
	for _, host := range []string{"alice--box--vnc.bob.knot.example.com", "box--vnc.alice.knot.example.com", "alice--box--vnc.evil.com"} {
		if isSignInSubdomain(host) {
			t.Errorf("%s was taken for VNC", host)
		}
	}
}
