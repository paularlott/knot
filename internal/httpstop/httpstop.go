// Package httpstop stops the web server without cutting off the requests under
// way: those that end by themselves are given time to, and those that wouldn't
// are ended at once so they don't hold up the stop.
package httpstop

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// cutOffWait is how long the handlers of requests that were cut off are given
// to return, before what they use is closed.
const cutOffWait = time.Second

type stopKey struct{}

// Context returns the context for a server's requests, which lasts until
// cancel is called. It carries stop, which ends as the server begins to stop,
// for UntilStop.
func Context(stop context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(context.WithValue(context.Background(), stopKey{}, stop))
}

// UntilStop returns a request's context for work that may go on for ever, or
// only waits: it also ends as the server begins to stop.
func UntilStop(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop, ok := ctx.Value(stopKey{}).(context.Context)
	if !ok {
		return ctx, cancel
	}
	release := context.AfterFunc(stop, cancel)
	return ctx, func() {
		release()
		cancel()
	}
}

// Handler ends the requests that wouldn't end by themselves as the server
// begins to stop, those passed on to a space or another server included.
func Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if endless(r) {
			ctx, cancel := UntilStop(r.Context())
			defer cancel()
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// endless reports whether a request opens a websocket or an event stream. A
// POST that accepts an event stream is a call, such as an MCP client's, whose
// answer ends, unless it is MCP's subscription to notifications.
func endless(r *http.Request) bool {
	return websocket.IsWebSocketUpgrade(r) ||
		(r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/event-stream")) ||
		r.Header.Get("Mcp-Method") == "subscriptions/listen"
}

// Shutdown stops servers taking connections and gives the requests under way
// up to limit to finish. What is left then is cut off, by cancel, which ends
// the servers' request context. Call it once the context UntilStop goes by has
// ended.
func Shutdown(limit time.Duration, cancel context.CancelFunc, servers ...*http.Server) {
	// Hijacked connections aren't waited for
	defer cancel()

	if drain(limit, servers) {
		return
	}
	cancel()
	if !drain(cutOffWait, servers) {
		for _, server := range servers {
			server.Close()
		}
	}
}

// drain reports whether all the servers' requests ended within limit.
func drain(limit time.Duration, servers []*http.Server) bool {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()

	var wg sync.WaitGroup
	for _, server := range servers {
		wg.Go(func() { server.Shutdown(ctx) })
	}
	wg.Wait()
	return ctx.Err() == nil
}
