package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// responsesEnv sets up a database, a worker pool that runs nothing, and two
// users who may both use the web assistant.
func responsesEnv(t *testing.T) (s *Service, owner, other *model.User) {
	t.Helper()
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
	})
	prevPool := globalResponseWorkerPool.Load()
	globalResponseWorkerPool.Store(NewResponseWorkerPool(nil, 1, nil)) // not started
	t.Cleanup(func() {
		config.SetServerConfig(prev)
		globalResponseWorkerPool.Store(prevPool)
	})

	role := model.NewRole("assistant", []uint16{model.PermissionUseWebAssistant}, "")
	model.SetRoleCache([]*model.Role{role})
	t.Cleanup(func() { model.SetRoleCache(nil) })

	owner = &model.User{Id: "response-owner", Username: "owner", Active: true, Roles: []string{role.Id}}
	other = &model.User{Id: "response-other", Username: "other", Active: true, Roles: []string{role.Id}}
	for _, u := range []*model.User{owner, other} {
		if !u.HasPermission(model.PermissionUseWebAssistant) {
			t.Fatalf("%s may not use the web assistant", u.Username)
		}
	}
	return NewService(nil, "", "test-model"), owner, other
}

func storedResponse(t *testing.T, owner *model.User, status model.ResponseStatus, deleted bool) *model.Response {
	t.Helper()
	response := model.NewResponse(owner.Id, "", time.Hour)
	response.Status = status
	response.IsDeleted = deleted
	if err := response.SetResponse(map[string]any{"output": []any{}}); err != nil {
		t.Fatal(err)
	}
	if err := database.GetInstance().SaveResponse(response); err != nil {
		t.Fatal(err)
	}
	return loadResponse(t, response.Id)
}

func loadResponse(t *testing.T, id string) *model.Response {
	t.Helper()
	response, err := database.GetInstance().GetResponse(id)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// A stored response is its creator's alone: to anyone else, and to its
// creator once deleted, it does not exist.
func TestStoredResponseOwner(t *testing.T) {
	s, owner, other := responsesEnv(t)

	for _, h := range []struct {
		name    string
		method  string
		handler http.HandlerFunc
		done    func(*model.Response) bool // the stored effect of a success
	}{
		{"get", http.MethodGet, s.HandleGetResponse, func(r *model.Response) bool { return r.Status == model.StatusPending && !r.IsDeleted }},
		{"delete", http.MethodDelete, s.HandleDeleteResponse, func(r *model.Response) bool { return r.IsDeleted }},
		{"cancel", http.MethodPost, s.HandleCancelResponse, func(r *model.Response) bool { return r.Status == model.StatusCancelled }},
	} {
		call := func(user *model.User, id string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(h.method, "/v1/responses/"+id, nil)
			req.SetPathValue("response_id", id)
			rec := httptest.NewRecorder()
			h.handler(rec, withUser(req, user))
			return rec
		}
		refused := func(t *testing.T, user *model.User, stored *model.Response) {
			t.Helper()
			rec := call(user, stored.Id)
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Response not found") {
				t.Errorf("got %d %s, want 404", rec.Code, rec.Body)
			}
			if after := loadResponse(t, stored.Id); !reflect.DeepEqual(after, stored) {
				t.Errorf("stored response changed:\n%+v\n%+v", stored, after)
			}
		}

		t.Run(h.name+" by another user", func(t *testing.T) {
			refused(t, other, storedResponse(t, owner, model.StatusPending, false))
		})
		t.Run(h.name+" once deleted", func(t *testing.T) {
			refused(t, owner, storedResponse(t, owner, model.StatusPending, true))
		})
		t.Run(h.name+" by its owner", func(t *testing.T) {
			stored := storedResponse(t, owner, model.StatusPending, false)
			if rec := call(owner, stored.Id); rec.Code != http.StatusOK {
				t.Errorf("got %d %s, want 200", rec.Code, rec.Body)
			}
			if after := loadResponse(t, stored.Id); !h.done(after) {
				t.Errorf("stored response = %+v", after)
			}
		})
	}
}

// A response can't carry on from another user's.
func TestPreviousResponseOwner(t *testing.T) {
	s, owner, other := responsesEnv(t)
	previous := storedResponse(t, owner, model.StatusCompleted, false)

	body := `{"input":"hello","previous_response_id":"` + previous.Id + `"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.HandleCreateResponse(rec, withUser(req, other))

	var created ResponseObject
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("%d %s: %v", rec.Code, rec.Body, err)
	}
	stored := loadResponse(t, created.ID)
	if stored.Status != model.StatusFailed || stored.Error != "previous response not found" {
		t.Errorf("response is %s with error %q, want failed as not found", stored.Status, stored.Error)
	}
}

func withUser(r *http.Request, user *model.User) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), "user", user))
}
