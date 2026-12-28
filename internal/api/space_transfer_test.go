package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type spaceGossipTransport struct {
	service.Transport
	gossiped  *model.Space
	meanwhile func() // happens while the lock is waited for
	locked    []string
	unlocked  int
}

func (s *spaceGossipTransport) LockResource(id string) (string, error) {
	s.locked = append(s.locked, id)
	if s.meanwhile != nil {
		s.meanwhile()
	}
	return "lock", nil
}

func (s *spaceGossipTransport) UnlockResource(string, string) { s.unlocked++ }

func (s *spaceGossipTransport) GossipSpace(space *model.Space) { s.gossiped = space }

func (s *spaceGossipTransport) GossipAuditLog(*model.AuditLogEntry) {}

// A transferred space, renamed as its new owner has one of that name, keeps
// its volumes, and one whose volumes can't be matched isn't transferred.
func TestTransferKeepsVolumes(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
		Audit:    config.AuditConfig{Routing: "external"},
		Zone:     "z-transfer",
	})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	model.SetRoleCache(nil)
	transport := &spaceGossipTransport{}
	prevTransport := service.GetTransport()
	service.SetTransport(transport)
	t.Cleanup(func() { service.SetTransport(prevTransport) })

	db := database.GetInstance()
	from := &model.User{Id: "11111111-1111-7111-8111-111111111111", Username: "tr-from", Email: "tr-from@test.local", Active: true, Roles: []string{model.RoleAdminUUID}}
	to := &model.User{Id: "22222222-2222-7222-8222-222222222222", Username: "tr-to", Email: "tr-to@test.local", Active: true, Roles: []string{model.RoleAdminUUID}}
	for _, user := range []*model.User{from, to} {
		if err := db.SaveUser(user, nil); err != nil {
			t.Fatal(err)
		}
	}
	template := &model.Template{Id: "tmpl-transfer", Name: "transfer", Platform: model.PlatformDocker, Active: true}
	create := func(user *model.User, volumes model.VolumeDataMap) *model.Space {
		space := model.NewSpace("data", "", user.Id, template.Id, "bash", &[]model.AltNameEntry{}, "z-transfer", "", nil)
		space.VolumeData = volumes
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(space) })
		return space
	}
	create(to, model.VolumeDataMap{})
	space := create(from, model.VolumeDataMap{
		"data-configs":     {Id: "data-configs", Namespace: "_docker"},
		"cache-" + from.Id: {Id: "cache-" + from.Id, Namespace: "_docker"},
	})
	transfer := func() int {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"user_id": "`+to.Id+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.SetPathValue("space_id", space.Id)
		req = req.WithContext(context.WithValue(req.Context(), "user", from))
		rec := httptest.NewRecorder()
		HandleSpaceTransfer(rec, req)
		return rec.Code
	}

	template.Volumes = "volumes: ["
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	if code := transfer(); code != http.StatusBadRequest {
		t.Errorf("status %d, want 400", code)
	}
	if got, _ := db.GetSpace(space.Id); got.UserId != from.Id || got.Name != "data" {
		t.Errorf("transferred to %s as %s", got.UserId, got.Name)
	}

	template.Volumes = "volumes:\n  ${{ .space.name }}-configs:\n  cache-${{ .user.id }}:\n"
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	if code := transfer(); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	got, err := db.GetSpace(space.Id)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*model.Space{got, transport.gossiped} {
		if s.UserId != to.Id || s.Name != "data-1" || len(s.VolumeData) != 2 ||
			s.VolumeData["data-1-configs"].Id != "data-configs" || s.VolumeData["cache-"+to.Id].Id != "cache-"+from.Id {
			t.Errorf("transferred to %s as %s with %v", s.UserId, s.Name, s.VolumeData)
		}
	}
}

// What a space is once the lock is had decides whether it is transferred, and all else
// that was changed by then is kept. The lock is given back whatever comes of it.
func TestTransferAfterTheLock(t *testing.T) {
	setupDataAccessAudit(t)
	model.SetRoleCache(nil)
	db := database.GetInstance()
	save := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	newUser := func() *model.User {
		user := &model.User{Id: uuid.NewString(), Username: "tl" + uuid.NewString()[:8], Email: uuid.NewString() + "@test.local", Active: true, Roles: []string{model.RoleAdminUUID}}
		save(db.SaveUser(user, nil))
		return user
	}
	from, to := newUser(), newUser()
	template := &model.Template{Id: uuid.NewString(), Name: "tl", Platform: model.PlatformDocker, Job: "image: x\n", Active: true}
	save(db.SaveTemplate(template, nil))

	for name, tt := range map[string]struct {
		before bool // or while the lock is waited for
		change func(*model.Space)
		status int
		text   string
	}{
		"nothing":            {false, func(*model.Space) {}, 200, ""},
		"note changed":       {false, func(s *model.Space) { s.Note = "new" }, 200, ""},
		"started":            {false, func(s *model.Space) { s.IsDeployed = true }, 423, "at this time"},
		"being started":      {false, func(s *model.Space) { s.IsPending = true }, 423, "at this time"},
		"being deleted":      {false, func(s *model.Space) { s.IsDeleting = true }, 423, "at this time"},
		"deleted":            {false, func(s *model.Space) { s.IsDeleted = true }, 404, "not found"},
		"in another zone":    {false, func(s *model.Space) { s.Zone = "elsewhere" }, 406, "not on this server"},
		"theirs already":     {false, func(s *model.Space) { s.UserId = to.Id }, 400, "to yourself"},
		"a pool's meanwhile": {false, func(s *model.Space) { s.PoolId = uuid.NewString() }, 409, "belongs to a pool"},
		"a pool's":           {true, func(s *model.Space) { s.PoolId = uuid.NewString() }, 409, "belongs to a pool"},
	} {
		t.Run(name, func(t *testing.T) {
			space := &model.Space{Id: uuid.NewString(), Name: "s" + uuid.NewString()[:8], UserId: from.Id, TemplateId: template.Id}
			save(db.SaveSpace(space, nil))
			change := func() {
				now, err := db.GetSpace(space.Id)
				save(err)
				tt.change(now)
				save(db.SaveSpace(now, nil))
			}
			transport := &spaceGossipTransport{meanwhile: change}
			if tt.before {
				change()
				transport.meanwhile = nil
			}
			service.SetTransport(transport) // put back by setupDataAccessAudit
			req := filesRequest("POST", "/", `{"user_id":"`+to.Id+`"}`, from)
			req.SetPathValue("space_id", space.Id)
			rr := httptest.NewRecorder()
			HandleSpaceTransfer(rr, req)
			if rr.Code != tt.status || !strings.Contains(rr.Body.String(), tt.text) {
				t.Errorf("%d %s, want %d %q", rr.Code, rr.Body.String(), tt.status, tt.text)
			}
			if locks := len(transport.locked); transport.unlocked != locks || (locks != 1) != tt.before || (locks == 1 && transport.locked[0] != space.Id) {
				t.Errorf("locked %v, unlocked %d", transport.locked, transport.unlocked)
			}
			if tt.status == 404 {
				return
			}
			want := *space
			tt.change(&want)
			if tt.status == 200 {
				want.UserId = to.Id
			}
			if now, err := db.GetSpace(space.Id); err != nil || now.UserId != want.UserId || now.Note != want.Note {
				t.Errorf("the space is %+v (%v)", now, err)
			}
		})
	}
}
