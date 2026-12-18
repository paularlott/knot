package relay

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync"
)

// The agent side of listen mode (KNOT_AGENT_DIAL=listen:<path>), used in
// restricted Apple containers. Apple cannot carry a host socket into the
// container's VM, but it can publish a socket the container listens on
// (--publish-socket host_path:container_path), so the agent listens and
// the knot server dials in. Every connection the agent accepts is used as
// if the agent had dialled the relay: it sends the preamble naming the
// server it wants and runs the same TLS and registration through it.
//
// The server keeps one unused connection waiting in the agent's accept
// queue and opens another as soon as the agent takes one (sends its
// preamble), so the agent can hold as many connections (one per knot
// server it connects to) as it needs without the server knowing in
// advance.

var (
	agentListenersMu sync.Mutex
	agentListeners   = map[string]*agentListener{}
)

// agentListener is the agent's listening socket. One goroutine accepts and
// hands connections to whichever Dial is waiting; while no Dial waits, the
// accepted connection is held and the next ones queue in the kernel.
type agentListener struct {
	path  string
	l     net.Listener
	conns chan net.Conn
	done  chan struct{} // closed when the listener has stopped
	stop  chan struct{} // closed to stop it
	err   error
}

// acceptServerConn returns the next connection the server opens to the
// agent's socket at path, listening on it first if this process is not
// yet.
func acceptServerConn(ctx context.Context, path string) (net.Conn, error) {
	al, err := agentListenerFor(path)
	if err != nil {
		return nil, err
	}
	select {
	case c := <-al.conns:
		return c, nil
	case <-al.done:
		return nil, fmt.Errorf("listening on %s: %w", path, al.err)
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for the knot server to connect to %s: %w", path, ctx.Err())
	}
}

func agentListenerFor(path string) (*agentListener, error) {
	agentListenersMu.Lock()
	defer agentListenersMu.Unlock()
	if al := agentListeners[path]; al != nil {
		select {
		case <-al.done:
		default:
			return al, nil
		}
	}

	// A socket left by an earlier agent (the container restarted, or the
	// agent did) blocks the bind; nothing can be listening on it, since
	// only one agent runs in a space.
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
		os.Remove(path)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen for the knot server on %s: %w", path, err)
	}
	// Only the agent's user (and root, which the publishing runtime runs
	// as) may connect; other users in the space have no business there.
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, fmt.Errorf("chmod %s: %w", path, err)
	}

	al := &agentListener{path: path, l: l, conns: make(chan net.Conn), done: make(chan struct{}), stop: make(chan struct{})}
	agentListeners[path] = al
	go al.serve()
	return al, nil
}

func (al *agentListener) serve() {
	for {
		c, err := al.l.Accept()
		if err != nil {
			al.err = err
			al.l.Close()
			close(al.done)
			return
		}
		select {
		case al.conns <- c:
		case <-al.stop:
			c.Close()
		}
	}
}
