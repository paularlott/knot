package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type restartContainer struct {
	service.Container
	err error
}

func (c restartContainer) RestartSpace(*model.Space) error { return c.err }

// restartTransport also takes the usage samples a restart may record.
type restartTransport struct{ nopTransport }

func (restartTransport) GossipSpaceUsageSample(*model.SpaceUsageSample) {}

// A restart refused because the space can't start (service.IsStartRefused)
// answers 400 and is not audited as a restart; another failure answers
// 500; a restart that goes ahead is audited.
func TestHandleSpaceRestartRefusedStart(t *testing.T) {
	entries := setupDataAccessAudit(t)
	service.SetTransport(restartTransport{}) // setupDataAccessAudit restores it
	model.SetRoleCache(nil)

	db := database.GetInstance()
	user := &model.User{Id: uuid.NewString(), Username: "restarter", Roles: []string{model.RoleAdminUUID}, Active: true}
	space := &model.Space{Id: uuid.NewString(), Name: "web", UserId: user.Id, TemplateId: uuid.NewString(), IsDeployed: true}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteSpace(space) })

	prev := service.GetContainerService()
	t.Cleanup(func() { service.SetContainerService(prev) })

	restart := func(err error) (int, bool) {
		service.SetContainerService(restartContainer{err: err})
		*entries = nil
		r := httptest.NewRequest(http.MethodPost, "/api/spaces/"+space.Id+"/restart", nil)
		r.SetPathValue("space_id", space.Id)
		r = r.WithContext(context.WithValue(r.Context(), "user", user))
		w := httptest.NewRecorder()
		HandleSpaceRestart(w, r)
		audited := false
		for _, e := range *entries {
			if e.Event == model.AuditEventSpaceRestart {
				audited = true
			}
		}
		return w.Code, audited
	}

	if code, audited := restart(&service.StartRefusedError{Reason: "the template cannot run restricted spaces"}); code != http.StatusBadRequest || audited {
		t.Errorf("refused start: status %d, audited %v; want 400, not audited", code, audited)
	}
	if code, audited := restart(errors.New("runtime unreachable")); code != http.StatusInternalServerError || audited {
		t.Errorf("other failure: status %d, audited %v; want 500, not audited", code, audited)
	}
	if code, audited := restart(nil); code != http.StatusOK || !audited {
		t.Errorf("restart: status %d, audited %v; want 200, audited", code, audited)
	}
}
