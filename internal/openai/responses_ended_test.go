package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// blockingClient is an AI client that answers a chat completion only when
// told to, whether or not the request has been cancelled meanwhile.
type blockingClient struct {
	AIClient
	started chan context.Context // the context of each completion begun
	release chan error           // nil to answer, else the error to fail with
}

func newBlockingClient() *blockingClient {
	return &blockingClient{started: make(chan context.Context, 10), release: make(chan error, 10)}
}

func (c *blockingClient) ChatCompletion(ctx context.Context, req ChatCompletionRequest) (*ChatCompletionResponse, error) {
	c.started <- ctx
	if err := <-c.release; err != nil {
		return nil, err
	}
	msg := Message{Role: "assistant"}
	msg.SetContentAsString("the answer")
	return &ChatCompletionResponse{Choices: []Choice{{Message: msg}}}, nil
}

// gossiped records the responses gossiped, as they were at the time.
type gossiped struct {
	mu   sync.Mutex
	sent []model.Response
}

func (g *gossiped) add(r *model.Response) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sent = append(g.sent, *r)
}

func (g *gossiped) last(id string) (last model.Response) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range g.sent {
		if r.Id == id {
			last = r
		}
	}
	return last
}

// endedEnv is responsesEnv with a client that blocks and a worker pool for
// it, which processes nothing until started.
func endedEnv(t *testing.T) (*Service, *model.User, *blockingClient, *gossiped) {
	t.Helper()
	_, owner, _ := responsesEnv(t)
	client, sent := newBlockingClient(), &gossiped{}
	prevGossip := globalGossipFunc
	globalGossipFunc = sent.add
	globalResponseWorkerPool.Store(NewResponseWorkerPool(client, 1, sent.add))
	t.Cleanup(func() { globalGossipFunc = prevGossip })
	return NewService(client, "", "test-model"), owner, client, sent
}

func startPool(t *testing.T) {
	t.Helper()
	pool := globalResponseWorkerPool.Load()
	pool.Start()
	t.Cleanup(pool.Stop)
}

func createResponse(s *Service, user *model.User, background bool) *httptest.ResponseRecorder {
	body := `{"input":"hello"}`
	if background {
		body = `{"input":"hello","background":true}`
	}
	rec := httptest.NewRecorder()
	s.HandleCreateResponse(rec, withUser(httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)), user))
	return rec
}

func createdId(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var created ResponseObject
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("create gave %d %s", rec.Code, rec.Body)
	}
	return created.ID
}

func waitStarted(t *testing.T, client *blockingClient) context.Context {
	t.Helper()
	select {
	case ctx := <-client.started:
		return ctx
	case <-time.After(10 * time.Second):
		t.Fatal("the response was not processed")
		return nil
	}
}

func waitStopped(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Error("the running work was not cancelled")
	}
}

// waitIdle waits until nothing is being processed.
func waitIdle(t *testing.T) {
	t.Helper()
	pool := globalResponseWorkerPool.Load()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		pool.cancelMux.Lock()
		n := len(pool.cancelReqs)
		pool.cancelMux.Unlock()
		if n == 0 {
			return
		}
	}
	t.Fatal("still processing")
}

// ending is a way to end a response before it is finished.
type ending struct {
	name  string
	end   func(t *testing.T, s *Service, user *model.User, id string)
	check func(r *model.Response) bool
}

func endings() []ending {
	call := func(t *testing.T, h http.HandlerFunc, method string, user *model.User, id string) {
		t.Helper()
		req := httptest.NewRequest(method, "/v1/responses/"+id, nil)
		req.SetPathValue("response_id", id)
		rec := httptest.NewRecorder()
		h(rec, withUser(req, user))
		if rec.Code != http.StatusOK {
			t.Fatalf("got %d %s", rec.Code, rec.Body)
		}
	}
	return []ending{
		{"delete", func(t *testing.T, s *Service, user *model.User, id string) {
			call(t, s.HandleDeleteResponse, http.MethodDelete, user, id)
		}, func(r *model.Response) bool { return r.IsDeleted }},
		{"cancel", func(t *testing.T, s *Service, user *model.User, id string) {
			call(t, s.HandleCancelResponse, http.MethodPost, user, id)
		}, func(r *model.Response) bool { return !r.IsDeleted && r.Status == model.StatusCancelled }},
	}
}

// checkEnded checks that a response stays as e left it, in the store and in
// the cluster, with no result.
func checkEnded(t *testing.T, e ending, id string, sent *gossiped) {
	t.Helper()
	stored := loadResponse(t, id)
	if !e.check(stored) || len(stored.Response) != 0 || stored.Error != "" {
		t.Errorf("stored after %s: deleted %v, status %s, result %v, error %q", e.name, stored.IsDeleted, stored.Status, stored.Response, stored.Error)
	}
	if last := sent.last(id); !e.check(&last) {
		t.Errorf("last gossiped after %s: deleted %v, status %s", e.name, last.IsDeleted, last.Status)
	}
}

var outcomes = map[string]error{"success": nil, "error": errors.New("upstream failed")}

func TestEndedWhileQueued(t *testing.T) {
	for _, e := range endings() {
		t.Run(e.name, func(t *testing.T) {
			s, owner, client, sent := endedEnv(t)
			id := createdId(t, createResponse(s, owner, true))
			e.end(t, s, owner, id)

			// One queued behind it shows when the worker is past it.
			startPool(t)
			next := createdId(t, createResponse(s, owner, true))
			client.release <- nil
			waitStarted(t, client)
			for deadline := time.Now().Add(10 * time.Second); loadResponse(t, next).Status != model.StatusCompleted; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the next response did not complete")
				}
			}
			waitIdle(t)
			if len(client.started) != 0 {
				t.Error("the ended response was processed")
			}
			checkEnded(t, e, id, sent)
		})
	}
}

// The gap between the worker's check of the queue and its first save.
func TestEndedBeforeInProgress(t *testing.T) {
	for _, e := range endings() {
		t.Run(e.name, func(t *testing.T) {
			s, owner, client, sent := endedEnv(t)
			id := createdId(t, createResponse(s, owner, true))
			checked := loadResponse(t, id)
			e.end(t, s, owner, id)
			globalResponseWorkerPool.Load().processResponse(checked)
			if len(client.started) != 0 {
				t.Error("the ended response was processed")
			}
			checkEnded(t, e, id, sent)
		})
	}
}

func TestEndedWhileRunning(t *testing.T) {
	for _, e := range endings() {
		for outcome, result := range outcomes {
			t.Run(e.name+" then "+outcome, func(t *testing.T) {
				s, owner, client, sent := endedEnv(t)
				startPool(t)
				id := createdId(t, createResponse(s, owner, true))
				ctx := waitStarted(t, client)
				e.end(t, s, owner, id)
				waitStopped(t, ctx)
				client.release <- result
				waitIdle(t)
				checkEnded(t, e, id, sent)
			})
		}
	}
}

// A create that waits for its response answers as a get of it would: 404 once
// deleted, the cancelled response without a result once cancelled.
func TestEndedWhileSynchronous(t *testing.T) {
	for _, e := range endings() {
		for outcome, result := range outcomes {
			t.Run(e.name+" then "+outcome, func(t *testing.T) {
				s, owner, client, sent := endedEnv(t)
				answer := make(chan *httptest.ResponseRecorder, 1)
				go func() { answer <- createResponse(s, owner, false) }()
				ctx := waitStarted(t, client)

				// The client doesn't know the ID yet: take it from the gossip.
				sent.mu.Lock()
				id := sent.sent[0].Id
				sent.mu.Unlock()
				e.end(t, s, owner, id)
				waitStopped(t, ctx)
				client.release <- result
				rec := <-answer

				if e.name == "delete" {
					if rec.Code != http.StatusNotFound {
						t.Errorf("create gave %d %s, want 404", rec.Code, rec.Body)
					}
				} else {
					var obj ResponseObject
					if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
						t.Fatal(err)
					}
					if rec.Code != http.StatusOK || obj.Status != string(model.StatusCancelled) || len(obj.Output) != 0 {
						t.Errorf("create gave %d %s, want it cancelled", rec.Code, rec.Body)
					}
				}
				checkEnded(t, e, id, sent)
			})
		}
	}
}

func TestResponseCompletes(t *testing.T) {
	for _, background := range []bool{true, false} {
		for outcome, result := range outcomes {
			t.Run(map[bool]string{true: "background ", false: "synchronous "}[background]+outcome, func(t *testing.T) {
				s, owner, client, sent := endedEnv(t)
				startPool(t)
				client.release <- result
				id := createdId(t, createResponse(s, owner, background))
				waitStarted(t, client)
				want := model.StatusCompleted
				if result != nil {
					want = model.StatusFailed
				}
				for deadline := time.Now().Add(10 * time.Second); loadResponse(t, id).Status != want; time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("status %s, want %s", loadResponse(t, id).Status, want)
					}
				}
				waitIdle(t)
				stored := loadResponse(t, id)
				if (len(stored.Response) != 0) != (result == nil) || (stored.Error != "") != (result != nil) {
					t.Errorf("stored result %v, error %q", stored.Response, stored.Error)
				}
				if last := sent.last(id); last.Status != want {
					t.Errorf("last gossiped as %s, want %s", last.Status, want)
				}
			})
		}
	}
}

// Once the pool is shut down, delete and cancel still store their change, a
// synchronous create still completes, a background one stays pending for
// recovery, and recovery does nothing.
func TestResponsesWithoutPool(t *testing.T) {
	s, owner, client, sent := endedEnv(t)
	globalResponseWorkerPool.Load().Start()
	ShutdownResponseWorker()

	for _, e := range endings() {
		stored := storedResponse(t, owner, model.StatusPending, false)
		e.end(t, s, owner, stored.Id)
		if r := loadResponse(t, stored.Id); !e.check(r) {
			t.Errorf("stored after %s: deleted %v, status %s", e.name, r.IsDeleted, r.Status)
		}
	}

	client.release <- nil
	if r := loadResponse(t, createdId(t, createResponse(s, owner, false))); r.Status != model.StatusCompleted {
		t.Errorf("synchronous create stored as %s", r.Status)
	}

	rec := createResponse(s, owner, true)
	id := createdId(t, rec)
	t.Cleanup(func() { database.GetInstance().DeleteResponse(&model.Response{Id: id}) })
	if r := loadResponse(t, id); rec.Code != http.StatusAccepted || r.Status != model.StatusPending {
		t.Errorf("background create gave %d, stored as %s", rec.Code, r.Status)
	}
	if last := sent.last(id); last.Status != model.StatusPending {
		t.Errorf("background create gossiped as %s", last.Status)
	}

	RecoverResponses()
}

// Requests may still be arriving while the pool shuts down.
func TestResponsesDuringShutdown(t *testing.T) {
	s, owner, client, _ := endedEnv(t)
	client.started = make(chan context.Context, 1000)
	close(client.release) // every completion answers at once
	globalResponseWorkerPool.Load().Start()

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 10 {
				rec := createResponse(s, owner, i%2 == 0)
				var created ResponseObject
				if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code >= 300 {
					t.Errorf("create gave %d %s", rec.Code, rec.Body)
					return
				}
				req := httptest.NewRequest(http.MethodDelete, "/v1/responses/"+created.ID, nil)
				req.SetPathValue("response_id", created.ID)
				rec = httptest.NewRecorder()
				s.HandleDeleteResponse(rec, withUser(req, owner))
				if stored, err := database.GetInstance().GetResponse(created.ID); rec.Code != http.StatusOK || err != nil || !stored.IsDeleted {
					t.Errorf("delete gave %d %s", rec.Code, rec.Body)
				}
			}
		})
	}
	globalResponseWorkerPool.Load().incomplete = incompleteResponses()
	wg.Go(RecoverResponses)
	time.Sleep(5 * time.Millisecond)
	ShutdownResponseWorker()
	wg.Wait()
}

// Responses created with the queue full are processed once there is room,
// unless ended first, and only once each.
func TestQueueFull(t *testing.T) {
	s, owner, client, sent := endedEnv(t)
	client.started = make(chan context.Context, 1000)
	var ids []string
	create := func() string {
		rec := createResponse(s, owner, true)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("create gave %d %s", rec.Code, rec.Body)
		}
		return createdId(t, rec)
	}
	for range cap(globalResponseWorkerPool.Load().queue) + 5 {
		ids = append(ids, create())
	}
	ended := map[string]ending{}
	for _, e := range endings() {
		id := create()
		e.end(t, s, owner, id)
		ended[id] = e
	}

	startPool(t)
	close(client.release)
	for _, id := range ids {
		waitStatus(t, id, model.StatusCompleted)
	}
	waitIdle(t)
	if n := len(client.started); n != len(ids) {
		t.Errorf("%d responses processed, want %d", n, len(ids))
	}
	for id, e := range ended {
		checkEnded(t, e, id, sent)
	}
}

// One still waiting for room when the pool stops is left for recovery.
func TestQueueFullAtShutdown(t *testing.T) {
	s, owner, client, _ := endedEnv(t)
	var id string
	for range cap(globalResponseWorkerPool.Load().queue) + 1 {
		created := createdId(t, createResponse(s, owner, true))
		t.Cleanup(func() { database.GetInstance().DeleteResponse(&model.Response{Id: created}) })
		id = created
	}
	ShutdownResponseWorker()
	if r := loadResponse(t, id); r.Status != model.StatusPending || len(client.started) != 0 {
		t.Errorf("stored as %s, %d processed", r.Status, len(client.started))
	}
	found := false
	for _, r := range incompleteResponses() {
		found = found || r.Id == id
	}
	if !found {
		t.Error("not found for recovery")
	}
}
