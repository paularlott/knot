package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type scheduleTransport struct{ nopTransport }

func (scheduleTransport) GossipTemplate(*model.Template) {}
func (scheduleTransport) Nodes() []*gossip.Node          { return nil }

func scheduleDays(n int) []apiclient.TemplateDetailsDay {
	days := make([]apiclient.TemplateDetailsDay, n)
	for i := range days {
		days[i] = apiclient.TemplateDetailsDay{Enabled: true, From: "9:00am", To: "5:00pm"}
	}
	return days
}

// TestTemplateScheduleLength pins that a schedule of more than 7 days is
// refused on update and on an import over an existing template, leaving the
// template as it was, that a shorter one is padded, and that a stored one
// that is too long can still be listed.
func TestTemplateScheduleLength(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(scheduleTransport{}) // put back by setupDataAccessAudit

	model.SetRoleCache(nil)

	db := database.GetInstance()
	admin := &model.User{Id: "sched-admin", Username: "schedadmin", Active: true, Roles: []string{model.RoleAdminUUID}}
	tmpl := model.NewTemplate("schedule-length", "before", "", "", admin.Id, nil, model.PlatformNomad,
		false, false, false, false, false, false, "", "", 0, 0, false, nil, nil, false, true, 0, "disabled", "", nil)
	if err := db.SaveTemplate(tmpl, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteTemplate(tmpl) })

	call := func(handler http.HandlerFunc, method, contentType, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/templates", strings.NewReader(body))
		r.SetPathValue("template_id", tmpl.Id)
		r.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		handler(w, r.WithContext(context.WithValue(r.Context(), "user", admin)))
		return w
	}
	stored := func() *model.Template {
		t.Helper()
		got, err := db.GetTemplate(tmpl.Id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	for _, c := range []struct{ days, code int }{{0, 200}, {7, 200}, {8, 400}} {
		desc := fmt.Sprintf("%d days", c.days)
		body, _ := json.Marshal(apiclient.TemplateUpdateRequest{
			Name: tmpl.Name, Description: desc, Job: "job \"x\" {}", Platform: model.PlatformNomad, Active: true,
			ScheduleEnabled: c.days >= 7, Schedule: scheduleDays(c.days),
		})
		w := call(HandleUpdateTemplate, http.MethodPut, "application/json", string(body))
		if w.Code != c.code {
			t.Fatalf("%s: %d %s, want %d", desc, w.Code, w.Body, c.code)
		}
		got := stored()
		if c.code == 200 && (got.Description != desc || len(got.Schedule) != 7) {
			t.Errorf("%s: stored %q with %d days", desc, got.Description, len(got.Schedule))
		}
		if c.code == 400 && (!strings.Contains(w.Body.String(), "schedule must have 7 days") || got.Description != "7 days") {
			t.Errorf("%s: %s, stored %q", desc, w.Body, got.Description)
		}
	}

	day := "  - {enabled: true, from: 9:00am, to: 5:00pm}\n"
	for _, name := range []string{tmpl.Name, "schedule-length-new"} {
		yaml := "name: " + name + "\nplatform: nomad\nactive: true\njob: 'job \"x\" {}'\nschedule_enabled: true\nschedule:\n" + strings.Repeat(day, 8)
		body, _ := json.Marshal(yaml)
		if w := call(HandleImportTemplate, http.MethodPost, "application/json", string(body)); w.Code != 400 || !strings.Contains(w.Body.String(), "schedule must have 7 days") {
			t.Errorf("import %s: %d %s", name, w.Code, w.Body)
		}
	}

	// As a restore or an older server could leave it.
	long := stored()
	long.ScheduleEnabled = true
	long.Schedule = make([]model.TemplateScheduleDays, 8)
	if err := db.SaveTemplate(long, nil); err != nil {
		t.Fatal(err)
	}
	for name, handler := range map[string]http.HandlerFunc{"list": HandleGetTemplates, "get": HandleGetTemplate} {
		if w := call(handler, http.MethodGet, "application/json", ""); w.Code != 200 || !strings.Contains(w.Body.String(), tmpl.Id) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}
