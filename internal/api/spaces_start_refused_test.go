package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type refusedStartTransport struct{ nopTransport }

func (refusedStartTransport) LockResource(string) (string, error)   { return "lock", nil }
func (refusedStartTransport) UnlockResource(string, string)         {}
func (refusedStartTransport) IsLeader() bool                        { return false }
func (refusedStartTransport) BroadcastEvent(*service.EventEnvelope) {}

type startFailer struct {
	service.Container
	err error
}

func (c startFailer) StartSpace(*model.Space, *model.Template, *model.User) error { return c.err }

// TestStartUndeclaredVolumeIsBadRequest pins that starting a space, or its
// stack, whose template uses a named volume it doesn't declare answers 400
// with the volume's name, and a platform failure still 500.
func TestStartUndeclaredVolumeIsBadRequest(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(refusedStartTransport{}) // put back by setupDataAccessAudit
	model.SetRoleCache(nil)
	prev := service.GetContainerService()
	t.Cleanup(func() { service.SetContainerService(prev) })

	db := database.GetInstance()
	template := poolTestTemplate(t)
	user := model.NewUser("start-"+uuid.NewString()[:8], "start@example.com", "password", []string{model.RoleAdminUUID}, nil, "", "bash", "UTC", 0, "", 0, 0, 0)
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteUser(user) })
	space := model.NewSpace("web", "", user.Id, template.Id, "bash", &[]model.AltNameEntry{}, "", "", nil)
	space.Stack = "shop"
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		err  error
		code int
		want string
	}{
		{&service.StartRefusedError{Reason: `undeclared named volume "data"`}, http.StatusBadRequest, `undeclared named volume \"data\"`},
		{errors.New("no such image"), http.StatusInternalServerError, "no such image"},
	} {
		service.SetContainerService(startFailer{err: tt.err})
		for name, handler := range map[string]http.HandlerFunc{"space": HandleSpaceStart, "stack": HandleStackStart} {
			req := filesRequest("POST", "/start", "", user)
			req.SetPathValue("space_id", space.Id)
			req.SetPathValue("stack_name", "shop")
			rr := httptest.NewRecorder()
			handler(rr, req)
			if rr.Code != tt.code || !strings.Contains(rr.Body.String(), tt.want) {
				t.Errorf("%s: got %d %s, want %d %q", name, rr.Code, rr.Body.String(), tt.code, tt.want)
			}
		}
	}
}
