package service

import (
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/startlog"
)

// deployingContainer marks a space as running once it is started, after a while.
type deployingContainer struct{ fakeContainer }

func (c *deployingContainer) StartSpace(space *model.Space, template *model.Template, user *model.User) error {
	time.Sleep(20 * time.Millisecond)
	c.fakeContainer.StartSpace(space, template, user)
	space.IsDeployed = true
	return database.GetInstance().SaveSpace(space, []string{"IsDeployed"})
}

// A pool starts no more members than its owner has compute units for, also when they
// start at once, and none outside its template's schedule. The sweep starts the others
// when they may, and makes no more of them meanwhile.
func TestPoolMembersHeldToStartRules(t *testing.T) {
	f := newReconcileFixture(t, "rules")
	fc := &deployingContainer{}
	SetContainerService(fc)
	db := database.GetInstance()
	f.tmpl.ComputeUnits, f.user.ComputeUnits = 2, 5
	save := func() {
		t.Helper()
		if err := db.SaveUser(f.user, nil); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveTemplate(f.tmpl, nil); err != nil {
			t.Fatal(err)
		}
	}
	save()
	pool := f.pool("rules", false, 4)
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		f.member(t, pool, false, false, false)
	}
	members := func() (all, running int) {
		spaces, err := db.GetSpaces()
		if err != nil {
			t.Fatal(err)
		}
		for _, sp := range poolMembers(pool, spaces) {
			all++
			if sp.IsDeployed {
				running++
			}
		}
		return
	}
	sweep := func() {
		t.Helper()
		for range 6 {
			if err := f.svc.SweepOnce(); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := f.svc.Start(pool, f.user); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		f.svc.mu.Lock()
		busy := len(f.svc.starting)
		f.svc.mu.Unlock()
		if busy == 0 {
			break
		}
	}
	if all, running := members(); all != 4 || running != 2 {
		t.Fatalf("%d of %d members run, want 2 of 4", running, all)
	}
	sweep()
	if all, running := members(); all != 4 || running != 2 {
		t.Fatalf("after sweeps %d of %d members run, want 2 of 4", running, all)
	}
	spaces, _ := db.GetSpaces()
	for _, sp := range poolMembers(pool, spaces) {
		if sp.IsDeployed {
			continue
		}
		history, _, cancel := startlog.Subscribe(sp.Id)
		cancel()
		if n := len(history); n == 0 || !strings.Contains(history[n-1].Message, "compute unit quota exceeded") {
			t.Errorf("start-up log = %+v, want the reason", history)
		}
	}

	// Units for all, outside the schedule and then within it
	f.user.ComputeUnits = 8
	f.tmpl.ScheduleEnabled, f.tmpl.Schedule = true, make([]model.TemplateScheduleDays, 7)
	save()
	sweep()
	if _, running := members(); running != 2 {
		t.Errorf("outside the schedule %d members run, want 2 still", running)
	}
	f.tmpl.ScheduleEnabled = false
	save()
	sweep()
	if all, running := members(); all != 4 || running != 4 {
		t.Errorf("at the end %d of %d members run, want all 4", running, all)
	}
}
