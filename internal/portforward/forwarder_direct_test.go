package portforward

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"
)

// Each accepted connection reaches the direct dialer with the forward that
// accepted it, even when another forward has the same target.
func TestDirectDialerGetsAcceptingForward(t *testing.T) {
	got := make(chan *ForwardInfo, 1)
	SetDirectDialer(func(_ context.Context, _ net.Conn, fwd *ForwardInfo) error {
		got <- fwd
		return nil
	})
	t.Cleanup(func() { SetDirectDialer(nil) })

	var fwds []*ForwardInfo
	for range 2 {
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := uint16(probe.Addr().(*net.TCPAddr).Port)
		probe.Close()

		ctx, cancel := context.WithCancel(context.Background())
		fwds = append(fwds, StartForward(port, 5432, "target", cancel))
		t.Cleanup(func() { StopForward(port) })
		ln := RunTCPForwarderViaAgentWithContext(ctx, "http://127.0.0.1:1", fmt.Sprintf("127.0.0.1:%d", port), "target", 5432, "", false)
		if ln == nil {
			t.Fatal("forward did not listen")
		}
		StoreListener(port, ln)
	}

	for _, want := range fwds {
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", want.LocalPort))
		if err != nil {
			t.Fatal(err)
		}
		select {
		case fwd := <-got:
			if fwd != want {
				t.Errorf("dialer got the forward on port %d, want %d", fwd.LocalPort, want.LocalPort)
			}
		case <-time.After(10 * time.Second):
			t.Error("dialer not called")
		}
		conn.Close()
	}
}
