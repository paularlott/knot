package relay

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

// closeWriter is a connection that can shut down its sending side alone:
// *net.TCPConn, *net.UnixConn and *tls.Conn (which sends close_notify).
type closeWriter interface {
	CloseWrite() error
}

// CloseWrite ends conn's sending side, so the peer reads EOF while bytes
// it still sends can be read. A yamux stream's Close is already a half
// close (it sends FIN and keeps reading); a connection that supports
// neither is closed outright.
func CloseWrite(conn net.Conn) {
	switch c := conn.(type) {
	case closeWriter:
		c.CloseWrite()
	case *yamux.Stream:
		c.Close()
	default:
		conn.Close()
	}
}

// Pipe copies both ways between a and b. When one side finishes sending
// (reads EOF), the other side's write half is shut so it sees the end of
// the stream while the reverse direction carries on; this keeps protocols
// that half-close (send a request, shut down writing, read the reply)
// working. Both connections are closed once both directions have ended, on
// any error, or when nothing has moved either way for idle (0 = no limit).
func Pipe(a, b net.Conn, idle time.Duration) {
	var lastActive atomic.Int64
	lastActive.Store(time.Now().UnixNano())

	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			a.Close()
			b.Close()
		})
	}

	copyHalf := func(dst, src net.Conn, done chan<- struct{}) {
		defer close(done)
		_, err := io.Copy(&activityWriter{w: dst, last: &lastActive}, src)
		if err == nil || errors.Is(err, io.EOF) {
			// src finished sending: pass the end on, keep the other way open.
			CloseWrite(dst)
			return
		}
		closeBoth()
	}

	aToB := make(chan struct{})
	bToA := make(chan struct{})
	go copyHalf(b, a, aToB)
	go copyHalf(a, b, bToA)

	var idleC <-chan time.Time
	if idle > 0 {
		interval := idle / 4
		if interval < 10*time.Millisecond {
			interval = 10 * time.Millisecond
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		idleC = ticker.C
	}

	remaining := 2
	for remaining > 0 {
		select {
		case <-aToB:
			aToB = nil
			remaining--
		case <-bToA:
			bToA = nil
			remaining--
		case <-idleC:
			if time.Since(time.Unix(0, lastActive.Load())) >= idle {
				closeBoth()
			}
		}
	}
	closeBoth()
}

// activityWriter records the time of every write, for the idle timeout.
type activityWriter struct {
	w    io.Writer
	last *atomic.Int64
}

func (a *activityWriter) Write(p []byte) (int, error) {
	n, err := a.w.Write(p)
	if n > 0 {
		a.last.Store(time.Now().UnixNano())
	}
	return n, err
}
