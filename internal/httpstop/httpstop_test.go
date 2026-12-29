package httpstop

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// startServer serves handler as the knot server does. stop stops it as the
// server stops, giving requests limit, and returns how long that took.
func startServer(t *testing.T, handler http.Handler) (addr string, stop func(limit time.Duration) time.Duration) {
	t.Helper()
	serverCtx, serverCancel := context.WithCancel(context.Background())
	requestCtx, requestCancel := Context(serverCtx)
	srv := httptest.NewUnstartedServer(Handler(handler))
	srv.Config.BaseContext = func(net.Listener) context.Context { return requestCtx }
	srv.Start()
	t.Cleanup(func() { serverCancel(); requestCancel(); srv.Close() })
	return srv.URL, func(limit time.Duration) time.Duration {
		began := time.Now()
		serverCancel()
		Shutdown(limit, requestCancel, srv.Config)
		return time.Since(began)
	}
}

type result struct {
	status int
	body   string
	err    error
}

func get(addr string) <-chan result {
	done := make(chan result, 1)
	go func() {
		resp, err := http.Get(addr)
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		done <- result{resp.StatusCode, string(body), err}
	}()
	return done
}

// A request under way as the server stops, here or passed on to a space or
// another server, is finished, and new connections are refused meanwhile.
func TestSlowRequestFinishes(t *testing.T) {
	entered, finish := make(chan struct{}, 1), make(chan struct{})
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first ")
		w.(http.Flusher).Flush()
		entered <- struct{}{}
		select {
		case <-finish:
			io.WriteString(w, "last")
		case <-r.Context().Done():
		}
	})
	backend := httptest.NewServer(slow)
	defer backend.Close()
	target, _ := url.Parse(backend.URL)

	for name, handler := range map[string]http.Handler{
		"here":      slow,
		"passed on": httputil.NewSingleHostReverseProxy(target),
	} {
		t.Run(name, func(t *testing.T) {
			addr, stop := startServer(t, handler)
			done := get(addr)
			<-entered

			stopped := make(chan time.Duration, 1)
			go func() { stopped <- stop(5 * time.Second) }()
			for began := time.Now(); ; time.Sleep(5 * time.Millisecond) {
				conn, err := net.Dial("tcp", strings.TrimPrefix(addr, "http://"))
				if err != nil {
					break
				}
				conn.Close()
				if time.Since(began) > 3*time.Second {
					t.Fatal("still takes connections")
				}
			}
			select {
			case got := <-done:
				t.Fatalf("cut off as the server began to stop: %+v", got)
			case <-time.After(100 * time.Millisecond):
			}
			finish <- struct{}{}
			if got := <-done; got.err != nil || got.status != http.StatusOK || got.body != "first last" {
				t.Fatalf("got %+v", got)
			}
			if took := <-stopped; took > 3*time.Second {
				t.Errorf("the stop took %s", took)
			}
		})
	}
}

// Event streams, from a space too, and websockets end at once.
func TestEndlessRequestsEndAtOnce(t *testing.T) {
	var entered, ended chan struct{}
	stream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		entered <- struct{}{}
		<-r.Context().Done()
		ended <- struct{}{}
	})
	backend := httptest.NewServer(stream)
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	socket := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer context.AfterFunc(r.Context(), func() { conn.Close() })()
		entered <- struct{}{}
		conn.ReadMessage()
		ended <- struct{}{}
	})

	events := func(method, header, value string) func(addr string) {
		return func(addr string) {
			req, _ := http.NewRequest(method, addr, nil)
			req.Header.Set(header, value)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				t.Cleanup(func() { resp.Body.Close() })
			}
		}
	}
	for _, c := range []struct {
		name    string
		handler http.Handler
		open    func(addr string)
	}{
		{"event stream", stream, events("GET", "Accept", "text/event-stream")},
		{"event stream of a space", httputil.NewSingleHostReverseProxy(target), events("GET", "Accept", "text/event-stream")},
		{"MCP subscription", stream, events("POST", "Mcp-Method", "subscriptions/listen")},
		{"websocket", socket, func(addr string) {
			if conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(addr, "http"), nil); err == nil {
				t.Cleanup(func() { conn.Close() })
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			entered, ended = make(chan struct{}, 1), make(chan struct{}, 1)
			// Keeps the stop waiting, so that what ends does so of itself
			finish, busy := make(chan struct{}), make(chan struct{})
			mux := http.NewServeMux()
			mux.Handle("/", c.handler)
			mux.HandleFunc("/busy", func(http.ResponseWriter, *http.Request) { close(busy); <-finish })
			addr, stop := startServer(t, mux)
			done := get(addr + "/busy")
			<-busy
			go c.open(addr)
			<-entered

			stopped := make(chan struct{})
			go func() { stop(10 * time.Second); close(stopped) }()
			select {
			case <-ended:
			case <-time.After(3 * time.Second):
				t.Error("still open")
			}
			close(finish)
			<-done
			<-stopped
		})
	}
}

// A request that outlasts the limit is cut off, its handler told, and one
// whose handler doesn't listen doesn't hold up the stop.
func TestRequestCutOffAtLimit(t *testing.T) {
	const limit = 300 * time.Millisecond

	t.Run("handler returns", func(t *testing.T) {
		entered, cut := make(chan struct{}), make(chan time.Time, 1)
		addr, stop := startServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-r.Context().Done()
			cut <- time.Now()
			http.Error(w, "cut off", http.StatusBadGateway)
		}))
		done := get(addr)
		<-entered
		began := time.Now()
		stop(limit)
		select {
		case at := <-cut:
			if at.Sub(began) < limit {
				t.Errorf("cut off after %s", at.Sub(began))
			}
		default:
			t.Fatal("the handler was still running once stopped")
		}
		if got := <-done; got.status != http.StatusBadGateway {
			t.Errorf("got %+v", got)
		}
	})

	t.Run("handler doesn't listen", func(t *testing.T) {
		entered, finish := make(chan struct{}), make(chan struct{})
		defer close(finish)
		addr, stop := startServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(entered)
			<-finish
		}))
		done := get(addr)
		<-entered
		if took := stop(limit); took > limit+cutOffWait+2*time.Second {
			t.Errorf("the stop took %s", took)
		}
		if got := <-done; got.err == nil {
			t.Errorf("got %+v", got)
		}
	})
}
