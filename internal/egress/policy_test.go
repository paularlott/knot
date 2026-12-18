package egress

import (
	"net"
	"testing"
)

func mustPolicy(t *testing.T, entries ...string) *Policy {
	t.Helper()
	p, err := ParsePolicy(entries)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseEntry(t *testing.T) {
	bad := []string{"example.com", "example.com:", "example.com:0", "example.com:70000", ":443",
		"foo.*.com:443", "*:443", "*.:443", "exa mple.com:443"}
	for _, s := range bad {
		if _, err := ParseEntry(s); err == nil {
			t.Errorf("ParseEntry(%q) accepted", s)
		}
	}

	e, err := ParseEntry("*.Example.ORG.:443")
	if err != nil || !e.Wildcard || e.Host != "example.org" || e.Port != 443 {
		t.Errorf("wildcard entry parsed as %+v, %v", e, err)
	}
	e, err = ParseEntry("[::1]:8080")
	if err != nil || e.IP == nil || e.Port != 8080 {
		t.Errorf("ipv6 entry parsed as %+v, %v", e, err)
	}
}

func TestPolicyMatch(t *testing.T) {
	p := mustPolicy(t, "example.com:443", "*.example.org:443", "10.1.2.3:5432", "[fd00::1]:80")

	cases := []struct {
		host string
		port uint16
		want bool
	}{
		{"example.com", 443, true},
		{"EXAMPLE.com.", 443, true},
		{"example.com", 80, false},      // port must match
		{"www.example.com", 443, false}, // exact entry does not cover subdomains
		{"example.org", 443, false},     // wildcard does not cover the apex
		{"a.example.org", 443, true},    //
		{"a.b.example.org", 443, true},  //
		{"badexample.org", 443, false},  // suffix must be on a label boundary
		{"example.org.evil.com", 443, false},
		{"10.1.2.3", 5432, true}, // IP literal entry
		{"10.1.2.3", 443, false},
		{"93.184.215.14", 443, false}, // a client IP never matches a name entry
		{"fd00::1", 80, true},
		{"", 443, false},
	}
	for _, c := range cases {
		_, got := p.Match(c.host, c.port)
		if got != c.want {
			t.Errorf("Match(%q, %d) = %v, want %v", c.host, c.port, got, c.want)
		}
	}

	var nilPolicy *Policy
	if _, ok := nilPolicy.Match("example.com", 443); ok {
		t.Error("nil policy allowed a host")
	}
}

func TestIsRestrictedIP(t *testing.T) {
	restricted := []string{"127.0.0.1", "10.0.0.1", "172.16.5.4", "172.31.255.255", "192.168.1.1",
		"169.254.169.254", "100.64.0.1", "0.0.0.0", "224.0.0.1", "255.255.255.255",
		"::1", "::", "fe80::1", "fd00:ec2::254", "fc00::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "ff02::1"}
	for _, s := range restricted {
		if !IsRestrictedIP(net.ParseIP(s)) {
			t.Errorf("%s not restricted", s)
		}
	}
	public := []string{"93.184.215.14", "1.1.1.1", "172.32.0.1", "8.8.8.8", "2606:4700:4700::1111", "::ffff:8.8.8.8"}
	for _, s := range public {
		if IsRestrictedIP(net.ParseIP(s)) {
			t.Errorf("%s restricted", s)
		}
	}
	if !IsRestrictedIP(nil) {
		t.Error("nil IP not restricted")
	}
}

func TestAllowedAddress(t *testing.T) {
	name, _ := ParseEntry("internal.example.com:443")
	if AllowedAddress(name, net.ParseIP("10.0.0.5")) {
		t.Error("name entry resolving to a private address allowed")
	}
	if !AllowedAddress(name, net.ParseIP("93.184.215.14")) {
		t.Error("name entry resolving to a public address refused")
	}
	lit, _ := ParseEntry("10.0.0.5:443")
	if !AllowedAddress(lit, net.ParseIP("10.0.0.5")) {
		t.Error("explicit IP entry refused")
	}
	if AllowedAddress(lit, net.ParseIP("10.0.0.6")) {
		t.Error("explicit IP entry allowed another address")
	}
}

func TestIsRestrictedIPEmbeddedIPv4(t *testing.T) {
	restricted := []string{
		"2002:7f00:1::1",                       // 6to4 carrying 127.0.0.1
		"2002:a00:1::",                         // 6to4 carrying 10.0.0.1
		"2002:a9fe:a9fe::1",                    // 6to4 carrying 169.254.169.254
		"64:ff9b::7f00:1",                      // NAT64 carrying 127.0.0.1
		"64:ff9b::a9fe:a9fe",                   // NAT64 carrying 169.254.169.254
		"64:ff9b::c0a8:101",                    // NAT64 carrying 192.168.1.1
		"64:ff9b:1::808:808",                   // local-use NAT64
		"2001:0:4136:e378:8000:63bf:3fff:fdd2", // Teredo
		"::7f00:1",                             // IPv4-compatible 127.0.0.1
		"::808:808",                            // IPv4-compatible, deprecated
		"fec0::1",                              // site-local
		"2001:db8::1",                          // documentation
		"192.0.2.1", "198.51.100.7", "203.0.113.9", "192.88.99.1",
	}
	for _, s := range restricted {
		if !IsRestrictedIP(net.ParseIP(s)) {
			t.Errorf("%s not restricted", s)
		}
	}
	public := []string{
		"2002:808:808::1",   // 6to4 carrying 8.8.8.8
		"64:ff9b::808:808",  // NAT64 carrying 8.8.8.8
		"2a00:1450:4009::1", // ordinary global unicast
	}
	for _, s := range public {
		if IsRestrictedIP(net.ParseIP(s)) {
			t.Errorf("%s restricted", s)
		}
	}
	if v4 := EmbeddedIPv4(net.ParseIP("64:ff9b::102:304")); !v4.Equal(net.ParseIP("1.2.3.4")) {
		t.Errorf("NAT64 embedded = %v", v4)
	}
	if v4 := EmbeddedIPv4(net.ParseIP("2002:102:304::")); !v4.Equal(net.ParseIP("1.2.3.4")) {
		t.Errorf("6to4 embedded = %v", v4)
	}
	if EmbeddedIPv4(net.ParseIP("1.2.3.4")) != nil {
		t.Error("IPv4 reported as embedding")
	}
	if !IsRestrictedIP(net.IP{1, 2, 3}) {
		t.Error("malformed IP not restricted")
	}
}
