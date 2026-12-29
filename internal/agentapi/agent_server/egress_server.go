package agent_server

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util"
)

// The knot server's own URL is always reachable from a restricted space, so
// the knot CLI, scripts and the MCP proxy can call the API. Those
// connections are not dialled: the stream is handed to this server's own
// HTTP handler, in process. Dialling the URL would let the space choose
// the TLS server name and Host header, and so reach other virtual hosts
// behind a shared ingress, or whatever else answers on that address and
// port. In process it can reach only this server's API, whatever it sends.
//
// The stream carries either plain HTTP or TLS, told apart by the first
// byte (a TLS ClientHello starts with a handshake record, 0x16):
//
//   - plain HTTP is what knot's own clients send in a restricted space
//     (netrestrictenv.ConfigureServerTransport): the hop from the client to
//     the agent is loopback inside the space, and the agent's link to the
//     server is the pinned TLS of the agent protocol, so TLS on top would
//     add nothing and could not be verified behind a TLS-terminating
//     ingress whose certificate this server does not have;
//   - TLS is terminated here with the server's own certificate (its
//     configured or self-signed one; a self-signed one is made when the
//     server listens without TLS). Other clients that insist on TLS work
//     when they trust that certificate.
//
// Every request goes through the restricted spaces' allowlist and then the
// same handler as the server's listener, so authentication, rate limits and
// audit apply unchanged, and the request counts as the space's whatever
// token it carries. On top of that the request's Host is
// set to the server URL's host (so the wildcard-domain and tunnel-domain
// routes on the same listener cannot be reached), forwarding and X-Cluster-*
// headers the space sent are dropped, and RemoteAddr names the space
// ("restricted-space-<space id>:0"), so the client address used by audit
// entries and the login rate limiter is the space, not something it chose.

// inProcessAPI serves server-URL connections from restricted spaces.
type inProcessAPI struct {
	server   *http.Server
	tls      *tls.Config
	listener *streamListener
}

var (
	inProcessMu  sync.RWMutex
	inProcess    *inProcessAPI
	selfSignOnce sync.Once
	selfSigned   *tls.Config
)

// SetInProcessAPI registers the server's HTTP server, whose handler,
// timeouts, TLS certificate and base context serve the knot server URL
// connections of restricted spaces, behind gate. Each request carries the
// space in its context ("space_channel"): everything on the channel is the
// space's, whatever token it sends. Call it once the server is built. It
// returns the server of those connections, to shut down with srv.
func SetInProcessAPI(srv *http.Server, gate func(http.Handler) http.Handler) *http.Server {
	if srv == nil || srv.Handler == nil {
		return nil
	}
	cfg := config.GetServerConfig()
	host, scheme := "", "https"
	if cfg != nil {
		if u, err := url.Parse(cfg.URL); err == nil {
			host, scheme = u.Host, strings.ToLower(u.Scheme)
		}
	}

	tlsCfg := srv.TLSConfig
	if tlsCfg == nil {
		tlsCfg = selfSignedTLS(host)
	}
	if tlsCfg != nil {
		tlsCfg = tlsCfg.Clone()
		tlsCfg.NextProtos = []string{"h2", "http/1.1"}
	}

	api := &inProcessAPI{
		tls:      tlsCfg,
		listener: newStreamListener(),
	}
	api.server = &http.Server{
		Handler:           inProcessHandler(gate(srv.Handler), host, scheme),
		ReadTimeout:       srv.ReadTimeout,
		WriteTimeout:      srv.WriteTimeout,
		IdleTimeout:       srv.IdleTimeout,
		ReadHeaderTimeout: srv.ReadHeaderTimeout,
		TLSConfig:         tlsCfg,
		BaseContext:       srv.BaseContext,
		ConnContext:       channelContext,
		ErrorLog:          srv.ErrorLog,
	}
	go func() {
		if err := api.server.Serve(api.listener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.WithGroup("egress").WithError(err).Error("in-process API server stopped")
		}
	}()

	inProcessMu.Lock()
	inProcess = api
	inProcessMu.Unlock()
	return api.server
}

func getInProcessAPI() *inProcessAPI {
	inProcessMu.RLock()
	defer inProcessMu.RUnlock()
	return inProcess
}

// selfSignedTLS makes a certificate for host when the server has none of
// its own.
func selfSignedTLS(hostport string) *tls.Config {
	selfSignOnce.Do(func() {
		host := hostport
		if h, _, err := net.SplitHostPort(hostport); err == nil {
			host = h
		}
		if host == "" {
			host = "localhost"
		}
		cert, key, err := util.GenerateCertificate([]string{host}, nil)
		if err != nil {
			log.WithGroup("egress").WithError(err).Warn("in-process API: generating a certificate; TLS from restricted spaces will fail")
			return
		}
		pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
		if err != nil {
			return
		}
		selfSigned = &tls.Config{Certificates: []tls.Certificate{pair}}
	})
	return selfSigned
}

// forwardingHeaders are dropped from in-process requests: the space must
// not choose the client address or scheme the server believes.
var forwardingHeaders = []string{
	"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port",
	"X-Real-Ip", "Forwarded", "X-Client-Ip", "True-Client-Ip", "Cf-Connecting-Ip",
}

func inProcessHandler(next http.Handler, host, scheme string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range forwardingHeaders {
			r.Header.Del(h)
		}
		// X-Cluster-* headers carry a cluster member's identity (key, user,
		// space; see the auth middleware): a space never sends them.
		for k := range r.Header {
			if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Cluster-") {
				delete(r.Header, k)
			}
		}
		// The scheme the server URL is reached by, as an ingress would say.
		r.Header.Set("X-Forwarded-Proto", scheme)
		if host != "" {
			r.Host = host
		}
		next.ServeHTTP(w, r)
	})
}

// serve hands an allowed server-URL stream to the in-process server and
// returns once the connection is closed.
func (a *inProcessAPI) serve(stream net.Conn, spaceId string) error {
	br := bufio.NewReaderSize(stream, 4096)
	stream.SetReadDeadline(time.Now().Add(30 * time.Second))
	first, err := br.Peek(1)
	stream.SetReadDeadline(time.Time{})
	if err != nil {
		stream.Close()
		return err
	}

	sc := &spaceConn{
		Conn:    &peekedConn{Conn: stream, r: br},
		spaceId: spaceId,
		remote:  spaceAddr("restricted-space-" + spaceId + ":0"),
		done:    make(chan struct{}),
	}
	var conn net.Conn = sc
	if first[0] == 0x16 {
		if a.tls == nil {
			stream.Close()
			return errors.New("no certificate for TLS from restricted spaces")
		}
		conn = tls.Server(sc, a.tls)
	}
	if err := a.listener.push(conn); err != nil {
		stream.Close()
		return err
	}
	<-sc.done
	return nil
}

// spaceAddr is the RemoteAddr of an in-process connection.
type spaceAddr string

func (a spaceAddr) Network() string { return "knot-restricted-space" }
func (a spaceAddr) String() string  { return string(a) }

// spaceConn is an egress stream served in process: it reports the space
// as its remote address and signals when it is closed.
type spaceConn struct {
	net.Conn
	spaceId string
	remote  net.Addr
	once    sync.Once
	done    chan struct{}
}

func (c *spaceConn) RemoteAddr() net.Addr { return c.remote }

func (c *spaceConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.done) })
	return err
}

// channelContext puts the space a connection comes from into the context
// of every request on it.
func channelContext(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	if sc, ok := c.(*spaceConn); ok {
		return context.WithValue(ctx, "space_channel", sc.spaceId)
	}
	return ctx
}

// streamListener is a net.Listener fed with connections by push.
type streamListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newStreamListener() *streamListener {
	return &streamListener{ch: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *streamListener) push(c net.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	select {
	case l.ch <- c:
		return nil
	case <-l.closed:
		return net.ErrClosed
	case <-ctx.Done():
		return errors.New("in-process API server not accepting")
	}
}

func (l *streamListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *streamListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *streamListener) Addr() net.Addr { return spaceAddr("in-process:0") }
