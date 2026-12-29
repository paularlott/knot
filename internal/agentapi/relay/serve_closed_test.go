package relay

import (
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

// failingListener's Accept gives each of errs in turn, then blocks.
type failingListener struct {
	net.Listener
	errs chan error
}

func (l *failingListener) Accept() (net.Conn, error) { return nil, <-l.errs }

// Serve stops when its listener is closed, also when that is a file's error,
// and goes on after an error that passes.
func TestServeStopsOnlyWhenClosed(t *testing.T) {
	for _, closed := range []error{
		&net.OpError{Op: "accept", Err: net.ErrClosed},
		&os.PathError{Op: "accept", Path: "vsock", Err: os.ErrClosed},
	} {
		l := &failingListener{errs: make(chan error)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			(&Server{}).Serve(l)
		}()
		// Each is taken only if Serve called Accept again after the last.
		for _, err := range []error{syscall.EMFILE, syscall.ECONNABORTED, closed} {
			select {
			case l.errs <- err:
			case <-done:
				t.Fatalf("Serve stopped before it was given %v", err)
			case <-time.After(5 * time.Second):
				t.Fatalf("Serve did not accept again to be given %v", err)
			}
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("Serve goes on after %v", closed)
			l.errs <- net.ErrClosed
		}
	}
}
