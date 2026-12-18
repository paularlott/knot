//go:build linux

package relay

import (
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/util/vsock"
)

// TestRelayVsockEndToEnd runs the relay on vsock (the loopback CID, as a
// guest would reach the host) in front of a TCP echo server standing in for
// an agent listener. Skipped where vsock or its loopback transport is
// unavailable.
func TestRelayVsockEndToEnd(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				// The relay announces itself to the agent listener first.
				if readMarker(c) {
					io.Copy(c, c)
				}
			}()
		}
	}()

	l, err := vsock.Listen(0xFFFFFFFF)
	if err != nil {
		t.Skipf("vsock not available: %v", err)
	}
	port := l.Addr().(*vsock.Addr).Port
	var named atomic.Uint32
	srv := &Server{
		OwnEndpoint: echo.Addr().String(),
		VsockPeerName: func(cid uint32) string {
			named.Store(cid)
			return "test-domain"
		},
	}
	go srv.Serve(l)
	defer srv.Close()

	spec, err := ParseDialSpec("vsock:1:" + strconv.FormatUint(uint64(port), 10))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := spec.Dial(ctx, echo.Addr().String())
	if err != nil {
		if strings.Contains(err.Error(), "vsock connect") {
			t.Skipf("vsock loopback not available: %v", err)
		}
		t.Fatal(err)
	}
	conn.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo through vsock relay = %q, %v", buf, err)
	}
	conn.Close()
	if named.Load() != 1 {
		t.Errorf("peer CID passed to VsockPeerName = %d, want 1", named.Load())
	}

	if _, err := spec.Dial(ctx, "127.0.0.1:22"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("vsock relay to a non-agent endpoint: %v", err)
	}
}
