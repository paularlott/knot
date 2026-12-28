package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container/helper"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// restrictedVolumeCases are volumes a restricted space's start refuses, with
// the platforms whose start refuses them: Docker and Podman at or above the
// agent binary and exactly at the socket directory or resolv.conf, Apple at
// or above the agent binary, resolv.conf or its agent's socket, and the
// generic container platform both.
var restrictedVolumeCases = []struct {
	volume    string
	refusedOn []string
}{
	{"/srv/knot:/usr/local/bin/knot", []string{model.PlatformDocker, model.PlatformPodman, model.PlatformApple, model.PlatformContainer}},
	{"bin:/usr/local/bin", []string{model.PlatformDocker, model.PlatformPodman, model.PlatformApple, model.PlatformContainer}},
	{"/srv/x:/run/knot", []string{model.PlatformDocker, model.PlatformPodman, model.PlatformContainer}},
	{"/srv/r:/etc/resolv.conf:ro", []string{model.PlatformDocker, model.PlatformPodman, model.PlatformApple, model.PlatformContainer}},
	{"etc:/etc", []string{model.PlatformApple, model.PlatformContainer}},
	{"scratch:/tmp", []string{model.PlatformApple, model.PlatformContainer}},
	{"/tmp/.knot-agent.sock", []string{model.PlatformApple, model.PlatformContainer}},
}

func volumeJob(restricted bool, volume string) string {
	job := "image: x\n"
	if restricted {
		job += "restrictions: {}\n"
	}
	return job + "volumes:\n  - \"" + volume + "\"\n"
}

// A restricted container template whose volumes its spaces' start would
// refuse is refused on every save (create, update, import, restore) and
// reported by the validate endpoint, by the platform's rules; an ordinary
// template with the same volumes saves.
func TestTemplateSaveRefusesRestrictedVolumes(t *testing.T) {
	s := newTemplateSaver(t)
	newName := func() string { return "rv-" + uuid.NewString()[:8] }
	platforms := []string{model.PlatformDocker, model.PlatformPodman, model.PlatformApple, model.PlatformContainer}

	validate := func(platform, job string) apiclient.ValidationResponse {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"platform": platform, "job": job})
		rr := httptest.NewRecorder()
		HandleValidateTemplate(rr, filesRequest("POST", "/api/templates/validate", string(b), s.user))
		var res apiclient.ValidationResponse
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &res) != nil {
			t.Fatalf("validate: %d %s", rr.Code, rr.Body.String())
		}
		return res
	}
	reportsVolume := func(res apiclient.ValidationResponse) bool {
		for _, e := range res.Errors {
			if strings.Contains(e.Message, "cannot mount a volume") {
				return true
			}
		}
		return false
	}

	for _, platform := range platforms {
		existing := storedTemplate(t, platform, "image: x\nrestrictions: {}\n", false)
		for _, c := range restrictedVolumeCases {
			refused := false
			for _, p := range c.refusedOn {
				refused = refused || p == platform
			}
			job := volumeJob(true, c.volume)
			what := platform + " " + c.volume

			if got := reportsVolume(validate(platform, job)); got != refused {
				t.Errorf("validate %s: reported=%v, want %v", what, got, refused)
			}
			if got := reportsVolume(validate(platform, volumeJob(false, c.volume))); got {
				t.Errorf("validate ordinary %s: reported", what)
			}

			if !refused {
				if code, res := s.create(map[string]any{"name": newName(), "platform": platform, "job": job}); code != http.StatusCreated {
					t.Errorf("create %s: %d %s", what, code, res)
				}
				continue
			}
			want := func(how string, code int, res string) {
				t.Helper()
				if code != http.StatusBadRequest || !strings.Contains(res, "invalid restrictions") || !strings.Contains(res, "cannot mount a volume") {
					t.Errorf("%s %s: %d %s", how, what, code, res)
				}
			}
			name := newName()
			code, res := s.create(map[string]any{"name": name, "platform": platform, "job": job})
			want("create", code, res)
			if tpl, _ := database.GetInstance().GetTemplateByName(name); tpl != nil {
				t.Errorf("create %s: stored", what)
			}
			code, res = s.update(existing.Id, map[string]any{"name": existing.Name, "platform": platform, "job": job})
			want("update", code, res)
			code, res = s.importYAML(newName(), platform, job)
			want("import new", code, res)
			code, res = s.importYAML(existing.Name, platform, job)
			want("import over existing", code, res)
			if tpl, _ := database.GetInstance().GetTemplate(existing.Id); tpl == nil || tpl.Job != existing.Job {
				t.Errorf("%s: the existing template was changed", what)
			}

			rec := model.Template{Id: uuid.NewString(), Name: newName(), Platform: platform, Job: job, Active: true, MaxUptimeUnit: "disabled", IdleTimeoutUnit: "disabled"}
			if n, skipped, errs := restoreRecords(t, "templates", &rec); n != 0 || skipped != 1 || len(errs) != 1 || !strings.Contains(errs[0], "cannot mount a volume") {
				t.Errorf("restore %s: %d %d %v", what, n, skipped, errs)
			}

			// The same volume in an ordinary template saves.
			if code, res := s.create(map[string]any{"name": newName(), "platform": platform, "job": volumeJob(false, c.volume)}); code != http.StatusCreated {
				t.Errorf("create ordinary %s: %d %s", what, code, res)
			}
		}
	}
}

// startTransport takes what a space start gossips and locks.
type startTransport struct{ nopTransport }

func (startTransport) GossipSpace(*model.Space)                       {}
func (startTransport) GossipTemplate(*model.Template)                 {}
func (startTransport) LockResource(string) (string, error)            { return "token", nil }
func (startTransport) UnlockResource(string, string)                  {}
func (startTransport) GossipSpaceUsageSample(*model.SpaceUsageSample) {}

// A restricted space whose template (stored before saves checked volumes,
// or by a server that doesn't) mounts a volume its start refuses is
// refused with 400, the request's fault, not 500, and is left not pending.
func TestSpaceStartRefusesRestrictedVolume400(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(startTransport{}) // setupDataAccessAudit restores it
	cfg := config.GetServerConfig()
	cfg.Docker.Host = "unix:///nonexistent/knot-test-docker.sock"
	cfg.RestrictedSocketDir = t.TempDir()

	prev := service.GetContainerService()
	service.SetContainerService(helper.NewContainerHelper())
	t.Cleanup(func() { service.SetContainerService(prev) })

	db := database.GetInstance()
	user := &model.User{Id: uuid.NewString(), Username: "vs" + uuid.NewString()[:6], Roles: []string{model.RoleAdminUUID}, Active: true}
	user.Email = user.Username + "@test.local"
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	tpl := storedTemplate(t, model.PlatformDocker, volumeJob(true, "/srv/bin:/usr/local/bin"), false)
	space := &model.Space{Id: uuid.NewString(), Name: "rv", UserId: user.Id, TemplateId: tpl.Id}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteSpace(space) })

	r := httptest.NewRequest(http.MethodPost, "/api/spaces/"+space.Id+"/start", nil)
	r.SetPathValue("space_id", space.Id)
	r = r.WithContext(context.WithValue(r.Context(), "user", user))
	w := httptest.NewRecorder()
	HandleSpaceStart(w, r)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cannot mount a volume at /usr/local/bin") {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	if got, _ := db.GetSpace(space.Id); got == nil || got.IsPending || got.IsDeployed {
		t.Errorf("space after a refused start: %+v", got)
	}
}
