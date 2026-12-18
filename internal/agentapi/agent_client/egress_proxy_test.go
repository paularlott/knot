package agent_client

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// halfCloseServer accepts one connection, reads until EOF, then answers
// "got:<data>" and closes: it only answers once the client half-closes.
func halfCloseServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				data, _ := io.ReadAll(c)
				c.Write([]byte("got:" + string(data)))
			}(c)
		}
	}()
	return l.Addr().String()
}

// testOpener records what it was asked for and dials target.
type testOpener struct {
	mu     sync.Mutex
	asked  []string
	target string
	refuse string
}

func (o *testOpener) open(host string, port uint16) (net.Conn, error) {
	o.mu.Lock()
	o.asked = append(o.asked, net.JoinHostPort(host, fmt.Sprint(port)))
	o.mu.Unlock()
	if o.refuse != "" {
		return nil, &egressRefused{reason: o.refuse}
	}
	return net.Dial("tcp", o.target)
}

func (o *testOpener) lastAsked() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.asked) == 0 {
		return ""
	}
	return o.asked[len(o.asked)-1]
}

// proxyListener serves serveEgressClient on a local port.
func proxyListener(t *testing.T, o *testOpener) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serveEgressClient(c, o.open)
		}
	}()
	return l.Addr().String()
}

func dialProxy(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	t.Cleanup(func() { c.Close() })
	return c.(*net.TCPConn)
}

func TestEgressProxyConnectHalfClose(t *testing.T) {
	o := &testOpener{target: halfCloseServer(t)}
	c := dialProxy(t, proxyListener(t, o))

	// Data sent straight after the CONNECT head, before the 200, must not
	// be lost.
	fmt.Fprintf(c, "CONNECT api.example.com:443 HTTP/1.1\r\nHost: api.example.com:443\r\n\r\nhello")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	c.Write([]byte(" world"))
	c.CloseWrite()
	got, err := io.ReadAll(br)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "got:hello world" {
		t.Fatalf("got %q", got)
	}
	if o.lastAsked() != "api.example.com:443" {
		t.Fatalf("asked %q", o.lastAsked())
	}
}

func TestEgressProxyConnectRefused(t *testing.T) {
	o := &testOpener{refuse: "not on the template's network allow list"}
	c := dialProxy(t, proxyListener(t, o))
	fmt.Fprintf(c, "CONNECT evil.example.org:443 HTTP/1.1\r\nHost: evil.example.org:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "allow list") {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
}

func TestEgressProxyPlainHTTP(t *testing.T) {
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Connection") != "" {
			t.Error("Proxy-Connection should be removed")
		}
		fmt.Fprintf(w, "path=%s host=%s", r.URL.Path, r.Host)
	})}
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	go srv.Serve(l)
	defer srv.Close()

	o := &testOpener{target: l.Addr().String()}
	c := dialProxy(t, proxyListener(t, o))
	fmt.Fprintf(c, "GET http://plain.example.com/x HTTP/1.1\r\nHost: plain.example.com\r\nProxy-Connection: keep-alive\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "path=/x host=plain.example.com" {
		t.Fatalf("body %q", body)
	}
	if o.lastAsked() != "plain.example.com:80" {
		t.Fatalf("asked %q", o.lastAsked())
	}

	// Origin-form requests are not proxied.
	c2 := dialProxy(t, proxyListener(t, o))
	fmt.Fprintf(c2, "GET /x HTTP/1.1\r\nHost: plain.example.com\r\n\r\n")
	resp, err = http.ReadResponse(bufio.NewReader(c2), nil)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("origin-form: %v %v", resp, err)
	}
}

func socksHandshake(t *testing.T, c net.Conn, methods ...byte) byte {
	t.Helper()
	c.Write(append([]byte{0x05, byte(len(methods))}, methods...))
	r := make([]byte, 2)
	if _, err := io.ReadFull(c, r); err != nil {
		t.Fatal(err)
	}
	return r[1]
}

func socksDomainRequest(cmd byte, host string, port uint16) []byte {
	b := []byte{0x05, cmd, 0x00, 0x03, byte(len(host))}
	b = append(b, host...)
	return binary.BigEndian.AppendUint16(b, port)
}

func readSocksReply(t *testing.T, c net.Conn) byte {
	t.Helper()
	r := make([]byte, 10)
	if _, err := io.ReadFull(c, r); err != nil {
		t.Fatal(err)
	}
	return r[1]
}

func TestEgressProxySOCKS5(t *testing.T) {
	o := &testOpener{target: halfCloseServer(t)}
	addr := proxyListener(t, o)

	c := dialProxy(t, addr)
	if m := socksHandshake(t, c, 0x02, 0x00); m != 0x00 {
		t.Fatalf("method %x", m)
	}
	// The name is passed on unresolved: the space has no DNS.
	c.Write(socksDomainRequest(0x01, "git.example.com", 22))
	if r := readSocksReply(t, c); r != 0x00 {
		t.Fatalf("reply %x", r)
	}
	if o.lastAsked() != "git.example.com:22" {
		t.Fatalf("asked %q", o.lastAsked())
	}
	c.Write([]byte("ssh"))
	c.CloseWrite()
	got, _ := io.ReadAll(c)
	if string(got) != "got:ssh" {
		t.Fatalf("got %q", got)
	}

	// IPv4 address type.
	c = dialProxy(t, addr)
	socksHandshake(t, c, 0x00)
	c.Write([]byte{0x05, 0x01, 0x00, 0x01, 93, 184, 216, 34, 0x01, 0xbb})
	if r := readSocksReply(t, c); r != 0x00 {
		t.Fatalf("ipv4 reply %x", r)
	}
	if o.lastAsked() != "93.184.216.34:443" {
		t.Fatalf("asked %q", o.lastAsked())
	}
}

func TestEgressProxySOCKS5Refusals(t *testing.T) {
	o := &testOpener{refuse: "not on the template's network allow list"}
	addr := proxyListener(t, o)

	// Refused by policy: "connection not allowed by ruleset".
	c := dialProxy(t, addr)
	socksHandshake(t, c, 0x00)
	c.Write(socksDomainRequest(0x01, "evil.example.org", 443))
	if r := readSocksReply(t, c); r != 0x02 {
		t.Fatalf("refusal reply %x", r)
	}

	// BIND and UDP ASSOCIATE are not supported.
	c = dialProxy(t, addr)
	socksHandshake(t, c, 0x00)
	c.Write(socksDomainRequest(0x02, "x.example.com", 1))
	if r := readSocksReply(t, c); r != 0x07 {
		t.Fatalf("bind reply %x", r)
	}

	// Only no-auth is offered.
	c = dialProxy(t, addr)
	if m := socksHandshake(t, c, 0x02); m != 0xff {
		t.Fatalf("user/pass only: method %x", m)
	}

	// Unknown address type.
	c = dialProxy(t, addr)
	socksHandshake(t, c, 0x00)
	c.Write([]byte{0x05, 0x01, 0x00, 0x09})
	if r := readSocksReply(t, c); r != 0x08 {
		t.Fatalf("atyp reply %x", r)
	}

	// Unreachable (not a refusal): host unreachable.
	o2 := &testOpener{target: "127.0.0.1:1"}
	c = dialProxy(t, proxyListener(t, o2))
	socksHandshake(t, c, 0x00)
	c.Write(socksDomainRequest(0x01, "down.example.com", 443))
	if r := readSocksReply(t, c); r != 0x04 {
		t.Fatalf("unreachable reply %x", r)
	}
}
