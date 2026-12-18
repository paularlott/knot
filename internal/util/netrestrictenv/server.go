package netrestrictenv

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// In a restricted space the knot server's URL is reached through the
// agent's egress proxy, and the server answers that connection with its own
// HTTP handler in process rather than dialling the URL (see
// agent_server/egress_server.go). knot's own clients speak plain HTTP over
// the proxy's CONNECT tunnel: the tunnel runs over loopback to the agent
// and then over the agent's pinned-TLS link, so TLS inside it adds nothing,
// and it could not be verified when the URL is behind a TLS-terminating
// ingress whose certificate the server does not hold.

// ServerAddr returns the host:port a URL connects to.
func ServerAddr(u *url.URL) string {
	if u == nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https", "wss":
			port = "443"
		default:
			port = "80"
		}
	}
	return net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// DialServer opens a connection to the knot server at addr (host:port)
// through the agent's egress proxy. The connection carries plain HTTP.
func DialServer(ctx context.Context, addr string) (net.Conn, error) {
	proxyAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(EgressProxyPort()))
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("restricted space: egress proxy %s: %w", proxyAddr, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	} else {
		conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", addr, addr); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("restricted space: egress proxy: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		conn.Close()
		return nil, fmt.Errorf("restricted space: egress proxy refused %s: %s", addr, resp.Status)
	}
	conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		// Nothing should follow the 200 before the request is sent.
		conn.Close()
		return nil, fmt.Errorf("restricted space: egress proxy sent unexpected data")
	}
	return conn, nil
}

// ConfigureServerTransport makes t reach the knot server at serverURL the
// way a restricted space must (plain HTTP through the agent's egress proxy,
// served in process by the server). Other hosts keep t's proxy and TLS
// settings. Outside a restricted space it does nothing.
func ConfigureServerTransport(t *http.Transport, serverURL *url.URL) {
	if t == nil || !InNetworkRestrictedSpace() {
		return
	}
	// A client for a service in the space itself (code-server's health
	// check, say) is not one for the knot server, which a restricted space
	// never reaches on its own loopback.
	if serverURL == nil || isLoopbackHost(serverURL.Hostname()) {
		return
	}
	configureServerTransport(t, ServerAddr(serverURL))
}

func configureServerTransport(t *http.Transport, serverAddr string) {
	if serverAddr == "" {
		return
	}
	proxy := t.Proxy
	t.Proxy = func(r *http.Request) (*url.URL, error) {
		if ServerAddr(r.URL) == serverAddr {
			// Dialled by the functions below, not through the proxy's
			// CONNECT plus TLS.
			return nil, nil
		}
		if proxy == nil {
			return nil, nil
		}
		return proxy(r)
	}
	dial := t.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second}).DialContext
	}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.EqualFold(addr, serverAddr) {
			return DialServer(ctx, addr)
		}
		return dial(ctx, network, addr)
	}
	tlsDial := t.DialTLSContext
	tlsCfg := t.TLSClientConfig
	t.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.EqualFold(addr, serverAddr) {
			return DialServer(ctx, addr)
		}
		if tlsDial != nil {
			return tlsDial(ctx, network, addr)
		}
		return dialTLS(ctx, dial, tlsCfg, network, addr)
	}
}

func dialTLS(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), cfg *tls.Config, network, addr string) (net.Conn, error) {
	raw, err := dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	c := &tls.Config{}
	if cfg != nil {
		c = cfg.Clone()
	}
	if c.ServerName == "" {
		host, _, _ := net.SplitHostPort(addr)
		c.ServerName = host
	}
	conn := tls.Client(raw, c)
	if err := conn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return conn, nil
}

// ServerDialers returns the proxy and dial functions a websocket dialer
// uses to reach the knot server at serverURL from a restricted space (nil
// functions outside one, meaning the dialer's defaults).
func ServerDialers(serverURL *url.URL, tlsCfg *tls.Config) (proxy func(*http.Request) (*url.URL, error), dial, dialTLS func(ctx context.Context, network, addr string) (net.Conn, error)) {
	if !InNetworkRestrictedSpace() {
		return Proxy, nil, nil
	}
	t := &http.Transport{Proxy: Proxy, TLSClientConfig: tlsCfg}
	configureServerTransport(t, ServerAddr(serverURL))
	return t.Proxy, t.DialContext, t.DialTLSContext
}
