package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/paularlott/knot/internal/config"
)

func TestAllowed(t *testing.T) {
	for address, want := range map[string]bool{
		"169.254.169.254":          false,
		"169.254.170.2":            false,
		"169.254.1.1":              false,
		"169.254.1.2":              true, // the host, from a rootless Podman container
		"::ffff:169.254.1.2":       true,
		"169.254.1.3":              false,
		"::ffff:169.254.169.254":   false,
		"::ffff:a9fe:a9fe":         false,
		"64:ff9b::a9fe:a9fe":       false,
		"fe80::a9fe:a9fe":          false,
		"fe80::1%eth0":             false,
		"fd00:ec2::254":            false,
		"fd00:ec2:0:0::254%eth0":   false,
		"fd00:ec2::23":             false,
		"fd20:ce::254":             false,
		"fd00:c1::a9fe:a9fe":       false,
		"fd00:a9fe:a9fe::1":        false,
		"100.100.100.200":          false,
		"168.63.129.16":            false,
		"127.0.0.1":                true,
		"0.0.0.0":                  true,
		"::1":                      true,
		"10.0.0.1":                 true,
		"172.17.0.1":               true,
		"192.168.1.10":             true,
		"100.64.0.1":               true,
		"100.100.100.100":          true, // Tailscale's own DNS
		"100.100.101.200":          true,
		"fd7a:115c:a1e0::1":        true, // Tailscale
		"fd00::1":                  true,
		"fd00:ec2::1":              true,
		"64:ff9b::808:808":         true,
		"93.184.216.34":            true,
		"2606:2800:220:1::248:189": true,
	} {
		if got := allowed(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s: allowed %v, want %v", address, got, want)
		}
	}
}

// resolve makes names resolve to the addresses for the test.
func resolve(t *testing.T, names map[string]string) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	srv := &dns.Server{PacketConn: conn, NotifyStartedFunc: func() { close(started) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(q)
		if address, ok := names[strings.TrimSuffix(q.Question[0].Name, ".")]; !ok {
			m.Rcode = dns.RcodeNameError
		} else if q.Question[0].Qtype == dns.TypeA {
			m.Answer = append(m.Answer, &dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.ParseIP(address)})
		}
		_ = w.WriteMsg(m)
	})}
	go srv.ActivateAndServe()
	<-started
	prev := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp", conn.LocalAddr().String())
	}}
	t.Cleanup(func() { net.DefaultResolver = prev; srv.Shutdown() })
}

func client(t *testing.T, transport *http.Transport) *http.Client {
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 3 * time.Second}
}

func TestGuardRefusesMetadataServices(t *testing.T) {
	resolve(t, map[string]string{"metadata.example.test": "169.254.169.254", "home.example.test": "127.0.0.1"})
	target := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		}
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	c := client(t, DefaultTransport())

	for _, u := range []string{srv.URL, "http://home.example.test:" + port} {
		resp, err := c.Get(u)
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		resp.Body.Close()
	}
	for _, u := range []string{"http://169.254.169.254/", "http://[::ffff:169.254.169.254]/", "http://metadata.example.test/", "http://[fd00:ec2::254]/"} {
		target = u
		for _, from := range []string{u, srv.URL + "/redirect"} {
			_, err := c.Get(from)
			if !errors.Is(err, ErrNotAllowed) {
				t.Errorf("%s from %s: %v", u, from, err)
			} else if strings.Contains(u, "example.test") && strings.Contains(err.Error(), "169.254") {
				t.Errorf("the error gives the address: %v", err)
			}
		}
	}

	prev := config.GetServerConfig()
	defer config.SetServerConfig(prev)
	config.SetServerConfig(&config.ServerConfig{LeafNode: true})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	conn, err := DefaultTransport().DialContext(ctx, "tcp", "169.254.169.254:1")
	if errors.Is(err, ErrNotAllowed) {
		t.Error("refused on a leaf node")
	}
	if err == nil {
		conn.Close()
	}
}

// A proxy makes the connection, so what it is asked for is checked.
func TestGuardBehindProxy(t *testing.T) {
	resolve(t, map[string]string{"metadata.example.test": "169.254.169.254"})
	asked := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked++ }))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	transport := Guard(&http.Transport{Proxy: http.ProxyURL(proxyURL)}, net.Dialer{})
	c := client(t, transport)

	for _, host := range []string{"169.254.169.254", "2852039166", "0xa9fea9fe", "169.254.43518", "169.254.1.1", "169.254.1.3", "metadata.example.test", "[fd00:ec2::254]"} {
		if _, err := c.Get("http://" + host + "/"); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%s: %v", host, err)
		}
	}
	if asked != 0 {
		t.Errorf("the proxy was asked for %d of them", asked)
	}
	for _, host := range []string{"192.168.1.10", "169.254.1.2", "[::ffff:169.254.1.2]", "only-the-proxy-knows.example.test"} {
		resp, err := c.Get("http://" + host + "/")
		if err != nil {
			t.Errorf("%s: %v", host, err)
			continue
		}
		resp.Body.Close()
	}
	if asked != 4 {
		t.Errorf("the proxy was asked for %d of the others, want 4", asked)
	}
}
