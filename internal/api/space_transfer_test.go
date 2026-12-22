package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type spaceGossipTransport struct {
	service.Transport
	gossiped *model.Space
}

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
