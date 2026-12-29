package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/httpstop"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
)

// TestServerStopEndsEventStreams pins that open event streams don't hold up
// the server's stop, whatever Accept header they were asked for with.
func TestServerStopEndsEventStreams(t *testing.T) {
	e := setupSSE(t)
	router := http.NewServeMux()
	ApiRoutes(router)
	serverCtx, serverCancel := context.WithCancel(context.Background())
	requestCtx, requestCancel := httpstop.Context(serverCtx)
	srv := httptest.NewUnstartedServer(httpstop.Handler(router))
	srv.Config.BaseContext = func(net.Listener) context.Context { return requestCtx }
	srv.Start()
	t.Cleanup(srv.Close)
	e.url = srv.URL

	token := e.apiToken()
	var streams []*sseStream
	for range 5 {
		streams = append(streams, e.open(token, ""))
	}

	began := time.Now()
	serverCancel()
	httpstop.Shutdown(5*time.Second, requestCancel, srv.Config)
	sse.GetHub().Shutdown()
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("the stop took %s", took)
	}
	for _, s := range streams {
		s.wantEnd("once stopped")
	}
}

// TestServerStopEndsPoolWait pins that a request waiting for a pool member to
// be free, which may take minutes, ends as the server begins to stop.
func TestServerStopEndsPoolWait(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(poolTransport{}) // put back by setupDataAccessAudit
	template := poolTestTemplate(t)
	user := &model.User{Id: uuid.NewString(), Username: "pools", Active: true}
	pool := model.NewPoolDefinition("waited", template.Id, "", 1, user.Id)
	pool.Active, pool.LeaseMaxTime = true, 3600
	if err := database.GetInstance().SavePoolDefinition(pool, nil); err != nil {
		t.Fatal(err)
	}

	serverCtx, serverCancel := context.WithCancel(context.Background())
	requestCtx, requestCancel := httpstop.Context(serverCtx)
	defer requestCancel()
	req := filesRequest("POST", "/api/pools/"+pool.Id+"/acquire", `{"wait_seconds":60}`, user)
	req = req.WithContext(context.WithValue(requestCtx, "user", user))
	req.SetPathValue("id_or_name", pool.Id)
	done := make(chan struct{})
	go func() {
		HandlePoolAcquire(httptest.NewRecorder(), req)
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("didn't wait")
	case <-time.After(200 * time.Millisecond):
	}
	serverCancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("still waiting")
	}
}
