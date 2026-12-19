package service

import (
	"strings"
	"testing"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/startlog"
)

// refusingContainer refuses every start, as CheckStartRestrictions does for
// a restrictions block the space can't run with.
type refusingContainer struct{ fakeContainer }

func (c *refusingContainer) StartSpace(space *model.Space, template *model.Template, user *model.User) error {
	c.fakeContainer.StartSpace(space, template, user)
	return &StartRefusedError{Reason: "refused for the test"}
}

// The sweep tries a pool member whose start is refused once, and again only
// when the template, the member, the pool or the template variables change,
// rather than every pass.
func TestSweepTriesRefusedMemberOnce(t *testing.T) {
	restorePoolDeps(t)
	SetTransport(&fakeTransport{leader: true})
	fc := &refusingContainer{}
	SetContainerService(fc)
	setServerZone(t, "")

	db := database.GetInstance()
	template := newPoolTestTemplate(t, "pool-refused-tmpl")
	user := newPoolTestUser("pool-refused-user")
	user.Username = user.Id
	user.Email = user.Id + "@test.local"
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatalf("SaveUser: %v", err)
	}
	pool := model.NewPoolDefinition("pool-refused", template.Id, "", 1, user.Id)
	pool.Active = true
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatalf("SavePoolDefinition: %v", err)
	}
	member := model.NewSpace("pool-refused-1", "", user.Id, template.Id, "bash", &[]model.AltNameEntry{}, "", "", nil)
	member.PoolId = pool.Id
	if err := db.SaveSpace(member, nil); err != nil {
		t.Fatalf("SaveSpace: %v", err)
	}

	svc := GetPoolService()
	sweep := func(times int) {
		for i := 0; i < times; i++ {
			if err := svc.SweepOnce(); err != nil {
				t.Fatalf("SweepOnce: %v", err)
			}
		}
	}

	sweep(3)
	if n := fc.startedCount(member.Id); n != 1 {
		t.Fatalf("refused member started %d times over three sweeps, want 1", n)
	}
	// The member's start-up log, shown on its logs page, says the pool
	// won't start it again.
	history, _, cancel := startlog.Subscribe(member.Id)
	cancel()
	if len(history) == 0 || !strings.Contains(history[len(history)-1].Message, "The pool pool-refused won't start this space again") {
		t.Fatalf("member start-up log = %+v, want the pool's note", history)
	}

	// A template change lets the sweep try it again, once.
	template.UpdatedAt = hlc.Now()
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatalf("SaveTemplate: %v", err)
	}
	sweep(2)
	if n := fc.startedCount(member.Id); n != 2 {
		t.Fatalf("after a template change: started %d times, want 2", n)
	}

	// So does a change to the pool.
	pool.UpdatedAt = hlc.Now()
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatalf("SavePoolDefinition: %v", err)
	}
	sweep(2)
	if n := fc.startedCount(member.Id); n != 3 {
		t.Fatalf("after a pool change: started %d times, want 3", n)
	}

	// A member that is no longer stopped is forgotten.
	member.IsDeployed = true
	if err := db.SaveSpace(member, nil); err != nil {
		t.Fatalf("SaveSpace: %v", err)
	}
	sweep(1)
	if svc.refusals.Skip(member, template, memberRefusalVersion(pool, TemplateVarsVersion())) {
		t.Fatal("a deployed member's refusal was kept")
	}
}
