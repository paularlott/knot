package util

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/gorilla/websocket"
	"github.com/paularlott/knot/internal/config"
)

// SameOrigin reports whether a request came from one of knot's own pages, or
// from no page at all. Spaces' web ports are served from subdomains of knot's
// domain, so a page in someone's space is same-site with knot and its requests
// carry the visitor's session cookie; only the origin tells them apart.
//
// Sec-Fetch-Site decides when the browser sends it, which it does over https
// and to localhost. It isn't used for websockets, where not every browser sends
// it but all send Origin.
func SameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && !websocket.IsWebSocketUpgrade(r) {
		return site == "same-origin" || site == "none"
	}

	header := r.Header.Get("Origin")
	if header == "" {
		return true
	}
	origin, err := url.Parse(header)
	if err != nil || origin.Host == "" {
		return false // includes "null", a sandboxed page
	}

	// Any name knot is reached by will do: the Host asked for, the one a
	// reverse proxy says was asked for, and server.url for a proxy that says
	// nothing. A page can't set any of them. The scheme isn't compared, as TLS
	// often ends at the proxy.
	forwarded, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Host"), ",")
	hosts := []string{r.Host, strings.TrimSpace(forwarded)}
	if cfg := config.GetServerConfig(); cfg != nil {
		if u, err := url.Parse(cfg.URL); err == nil {
			hosts = append(hosts, u.Host)
		}
	}
	for _, host := range hosts {
		if host != "" && hostPort(host, origin.Scheme) == hostPort(origin.Host, origin.Scheme) {
			return true
		}
	}
	return false
}

// hostPort returns host in lower case and without scheme's default port.
func hostPort(host, scheme string) string {
	host = strings.ToLower(host)
	if name, port, err := net.SplitHostPort(host); err == nil &&
		((scheme == "https" && port == "443") || (scheme == "http" && port == "80")) {
		if strings.Contains(name, ":") {
			return "[" + name + "]"
		}
		return name
	}
	return host
}

// SameServerURL reports whether two server URLs have the same scheme, host and
// port.
func SameServerURL(a, b string) bool {
	x, errX := url.Parse(a)
	y, errY := url.Parse(b)
	return errX == nil && errY == nil && x.Host != "" && x.Scheme == y.Scheme &&
		hostPort(x.Host, x.Scheme) == hostPort(y.Host, y.Scheme)
}

// CheckWSOrigin reports whether a websocket may be opened: from one of knot's
// own pages or from no page, or with a credential no page can make a browser
// send, which are a bearer token and the cluster key of another node.
func CheckWSOrigin(r *http.Request) bool {
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		return true
	}
	if key := r.Header.Get("X-Cluster-Key"); key != "" {
		if cfg := config.GetServerConfig(); cfg != nil && key == cfg.Cluster.Key {
			return true
		}
	}
	return SameOrigin(r)
}
