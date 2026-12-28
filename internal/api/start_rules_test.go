package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/startlog"
)

// An administrator can't start a disabled user's space or stack either.
func TestAdminStartOfDisabledUsersSpace(t *testing.T) {
	f := newRulesFixture(t)
	space := f.space("shop", false, f.open)
	f.user.Active = false
	f.save(database.GetInstance().SaveUser(f.user, nil))
	admin := &model.User{Id: uuid.NewString(), Username: "admin", Active: true, Roles: []string{model.RoleAdminUUID}}

	for name, tt := range map[string]struct {
		handler      http.HandlerFunc
		url          string
		param, value string
	}{
		"space": {HandleSpaceStart, "/", "space_id", space.Id},
		"stack": {HandleStackStart, "/?user_id=" + f.user.Id, "stack_name", "shop"},
	} {
		req := filesRequest("POST", tt.url, "", admin)
		req.SetPathValue(tt.param, tt.value)
		rr := httptest.NewRecorder()
		tt.handler(rr, req)
		if rr.Code != http.StatusLocked || !strings.Contains(rr.Body.String(), "the owner's account is disabled") {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body.String())
		}
	}
	if f.starts.Load() != 0 {
		t.Errorf("started %d spaces", f.starts.Load())
	}
}

// refusedRestart refuses restarts as the container service does.
type refusedRestart struct{ service.Container }

func (refusedRestart) RestartSpace(space *model.Space) error {
	return service.CheckStartAddress(space, &model.Template{Platform: model.PlatformKvm})
}

func TestRestartRefusalStatus(t *testing.T) {
	f := newRulesFixture(t)
	service.SetContainerService(refusedRestart{}) // put back by the fixture
	code, text := f.ask(HandleSpaceRestart, "space_id", f.space("", true, f.open).Id)
	if code != http.StatusLocked || !strings.Contains(text, "no IP address") {
		t.Errorf("%d %q", code, text)
	}
}

// Whoever creates, starts or resizes a pool is told what of it can't start for now,
// but only of a pool that is to run.
func TestPoolRequestsTellShortfall(t *testing.T) {
	short := func(n, of string) string {
		return n + " of the pool's " + of + " spaces can't start for now: compute unit quota exceeded"
	}
	for name, tt := range map[string]struct {
		handler http.HandlerFunc
		active  bool // before, unless it is created
		body    string
		want    string
	}{
		"create, started":         {HandleCreatePool, false, `"desired_count":4,"active":true`, short("2", "4")},
		"create, fits":            {HandleCreatePool, false, `"desired_count":2,"active":true`, ""},
		"create, stopped":         {HandleCreatePool, false, `"desired_count":4`, ""},
		"start":                   {HandlePoolStart, false, "", short("1", "3")},
		"size":                    {HandleSetPoolSize, true, `"desired_count":4`, short("2", "4")},
		"size, stopped":           {HandleSetPoolSize, false, `"desired_count":4`, ""},
		"update to started":       {HandleUpdatePool, false, `"active":true`, short("1", "3")},
		"update of the size":      {HandleUpdatePool, true, `"desired_count":4`, short("2", "4")},
		"update to stopped":       {HandleUpdatePool, true, `"desired_count":4,"active":false`, ""},
		"update of another thing": {HandleUpdatePool, true, `"desired_count":3,"active":true,"lease_max_time":60`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRulesFixture(t) // 5 units, 2 for each
			service.SetTransport(poolTransport{})
			db := database.GetInstance()
			f.user.Roles = []string{model.RoleAdminUUID}
			f.open.Platform = model.PlatformManual // which needs no server chosen
			f.save(db.SaveUser(f.user, nil))
			f.save(db.SaveTemplate(f.open, nil))
			pool := model.NewPoolDefinition("pool", f.open.Id, "", 3, f.user.Id)
			pool.Active = tt.active
			f.save(db.SavePoolDefinition(pool, nil))

			req := filesRequest("POST", "/", `{"name":"pool","template_id":"`+f.open.Id+`"`+strings.TrimSuffix(","+tt.body, ",")+`}`, f.user)
			if strings.HasPrefix(name, "create") {
				req = filesRequest("POST", "/", `{"name":"new","template_id":"`+f.open.Id+`",`+tt.body+`}`, f.user)
			}
			req.SetPathValue("id_or_name", pool.Id)
			rr := httptest.NewRecorder()
			tt.handler(rr, req)
			var res apiclient.PoolActionResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || rr.Code/100 != 2 || res.Message != tt.want {
				t.Errorf("%d %s (%v), want %q", rr.Code, rr.Body.String(), err, tt.want)
			}

			// The members start in the background, or not, before the fixture goes
			for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				spaces, err := db.GetSpacesForUser(f.user.Id)
				f.save(err)
				waiting := 0
				for _, space := range spaces {
					if member, err := db.GetPoolDefinition(space.PoolId); err != nil || !member.Active || space.IsDeployed {
						continue
					}
					history, _, cancel := startlog.Subscribe(space.Id)
					cancel()
					if len(history) == 0 {
						waiting++
					}
				}
				if waiting == 0 {
					break
				}
				if time.Now().After(end) {
					t.Fatalf("%d members neither started nor refused", waiting)
				}
			}
		})
	}
}
