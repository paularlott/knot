package service

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// The spaces of a disabled or deleted user aren't started, whoever asks and whatever
// the caller knows of the user, nor counted as starting.
func TestReserveStartOfDisabledUser(t *testing.T) {
	f := newReconcileFixture(t, "disabled")
	db := database.GetInstance()
	space := f.member(t, f.pool("disabled", false, 1), false, false, false)
	asked := *f.user // as read before
	for _, tt := range []struct {
		name            string
		active, deleted bool
		refused         bool
	}{{"disabled", false, false, true}, {"deleted", false, true, true}, {"enabled again", true, false, false}} {
		f.user.Active, f.user.IsDeleted = tt.active, tt.deleted
		if err := db.SaveUser(f.user, nil); err != nil {
			t.Fatal(err)
		}
		release, err := ReserveStart(&asked, []*model.Space{space})
		var rule *StartRuleError
		if errors.As(err, &rule) != tt.refused || (tt.refused && rule.Status != 423) || (!tt.refused && err != nil) {
			t.Errorf("%s: %v", tt.name, err)
		}
		if release != nil {
			release()
		}
	}
}

// A disabled user's pool is neither started nor filled up, and goes on once they are
// enabled again.
func TestSweepLeavesDisabledUsersPool(t *testing.T) {
	f := newReconcileFixture(t, "sleeping")
	fc := &deployingContainer{}
	SetContainerService(fc)
	db := database.GetInstance()
	pool := f.pool("sleeping", true, 3)
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatal(err)
	}
	f.member(t, pool, false, false, false)
	sweep := func(active bool) (all, running int) {
		t.Helper()
		f.user.Active = active
		if err := db.SaveUser(f.user, nil); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if err := f.svc.SweepOnce(); err != nil {
				t.Fatal(err)
			}
		}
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
	if all, running := sweep(false); all != 1 || running != 0 {
		t.Errorf("disabled: %d of %d members run, want none of the 1", running, all)
	}
	if all, running := sweep(true); all != 3 || running != 3 {
		t.Errorf("enabled again: %d of %d members run, want all 3", running, all)
	}
}

// What a pool's owner is told of the members that can't start for now.
func TestPoolStartShortfall(t *testing.T) {
	never := func(f *reconcileFixture) {
		f.tmpl.ScheduleEnabled, f.tmpl.Schedule = true, make([]model.TemplateScheduleDays, 7)
	}
	for name, tt := range map[string]struct {
		members, running int
		edit             func(f *reconcileFixture)
		want             string
	}{
		"no limits":            {members: 4},
		"room for all":         {edit: func(f *reconcileFixture) { f.user.ComputeUnits = 8 }},
		"room for some":        {members: 4, edit: func(f *reconcileFixture) { f.user.ComputeUnits = 5 }, want: "2 of the pool's 4 spaces can't start for now: compute unit quota exceeded"},
		"some run":             {members: 4, running: 1, edit: func(f *reconcileFixture) { f.user.ComputeUnits = 5 }, want: "2 of the pool's 4 spaces can't start for now: compute unit quota exceeded"},
		"more used than given": {members: 4, running: 2, edit: func(f *reconcileFixture) { f.user.ComputeUnits = 1 }, want: "2 of the pool's 4 spaces can't start for now: compute unit quota exceeded"},
		"all run":              {members: 4, running: 4, edit: never},
		"more than wanted run": {members: 5, running: 5, edit: func(f *reconcileFixture) { f.user.ComputeUnits = 1 }},
		"schedule":             {members: 4, running: 1, edit: never, want: "3 of the pool's 4 spaces can't start for now: outside of schedule"},
		"spaces":               {members: 1, edit: func(f *reconcileFixture) { f.user.MaxSpaces = 3 }, want: "1 of the pool's 4 spaces can't start for now: space quota exceeded"},
		"disabled":             {members: 4, edit: func(f *reconcileFixture) { f.user.Active = false }, want: "4 of the pool's 4 spaces can't start for now: the owner's account is disabled"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReconcileFixture(t, "short")
			db := database.GetInstance()
			f.tmpl.ComputeUnits = 2
			if tt.edit != nil {
				tt.edit(f)
			}
			if err := errors.Join(db.SaveUser(f.user, nil), db.SaveTemplate(f.tmpl, nil)); err != nil {
				t.Fatal(err)
			}
			pool := f.pool("short", true, 1)
			for i := range tt.members {
				f.member(t, pool, i < tt.running, false, false)
			}
			if got := f.svc.StartShortfall(pool, 4); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// A disabled user's own event sinks do nothing; those for everyone still get the
// events about them.
func TestSinksOfDisabledUser(t *testing.T) {
	f := newReconcileFixture(t, "sinks")
	event := &EventEnvelope{UserId: f.user.Id}
	own, global := &model.EventSink{Id: uuid.NewString(), UserId: f.user.Id}, &model.EventSink{Id: uuid.NewString()}
	d := &EventDispatcher{}
	for _, active := range []bool{true, false, true} {
		f.user.Active, f.user.UpdatedAt = active, hlc.Now()
		if err := database.GetInstance().SaveUser(f.user, nil); err != nil {
			t.Fatal(err)
		}
		if got := d.isVisible(own, event); got != active {
			t.Errorf("active %v: their own sink gets the event: %v", active, got)
		}
		if !d.isVisible(global, event) {
			t.Errorf("active %v: a global sink misses the event", active)
		}
	}
}

// A member given to someone else isn't started from its pool's owner's units, also when
// that happens after the sweep read it, and doesn't hold up the others.
func TestPoolLeavesTransferredMember(t *testing.T) {
	f := newReconcileFixture(t, "given")
	db := database.GetInstance()
	pool := f.pool("given", true, 2)
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatal(err)
	}
	given, kept := f.member(t, pool, false, false, false), f.member(t, pool, false, false, false)
	asRead := *given
	given.UserId = uuid.NewString()
	if err := db.SaveSpace(given, nil); err != nil {
		t.Fatal(err)
	}
	var rule *StartRuleError
	if err := f.svc.startPoolSpace(pool, &asRead); !errors.As(err, &rule) || rule.Status != 409 {
		t.Errorf("as read before: %v", err)
	}
	for range 2 {
		if err := f.svc.SweepOnce(); err != nil {
			t.Fatal(err)
		}
	}
	// The sweep sees the pools of other tests too
	if slices.Contains(f.fc.started, given.Id) || !slices.Contains(f.fc.started, kept.Id) {
		t.Errorf("started %v, want %s and not %s", f.fc.started, kept.Id, given.Id)
	}
}
