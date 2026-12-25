package service

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/util"
)

// DirectURL returns the URL the other servers of the cluster can call this
// one at when they share its server.url: server.cluster.direct_url, else one
// worked out from the address it gossips on and the port it listens on. The
// error says why there is none.
func DirectURL(cfg *config.ServerConfig) (string, error) {
	if set := cfg.Cluster.DirectURL; set != "" {
		u, err := url.Parse(set)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || strings.Trim(u.Path, "/") != "" {
			return "", fmt.Errorf("it must be http:// or https://, a host and optionally a port, not %q", set)
		}
		return u.Scheme + "://" + u.Host, nil
	}

	// HTTP gossip is served by the web server, so its address reaches that.
	advertise := cfg.Cluster.AdvertiseAddr
	if strings.HasPrefix(advertise, "http://") || strings.HasPrefix(advertise, "https://") {
		u, err := url.Parse(advertise)
		if err != nil || u.Hostname() == "" {
			return "", fmt.Errorf("server.cluster.advertise_addr %q is not a valid URL", advertise)
		}
		return u.Scheme + "://" + u.Host, nil
	}

	// The records of an SRV name are for the gossip port.
	if strings.HasPrefix(strings.ToLower(advertise), "srv+") {
		return "", errors.New("server.cluster.advertise_addr is an SRV name")
	}
	host, _, err := net.SplitHostPort(util.FixListenAddress(advertise))
	if err != nil {
		return "", fmt.Errorf("server.cluster.advertise_addr %q is not a host and port", advertise)
	}
	if host == "" {
		host = "127.0.0.1" // as gossip takes it
	}
	listenHost, listenPort, err := net.SplitHostPort(util.FixListenAddress(cfg.Listen))
	if err != nil {
		return "", fmt.Errorf("server.listen %q is not a host and port", cfg.Listen)
	}
	port, err := net.LookupPort("tcp", listenPort)
	if err != nil || port == 0 {
		return "", fmt.Errorf("server.listen %q has no fixed port", cfg.Listen)
	}

	// Listening on one address, the web server answers only there.
	hostIP, listenIP := parseIP(host), parseIP(listenHost)
	if listenIP != nil && !listenIP.IsUnspecified() {
		if listenIP.IsLoopback() && (hostIP == nil || !hostIP.IsLoopback()) {
			return "", fmt.Errorf("server.listen %q is only reachable from this machine", cfg.Listen)
		}
		host, hostIP = listenHost, listenIP
	}
	if hostIP != nil && hostIP.IsUnspecified() {
		return "", fmt.Errorf("server.cluster.advertise_addr %q is not an address others can use", advertise)
	}
	if listenHost == "0.0.0.0" && hostIP != nil && hostIP.To4() == nil {
		return "", fmt.Errorf("server.cluster.advertise_addr is IPv6 but server.listen %q is IPv4 only", cfg.Listen)
	}

	scheme := "http"
	if cfg.TLS.UseTLS {
		scheme = "https"
	}
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(host, strconv.Itoa(port))}
	return u.String(), nil
}

// parseIP returns the address host gives, or nil when it is another name.
func parseIP(host string) net.IP {
	if strings.EqualFold(host, "localhost") {
		return net.IPv4(127, 0, 0, 1)
	}
	host, _, _ = strings.Cut(host, "%") // an IPv6 zone
	return net.ParseIP(host)
}
