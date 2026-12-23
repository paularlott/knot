package proxy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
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

// With a user_domain, per-user hosts are read under it alone, and the
// wildcard domain's hosts stay its own whichever domain holds the other.
func TestReadWebHostUserDomain(t *testing.T) {
	alice := func(port string) webHost { return webHost{User: "alice", Name: "web", Port: port, PerUser: true} }
	flat := func(port string) webHost { return webHost{User: "alice", Name: "web", Port: port} }
	none := webHost{}
	for _, c := range []struct {
		wildcard, userDomain string
		hosts                map[string]webHost
	}{
		{"*.knot.example.com", "", map[string]webHost{
			"web.alice.knot.example.com":  alice(""),
			"web.alice.example.com":       none,
			"alice--web.knot.example.com": flat(""),
		}},
		{"*.knot.example.com", "*.Knot.example.com:8443", map[string]webHost{
			"web.alice.knot.example.com": alice(""),
		}},
		{"*.knot.example.com", "*.example.com", map[string]webHost{
			"web.alice.example.com":              alice(""),
			"Web--8080.Alice.Example.com:8443":   alice("8080"),
			"web.alice.knot.example.com":         none,
			"web--8080.alice.knot.example.com":   none,
			"alice--web.knot.example.com":        flat(""),
			"alice--web--8080.knot.example.com":  flat("8080"),
			"alice--web--vnc.knot.example.com":   flat("vnc"),
			"alice--web--code.knot.example.com":  flat("code"),
			"web.knot.example.com":               none, // not user knot's
			"alice.example.com":                  none,
			"alice--web.example.com":             none,
			"alice--web--vnc.example.com":        none,
			"a.web.alice.example.com":            none,
			"web--vnc.alice.example.com":         none,
			"web--code.alice.example.com":        none,
			"alice--web--vnc.alice.example.com":  none,
			"alice--web--code.alice.example.com": none,
		}},
		{"*.example.com", "*.u.example.com", map[string]webHost{
			"web.alice.u.example.com":       alice(""),
			"web--8080.alice.u.example.com": alice("8080"),
			"alice.u.example.com":           none,
			"alice--web.u.example.com":      none,
			"web.alice.example.com":         none,
			"alice--web.example.com":        flat(""),
			"alice--web--vnc.example.com":   flat("vnc"),
			"alice--web--vnc.u.example.com": none,
			"web--vnc.alice.u.example.com":  none,
			"a.web.alice.u.example.com":     none,
		}},
	} {
		cfg := &config.ServerConfig{URL: "https://knot.example.com", WildcardDomain: c.wildcard, UserDomain: c.userDomain, UserSubdomains: config.UserSubdomainsOn}
		for host, want := range c.hosts {
			if got, ok := readWebHost(host, cfg); got != want || ok != (want != none) {
				t.Errorf("wildcard %s, user %q: %s = %+v, %v; want %+v", c.wildcard, c.userDomain, host, got, ok, want)
			}
		}
	}
}

// The links made for a user are the hosts served, under a user_domain and
// for a user whose name clashes with another domain, and the space is sent
// the host asked for.
func TestUserDomainServed(t *testing.T) {
	name := ""
	f := newCodeServerFixture(t, func(owner *model.User) { name = owner.Username })
	cfg := config.GetServerConfig()
	cfg.WildcardDomain = "*.knot.example.com"
	cfg.UserSubdomains = config.UserSubdomainsOn
	client := &http.Client{Transport: &http.Transport{Dial: f.dial, DisableKeepAlives: true}}
	get := func(host string) int {
		t.Helper()
		code, _, _ := f.get(client, "http://"+host+"/")
		return code
	}
	perUser := func(domain string) string {
		return hostlabel.UserLabel(f.space.Name, "8080") + "." + name + "." + domain
	}

	cfg.UserDomain = "*.example.com"
	link := strings.TrimPrefix(service.NewWebLinks(f.owner).URL(f.space.Name, "8080"), "https://")
	if link != perUser("example.com") {
		t.Errorf("link = %s", link)
	}
	if code := get(link); code != http.StatusOK || f.seen.Load().Host != link {
		t.Errorf("%s = %d, the space saw host %q", link, code, f.seen.Load().Host)
	}
	if code := get(f.host("8080")); code != http.StatusOK {
		t.Errorf("flat host = %d", code)
	}
	served := f.served.Load()
	for _, host := range []string{perUser("knot.example.com"), hostlabel.UserLabel(f.space.Name, "vnc") + "." + name + ".example.com", hostlabel.UserLabel(f.space.Name, "code") + "." + name + ".example.com", name + ".example.com"} {
		if code := get(host); code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", host, code)
		}
	}

	// The tunnel domain takes the user's name.
	cfg.TunnelDomain = "." + name + ".example.com"
	if link := strings.TrimPrefix(service.NewWebLinks(f.owner).URL(f.space.Name, "8080"), "https://"); link != f.host("8080") {
		t.Errorf("clashing user's link = %s", link)
	}
	if code := get(perUser("example.com")); code != http.StatusNotFound {
		t.Errorf("clashing user's host = %d, want 404", code)
	}
	if got := f.served.Load(); got != served {
		t.Errorf("%d refused requests reached the space", got-served)
	}
	if code := get(f.host("8080")); code != http.StatusOK {
		t.Errorf("clashing user's flat host = %d", code)
	}
}
