package agent_server_test

import (
	"testing"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// ownerOf saves a change to the owner of the spaces.
func ownerOf(t *testing.T, space *model.Space, edit func(*model.User)) *model.User {
	t.Helper()
	db := database.GetInstance()
	owner, err := db.GetUser(space.UserId)
	if err != nil {
		t.Fatal(err)
	}
	edit(owner)
	owner.UpdatedAt = hlc.Now()
	if err := db.SaveUser(owner, nil); err != nil {
		t.Fatal(err)
	}
	return owner
}

// The schedule starts nothing of a disabled or deleted user, and does again once they
// are enabled.
func TestScheduleLeavesDisabledUsers(t *testing.T) {
	spaces, containers, check := scheduleFixture(t)
	for _, deleted := range []bool{false, true} {
		ownerOf(t, spaces[0], func(u *model.User) { u.Active, u.IsDeleted = false, deleted })
		check(true)
		if len(containers.calls) != 0 {
			t.Fatalf("deleted %v: asked to %v", deleted, containers.calls)
		}
	}
	ownerOf(t, spaces[0], func(u *model.User) { u.Active, u.IsDeleted = true, false })
	check(true)
	for _, space := range spaces {
		if !containers.asked("start " + space.Id) {
			t.Error("not started once the owner is enabled again")
		}
	}
}

// A disabled user's space that runs here is stopped at the next check, with or
// without an agent, but not one on another server.
func TestDisabledUsersSpacesStopped(t *testing.T) {
	spaces, containers, check := scheduleFixture(t)
	spaces[1].NodeId = "asgard"
	check(false)
	if len(containers.calls) != 0 {
		t.Fatalf("enabled: asked to %v", containers.calls)
	}
	ownerOf(t, spaces[0], func(u *model.User) { u.Active = false })
	check(false)
	if len(containers.calls) != 1 || !containers.asked("stop "+spaces[0].Id) {
		t.Errorf("disabled: asked to %v, want one stop", containers.calls)
	}
}

// The schedule keeps to the owner's compute units, of which 0 is no limit, and counts
// what is on its way to running.
func TestScheduleComputeUnits(t *testing.T) {
	for name, tt := range map[string]struct {
		quota  uint32
		other  bool // the second is being started otherwise
		starts int
	}{
		"no limit":   {quota: 0, starts: 2},
		"too little": {quota: 1, starts: 0},
		"enough":     {quota: 2, starts: 2}, // each alone, as the fake start marks nothing
		"taken":      {quota: 2, other: true, starts: 0},
	} {
		t.Run(name, func(t *testing.T) {
			spaces, containers, check := scheduleFixture(t)
			owner := ownerOf(t, spaces[0], func(u *model.User) { u.ComputeUnits = tt.quota })
			db := database.GetInstance()
			check(false) // saves the fixture's template
			template, err := db.GetTemplate(spaces[0].TemplateId)
			if err != nil {
				t.Fatal(err)
			}
			template.Id, template.ComputeUnits, template.Schedule = model.NewResponse("", "", 0).Id, 2, nil
			for range 7 {
				template.Schedule = append(template.Schedule, model.TemplateScheduleDays{Enabled: true, From: "12:00am", To: "11:59pm"})
			}
			if err := db.SaveTemplate(template, nil); err != nil {
				t.Fatal(err)
			}
			for _, space := range spaces {
				space.TemplateId = template.Id
			}
			if tt.other {
				third := *spaces[1]
				third.Id, third.Name, third.NodeId, third.IsDeployed = model.NewResponse("", "", 0).Id, "third", "asgard", false
				if err := db.SaveSpace(&third, nil); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.DeleteSpace(&third) })
				release, err := service.ReserveStart(owner, []*model.Space{&third})
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			check(true)
			if len(containers.calls) != tt.starts {
				t.Errorf("asked to %v, want %d starts", containers.calls, tt.starts)
			}
		})
	}
}

// Stops are made one after the other. Those left once the owner is enabled again
// aren't made.
func TestEnabledAgainWhileStopping(t *testing.T) {
	spaces, containers, check := scheduleFixture(t)
	service.SetContainerService(&slowStops{containers, func(*model.Space) { // put back by the fixture
		ownerOf(t, spaces[0], func(u *model.User) { u.Active = true })
	}})
	ownerOf(t, spaces[0], func(u *model.User) { u.Active = false })
	check(false)
	if len(containers.calls) != 1 {
		t.Errorf("asked to %v, want one stop", containers.calls)
	}
}
