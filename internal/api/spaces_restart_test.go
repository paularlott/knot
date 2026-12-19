package api

import (
	"context"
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

// stackContainer records the stops and starts a stack operation asks for.
type stackContainer struct {
	service.Container
	calls *[]string
}

func (c stackContainer) StopSpace(s *model.Space) error {
	*c.calls = append(*c.calls, "stop "+s.Name)
	return nil
}

func (c stackContainer) StartSpace(s *model.Space, _ *model.Template, _ *model.User) error {
	*c.calls = append(*c.calls, "start "+s.Name)
	return nil
}

// A stack restart or start in which one space's start would be refused
// answers 400 naming the space, before any space is stopped or started.
func TestStackStartRestartRefusedUpFront(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(restartTransport{})
	model.SetRoleCache(nil)

	db := database.GetInstance()
	user := &model.User{Id: uuid.NewString(), Username: "stacker" + uuid.NewString()[:6], Roles: []string{model.RoleAdminUUID}, Active: true}
	user.Email = user.Username + "@test.local"
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	ordinary := &model.Template{Id: uuid.NewString(), Name: "ok", Platform: model.PlatformDocker, Job: "image: x\n", Active: true}
	refused := &model.Template{Id: uuid.NewString(), Name: "nomad-restricted", Platform: model.PlatformNomad, Job: "job \"x\" {}\nrestrictions: {}\n", Active: true}
	for _, tpl := range []*model.Template{ordinary, refused} {
		if err := db.SaveTemplate(tpl, nil); err != nil {
			t.Fatal(err)
		}
	}
	stack := "st" + uuid.NewString()[:6]
	web := &model.Space{Id: uuid.NewString(), Name: "web", UserId: user.Id, TemplateId: ordinary.Id, Stack: stack, IsDeployed: true}
	db1 := &model.Space{Id: uuid.NewString(), Name: "db", UserId: user.Id, TemplateId: refused.Id, Stack: stack}
	for _, s := range []*model.Space{web, db1} {
		if err := db.SaveSpace(s, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(s) })
	}

	prev := service.GetContainerService()
	t.Cleanup(func() { service.SetContainerService(prev) })
	var calls []string
	service.SetContainerService(stackContainer{calls: &calls})

	for name, handler := range map[string]http.HandlerFunc{"restart": HandleStackRestart, "start": HandleStackStart} {
		calls = nil
		r := httptest.NewRequest(http.MethodPost, "/api/stacks/"+stack+"/"+name, nil)
		r.SetPathValue("stack_name", stack)
		r = r.WithContext(context.WithValue(r.Context(), "user", user))
		w := httptest.NewRecorder()
		handler(w, r)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `space \"db\"`) {
			t.Errorf("%s: got %d %s, want 400 naming space db", name, w.Code, w.Body.String())
		}
		if len(calls) != 0 {
			t.Errorf("%s: spaces were touched before the refusal: %v", name, calls)
		}
	}
}
