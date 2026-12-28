package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// countedContainer is a startingContainer that counts the starts, and may have
// something happen before each, when the space isn't marked as starting yet.
type countedContainer struct {
	startingContainer
	starts *atomic.Int32
	before func()
}

func (c countedContainer) StartSpace(s *model.Space, t *model.Template, u *model.User) error {
	c.starts.Add(1)
	if c.before != nil {
		c.before()
	}
	return c.startingContainer.StartSpace(s, t, u)
}

// rulesFixture has a user with 5 compute units and, for a test's stacks, templates
// of 2 units: one without a schedule and one that is never within it.
type rulesFixture struct {
	t             *testing.T
	user          *model.User
	open, closed  *model.Template
	starts, stops atomic.Int32
	before        func()
}

func newRulesFixture(t *testing.T) *rulesFixture {
	user, _, _ := restrictedFilesFixture(t)
	service.SetTransport(&losingTransport{give: 1000}) // put back by the fixture
	f := &rulesFixture{t: t, user: user}
	f.open = &model.Template{Id: uuid.NewString(), Name: "open", Platform: model.PlatformDocker, Job: "image: x\n", Active: true, ComputeUnits: 2}
	f.closed = &model.Template{Id: uuid.NewString(), Name: "closed", Platform: model.PlatformDocker, Job: "image: x\n", Active: true, ScheduleEnabled: true, Schedule: make([]model.TemplateScheduleDays, 7)}
	for _, template := range []*model.Template{f.open, f.closed} {
		f.save(database.GetInstance().SaveTemplate(template, nil))
	}
	f.units(5)
	prev := service.GetContainerService()
	t.Cleanup(func() { service.SetContainerService(prev) })
	service.SetContainerService(countedContainer{startingContainer{stoppingContainer{stops: &f.stops}}, &f.starts, func() {
		if f.before != nil {
			f.before()
		}
	}})
	return f
}

func (f *rulesFixture) save(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *rulesFixture) units(quota uint32) {
	f.t.Helper()
	f.user.ComputeUnits, f.user.Groups = quota, nil
	f.save(database.GetInstance().SaveUser(f.user, nil))
}

func (f *rulesFixture) space(stack string, running bool, template *model.Template, after ...*model.Space) *model.Space {
	f.t.Helper()
	s := &model.Space{Id: uuid.NewString(), Name: "s" + uuid.NewString()[:8], UserId: f.user.Id, TemplateId: template.Id, Stack: stack, IsDeployed: running}
	for _, other := range after {
		s.DependsOn = append(s.DependsOn, other.Id)
	}
	f.save(database.GetInstance().SaveSpace(s, nil))
	f.t.Cleanup(func() { database.GetInstance().DeleteSpace(s) })
	return s
}

func (f *rulesFixture) ask(handler http.HandlerFunc, param, value string) (int, string) {
	req := filesRequest("POST", "/", "", f.user)
	req.SetPathValue(param, value)
	rr := httptest.NewRecorder()
	handler(rr, req)
	var res ErrorResponse
	json.Unmarshal(rr.Body.Bytes(), &res)
	return rr.Code, res.Error
}

// A stack is refused by what refuses a start of its space alone, with the same
// status and words, before any of it is started or stopped.
func TestStackHeldToStartRules(t *testing.T) {
	for name, tt := range map[string]struct {
		edit   func(f *rulesFixture, second *model.Space)
		status int
		text   string
	}{
		"schedule": {func(f *rulesFixture, s *model.Space) { s.TemplateId = f.closed.Id }, 503, "outside of schedule"},
		"zone":     {func(_ *rulesFixture, s *model.Space) { s.Zone = "elsewhere" }, 406, "space zone does not match server zone"},
		"quota":    {func(f *rulesFixture, s *model.Space) { f.units(3) }, 507, "compute unit quota exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRulesFixture(t)
			first := f.space("shop", false, f.open)
			second := f.space("shop", false, f.open, first)
			tt.edit(f, second)
			f.save(database.GetInstance().SaveSpace(second, nil))
			for action, handler := range map[string]http.HandlerFunc{"start": HandleStackStart, "restart": HandleStackRestart} {
				code, text := f.ask(handler, "stack_name", "shop")
				if code != tt.status || !strings.HasSuffix(text, tt.text) {
					t.Errorf("%s: %d %q, want %d %q", action, code, text, tt.status, tt.text)
				}
				if tt.status != 507 && !strings.Contains(text, second.Name) {
					t.Errorf("%s: %q doesn't name the space", action, text)
				}
			}
			if f.starts.Load() != 0 || f.stops.Load() != 0 {
				t.Errorf("started %d spaces, stopped %d", f.starts.Load(), f.stops.Load())
			}

			// Alone, with what it depends on running
			first.IsDeployed = true
			f.save(database.GetInstance().SaveSpace(first, nil))
			if code, text := f.ask(HandleSpaceStart, "space_id", second.Id); code != tt.status || text != tt.text {
				t.Errorf("alone: %d %q, want %d %q", code, text, tt.status, tt.text)
			}
		})
	}
}

// What a stack adds counts as a whole, and what runs already once.
func TestStackQuotaCounted(t *testing.T) {
	for name, tt := range map[string]struct {
		quota   uint32
		running [3]bool // two of a stack, and one that isn't in it
		leaf    bool
		start   int
		restart int
	}{
		"fits":                       {quota: 4, start: 202, restart: 202},
		"no limit":                   {quota: 0, running: [3]bool{false, false, true}, start: 202, restart: 202},
		"another runs":               {quota: 5, running: [3]bool{false, false, true}, start: 507, restart: 507},
		"one of it runs":             {quota: 4, running: [3]bool{true, false, false}, start: 202, restart: 202},
		"all of it runs":             {quota: 6, running: [3]bool{true, true, true}, start: 202, restart: 202},
		"it runs, the quota lowered": {quota: 1, running: [3]bool{true, true, false}, start: 202, restart: 202},
		"part runs, no room":         {quota: 3, running: [3]bool{true, false, false}, start: 507, restart: 507},
		"a leaf":                     {quota: 1, leaf: true, start: 202, restart: 202},
	} {
		for action, want := range map[string]int{"start": tt.start, "restart": tt.restart} {
			t.Run(name+", "+action, func(t *testing.T) {
				f := newRulesFixture(t)
				f.units(tt.quota)
				if tt.leaf {
					cfg := *config.GetServerConfig()
					prev := config.GetServerConfig()
					cfg.LeafNode = true
					config.SetServerConfig(&cfg)
					t.Cleanup(func() { config.SetServerConfig(prev) })
				}
				f.space("shop", tt.running[0], f.open)
				f.space("shop", tt.running[1], f.open)
				f.space("", tt.running[2], f.open)
				handler := http.HandlerFunc(HandleStackStart)
				if action == "restart" {
					handler = HandleStackRestart
				}
				code, text := f.ask(handler, "stack_name", "shop")
				if code != want {
					t.Errorf("%d %q, want %d", code, text, want)
				}
				if want == 507 && (f.starts.Load() != 0 || f.stops.Load() != 0) {
					t.Errorf("started %d spaces, stopped %d", f.starts.Load(), f.stops.Load())
				}
			})
		}
	}
}

// A stack that runs is restarted outside its schedule, as a space is, but isn't a way
// to start one of it that doesn't run.
func TestStackRestartOutsideSchedule(t *testing.T) {
	f := newRulesFixture(t)
	f.space("shop", true, f.closed)
	second := f.space("shop", true, f.closed)
	if code, text := f.ask(HandleStackRestart, "stack_name", "shop"); code != 202 || f.starts.Load() != 2 {
		t.Fatalf("%d %q, started %d", code, text, f.starts.Load())
	}
	second.IsDeployed = false
	f.save(database.GetInstance().SaveSpace(second, nil))
	f.stops.Store(0)
	if code, text := f.ask(HandleStackRestart, "stack_name", "shop"); code != 503 || f.stops.Load() != 0 {
		t.Errorf("one stopped: %d %q, stopped %d", code, text, f.stops.Load())
	}
}

// Units are taken from the check on: a start that is asked for while another is on
// its way, or while a stack's other spaces wait their turn, finds them gone, and
// after it only what runs.
func TestStartsCountedTogether(t *testing.T) {
	f := newRulesFixture(t)
	f.units(4)
	other := f.space("", false, f.open)
	first := f.space("shop", false, f.open)
	f.space("shop", false, f.open, first)
	asked := 0
	f.before = func() {
		if asked++; asked == 1 {
			if code, text := f.ask(HandleSpaceStart, "space_id", other.Id); code != 507 {
				t.Errorf("during a stack's start: %d %q, want 507", code, text)
			}
		}
	}
	if code, text := f.ask(HandleStackStart, "stack_name", "shop"); code != 202 {
		t.Fatalf("the stack: %d %q", code, text)
	}

	// Two alone, with room for one
	f.units(6)
	third := f.space("", false, f.open)
	asked = 0
	f.before = func() {
		if asked++; asked == 1 {
			if code, text := f.ask(HandleSpaceStart, "space_id", third.Id); code != 507 {
				t.Errorf("during a space's start: %d %q, want 507", code, text)
			}
		}
	}
	if code, text := f.ask(HandleSpaceStart, "space_id", other.Id); code != 200 {
		t.Fatalf("a space: %d %q", code, text)
	}
	f.units(8)
	if code, text := f.ask(HandleSpaceStart, "space_id", third.Id); code != 200 {
		t.Errorf("once all is started: %d %q", code, text)
	}
}
