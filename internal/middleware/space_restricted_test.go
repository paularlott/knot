package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/crypt"
)

// A restricted space reaches the knot API from inside only through the
// allowlist, whatever credential it uses; the same requests from outside,
// with the user's own token, are not affected.
func TestRestrictedSpaceAllowlist(t *testing.T) {
	prevHas := HasUsers
	HasUsers = true
	t.Cleanup(func() { HasUsers = prevHas })
	prevCfg := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{
		Zone:          "z1",
		Cluster:       config.ClusterConfig{Key: "cluster-key"},
		EncryptionKey: "restricted-test-key",
		BadgerDB:      config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
	})
	t.Cleanup(func() { config.SetServerConfig(prevCfg) })

	db := database.GetInstance()
	name := "ra" + uuid.NewString()[:8]
	user := &model.User{Id: uuid.NewString(), Username: name, Email: name + "@example.com", Active: true}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	restrictedTpl := &model.Template{Id: uuid.NewString(), Name: "r", Platform: model.PlatformDocker,
		Job: "image: x\nrestrictions:\n  update_custom_fields: [status]\n"}
	plainTpl := &model.Template{Id: uuid.NewString(), Name: "p", Platform: model.PlatformDocker, Job: "image: x\n"}
	for _, tpl := range []*model.Template{restrictedTpl, plainTpl} {
		if err := db.SaveTemplate(tpl, nil); err != nil {
			t.Fatal(err)
		}
	}
	db1 := &model.Space{Id: uuid.NewString(), Name: "db1", UserId: user.Id, TemplateId: plainTpl.Id}
	db2 := &model.Space{Id: uuid.NewString(), Name: "db2", UserId: user.Id, TemplateId: plainTpl.Id}
	agent := &model.Space{Id: uuid.NewString(), Name: "agent", UserId: user.Id, TemplateId: restrictedTpl.Id,
		// Set up from outside: a grant to db1's port 5432 only.
		PortForwards: []model.PortForwardEntry{{LocalPort: 5432, Space: "db1", RemotePort: 5432}}}
	for _, s := range []*model.Space{db1, db2, agent} {
		if err := db.SaveSpace(s, nil); err != nil {
			t.Fatal(err)
		}
	}
	cliToken, err := crypt.GenerateAgentCliToken(agent.Id, user.Id, "z1", "restricted-test-key")
	if err != nil {
		t.Fatal(err)
	}
	personal := model.NewToken("mine", user.Id)
	if err := db.SaveToken(personal); err != nil {
		t.Fatal(err)
	}

	routes := []struct {
		method, path string
		inside       bool // allowed from inside the restricted space
	}{
		{"GET", "/health", true},
		{"GET", "/api/ping", true},
		{"POST", "/api/ping", false},
		{"GET", "/api/spaces/agent/restrictions", true},
		{"GET", "/api/spaces/" + agent.Id + "/restrictions", true},
		{"PUT", "/api/spaces/agent/custom-field", true}, // the handler checks the field
		{"GET", "/api/spaces/agent/custom-field/status", true},
		{"GET", "/api/spaces/agent/custom-field/other", false},
		{"GET", "/api/files/buckets", true},
		{"GET", "/api/files/buckets/data", true},
		{"GET", "/api/files/objects/data/a/b.txt", true},
		{"PUT", "/api/files/objects/data/a/b.txt", true},
		{"DELETE", "/api/files/objects/data/a/b.txt", true},
		{"GET", "/api/files/changes/data", true},
		{"POST", "/api/files/copy", true},
		{"POST", "/api/files/buckets", false},
		{"DELETE", "/api/files/buckets/data", false},
		{"POST", "/api/files/buckets/data/share", false},
		{"GET", "/api/files/usage", false},
		{"POST", "/api/files/buckets/data/unshare", false},
		{"POST", "/api/files/buckets/data/transfer", false},
		{"POST", "/api/files/fsck", false},
		{"GET", "/api/files/share-targets", false},
		{"GET", "/api/files/list/data", true},
		{"GET", "/api/files/stat/data/a", true},
		{"PATCH", "/api/files/objects/data/a", true},
		{"POST", "/api/files/move", true},
		{"POST", "/api/files/snapshot", true},
		{"GET", "/api/files/snapshots/work", true},
		{"POST", "/api/files/snapshots/work", true},
		{"POST", "/api/files/snapshots/work/restore", true},
		{"DELETE", "/api/files/snapshots/work", false},
		{"GET", "/api/files/snapshot-schedules/work", true},
		{"PUT", "/api/files/snapshot-schedules/work", false},
		{"DELETE", "/api/files/snapshot-schedules/work", false},
		{"POST", "/api/files/uploads/data/big", true},
		{"PUT", "/api/files/uploads/data/big", true},
		{"GET", "/api/files/uploads/data/big", true},
		{"DELETE", "/api/files/uploads/data/big", true},
		{"GET", "/proxy/spaces/db1/port/5432", true},
		{"GET", "/proxy/spaces/" + db1.Id + "/port/5432", true},
		{"GET", "/proxy/spaces/db1/port/22", false},
		{"GET", "/proxy/spaces/db2/port/5432", false},
		{"POST", "/mcp", false},
		{"POST", "/api/chat/stream", false},
		{"GET", "/api/events", false},
		{"POST", "/v1/chat/completions", false},
		{"POST", "/v1/responses", false},
		{"GET", "/api/scripts", false},
		{"POST", "/api/scripts/x/execute", false},
		{"POST", "/api/tokens", false},
		{"GET", "/api/users/whoami", false},
		{"POST", "/api/spaces/db1/run-command", false},
		{"POST", "/api/spaces/agent/start", false},
		{"POST", "/api/spaces/agent/stop", false},
		{"POST", "/api/spaces/agent/restrict", false},
		{"DELETE", "/api/spaces/agent/restrictions", false},
		{"POST", "/space-io/" + agent.Id + "/port/forward", false},
		{"POST", "/space-io/" + agent.Id + "/port/stop", false},
		{"POST", "/space-io/" + agent.Id + "/port/apply", false},
		{"POST", "/api/spaces/agent/tunnel", false},
		{"PUT", "/api/spaces/agent", false},
		{"GET", "/api/spaces", false},
		{"GET", "/api/templates", false},
		{"GET", "/api/files/../spaces", false},
	}

	call := func(h http.Handler, method, path, bearer string, channel bool) (bool, int) {
		req := httptest.NewRequest(method, "http://knot.test"+path, nil)
		req.URL.Path = path // keep unclean paths as sent
		req.Header.Set("Authorization", "Bearer "+bearer)
		if channel {
			req = req.WithContext(context.WithValue(req.Context(), "space_channel", agent.Id))
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code == http.StatusTeapot, rec.Code
	}
	stub := ApiAuth(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	channel := RestrictedChannel(stub)

	for _, rt := range routes {
		// The space's own credential.
		if got, code := call(stub, rt.method, rt.path, cliToken, false); got != rt.inside {
			t.Errorf("space token %s %s: allowed=%v (%d), want %v", rt.method, rt.path, got, code, rt.inside)
		}
		// The owner's personal token, arriving through the space's channel:
		// still the space.
		if got, code := call(channel, rt.method, rt.path, personal.Id, true); got != rt.inside {
			t.Errorf("personal token via channel %s %s: allowed=%v (%d), want %v", rt.method, rt.path, got, code, rt.inside)
		}
		// The same token from outside: the user's own permissions.
		if rt.path != "/api/files/../spaces" {
			if got, code := call(stub, rt.method, rt.path, personal.Id, false); !got {
				t.Errorf("personal token outside %s %s: refused (%d)", rt.method, rt.path, code)
			}
		}
	}

	// A request on the channel carrying no or someone else's credential is
	// refused, never served as the space.
	if got, _ := call(channel, "GET", "/api/spaces/agent/restrictions", "", true); got {
		t.Error("unauthenticated channel request served")
	}
	other := &model.User{Id: uuid.NewString(), Username: name + "o", Email: name + "o@example.com", Active: true}
	db.SaveUser(other, nil)
	otherToken := model.NewToken("other", other.Id)
	db.SaveToken(otherToken)
	if got, _ := call(channel, "GET", "/api/spaces/agent/restrictions", otherToken.Id, true); got {
		t.Error("another user's token served on the space's channel")
	}

	// A request another node forwarded for a space it treats as restricted
	// is restricted here too, even for a space whose template is not.
	forwarded := func(restricted string) bool {
		req := httptest.NewRequest("GET", "/api/spaces", nil)
		req.Header.Set("X-Cluster-Key", "cluster-key")
		req.Header.Set("X-Cluster-User-Id", user.Id)
		req.Header.Set("X-Cluster-Space-Id", db2.Id)
		req.Header.Set("X-Cluster-Space-Restricted", restricted)
		rec := httptest.NewRecorder()
		stub(rec, req)
		return rec.Code == http.StatusTeapot
	}
	if forwarded("1") {
		t.Error("forwarded request for a restricted space served")
	}
	if !forwarded("") {
		t.Error("forwarded request for an ordinary space refused")
	}

	// The refusal says why.
	req := httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+cliToken)
	rec := httptest.NewRecorder()
	stub(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "this space is restricted: the knot API is not available from inside it") {
		t.Errorf("refusal: %d %s", rec.Code, rec.Body.String())
	}

	// A restricted space whose owner granted it buckets (which also confines
	// its credential) still gets the one refusal for a route off its list.
	agent.Restrictions = model.SpaceRestrictions{Active: true, LimitBuckets: true}
	if err := db.SaveSpace(agent, nil); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/api/templates", "/api/tokens", "/api/spaces/" + db1.Id + "/run-command"} {
		req := httptest.NewRequest("POST", p, nil)
		req.Header.Set("Authorization", "Bearer "+cliToken)
		rec := httptest.NewRecorder()
		stub(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "the knot API is not available from inside it") {
			t.Errorf("confined restricted space %s: %d %s", p, rec.Code, rec.Body.String())
		}
	}
	if got, code := call(stub, "GET", "/api/spaces/agent/restrictions", cliToken, false); !got {
		t.Errorf("confined restricted space: own restrictions refused (%d)", code)
	}

	// A refusal on the channel, given before the server's version stamp
	// runs, still carries the version: the knot command rejects a reply
	// without it, hiding the refusal.
	req = httptest.NewRequest("GET", "/api/spaces", nil)
	req.Header.Set("Authorization", "Bearer "+personal.Id)
	req = req.WithContext(context.WithValue(req.Context(), "space_channel", agent.Id))
	rec = httptest.NewRecorder()
	channel.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Header().Get(build.VersionHeader) != build.Version {
		t.Errorf("channel refusal: %d, version header %q", rec.Code, rec.Header().Get(build.VersionHeader))
	}
}

// A reference that is a UUID matches only the space's id, and anything
// else only its name, as the handlers resolve them: a space named with
// another space's id is not taken for it.
func TestRestrictedOwnRefMatchesLikeHandlers(t *testing.T) {
	other := uuid.NewString()
	space := &model.Space{Id: uuid.NewString(), Name: other}
	allows := func(ref string) bool {
		r := httptest.NewRequest(http.MethodGet, "/api/spaces/"+ref+"/restrictions", nil)
		return restrictedAllows(r, space, nil)
	}
	if !allows(space.Id) {
		t.Fatal("own id refused")
	}
	if allows(other) {
		t.Fatal("a UUID equal to the space's name matched, but handlers read it as another space's id")
	}
	named := &model.Space{Id: uuid.NewString(), Name: "agent"}
	r := httptest.NewRequest(http.MethodGet, "/api/spaces/agent/restrictions", nil)
	if !restrictedAllows(r, named, nil) {
		t.Fatal("own name refused")
	}
}
