package egress

import (
	"net"
)

// restrictedNets are address ranges the proxy refuses to dial after
// resolving a name, unless the allowlist entry names the address itself.
// Without this an allowlisted name pointed at an internal address (by its
// owner, or by DNS rebinding) would make the proxy a route into the
// operator's own network.
var restrictedNets = func() []*net.IPNet {
	cidrs := []string{
		"0.0.0.0/8",       // "this network", includes 0.0.0.0
		"10.0.0.0/8",      // private
		"100.64.0.0/10",   // carrier-grade NAT
		"127.0.0.0/8",     // loopback
		"169.254.0.0/16",  // link-local, includes 169.254.169.254 cloud metadata
		"172.16.0.0/12",   // private
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // documentation
		"192.88.99.0/24",  // 6to4 relay anycast
		"192.168.0.0/16",  // private
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // documentation
		"203.0.113.0/24",  // documentation
		"224.0.0.0/4",     // multicast
		"240.0.0.0/4",     // reserved, includes broadcast
		"::/96",           // unspecified, loopback and deprecated IPv4-compatible
		"64:ff9b:1::/48",  // local-use NAT64
		"2001::/23",       // IETF special purpose, includes Teredo 2001::/32
		"fec0::/10",       // deprecated site-local
		"fc00::/7",        // unique local, includes fd00:ec2::254 metadata
		"fe80::/10",       // link-local
		"ff00::/8",        // multicast
		"100::/64",        // discard
		"2001:db8::/32",   // documentation
		"::ffff:0:0/96",   // IPv4-mapped: checked again as IPv4 below
	}
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		nets = append(nets, n)
	}
	return nets
}()

// Prefixes of IPv6 addresses that carry an IPv4 address inside them. A
// packet to one may end up at that IPv4 address (through a 6to4 relay or a
// NAT64 gateway), so the embedded address is checked as well.
var (
	sixToFour = mustCIDR("2002::/16")    // IPv4 in bits 16-47
	nat64     = mustCIDR("64:ff9b::/96") // IPv4 in the last 32 bits
)

func mustCIDR(c string) *net.IPNet {
	_, n, err := net.ParseCIDR(c)
	if err != nil {
		panic(err)
	}
	return n
}

// EmbeddedIPv4 returns the IPv4 address carried by a 6to4 or NAT64 IPv6
// address, or nil. IPv4-mapped addresses (::ffff:a.b.c.d) are handled by
// To4 and are not reported here.
func EmbeddedIPv4(ip net.IP) net.IP {
	ip16 := ip.To16()
	if ip16 == nil || ip.To4() != nil {
		return nil
	}
	switch {
	case sixToFour.Contains(ip16):
		return net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5]).To4()
	case nat64.Contains(ip16):
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]).To4()
	}
	return nil
}

// IsRestrictedIP reports whether ip is loopback, private, link-local,
// metadata, multicast or otherwise not a public unicast address. An IPv6
// address that embeds an IPv4 address (IPv4-mapped, 6to4, NAT64) is
// restricted when the embedded address is; Teredo and the deprecated
// IPv4-compatible form are refused outright.
func IsRestrictedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	} else if len(ip) != net.IPv6len {
		return true
	}
	if v4 := EmbeddedIPv4(ip); v4 != nil && IsRestrictedIP(v4) {
		return true
	}
	for _, n := range restrictedNets {
		if len(n.IP) == net.IPv6len && len(ip) == net.IPv4len {
			continue
		}
		if len(n.IP) == net.IPv4len && len(ip) != net.IPv4len {
			continue
		}
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// AllowedAddress reports whether the proxy may dial ip for entry: any
// public address, or a restricted one only when the entry names that
// literal address.
func AllowedAddress(entry Entry, ip net.IP) bool {
	if entry.IP != nil {
		return entry.IP.Equal(ip)
	}
	return !IsRestrictedIP(ip)
}
