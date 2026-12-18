package agent_server

import (
	"io"
	"net"
	"testing"

	"github.com/paularlott/knot/internal/agentapi/relay"
)

func TestReadRelayedMarker(t *testing.T) {
	cases := []struct {
		in      string
		relayed bool
		ok      bool
		rest    string
	}{
		{relay.RelayedMarker + "\x16\x03\x01hello", true, true, "\x16\x03\x01hello"},
		{"\x16\x03\x01hello", false, true, "\x16\x03\x01hello"},
		{"KNOT-RELAYED/2\n\x16", false, false, ""},
		{"KNOX", false, false, ""},
	}
	for _, c := range cases {
		a, b := net.Pipe()
		go func() { a.Write([]byte(c.in)); a.Close() }()
		conn, relayed, err := readRelayedMarker(b)
		if (err == nil) != c.ok || relayed != c.relayed {
			t.Errorf("%q: relayed=%v err=%v, want relayed=%v ok=%v", c.in, relayed, err, c.relayed, c.ok)
			b.Close()
			continue
		}
		if err == nil {
			rest, _ := io.ReadAll(conn)
			if string(rest) != c.rest {
				t.Errorf("%q: rest %q, want %q", c.in, rest, c.rest)
			}
		}
		b.Close()
	}
}

func TestValidEgressHost(t *testing.T) {
	for _, h := range []string{"github.com", "a-b_c.example.org", "1.2.3.4", "::1", "2001:db8::1", "xn--bcher-kva.example"} {
		if !validEgressHost(h) {
			t.Errorf("%q should be valid", h)
		}
	}
	for _, h := range []string{"", "a..b", ".a", "evil.com\x00.example.com", "a b", "a/b", "user@host", "ex%61mple.com", "a.b:80", "[::1]", "fe80::1%eth0", "bücher.example", string(make([]byte, 300))} {
		if validEgressHost(h) {
			t.Errorf("%q should be invalid", h)
		}
	}
}
