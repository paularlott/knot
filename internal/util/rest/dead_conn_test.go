package rest

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// blackHoleProxy is a TCP proxy that can stop passing traffic on the
// connections it has without closing them, as when a server's IP moves to
// another machine. New connections work.
type blackHoleProxy struct {
	net.Listener
	target string
	made   atomic.Int64 // connections accepted
	dead   atomic.Int64 // connections up to this one pass nothing
}

func newBlackHoleProxy(t *testing.T, target string) *blackHoleProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &blackHoleProxy{Listener: l, target: target}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			t.Cleanup(func() { client.Close(); server.Close() })
			n := p.made.Add(1)
			go p.pass(n, client, server)
			go p.pass(n, server, client)
		}
	}()
	return p
}

func (p *blackHoleProxy) pass(n int64, dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		c, err := src.Read(buf)
		if n <= p.dead.Load() {
			if err != nil {
				return
			}
			continue
		}
		if c > 0 {
			dst.Write(buf[:c])
		}
		if err != nil {
			dst.Close()
			return
		}
	}
}

// newHTTP2Client returns a client of an HTTP/2 server behind the proxy. Its
// health check, if it has one, is 50 times quicker than in use.
func newHTTP2Client(t *testing.T, handler http.HandlerFunc) (*HTTPClient, *blackHoleProxy) {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	proxy := newBlackHoleProxy(t, srv.Listener.Addr().String())

	c, err := NewClient("https://"+proxy.Addr().String(), "token", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if h2 := c.HTTPClient.Transport.(*http.Transport).HTTP2; h2 != nil {
		h2.SendPingTimeout /= 50
		h2.PingTimeout /= 50
	}
	return c, proxy
}

// A connection that dies without being closed is given up, not used again for
// each request until the system gives up on it.
func TestDeadConnectionNotReused(t *testing.T) {
	c, proxy := newHTTP2Client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("request over %s, not HTTP/2", r.Proto)
		}
	})
	c.SetTimeout(100 * time.Millisecond)

	// Reuses the connection, so the polls below are on a dead one.
	for range 2 {
		if _, err := c.Get(context.Background(), "/", nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := proxy.made.Load(); n != 1 {
		t.Fatalf("%d connections before the proxy went dead, not 1", n)
	}

	proxy.dead.Store(proxy.made.Load())
	start := time.Now()
	for {
		_, err := c.Get(context.Background(), "/", nil)
		if err == nil {
			t.Logf("recovered after %v", time.Since(start))
			return
		}
		if time.Since(start) > 3*time.Second {
			t.Fatalf("still using the dead connection after %v: %v", time.Since(start), err)
		}
	}
}

// A connection quiet for longer than the health check waits, as the server is
// slow to reply or to read the request, is kept while it answers.
func TestQuietConnectionKept(t *testing.T) {
	c, proxy := newHTTP2Client(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Second)
		io.Copy(w, r.Body)
	})

	// More than the server takes before it reads the body.
	body := strings.Repeat("x", 4<<20)
	resp, err := c.DoRaw(context.Background(), http.MethodPut, "/", strings.NewReader(body), int64(len(body)), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if n, err := io.Copy(io.Discard, resp.Body); err != nil || n != int64(len(body)) {
		t.Fatalf("got %d of %d bytes back: %v", n, len(body), err)
	}
	if n := proxy.made.Load(); n != 1 {
		t.Errorf("%d connections used, not 1", n)
	}
}
