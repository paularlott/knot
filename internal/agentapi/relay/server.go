package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/paularlott/knot/internal/dns"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util/loglimit"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
	"github.com/paularlott/knot/internal/util/vsock"
)

// Limits on the relay. A connection costs a goroutine and a dial to an
// agent listener, and anything in a restricted space can open them, so
// they are bounded.
const (
	// DefaultMaxConns caps the relay's connections, piping or not, from
	// all sources: a backstop behind the per-source limits.
	DefaultMaxConns = 4096
	// DefaultMaxPending caps connections that have not yet sent their
	// preamble, from all sources.
	DefaultMaxPending = 1024
	// DefaultMaxConnsPerSource caps one source's connections (a container
	// or VM; see defaultSourceKey). An agent holds one per knot server in
	// its zone.
	DefaultMaxConnsPerSource = 64
	// DefaultMaxPendingPerSource caps one source's connections that have
	// not yet sent their preamble: a space opening sockets and saying
	// nothing holds only its own. An agent reconnecting to every server at
	// once has one pending per server, briefly.
	DefaultMaxPendingPerSource = 16
	// DefaultPreambleTimeout is how long a connection has to send its
	// preamble.
	DefaultPreambleTimeout = 5 * time.Second
	// DefaultIdleTimeout closes a piped connection nothing has moved over
	// for this long. Agent links send keepalives every 30 seconds, so only
	// dead links reach it.
	DefaultIdleTimeout = 10 * time.Minute

	// acceptRetryDelay is the pause after a failed accept.
	acceptRetryDelay = 100 * time.Millisecond
	// liveSocketDialTimeout bounds Start's check of whether an existing
	// socket is still served.
	liveSocketDialTimeout = time.Second
)

// Server is the relay listener on a knot server. Start serves the unix
// socket mounted into restricted containers; StartVsock serves restricted KVM
// virtual machines over vsock. Both apply the same preamble, target
// allow-list and limits.
type Server struct {
	// Dir holds the socket; it is the directory mounted into spaces.
	Dir string
	// OwnEndpoint is this server's agent endpoint.
	OwnEndpoint string
	// OwnListen is the address this server's agent listener is bound to; a
	// target equal to OwnEndpoint is dialled here. "" dials OwnEndpoint.
	OwnListen string
	// ClusterEndpoints returns the agent endpoints advertised by the
	// current cluster members (the agent_endpoint gossip metadata).
	ClusterEndpoints func() []string

	// VsockPeerName names the VM behind a vsock peer CID, for the log;
	// nil or "" leaves it unnamed.
	VsockPeerName func(cid uint32) string

	// SourceKey names the source of a connection for the per-source
	// limits; "" applies only the global ones. nil means defaultSourceKey
	// (vsock CID, or the container of the connecting process).
	SourceKey func(net.Conn) string

	// Limits; zero means the default.
	MaxConns            int
	MaxPending          int
	MaxConnsPerSource   int
	MaxPendingPerSource int
	PreambleTimeout     time.Duration
	IdleTimeout         time.Duration
	// ReverseSpareTimeout replaces DefaultReverseSpareTimeout.
	ReverseSpareTimeout time.Duration

	// dial opens the upstream connection; nil means TCP. Tests replace it.
	dial func(ctx context.Context, addr string) (net.Conn, error)

	mu         sync.Mutex
	listeners  []net.Listener
	conns      int
	pending    int
	srcConns   map[string]int
	srcPending map[string]int
	reverse    *ReverseWatcher
	// ownsSocket is set once Start has bound the socket, so Close removes
	// only a socket this server made, never another server's.
	ownsSocket bool
	// logLimit rate limits the warnings of failed connections: the relay
	// socket is mounted into every restricted space, so anything in one
	// can open connections that fail as fast as it likes.
	logLimit loglimit.Limiter
}

// SocketPath is the relay socket on the host.
func (s *Server) SocketPath() string {
	return filepath.Join(s.Dir, netrestrictenv.SocketName)
}

// AllowedTarget reports whether target may be relayed to: this server's
// own agent endpoint, or one a current cluster member advertises. Matching
// is on the exact endpoint string, compared case-insensitively, so the
// relay can only ever reach knot agent listeners.
func AllowedTarget(target, own string, members []string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	if own != "" && strings.EqualFold(target, own) {
		return true
	}
	for _, m := range members {
		if m != "" && strings.EqualFold(target, m) {
			return true
		}
	}
	return false
}

// localDialAddress turns a listen address into one to dial on this host: an
// unspecified host (":3010", "0.0.0.0:3010", "[::]:3010") becomes loopback.
func localDialAddress(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
		if ip != nil && ip.To4() == nil {
			host = "::1"
		}
	}
	return net.JoinHostPort(host, port)
}

// dialLiveSocket is how Start checks an existing relay socket; tests
// replace it.
var dialLiveSocket = func(path string) (net.Conn, error) {
	return net.DialTimeout("unix", path, liveSocketDialTimeout)
}

// staleSocketDialError reports whether a failed dial of an existing relay
// socket shows that nothing serves it: the connection was refused, or the
// socket no longer exists.
func staleSocketDialError(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, errConnRefusedOS) ||
		errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOENT)
}

// Start creates the socket directory and socket, and serves connections in
// the background. The socket is made connectable by any uid, since the
// agent in a space runs as an arbitrary user; it only ever reaches agent
// listeners, which demand the registration proof.
func (s *Server) Start() error {
	logger := log.WithGroup("relay")

	if s.Dir == "" {
		return fmt.Errorf("no relay socket directory")
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return fmt.Errorf("create relay socket directory: %w", err)
	}
	// MkdirAll leaves an existing directory's mode alone.
	if err := os.Chmod(s.Dir, 0o755); err != nil {
		return fmt.Errorf("chmod relay socket directory: %w", err)
	}

	path := s.SocketPath()
	// A socket left by a previous run blocks the bind. One something still
	// answers on belongs to another knot server configured with the same
	// socket directory: taking it over would cut that server's restricted
	// spaces off, so refuse instead.
	// Only a refused connection, or a socket gone since the Lstat, shows
	// nothing is serving it; any other dial error, such as EAGAIN from a
	// live server's full backlog under load, or a timeout, says nothing
	// either way, so refuse rather than risk taking over a live socket.
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
		c, err := dialLiveSocket(path)
		if err == nil {
			c.Close()
			return fmt.Errorf("another knot server is using the relay socket at %s", path)
		}
		if !staleSocketDialError(err) {
			return fmt.Errorf("cannot tell whether another knot server is using the relay socket at %s: %w", path, err)
		}
		os.Remove(path)
	}

	l, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("listen on relay socket: %w", err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		l.Close()
		return fmt.Errorf("chmod relay socket: %w", err)
	}
	s.mu.Lock()
	s.ownsSocket = true
	s.mu.Unlock()

	logger.Info("relay listening for restricted space agents", "socket", path)
	go s.Serve(l)
	return nil
}

// StartVsock listens on the vsock port for the agents of restricted KVM
// virtual machines, which reach it at the host's CID (2). Any guest with a
// vsock device can connect; like the unix socket, it only ever reaches
// agent listeners, which demand the registration proof.
func (s *Server) StartVsock(port uint32) error {
	l, err := vsock.Listen(port)
	if err != nil {
		return fmt.Errorf("listen on relay vsock port %d: %w", port, err)
	}
	log.WithGroup("relay").Info("relay listening for restricted VM agents", "vsock_port", port)
	go s.Serve(l)
	return nil
}

// Serve accepts relay connections on l until it is closed.
func (s *Server) Serve(l net.Listener) {
	logger := log.WithGroup("relay")
	s.mu.Lock()
	s.listeners = append(s.listeners, l)
	s.mu.Unlock()

	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrClosed) {
				logger.WithError(err).Info("relay listener stopped")
				return
			}
			// Anything else (out of file descriptors, an aborted
			// connection) is transient: a space must not be able to stop
			// the relay for every other space by causing one.
			s.logLimit.Log(logger.WithError(err).Warn, "accept", "", "relay: accept failed, retrying")
			time.Sleep(acceptRetryDelay)
			continue
		}
		sourceKey := s.SourceKey
		if sourceKey == nil {
			sourceKey = defaultSourceKey
		}
		source := sourceKey(conn)
		if reason := s.admit(source); reason != "" {
			s.logLimit.Log(logger.Warn, "refused: "+reason, source, "relay: connection refused, "+reason, "source", source)
			conn.Close()
			continue
		}
		go s.handle(conn, source, handleOptions{})
	}
}

// admit counts a new connection from source, refusing it over the
// per-source or global limits; it returns why it refused, or "".
func (s *Server) admit(source string) string {
	maxConns := orDefault(s.MaxConns, DefaultMaxConns)
	maxPending := orDefault(s.MaxPending, DefaultMaxPending)
	maxSrcConns := orDefault(s.MaxConnsPerSource, DefaultMaxConnsPerSource)
	maxSrcPending := orDefault(s.MaxPendingPerSource, DefaultMaxPendingPerSource)
	s.mu.Lock()
	defer s.mu.Unlock()
	if source != "" {
		if s.srcConns[source] >= maxSrcConns {
			return "too many connections from this source"
		}
		if s.srcPending[source] >= maxSrcPending {
			return "too many connections from this source waiting for their preamble"
		}
	}
	if s.conns >= maxConns || s.pending >= maxPending {
		return "too many connections"
	}
	s.conns++
	s.pending++
	if source != "" {
		if s.srcConns == nil {
			s.srcConns = map[string]int{}
			s.srcPending = map[string]int{}
		}
		s.srcConns[source]++
		s.srcPending[source]++
	}
	return ""
}

func orDefault(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

func (s *Server) preambleDone(source string) {
	s.mu.Lock()
	s.pending--
	if source != "" {
		if s.srcPending[source]--; s.srcPending[source] <= 0 {
			delete(s.srcPending, source)
		}
	}
	s.mu.Unlock()
}

func (s *Server) connDone(source string) {
	s.mu.Lock()
	s.conns--
	if source != "" {
		if s.srcConns[source]--; s.srcConns[source] <= 0 {
			delete(s.srcConns, source)
		}
	}
	s.mu.Unlock()
}

// Close stops the listeners, removes the socket Start made and stops
// dialling Apple containers' sockets.
func (s *Server) Close() {
	s.mu.Lock()
	listeners := s.listeners
	s.listeners = nil
	reverse := s.reverse
	s.reverse = nil
	ownsSocket := s.ownsSocket
	s.ownsSocket = false
	s.mu.Unlock()
	if reverse != nil {
		reverse.Close()
	}
	for _, l := range listeners {
		l.Close()
	}
	if ownsSocket && s.Dir != "" {
		if fi, err := os.Lstat(s.SocketPath()); err == nil && fi.Mode()&os.ModeSocket != 0 {
			os.Remove(s.SocketPath())
		}
	}
}

// handleOptions adjust handle for connections the server dialled to an
// agent that listens (ServeReverse).
type handleOptions struct {
	// preambleTimeout replaces the server's; 0 keeps it.
	preambleTimeout time.Duration
	// onPreamble, if set, is called once the preamble was read, or failed.
	onPreamble func(err error)
	// reverse marks a connection the server dialled: an agent that is not
	// listening yet closes it at once, which is logged at debug level.
	reverse bool
}

func (s *Server) handle(conn net.Conn, source string, opts handleOptions) {
	logger := log.WithGroup("relay")
	if source != "" {
		logger = logger.With("source", source)
	}
	defer s.connDone(source)
	defer conn.Close()

	preambleTimeout := s.PreambleTimeout
	if preambleTimeout <= 0 {
		preambleTimeout = DefaultPreambleTimeout
	}
	if opts.preambleTimeout > 0 {
		preambleTimeout = opts.preambleTimeout
	}
	conn.SetDeadline(time.Now().Add(preambleTimeout))
	target, err := ReadPreamble(conn)
	s.preambleDone(source)
	if opts.onPreamble != nil {
		opts.onPreamble(err)
	}
	// Replies go out under a short deadline of their own.
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	// A vsock peer's CID identifies the VM it comes from.
	if peer, ok := conn.RemoteAddr().(*vsock.Addr); ok {
		logger = logger.With("vsock_cid", peer.CID)
		if s.VsockPeerName != nil {
			if name := s.VsockPeerName(peer.CID); name != "" {
				logger = logger.With("domain", name)
			}
		}
	}
	if err != nil {
		if opts.reverse && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrDeadlineExceeded)) {
			// The agent is not listening yet, went away, or did not need
			// the connection; ServeReverse dials again.
			logger.WithError(err).Debug("relay: agent connection closed before its preamble")
			return
		}
		s.logLimit.Log(logger.WithError(err).Warn, "preamble", source, "relay: bad preamble")
		io.WriteString(conn, "ERR bad preamble\n")
		return
	}

	var members []string
	if s.ClusterEndpoints != nil {
		members = s.ClusterEndpoints()
	}
	if !AllowedTarget(target, s.OwnEndpoint, members) {
		s.logLimit.Log(logger.Warn, "target", source, "relay: refused target", "target", target)
		io.WriteString(conn, "ERR target is not a knot agent endpoint of this cluster\n")
		return
	}

	addr := target
	if s.OwnListen != "" && s.OwnEndpoint != "" && strings.EqualFold(strings.TrimSpace(target), s.OwnEndpoint) {
		// The advertised endpoint need only resolve from spaces; this host
		// may not reach itself by it (other DNS answers, NAT without
		// hairpin), so its own listener is dialled directly.
		addr = localDialAddress(s.OwnListen)
	} else if strings.HasPrefix(strings.ToLower(addr), "srv+") {
		ips, err := dns.LookupSRV(addr[4:])
		if err != nil || len(ips) == 0 {
			s.logLimit.Log(logger.WithError(err).Warn, "resolve", source, "relay: resolving SRV target", "target", target)
			io.WriteString(conn, "ERR cannot resolve target\n")
			return
		}
		addr = ips[0].String()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	dial := s.dial
	if dial == nil {
		dial = func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		}
	}
	upstream, err := dial(ctx, addr)
	cancel()
	if err != nil {
		s.logLimit.Log(logger.WithError(err).Warn, "dial", source, "relay: dialling target", "target", target)
		io.WriteString(conn, "ERR cannot reach target\n")
		return
	}
	defer upstream.Close()

	// Tell the agent listener this connection comes through the relay, so
	// from a restricted space (see RelayedMarker).
	upstream.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(upstream, RelayedMarker); err != nil {
		s.logLimit.Log(logger.WithError(err).Warn, "write", source, "relay: writing to target", "target", target)
		io.WriteString(conn, "ERR cannot reach target\n")
		return
	}
	upstream.SetWriteDeadline(time.Time{})

	if _, err := io.WriteString(conn, "OK\n"); err != nil {
		return
	}
	conn.SetDeadline(time.Time{})

	idle := s.IdleTimeout
	if idle <= 0 {
		idle = DefaultIdleTimeout
	}
	if _, ok := conn.RemoteAddr().(*vsock.Addr); ok {
		s.logLimit.Log(logger.Info, "connected: "+target, source, "relay: VM agent connected", "target", target)
	} else if opts.reverse {
		s.logLimit.Log(logger.Info, "connected: "+target, source, "relay: Apple container agent connected", "target", target)
	} else {
		logger.Debug("relay: piping", "target", target)
	}
	Pipe(conn, upstream, idle)
}
