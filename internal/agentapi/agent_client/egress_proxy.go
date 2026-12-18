package agent_client

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/agentapi/relay"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// Egress proxy for restricted spaces. The space has no network device, so
// outbound traffic from proxy-aware software comes here and is carried to a
// knot server over the agent link, one stream per connection. The server
// decides whether to allow it; this side only forwards.
//
// One port serves both an HTTP proxy (CONNECT, and absolute-form plain
// http:// requests; what HTTP_PROXY / HTTPS_PROXY point at) and a SOCKS5
// proxy (CONNECT only, no authentication), told apart by the first byte.
// SOCKS5 lets SSH reach allowed hosts with a ProxyCommand. Host names are
// passed to the server unresolved; the space has no DNS to resolve them.

const (
	// egressIdleTimeout closes a proxied connection nothing has moved over
	// for this long; the server applies its own as well.
	egressIdleTimeout = 15 * time.Minute
	// egressHandshakeTimeout bounds reading a client's request.
	egressHandshakeTimeout = 30 * time.Second
	// maxEgressClients caps concurrent proxy clients in the space.
	maxEgressClients = 256
)

// StartEgressProxyIfNetworkRestricted starts the proxy when the agent runs in a
// restricted space (it reaches the server over the local channel).
func (c *AgentClient) StartEgressProxyIfNetworkRestricted() {
	if !netrestrictenv.InNetworkRestrictedSpace() {
		return
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(netrestrictenv.EgressProxyPort()))
	l, err := net.Listen("tcp", addr)
	if err != nil {
		log.WithError(err).Error("egress proxy: listen", "addr", addr)
		return
	}
	log.Info("egress proxy listening (HTTP and SOCKS5)", "addr", addr)
	slots := make(chan struct{}, maxEgressClients)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				log.WithError(err).Error("egress proxy: accept")
				return
			}
			select {
			case slots <- struct{}{}:
			default:
				conn.Close()
				continue
			}
			go func() {
				defer func() { <-slots }()
				c.serveEgressConn(conn)
			}()
		}
	}()
}

// egressOpener opens a connection to host:port through the knot server.
type egressOpener func(host string, port uint16) (net.Conn, error)

// openEgressStream asks a connected server for a connection to host:port.
// The returned stream carries the connection once the server allows it.
func (c *AgentClient) openEgressStream(host string, port uint16) (net.Conn, error) {
	c.serverListMutex.RLock()
	var servers []*agentServer
	for _, s := range c.serverList {
		if s.muxSession != nil && !s.muxSession.IsClosed() {
			servers = append(servers, s)
		}
	}
	c.serverListMutex.RUnlock()

	var errs []error
	for _, s := range servers {
		stream, err := s.muxSession.Open()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := msg.WriteCommand(stream, msg.CmdEgressConnect); err != nil {
			stream.Close()
			errs = append(errs, err)
			continue
		}
		if err := msg.WriteMessage(stream, &msg.EgressConnect{Host: host, Port: port}); err != nil {
			stream.Close()
			errs = append(errs, err)
			continue
		}
		var resp msg.EgressConnectResponse
		if err := msg.ReadMessageWithTimeout(stream, &resp, 20*time.Second); err != nil {
			stream.Close()
			errs = append(errs, err)
			continue
		}
		if !resp.Allowed {
			// A refusal is the policy's answer; another server would
			// give the same one.
			stream.Close()
			return nil, &egressRefused{reason: resp.Error}
		}
		return stream, nil
	}
	if len(errs) == 0 {
		return nil, errors.New("not connected to a knot server")
	}
	return nil, errors.Join(errs...)
}

type egressRefused struct{ reason string }

func (e *egressRefused) Error() string { return "refused by knot: " + e.reason }

func (c *AgentClient) serveEgressConn(conn net.Conn) {
	serveEgressClient(conn, c.openEgressStream)
}

// serveEgressClient handles one proxy client: SOCKS5 when its first byte
// is the SOCKS version, HTTP otherwise.
func serveEgressClient(conn net.Conn, open egressOpener) {
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(egressHandshakeTimeout))
	br := bufio.NewReader(conn)
	first, err := br.Peek(1)
	if err != nil {
		return
	}
	if first[0] == socksVersion5 {
		serveSOCKS5(conn, br, open)
		return
	}
	serveHTTPProxy(conn, br, open)
}

// bufferedConn reads first from the reader that already holds bytes the
// client sent, then from the connection; everything else is the conn's.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// CloseWrite passes a half close on to the client connection.
func (b *bufferedConn) CloseWrite() error {
	if cw, ok := b.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return b.Conn.Close()
}

func serveHTTPProxy(conn net.Conn, br *bufio.Reader, open egressOpener) {
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	conn.SetReadDeadline(time.Time{})

	if req.Method == http.MethodConnect {
		host, port, err := splitHostPortDefault(req.Host, 443)
		if err != nil {
			writeProxyError(conn, http.StatusBadRequest, err.Error())
			return
		}
		stream, err := open(host, port)
		if err != nil {
			writeProxyRefusal(conn, err)
			return
		}
		defer stream.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			return
		}
		// Bytes the client sent after the CONNECT head are still in br.
		relay.Pipe(&bufferedConn{Conn: conn, r: br}, stream, egressIdleTimeout)
		return
	}

	// Plain HTTP: absolute-form request. Forward this one request with
	// Connection: close and relay the response as it comes.
	if req.URL == nil || req.URL.Host == "" || !strings.EqualFold(req.URL.Scheme, "http") {
		writeProxyError(conn, http.StatusBadRequest, "only CONNECT and absolute http:// requests are proxied")
		return
	}
	host, port, err := splitHostPortDefault(req.URL.Host, 80)
	if err != nil {
		writeProxyError(conn, http.StatusBadRequest, err.Error())
		return
	}
	stream, err := open(host, port)
	if err != nil {
		writeProxyRefusal(conn, err)
		return
	}
	defer stream.Close()

	req.Header.Del("Proxy-Connection")
	req.Header.Del("Proxy-Authorization")
	req.Close = true
	req.RequestURI = ""
	if err := req.Write(stream); err != nil {
		return
	}
	// The stream is not half-closed after the request: some servers take
	// that as the client going away. The server side's idle timeout bounds
	// a response that never ends.
	io.Copy(conn, stream)
}

// SOCKS5 (RFC 1928), CONNECT only, no authentication.
const (
	socksVersion5 = 0x05

	socksMethodNone         = 0x00
	socksMethodNoAcceptable = 0xff

	socksCmdConnect = 0x01

	socksAtypIPv4   = 0x01
	socksAtypDomain = 0x03
	socksAtypIPv6   = 0x04

	socksReplySucceeded           = 0x00
	socksReplyGeneralFailure      = 0x01
	socksReplyNotAllowed          = 0x02
	socksReplyHostUnreachable     = 0x04
	socksReplyCommandNotSupported = 0x07
	socksReplyAtypNotSupported    = 0x08
)

func serveSOCKS5(conn net.Conn, br *bufio.Reader, open egressOpener) {
	host, port, reply, err := readSOCKS5Request(conn, br)
	if err != nil {
		if reply != 0 {
			writeSOCKS5Reply(conn, reply)
		}
		return
	}
	conn.SetReadDeadline(time.Time{})

	stream, err := open(host, port)
	if err != nil {
		var refused *egressRefused
		if errors.As(err, &refused) {
			writeSOCKS5Reply(conn, socksReplyNotAllowed)
		} else {
			writeSOCKS5Reply(conn, socksReplyHostUnreachable)
		}
		return
	}
	defer stream.Close()
	if err := writeSOCKS5Reply(conn, socksReplySucceeded); err != nil {
		return
	}
	relay.Pipe(&bufferedConn{Conn: conn, r: br}, stream, egressIdleTimeout)
}

// readSOCKS5Request runs the method negotiation and reads the request. On
// error, reply is the SOCKS reply code to send (0 when none should be).
func readSOCKS5Request(w io.Writer, r io.Reader) (host string, port uint16, reply byte, err error) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return "", 0, 0, err
	}
	if hdr[0] != socksVersion5 {
		return "", 0, 0, fmt.Errorf("not SOCKS5")
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(r, methods); err != nil {
		return "", 0, 0, err
	}
	noAuth := false
	for _, m := range methods {
		if m == socksMethodNone {
			noAuth = true
		}
	}
	if !noAuth {
		w.Write([]byte{socksVersion5, socksMethodNoAcceptable})
		return "", 0, 0, fmt.Errorf("no acceptable SOCKS5 method")
	}
	if _, err := w.Write([]byte{socksVersion5, socksMethodNone}); err != nil {
		return "", 0, 0, err
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(r, req); err != nil {
		return "", 0, 0, err
	}
	if req[0] != socksVersion5 {
		return "", 0, socksReplyGeneralFailure, fmt.Errorf("bad SOCKS5 request version")
	}
	switch req[3] {
	case socksAtypIPv4:
		b := make([]byte, 4)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", 0, 0, err
		}
		host = net.IP(b).String()
	case socksAtypIPv6:
		b := make([]byte, 16)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", 0, 0, err
		}
		host = net.IP(b).String()
	case socksAtypDomain:
		l := make([]byte, 1)
		if _, err := io.ReadFull(r, l); err != nil {
			return "", 0, 0, err
		}
		b := make([]byte, int(l[0]))
		if _, err := io.ReadFull(r, b); err != nil {
			return "", 0, 0, err
		}
		host = string(b)
	default:
		return "", 0, socksReplyAtypNotSupported, fmt.Errorf("unsupported SOCKS5 address type")
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(r, pb); err != nil {
		return "", 0, 0, err
	}
	port = binary.BigEndian.Uint16(pb)
	if req[1] != socksCmdConnect {
		return "", 0, socksReplyCommandNotSupported, fmt.Errorf("SOCKS5 command %d not supported", req[1])
	}
	if host == "" || port == 0 {
		return "", 0, socksReplyGeneralFailure, fmt.Errorf("invalid SOCKS5 destination")
	}
	return host, port, 0, nil
}

func writeSOCKS5Reply(w io.Writer, code byte) error {
	// The bound address is not meaningful here: report 0.0.0.0:0.
	_, err := w.Write([]byte{socksVersion5, code, 0x00, socksAtypIPv4, 0, 0, 0, 0, 0, 0})
	return err
}

func splitHostPortDefault(hostport string, defPort uint16) (string, uint16, error) {
	host, portStr, err := net.SplitHostPort(hostport)
	if err != nil {
		// No port given.
		return strings.Trim(hostport, "[]"), defPort, nil
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return "", 0, fmt.Errorf("invalid port %q", portStr)
	}
	return host, uint16(p), nil
}

func writeProxyRefusal(conn net.Conn, err error) {
	var refused *egressRefused
	if errors.As(err, &refused) {
		writeProxyError(conn, http.StatusForbidden, refused.Error())
		return
	}
	writeProxyError(conn, http.StatusBadGateway, "knot egress: "+err.Error())
}

func writeProxyError(conn net.Conn, status int, text string) {
	body := text + "\n"
	fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, http.StatusText(status), len(body), body)
}
