package relay

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/knot/internal/log"
)

// Reverse mode, for restricted Apple containers. Each such container runs
// with no network and with its agent's listening socket published on the
// host (container run --publish-socket <ReverseSocketPath>:<ListenSocket>).
// The server watches the directory holding those sockets and, for each,
// keeps dialling: one unused connection always waits for the agent, and a
// new one is dialled as soon as the agent takes the last (sends its
// preamble). The dialled connections then go through the same handling as
// connections accepted on the relay socket: preamble, target allow-list,
// relay marker, per-source limits, piping. The source is the space, named
// by the socket file, so the per-source limits key on it exactly.

const (
	// reverseSubdir is where, under the restriction socket directory, the
	// Apple containers' published sockets are.
	reverseSubdir = "apple"
	// reverseSocketSuffix ends a published socket's name, after the space
	// id.
	reverseSocketSuffix = ".sock"

	// MaxUnixSocketPath is the longest unix socket path that works on
	// every platform knot runs on: macOS's sun_path holds 104 bytes with
	// the terminating NUL.
	MaxUnixSocketPath = 103

	// DefaultReverseSpareTimeout is how long a dialled connection waits for
	// the agent to take it before it is replaced by a fresh one.
	DefaultReverseSpareTimeout = 10 * time.Minute
	// reverseBackoffMin and reverseBackoffMax bound the wait between
	// dials while the agent is not listening (the container is starting,
	// or stopped and its socket not yet removed).
	reverseBackoffMin = 250 * time.Millisecond
	reverseBackoffMax = 5 * time.Second
	// reverseQuickFailure is how soon a dialled connection must fail to
	// count as the agent not listening, which backs off; one that lived
	// longer was simply replaced, which redials at once.
	reverseQuickFailure = 2 * time.Second
	// reverseScanInterval is how often the socket directory is scanned
	// for sockets that appeared or went away (drivers also call Kick).
	reverseScanInterval = 2 * time.Second
)

// ReverseSocketDir is the directory holding the host ends of the published
// sockets of restricted Apple containers, under the restriction socket
// directory.
func ReverseSocketDir(socketDir string) string {
	return filepath.Join(socketDir, reverseSubdir)
}

// ReverseSocketPath is the host end of a restricted Apple container's
// published socket.
func ReverseSocketPath(socketDir, spaceId string) string {
	return filepath.Join(ReverseSocketDir(socketDir), spaceId+reverseSocketSuffix)
}

// ReverseSourceKey is the per-source limit key of a space's reverse
// connections.
func ReverseSourceKey(spaceId string) string {
	return "space:" + spaceId
}

// ServeReverse keeps one connection, opened with dial, waiting for an
// agent that listens, and opens the next each time the agent takes one,
// until ctx ends. Each connection is handled as one accepted on the relay
// socket would be, from source.
func (s *Server) ServeReverse(ctx context.Context, source string, dial func(ctx context.Context) (net.Conn, error)) {
	logger := log.WithGroup("relay").With("source", source)
	spareTimeout := s.ReverseSpareTimeout
	if spareTimeout <= 0 {
		spareTimeout = DefaultReverseSpareTimeout
	}
	backoff := reverseBackoffMin
	wait := func() bool {
		t := time.NewTimer(backoff)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
		if backoff *= 2; backoff > reverseBackoffMax {
			backoff = reverseBackoffMax
		}
		return true
	}

	for ctx.Err() == nil {
		if reason := s.admit(source); reason != "" {
			// The space holds as many connections as it may; wait for
			// one to close.
			logger.Debug("relay: not dialling the agent, " + reason)
			if !wait() {
				return
			}
			continue
		}

		dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := dial(dialCtx)
		cancel()
		if err != nil {
			s.preambleDone(source)
			s.connDone(source)
			logger.WithError(err).Debug("relay: dialling the agent")
			if !wait() {
				return
			}
			continue
		}

		started := time.Now()
		taken := make(chan error, 1)
		go s.handle(conn, source, handleOptions{
			preambleTimeout: spareTimeout,
			onPreamble:      func(err error) { taken <- err },
			reverse:         true,
		})

		select {
		case err = <-taken:
		case <-ctx.Done():
			// The socket went away (the container stopped); the waiting
			// connection is of no use. Connections already in use end on
			// their own.
			conn.Close()
			return
		}

		switch {
		case err == nil:
			backoff = reverseBackoffMin
		case time.Since(started) >= reverseQuickFailure:
			// A spare that waited long, or an agent that restarted: dial
			// a fresh one at once.
			backoff = reverseBackoffMin
		default:
			if !wait() {
				return
			}
		}
	}
}

// ReverseWatcher dials the published socket of every restricted Apple
// container on this server (see ServeReverse).
type ReverseWatcher struct {
	server *Server
	dir    string

	mu     sync.Mutex
	active map[string]context.CancelFunc
	kick   chan struct{}
	stop   chan struct{}
	done   chan struct{}
}

// StartReverse creates the directory for the published sockets of
// restricted Apple containers (mode 0700, so only the knot server's user,
// which also runs the container runtime, can reach them) and starts
// dialling every socket that appears there.
func (s *Server) StartReverse() (*ReverseWatcher, error) {
	if s.Dir == "" {
		return nil, fmt.Errorf("no relay socket directory")
	}
	dir := ReverseSocketDir(s.Dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create Apple container socket directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod Apple container socket directory: %w", err)
	}
	w := &ReverseWatcher{
		server: s,
		dir:    dir,
		active: map[string]context.CancelFunc{},
		kick:   make(chan struct{}, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	s.mu.Lock()
	s.reverse = w
	s.mu.Unlock()
	currentReverse.Store(w)
	log.WithGroup("relay").Info("relay dialling restricted Apple container agents", "dir", dir)
	go w.run()
	return w, nil
}

// currentReverse is the server's watcher, for KickReverse.
var currentReverse atomic.Pointer[ReverseWatcher]

// KickReverse makes this server's watcher, if it runs, look for new or
// removed Apple container sockets now.
func KickReverse() {
	currentReverse.Load().Kick()
}

// Kick makes the watcher look for new or removed sockets now; drivers call
// it after starting or removing a container.
func (w *ReverseWatcher) Kick() {
	if w == nil {
		return
	}
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// Close stops dialling.
func (w *ReverseWatcher) Close() {
	select {
	case <-w.stop:
		return
	default:
	}
	close(w.stop)
	<-w.done
	currentReverse.CompareAndSwap(w, nil)
}

func (w *ReverseWatcher) run() {
	defer close(w.done)
	t := time.NewTicker(reverseScanInterval)
	defer t.Stop()
	for {
		w.scan()
		select {
		case <-w.stop:
			w.mu.Lock()
			for id, cancel := range w.active {
				cancel()
				delete(w.active, id)
			}
			w.mu.Unlock()
			return
		case <-t.C:
		case <-w.kick:
		}
	}
}

// scan starts dialling sockets that appeared and stops for those that
// went away. Only sockets named <space id>.sock count; the directory is
// the server's own (0700), so nothing else puts files there.
func (w *ReverseWatcher) scan() {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		log.WithGroup("relay").WithError(err).Warn("relay: reading the Apple container socket directory")
		return
	}
	present := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if e.Type()&os.ModeSocket == 0 || !strings.HasSuffix(name, reverseSocketSuffix) {
			continue
		}
		id := strings.TrimSuffix(name, reverseSocketSuffix)
		if id == "" {
			continue
		}
		present[id] = filepath.Join(w.dir, name)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	for id, cancel := range w.active {
		if _, ok := present[id]; !ok {
			log.WithGroup("relay").Debug("relay: Apple container socket removed", "space_id", id)
			cancel()
			delete(w.active, id)
		}
	}
	for id, path := range present {
		if _, ok := w.active[id]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		w.active[id] = cancel
		log.WithGroup("relay").Debug("relay: dialling Apple container agent", "space_id", id, "socket", path)
		go w.server.ServeReverse(ctx, ReverseSourceKey(id), func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		})
	}
}
