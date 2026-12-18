//go:build integration

package suites

import (
	"context"
	"net"
	"net/http"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/paularlott/knot/internal/util"
)

// wsDial opens a websocket with a bearer token (same as apiclient
// ConnectWebSocket, exposed here for tests).
func wsDial(ctx context.Context, token, url string) (*websocket.Conn, *http.Response, error) {
	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	dialer := websocket.Dialer{}
	return dialer.DialContext(ctx, url, header)
}

// wsTCPListener listens on a loopback port and joins each connection to a
// new websocket to url, as knot forward ssh does for stdin and stdout. It
// returns the address to dial.
func wsTCPListener(t *testing.T, token, url string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				ws, _, err := wsDial(context.Background(), token, url)
				if err != nil {
					return
				}
				defer ws.Close()
				util.NewCopier(conn, ws).Run()
			}()
		}
	}()
	return ln.Addr().String()
}
