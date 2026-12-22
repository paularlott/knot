package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type poolTransport struct{ nopTransport }

func (poolTransport) GossipPoolDefinition(*model.PoolDefinition) {}
func (poolTransport) GossipSpace(*model.Space)                   {}
func (poolTransport) IsLeader() bool                             { return false }
func (poolTransport) BroadcastEvent(*service.EventEnvelope)      {}

func poolTestTemplate(t *testing.T) *model.Template {
	t.Helper()
	template := &model.Template{Id: uuid.NewString(), Name: "pool-" + uuid.NewString()[:8], Platform: model.PlatformManual, Active: true}
	if err := database.GetInstance().SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	return template
}

// TestCreatePoolDesiredCount pins that a desired_count left out means 1 and
// one below 1 is refused, as an update refuses it, not stored as 1.
func TestCreatePoolDesiredCount(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(poolTransport{}) // put back by setupDataAccessAudit
	model.SetRoleCache(nil)
	template := poolTestTemplate(t)
	user := &model.User{Id: uuid.NewString(), Username: "pools", Active: true, Roles: []string{model.RoleAdminUUID}}

	for name, tt := range map[string]struct {
		count string
		want  int // 0 for refused
	}{
		"left-out": {"", 1}, "zero": {`,"desired_count":0`, 0}, "negative": {`,"desired_count":-1`, 0}, "two": {`,"desired_count":2`, 2},
	} {
		rr := httptest.NewRecorder()
		HandleCreatePool(rr, filesRequest("POST", "/api/pools", `{"name":"`+name+`","template_id":"`+template.Id+`"`+tt.count+`}`, user))
		pool, err := database.GetInstance().GetPoolDefinitionByName(user.Id, name)
		if tt.want == 0 {
			if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "desired_count must be at least 1") || err == nil {
				t.Errorf("%s: got %d %s (pool %v), want 400 and no pool", name, rr.Code, rr.Body.String(), pool)
			}
			continue
		}
		if rr.Code != http.StatusCreated || err != nil || pool.DesiredCount != tt.want {
			t.Errorf("%s: got %d %s, pool %+v (%v), want a count of %d", name, rr.Code, rr.Body.String(), pool, err, tt.want)
		}
	}
}

// TestUpdatePoolFixedFields pins that an update naming another template or
// another name is refused before anything changes, and that the pool's own
// are accepted.
func TestUpdatePoolFixedFields(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(poolTransport{}) // put back by setupDataAccessAudit
	template, other := poolTestTemplate(t), poolTestTemplate(t)
	user := &model.User{Id: uuid.NewString(), Username: "pools", Active: true}
	db := database.GetInstance()
	pool := model.NewPoolDefinition("fixed", template.Id, "", 1, user.Id)
	pool.Active = false
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name, body string
		code, size int
		want       string
	}{
		{"other template", `{"template_id":"` + other.Id + `","desired_count":3}`, 400, 1, service.PoolTemplateFixedMessage},
		{"other name", `{"name":"renamed","desired_count":3}`, 400, 1, service.PoolNameFixedMessage},
		{"its own", `{"name":"fixed","template_id":"` + template.Id + `","desired_count":3}`, 200, 3, ""},
		{"left out", `{"desired_count":4}`, 200, 4, ""},
	} {
		req := filesRequest("PUT", "/api/pools/"+pool.Id, tt.body, user)
		req.SetPathValue("id_or_name", pool.Id)
		rr := httptest.NewRecorder()
		HandleUpdatePool(rr, req)
		if rr.Code != tt.code || !strings.Contains(rr.Body.String(), tt.want) {
			t.Errorf("%s: got %d %s, want %d %q", tt.name, rr.Code, rr.Body.String(), tt.code, tt.want)
		}
		got, err := db.GetPoolDefinition(pool.Id)
		if err != nil || got.Name != "fixed" || got.TemplateId != template.Id || got.DesiredCount != tt.size {
			t.Errorf("%s: stored %+v (%v), want a count of %d", tt.name, got, err, tt.size)
		}
	}
}
