package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// leftResponse stores a response as a node left it, removed after the test.
func leftResponse(t *testing.T, owner *model.User, status model.ResponseStatus, nodeId string) *model.Response {
	t.Helper()
	response := storedResponse(t, owner, status, false)
	if nodeId != "" {
		response.SetNodeId(nodeId)
	}
	if err := database.GetInstance().SaveResponse(response); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.GetInstance().DeleteResponse(response) })
	return response
}

// startUp starts the pool as the server does, up to the recovery.
func startUp(t *testing.T, client AIClient, gossipFunc GossipCallback) {
	t.Helper()
	globalResponseWorkerPool.Store(nil)
	InitResponseWorker(client, DefaultResponseWorkerPoolSize, gossipFunc)
	t.Cleanup(ShutdownResponseWorker)
}

func waitStatus(t *testing.T, id string, want model.ResponseStatus) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); loadResponse(t, id).Status != want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s is %s, want %s", id, loadResponse(t, id).Status, want)
		}
	}
}

// Shutting down leaves the response it interrupts for recovery, but one whose
// model call fails for its own reason has failed.
func TestShutdownWhileRunning(t *testing.T) {
	for name, want := range map[string]model.ResponseStatus{
		"interrupted": model.StatusInProgress,
		"failed":      model.StatusFailed,
	} {
		t.Run(name, func(t *testing.T) {
			s, owner, client, sent := endedEnv(t)
			pool := globalResponseWorkerPool.Load()
			pool.Start()
			id := createdId(t, createResponse(s, owner, true))
			t.Cleanup(func() { database.GetInstance().DeleteResponse(&model.Response{Id: id}) })
			ctx := waitStarted(t, client)

			stopped := make(chan struct{})
			go func() {
				pool.Stop()
				close(stopped)
			}()
			waitStopped(t, ctx)
			if want == model.StatusFailed {
				client.release <- errors.New("upstream failed")
			} else {
				client.release <- ctx.Err()
			}
			<-stopped

			if r := loadResponse(t, id); r.Status != want || (r.Error != "") != (want == model.StatusFailed) {
				t.Errorf("stored as %s with error %q, want %s", r.Status, r.Error, want)
			}
			if last := sent.last(id); last.Status != want {
				t.Errorf("last gossiped as %s, want %s", last.Status, want)
			}

			recovered := false
			for _, r := range incompleteResponses() {
				recovered = recovered || r.Id == id
			}
			if recovered != (want == model.StatusInProgress) {
				t.Errorf("recovered at the next start: %v", recovered)
			}
		})
	}
}

// A node recovers its own responses and those of versions that didn't record
// the node, not those of other nodes or deleted ones.
func TestRecoveryFindsOwn(t *testing.T) {
	_, owner, _, _ := endedEnv(t)
	want := map[string]bool{}
	for _, status := range []model.ResponseStatus{model.StatusPending, model.StatusInProgress} {
		want[leftResponse(t, owner, status, localNodeId()).Id] = true
		want[leftResponse(t, owner, status, "").Id] = true
		want[leftResponse(t, owner, status, "other-node").Id] = false
		deleted := leftResponse(t, owner, status, localNodeId())
		deleted.IsDeleted = true
		if err := database.GetInstance().SaveResponse(deleted); err != nil {
			t.Fatal(err)
		}
		want[deleted.Id] = false
	}

	got := map[string]bool{}
	for _, r := range incompleteResponses() {
		got[r.Id] = true
	}
	for id, recover := range want {
		if got[id] != recover {
			r := loadResponse(t, id)
			t.Errorf("%s from node %q, deleted %v: recovered %v, want %v", r.Status, r.NodeId(), r.IsDeleted, got[id], recover)
		}
	}
}

// The node is stored with a response, whatever the request says it is, and
// not shown.
func TestResponseNodeStored(t *testing.T) {
	s, owner, _, _ := endedEnv(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"hello","background":true,"_knot_node_id":"other-node"}`))
	rec := httptest.NewRecorder()
	s.HandleCreateResponse(rec, withUser(req, owner))
	id := createdId(t, rec)
	t.Cleanup(func() { database.GetInstance().DeleteResponse(&model.Response{Id: id}) })

	nodeId := localNodeId()
	if got := loadResponse(t, id).NodeId(); nodeId == "" || got != nodeId {
		t.Errorf("stored node %q, want %q", got, nodeId)
	}
	shown := rec.Body.String() + getResponse(t, s, owner, id).Body.String()
	if strings.Contains(shown, "node_id") || strings.Contains(shown, nodeId) {
		t.Errorf("node shown in %s", shown)
	}
}

// One of an older version, in the database without a node, may finish
// elsewhere while it waits here.
func TestRecoverySkipsFinished(t *testing.T) {
	_, owner, client, _ := endedEnv(t)
	client.release <- nil
	client.release <- nil
	pool := globalResponseWorkerPool.Load()
	pool.Enqueue(leftResponse(t, owner, model.StatusCompleted, ""))
	pool.Start()
	t.Cleanup(pool.Stop)

	// Taken after the first, which a worker may still hold: once the pool has
	// stopped, both are done with.
	next := leftResponse(t, owner, model.StatusPending, "")
	pool.Enqueue(next)
	waitStatus(t, next.Id, model.StatusCompleted)
	pool.Stop()
	if n := len(client.started); n != 1 {
		t.Errorf("%d responses processed, want only the pending one", n)
	}
}

// fakeTransport is a cluster transport that only takes responses.
type fakeTransport struct{ service.Transport }

func (fakeTransport) GossipResponse(*model.Response) {}

// Recovery gossips, so it waits for the transport, which is set after the
// pool is started. What is created meanwhile is processed once.
func TestRecoveryAfterTransport(t *testing.T) {
	s, owner, client, _ := endedEnv(t)
	client.started = make(chan context.Context, 1000)
	close(client.release)
	left := leftResponse(t, owner, model.StatusInProgress, "")
	prev := service.GetTransport()
	service.SetTransport(nil)
	t.Cleanup(func() { service.SetTransport(prev) })

	startUp(t, client, func(r *model.Response) { service.GetTransport().GossipResponse(r) })
	others := len(globalResponseWorkerPool.Load().incomplete) // with any left by other tests
	service.SetTransport(fakeTransport{})
	created := createdId(t, createResponse(s, owner, true))
	RecoverResponses()
	waitStatus(t, left.Id, model.StatusCompleted)
	waitStatus(t, created, model.StatusCompleted)
	if r := loadResponse(t, left.Id); r.NodeId() != localNodeId() {
		t.Errorf("recovered response is node %q's", r.NodeId())
	}
	for range others + 1 {
		waitStarted(t, client)
	}
	ShutdownResponseWorker()
	if n := len(client.started); n != 0 {
		t.Errorf("%d responses processed twice", n)
	}
}

// Recovery of more than the workers and queue can hold drops none, nor what
// is created while it waits.
func TestRecoveryWaitsForRoom(t *testing.T) {
	s, owner, client, _ := endedEnv(t)
	client.started = make(chan context.Context, 1000)
	var ids []string
	for range DefaultResponseWorkerPoolSize*3 + 10 {
		ids = append(ids, leftResponse(t, owner, model.StatusPending, localNodeId()).Id)
	}
	startUp(t, client, nil)
	RecoverResponses()
	for range DefaultResponseWorkerPoolSize {
		waitStarted(t, client)
	}
	ids = append(ids, createdId(t, createResponse(s, owner, true)))
	close(client.release)
	for _, id := range ids {
		waitStatus(t, id, model.StatusCompleted)
	}
}

// Recovery that waits for a worker ends when the pool stops.
func TestRecoveryEndsWithPool(t *testing.T) {
	_, owner, _, _ := endedEnv(t)
	pool := globalResponseWorkerPool.Load() // without workers
	pool.incomplete = []*model.Response{leftResponse(t, owner, model.StatusPending, "")}
	done := make(chan struct{})
	go func() {
		pool.recoverIncomplete()
		close(done)
	}()
	pool.Stop()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("recovery still waits")
	}
}
