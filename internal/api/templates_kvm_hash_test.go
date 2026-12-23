package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// TestKvmTemplateHashStable pins that saving a new KVM template unchanged
// keeps its hash, so its spaces aren't offered an update, and that changing
// its network does change it.
func TestKvmTemplateHashStable(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(templateTransport{}) // put back by setupDataAccessAudit

	model.SetRoleCache(nil)

	db := database.GetInstance()
	admin := &model.User{Id: "kvm-hash-admin", Username: "kvmhashadmin", Active: true, Roles: []string{model.RoleAdminUUID}}

	call := func(handler http.HandlerFunc, method, id string, request any) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, "/api/templates", strings.NewReader(string(body)))
		r.SetPathValue("template_id", id)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler(w, r.WithContext(context.WithValue(r.Context(), "user", admin)))
		return w
	}

	for mode, network := range map[string]string{
		"nat":     "  mode: nat\n",
		"bridged": "  mode: bridged\n  cidr: 192.0.2.0/24\n  bridge: br0\n  ip_range_start: 192.0.2.10\n  ip_range_end: 192.0.2.20\n  gateway: 192.0.2.1\n",
	} {
		t.Run(mode, func(t *testing.T) {
			name, job := "kvm-hash-"+mode, "image: base\nnetwork:\n"+network

			w := call(HandleCreateTemplate, http.MethodPost, "", apiclient.TemplateCreateRequest{
				Name: name, Job: job, Platform: model.PlatformKvm, Active: true, MaxUptimeUnit: "disabled",
			})
			var created apiclient.TemplateCreateResponse
			if err := json.Unmarshal(w.Body.Bytes(), &created); w.Code != http.StatusCreated || err != nil {
				t.Fatalf("create: %d %s", w.Code, w.Body)
			}
			stored := func() *model.Template {
				t.Helper()
				got, err := db.GetTemplate(created.Id)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			t.Cleanup(func() { db.DeleteTemplate(stored()) })
			hash := stored().Hash

			w = call(HandleUpdateTemplate, http.MethodPut, created.Id, apiclient.TemplateUpdateRequest{
				Name: name, Job: job, Platform: model.PlatformKvm, Active: true, MaxUptimeUnit: "disabled",
			})
			if w.Code != http.StatusOK {
				t.Fatalf("update: %d %s", w.Code, w.Body)
			}
			if got := stored().Hash; got != hash {
				t.Errorf("hash changed by an unchanged save: %s, want %s", got, hash)
			}

			// Through the service, so only the network field differs, not the job.
			changed := stored()
			changed.KvmBridge = "other"
			if err := service.GetTemplateService().UpdateTemplate(changed, admin); err != nil {
				t.Fatal(err)
			}
			if stored().Hash == hash {
				t.Error("hash not changed by a different bridge")
			}
		})
	}
}
