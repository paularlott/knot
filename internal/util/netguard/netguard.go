// Package netguard keeps requests to a URL a user chose away from the metadata
// services of cloud providers, which give any program on a server its cloud
// credentials. Every other address stays reachable, private ones included.
package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/paularlott/knot/internal/config"
)

// ErrNotAllowed doesn't name the address, which can be one a name resolved to.
var ErrNotAllowed = errors.New("this address is not allowed")

var blocked = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),         // link-local: AWS, Azure, Google, Oracle and most others
	netip.MustParsePrefix("fe80::/10"),              // link-local: OpenStack
	netip.MustParsePrefix("fd00:ec2::254/128"),      // AWS
	netip.MustParsePrefix("fd00:ec2::23/128"),       // AWS EKS Pod Identity
	netip.MustParsePrefix("fd20:ce::254/128"),       // Google
	netip.MustParsePrefix("fd00:c1::a9fe:a9fe/128"), // Oracle
	netip.MustParsePrefix("fd00:a9fe:a9fe::1/128"),  // Akamai (Linode)
	netip.MustParsePrefix("100.100.100.200/32"),     // Alibaba; in a range Tailscale gives to no device
	netip.MustParsePrefix("168.63.129.16/32"),       // Azure's platform service, the same address everywhere
}

// podmanHost is host.containers.internal, the host, in a rootless Podman container.
var podmanHost = netip.MustParseAddr("169.254.1.2")

var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// numericName matches a host whose last part is a number, which no domain
// name's is: another spelling of an IPv4 address, such as 2852039166.
var numericName = regexp.MustCompile(`(?i)(^|\.)([0-9]+|0x[0-9a-f]*)\.?$`)

func allowed(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if addr == podmanHost {
		return true
	}
	if nat64.Contains(addr) {
		b := addr.As16()
		addr = netip.AddrFrom4([4]byte(b[12:]))
	}
	for _, p := range blocked {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// exempt is true on a leaf node, which is its user's own machine.
func exempt() bool {
	cfg := config.GetServerConfig()
	return cfg != nil && cfg.LeafNode
}

// Guard makes t, which must not have been used yet, refuse to connect to a
// metadata service. It checks the address of each connection as it is made, so
// after DNS and for redirects too. t connects with dialer.
func Guard(t *http.Transport, dialer net.Dialer) *http.Transport {
	dialer.Control = func(_, address string, _ syscall.RawConn) error {
		if exempt() {
			return nil
		}
		if ap, err := netip.ParseAddrPort(address); err != nil || !allowed(ap.Addr()) {
			return ErrNotAllowed
		}
		return nil
	}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if errors.Is(err, ErrNotAllowed) {
			return nil, ErrNotAllowed // without the address
		}
		return conn, err
	}

	// Through a proxy the connection is the proxy's, so the URL is checked.
	if proxy := t.Proxy; proxy != nil {
		t.Proxy = func(r *http.Request) (*url.URL, error) {
			u, err := proxy(r)
			if err == nil && u != nil && !exempt() && !hostAllowed(r.Context(), r.URL.Hostname()) {
				return nil, ErrNotAllowed
			}
			return u, err
		}
	}
	return t
}

// hostAllowed checks a host a proxy will connect to. A name that doesn't
// resolve here is left to the proxy, as only it may have DNS.
func hostAllowed(ctx context.Context, host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return allowed(addr)
	}
	if numericName.MatchString(host) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addrs, _ := net.DefaultResolver.LookupNetIP(ctx, "ip", strings.TrimSuffix(host, "."))
	for _, addr := range addrs {
		if !allowed(addr) {
			return false
		}
	}
	return true
}

// DefaultTransport is a guarded transport with http.DefaultTransport's
// settings, and gives up an HTTP/2 connection that has died (see rest.NewClient).
func DefaultTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 15 * time.Second}
	return Guard(t, net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
}
