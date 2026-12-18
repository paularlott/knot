package netrestrictenv

import (
	"net/http"
	"net/url"
	"sync"
	"testing"
)

func resetProxy() {
	proxyOnce = sync.Once{}
	proxyFunc = nil
}

func proxyFor(t *testing.T, raw string) *url.URL {
	t.Helper()
	req, _ := http.NewRequest("GET", raw, nil)
	u, err := Proxy(req)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestEgressProxyPort(t *testing.T) {
	t.Setenv(EgressProxyPortEnvVar, "")
	if EgressProxyPort() != DefaultEgressProxyPort {
		t.Fatal("default port")
	}
	t.Setenv(EgressProxyPortEnvVar, "8888")
	if EgressProxyPort() != 8888 {
		t.Fatal("override port")
	}
	t.Setenv(EgressProxyPortEnvVar, "99999")
	if EgressProxyPort() != DefaultEgressProxyPort {
		t.Fatal("bad port should fall back")
	}
}

func TestProxyOutsideNetworkRestrictedSpace(t *testing.T) {
	t.Setenv(DialEnvVar, "")
	t.Setenv("HTTPS_PROXY", "http://corp-proxy:3128")
	defer resetProxy()
	resetProxy()
	if InNetworkRestrictedSpace() {
		t.Skip("this host has a relay socket mounted at " + ContainerDir)
	}
	// Server-side and desktop clients keep their old behaviour: no proxy,
	// even with proxy variables set.
	if u := proxyFor(t, "https://knot.example.com/api"); u != nil {
		t.Fatalf("expected no proxy, got %v", u)
	}
}

func TestProxyInNetworkRestrictedSpace(t *testing.T) {
	t.Setenv(DialEnvVar, "unix:/run/knot/agent.sock")
	for _, v := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(v, "")
	}
	t.Setenv(EgressProxyPortEnvVar, "3129")
	defer resetProxy()

	// With the variables missing (a reset environment) the agent's proxy
	// is used for anything not on loopback.
	resetProxy()
	if u := proxyFor(t, "https://knot.example.com/api"); u == nil || u.Host != "127.0.0.1:3129" {
		t.Fatalf("expected the egress proxy, got %v", u)
	}
	if u := proxyFor(t, "http://localhost:8080/"); u != nil {
		t.Fatalf("loopback must not be proxied, got %v", u)
	}

	// With the variables set they are honoured.
	resetProxy()
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:4000")
	if u := proxyFor(t, "https://knot.example.com/api"); u == nil || u.Host != "127.0.0.1:4000" {
		t.Fatalf("expected HTTPS_PROXY, got %v", u)
	}
}

func TestConfigureServerTransportOutsideNetworkRestrictedSpace(t *testing.T) {
	t.Setenv(DialEnvVar, "")
	if InNetworkRestrictedSpace() {
		t.Skip("this host looks like a restricted space")
	}
	tr := &http.Transport{}
	u, _ := url.Parse("https://knot.example.com")
	ConfigureServerTransport(tr, u)
	if tr.DialContext != nil || tr.DialTLSContext != nil || tr.Proxy != nil {
		t.Fatal("transport changed outside a restricted space")
	}
}

func TestServerAddr(t *testing.T) {
	for in, want := range map[string]string{
		"https://Knot.Example.com":      "knot.example.com:443",
		"http://knot.example.com":       "knot.example.com:80",
		"wss://knot.example.com:8443/x": "knot.example.com:8443",
		"http://[::1]:3000":             "[::1]:3000",
	} {
		u, _ := url.Parse(in)
		if got := ServerAddr(u); got != want {
			t.Errorf("ServerAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

// A client for a service on the space's own loopback is left alone: it is
// not the knot server, and must not be sent through the egress proxy.
func TestConfigureServerTransportLoopback(t *testing.T) {
	t.Setenv(DialEnvVar, "unix:/run/knot/agent.sock")
	for _, raw := range []string{"http://127.0.0.1:49374", "http://localhost:8080", "http://[::1]:9000"} {
		u, _ := url.Parse(raw)
		tr := &http.Transport{}
		ConfigureServerTransport(tr, u)
		if tr.DialContext != nil || tr.DialTLSContext != nil || tr.Proxy != nil {
			t.Errorf("%s: transport was rewired for the knot server", raw)
		}
	}
}
