package agent_server

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// fakeAgentProxy stands in for the agent's egress proxy and the server's
// egress handler: every CONNECT is treated as allowed for the knot server
// URL and handed to the in-process API, as handleEgressConnect does.
func fakeAgentProxy(t *testing.T, api *inProcessAPI) string {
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
			go func() {
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					c.Close()
					return
				}
				io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
				api.serve(&peekedConn{Conn: c, r: br}, "space-1")
			}()
		}
	}()
	return l.Addr().String()
}

type seen struct {
	host, remote, xff, proto, path string
	tls                            bool
}

func newTestInProcessAPI(t *testing.T, serverURL string, got chan<- seen) *inProcessAPI {
	t.Helper()
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{URL: serverURL})
	t.Cleanup(func() { config.SetServerConfig(prev) })

	upgrader := websocket.Upgrader{}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			mt, m, err := ws.ReadMessage()
			if err != nil {
				return
			}
			ws.WriteMessage(mt, m)
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		got <- seen{host: r.Host, remote: r.RemoteAddr, xff: r.Header.Get("X-Forwarded-For"),
			proto: r.Header.Get("X-Forwarded-Proto"), path: r.URL.Path, tls: r.TLS != nil}
		io.WriteString(w, "knot")
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	inProcessMu.Lock()
	inProcess = nil
	inProcessMu.Unlock()
	SetInProcessAPI(srv, func(h http.Handler) http.Handler { return h })
	api := getInProcessAPI()
	if api == nil {
		t.Fatal("in-process API not set")
	}
	t.Cleanup(func() { api.server.Close() })
	return api
}

// knot's own clients in a restricted space: plain HTTP through the proxy,
// whatever Host they send, reach only the server's handler, with the Host
// forced to the server URL's and the space as the client address.
func TestInProcessAPIPlainHTTP(t *testing.T) {
	got := make(chan seen, 4)
	api := newTestInProcessAPI(t, "https://knot.example.com", got)
	proxyAddr := fakeAgentProxy(t, api)
	_, port, _ := net.SplitHostPort(proxyAddr)
	t.Setenv(netrestrictenv.EgressProxyPortEnvVar, port)
	t.Setenv(netrestrictenv.DialEnvVar, "unix:/run/knot/agent.sock")

	tr := &http.Transport{}
	u, _ := url.Parse("https://knot.example.com")
	netrestrictenv.ConfigureServerTransport(tr, u)
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	req, _ := http.NewRequest("GET", "https://knot.example.com/api/whoami", nil)
	req.Host = "other-vhost.internal" // the abuse attempt: another virtual host
	req.Header.Set("X-Forwarded-For", "10.9.8.7")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "knot" {
		t.Fatalf("body %q", body)
	}
	s := <-got
	if s.host != "knot.example.com" || s.remote != "restricted-space-space-1:0" || s.xff != "" || s.proto != "https" || s.tls {
		t.Fatalf("handler saw %+v", s)
	}

	// Websockets (knot file sync, long-lived streams) work over it.
	proxy, dial, dialTLS := netrestrictenv.ServerDialers(u, nil)
	d := websocket.Dialer{Proxy: proxy, NetDialContext: dial, NetDialTLSContext: dialTLS}
	ws, _, err := d.DialContext(context.Background(), "wss://knot.example.com/ws", nil)
	if err != nil {
		t.Fatalf("websocket: %v", err)
	}
	ws.WriteMessage(websocket.TextMessage, []byte("hello"))
	_, m, err := ws.ReadMessage()
	ws.Close()
	if err != nil || string(m) != "hello" {
		t.Fatalf("websocket echo %q %v", m, err)
	}
}

// A client that insists on TLS, with any server name, gets the server's
// own certificate and still reaches only the server's handler.
func TestInProcessAPITLSAnySNI(t *testing.T) {
	got := make(chan seen, 4)
	api := newTestInProcessAPI(t, "https://knot.example.com:8443", got)
	proxyAddr := fakeAgentProxy(t, api)

	for _, proto := range []string{"h2", "http/1.1"} {
		c, err := net.Dial("tcp", proxyAddr)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(c, "CONNECT knot.example.com:8443 HTTP/1.1\r\nHost: knot.example.com:8443\r\n\r\n")
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("CONNECT: %v %v", resp, err)
		}
		tc := tls.Client(c, &tls.Config{ServerName: "admin.other-vhost.internal", InsecureSkipVerify: true, NextProtos: []string{proto}})
		if err := tc.Handshake(); err != nil {
			t.Fatalf("TLS: %v", err)
		}
		if tc.ConnectionState().NegotiatedProtocol != proto {
			t.Fatalf("ALPN %q, want %q", tc.ConnectionState().NegotiatedProtocol, proto)
		}
		if proto == "http/1.1" {
			io.WriteString(tc, "GET /secret HTTP/1.1\r\nHost: admin.other-vhost.internal\r\nConnection: close\r\n\r\n")
			resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			s := <-got
			if s.host != "knot.example.com:8443" || !s.tls || s.remote != "restricted-space-space-1:0" {
				t.Fatalf("handler saw %+v", s)
			}
		}
		tc.Close()
	}
}

// The slot is held, and handleEgressConnect blocks, until the in-process
// connection is closed.
func TestInProcessAPIServeBlocksUntilClosed(t *testing.T) {
	got := make(chan seen, 4)
	api := newTestInProcessAPI(t, "http://knot.example.com:"+strconv.Itoa(3000), got)
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() {
		api.serve(a, "space-2")
		close(done)
	}()
	io.WriteString(b, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(b), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if s := <-got; s.host != "knot.example.com:3000" || s.proto != "http" {
		t.Fatalf("handler saw %+v", s)
	}
	select {
	case <-done:
		t.Fatal("serve returned while the connection was open")
	case <-time.After(100 * time.Millisecond):
	}
	b.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not return after the client closed")
	}
}

// A space cannot present a cluster member's identity headers, nor choose
// the client address the server believes.
func TestInProcessHandlerStripsClusterHeaders(t *testing.T) {
	var got http.Header
	h := inProcessHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}), "knot.example.com", "https")
	req := httptest.NewRequest("GET", "http://other/api/users/whoami", nil)
	req.Header.Set("X-Cluster-Key", "k")
	req.Header.Set("X-Cluster-User-Id", "u")
	req.Header.Set("X-Cluster-Space-Id", "s")
	req.Header["x-cluster-other"] = []string{"raw"} // not canonical
	req.Header.Set("X-Forwarded-For", "10.9.8.7")
	req.Header.Set("Authorization", "Bearer t")
	h.ServeHTTP(httptest.NewRecorder(), req)
	for k := range got {
		if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Cluster-") {
			t.Errorf("header %s reached the handler", k)
		}
	}
	if got.Get("X-Forwarded-For") != "" || got.Get("X-Forwarded-Proto") != "https" || got.Get("Authorization") != "Bearer t" {
		t.Errorf("handler saw %v", got)
	}
}
