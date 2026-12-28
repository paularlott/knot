package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// refusingTransport gives no locks, and counts what it was asked for.
type refusingTransport struct {
	*fakeTransport
	refusal error
	asked   int
}

func (r *refusingTransport) LockResource(string) (string, error) {
	r.asked++
	return "", r.refusal
}

// Each lock is waited for, so once the zone gives none the other members are
// left alone; a member something else has locked is passed over.
func TestPoolStopsWhenZoneGivesNoLocks(t *testing.T) {
	none := &LocksUnavailableError{Why: LocksRecovering}
	for name, tt := range map[string]struct {
		refusal error
		asked   int
	}{"none": {none, 1}, "held": {ErrLockHeld, 3}} {
		t.Run(name, func(t *testing.T) {
			f := newReconcileFixture(t, "locks-"+name)
			pool := f.pool("p", true, 3)
			pool.LeaseMaxTime = 3600
			var members []*model.Space
			for range 3 {
				members = append(members, f.member(t, pool, true, false, false))
			}
			transport := &refusingTransport{fakeTransport: f.ft, refusal: tt.refusal}
			SetTransport(transport)

			_, err := f.svc.Acquire(context.Background(), pool, f.user, 60, 0)
			if LocksUnavailable(err) != (name == "none") || errors.Is(err, ErrPoolExhausted) != (name == "held") {
				t.Errorf("acquire: %v", err)
			}
			if transport.asked != tt.asked {
				t.Errorf("acquire asked for %d locks, want %d", transport.asked, tt.asked)
			}

			past := time.Now().Add(-time.Hour)
			for _, m := range members {
				m.LeaseId, m.LeaseUserId, m.LeaseExpiresAt = "lease", f.user.Id, &past
				if err := database.GetInstance().SaveSpace(m, nil); err != nil {
					t.Fatal(err)
				}
			}
			transport.asked = 0
			f.svc.reconcileLeases(members)
			if transport.asked != tt.asked {
				t.Errorf("the sweep asked for %d locks, want %d", transport.asked, tt.asked)
			}
		})
	}
}
