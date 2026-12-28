package cluster

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/openai"
)

// blockingClient is an AI client that answers only when told to.
type blockingClient struct {
	openai.AIClient
	started chan context.Context // the context of each completion begun
	release chan struct{}
}

func (c *blockingClient) ChatCompletion(ctx context.Context, _ openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	c.started <- ctx
	<-c.release
	msg := openai.Message{Role: "assistant"}
	msg.SetContentAsString("the answer")
	return &openai.ChatCompletionResponse{Choices: []openai.Choice{{Message: msg}}}, nil
}

func responsesCluster(t *testing.T) *Cluster {
	t.Helper()
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	if os.Getenv(ownProcessEnv) == "" { // where servers' goroutines read it to the end
		t.Cleanup(func() { config.SetServerConfig(prev) })
	}
	return &Cluster{logger: log.WithGroup("cluster")}
}

func storedResponse(t *testing.T, id string) *model.Response {
	t.Helper()
	response, err := database.GetInstance().GetResponse(id)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// endings are the ways another node can end a response.
var endings = map[string]func(*model.Response){
	"deleted":   func(r *model.Response) { r.IsDeleted = true },
	"cancelled": func(r *model.Response) { r.Status = model.StatusCancelled },
}

// A response deleted or cancelled on one node stays so though another saved
// its result later, whichever of the two a node hears of first.
func TestMergeResponsesEndedWins(t *testing.T) {
	c := responsesCluster(t)
	for name, end := range endings {
		running := model.NewResponse("u", "", time.Hour)
		ended, completed := *running, *running
		end(&ended)
		ended.UpdatedAt = hlc.Now()
		completed.Status = model.StatusCompleted
		completed.UpdatedAt = hlc.Now()

		for order, copies := range map[string][]model.Response{
			"result first": {completed, ended},
			"result last":  {ended, completed},
		} {
			t.Run(name+", "+order, func(t *testing.T) {
				id := model.NewResponse("u", "", 0).Id
				for _, r := range copies {
					r.Id = id
					if err := c.mergeResponses([]*model.Response{&r}); err != nil {
						t.Fatal(err)
					}
				}
				if r := storedResponse(t, id); r.IsDeleted != ended.IsDeleted || r.Status != ended.Status {
					t.Errorf("deleted %v, status %s, want it %s", r.IsDeleted, r.Status, name)
				}
			})
		}
	}
}

// createRunning creates a response, waited for by its creator, and returns its
// stored copy and context once the model is called. created gets the answer.
func createRunning(t *testing.T, s *openai.Service, client *blockingClient) (running *model.Response, ctx context.Context, created chan *httptest.ResponseRecorder) {
	t.Helper()
	created = make(chan *httptest.ResponseRecorder, 1)
	user := &model.User{Id: model.NewResponse("", "", 0).Id}
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"hello"}`))
		rec := httptest.NewRecorder()
		s.HandleCreateResponse(rec, req.WithContext(context.WithValue(req.Context(), "user", user)))
		created <- rec
	}()
	ctx = <-client.started
	mine, err := database.GetInstance().GetResponsesByUser(user.Id)
	if err != nil || len(mine) != 1 {
		t.Fatalf("got %d responses, %v", len(mine), err)
	}
	return mine[0], ctx, created
}

func responsesService(t *testing.T) (*openai.Service, *blockingClient) {
	t.Helper()
	client := &blockingClient{started: make(chan context.Context), release: make(chan struct{})}
	openai.InitResponseWorker(client, 1, nil)
	t.Cleanup(openai.ShutdownResponseWorker)
	return openai.NewService(client, "", "test-model"), client
}

// A delete or cancel heard from another node stops the work on it here.
func TestMergeResponsesStopsWork(t *testing.T) {
	c := responsesCluster(t)
	s, client := responsesService(t)
	for name, end := range endings {
		t.Run(name, func(t *testing.T) {
			ended, ctx, created := createRunning(t, s, client)
			end(ended)
			ended.UpdatedAt = hlc.Now()
			if err := c.mergeResponses([]*model.Response{ended}); err != nil {
				t.Fatal(err)
			}
			if ctx.Err() == nil {
				t.Error("the running work was not cancelled")
			}
			client.release <- struct{}{}
			<-created
			if r := storedResponse(t, ended.Id); r.IsDeleted != ended.IsDeleted || r.Status != ended.Status || len(r.Response) != 0 {
				t.Errorf("deleted %v, status %s, result %v, want it %s without a result", r.IsDeleted, r.Status, r.Response, name)
			}
		})
	}
}

// A deletion heard as the result is being saved isn't overwritten by it.
func TestMergeResponsesWhileSaving(t *testing.T) {
	c := responsesCluster(t)
	s, client := responsesService(t)
	for range 300 {
		deleted, _, created := createRunning(t, s, client)
		deleted.IsDeleted = true
		merged := make(chan error, 1)
		client.release <- struct{}{}
		go func() {
			deleted.UpdatedAt = hlc.Now()
			merged <- c.mergeResponses([]*model.Response{deleted})
		}()
		rec := <-created
		if err := <-merged; err != nil {
			t.Fatal(err)
		}
		if r := storedResponse(t, deleted.Id); !r.IsDeleted {
			t.Fatalf("the deletion was lost: stored as %s, create gave %d %s", r.Status, rec.Code, rec.Body)
		}
		database.GetInstance().DeleteResponse(deleted) // merging reads them all
	}
}
