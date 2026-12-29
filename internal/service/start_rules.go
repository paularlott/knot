package service

import (
	"net/http"
	"sync"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// StartRuleError is a start that a rule for its owner or its template refuses
// for now, with the status that a request for it is answered with.
type StartRuleError struct {
	Status int
	Reason string
	Space  string // the name of the space; none when it is about all of them
}

func (e *StartRuleError) Error() string { return e.Reason }

// CheckStartOwner refuses to start a space of a user who is disabled or deleted.
// The user is read again, as they may have been disabled since the caller did.
func CheckStartOwner(userId string) error {
	owner, err := database.GetInstance().GetUser(userId)
	if err != nil {
		return err
	}
	if !owner.Active || owner.IsDeleted {
		return &StartRuleError{Status: http.StatusLocked, Reason: "the owner's account is disabled"}
	}
	return nil
}

// CheckStartOwnedBy refuses to start a space that isn't, or is no longer, that of the
// user whose compute units its start was reserved from.
func CheckStartOwnedBy(space *model.Space, userId string) error {
	if space.UserId != userId {
		return &StartRuleError{http.StatusConflict, "the space has been transferred to another user", space.Name}
	}
	return nil
}

// CheckStart refuses a start for what holds whenever a space is started, however
// that is asked for: its template's restrictions block, its owner and its address.
func CheckStart(space *model.Space, template *model.Template, user *model.User) error {
	if err := CheckStartRestrictions(space, template, user); err != nil {
		return err
	}
	if err := CheckStartOwner(space.UserId); err != nil {
		return err
	}
	return CheckStartAddress(space, template)
}

// Spaces that are being started, by ID, until what they use shows on them.
var (
	startingMux sync.Mutex
	starting    = map[string]int{}
)

// ReserveStart checks that a user's spaces may start together: that the user isn't
// disabled, their zone, the user's compute units, the schedules and what their servers
// need. One that runs, as before a restart, keeps its units and isn't held to the
// schedule. Until release is called the units of all of them count as used, for starts
// on this server.
func ReserveStart(user *model.User, spaces []*model.Space) (release func(), err error) {
	db := database.GetInstance()
	cfg := config.GetServerConfig()

	if err := CheckStartOwner(user.Id); err != nil {
		return nil, err
	}

	templates := make([]*model.Template, len(spaces))
	stopped := false
	for i, space := range spaces {
		if elsewhere, _ := ShouldForwardToNode(space.NodeId); elsewhere {
			if refusal := SpaceNodeNetRestrictionRefusal(space); refusal != "" {
				return nil, &StartRuleError{http.StatusConflict, refusal, space.Name}
			}
		} else if space.Zone != "" && space.Zone != cfg.Zone {
			return nil, &StartRuleError{http.StatusNotAcceptable, "space zone does not match server zone", space.Name}
		}
		if templates[i], err = db.GetTemplate(space.TemplateId); err != nil {
			return nil, err
		}
		stopped = stopped || !startsAgain(space)
	}

	startingMux.Lock()
	defer startingMux.Unlock()

	if !cfg.LeafNode && stopped {
		counted := make(map[string]bool, len(starting)+len(spaces))
		for id := range starting {
			counted[id] = true
		}
		for _, space := range spaces {
			counted[space.Id] = true
		}
		usage, err := database.GetUserUsageWith(user.Id, "", counted)
		if err != nil {
			return nil, err
		}
		quota, err := database.GetUserQuota(user)
		if err != nil {
			return nil, err
		}
		if quota.ComputeUnits > 0 && usage.ComputeUnits > quota.ComputeUnits {
			return nil, &StartRuleError{Status: http.StatusInsufficientStorage, Reason: "compute unit quota exceeded"}
		}
	}

	for i, space := range spaces {
		if !startsAgain(space) && !templates[i].AllowedBySchedule() {
			return nil, &StartRuleError{http.StatusServiceUnavailable, "outside of schedule", space.Name}
		}
		if err := CheckStartAddress(space, templates[i]); err != nil {
			return nil, err
		}
	}

	for _, space := range spaces {
		starting[space.Id]++
	}
	return sync.OnceFunc(func() {
		startingMux.Lock()
		defer startingMux.Unlock()
		for _, space := range spaces {
			if starting[space.Id]--; starting[space.Id] == 0 {
				delete(starting, space.Id)
			}
		}
	}), nil
}

// startsAgain reports whether a space has its units already.
func startsAgain(space *model.Space) bool { return space.IsDeployed || space.IsPending }

// StartUnderWay reports whether a start that has just failed was still wanted. A
// stop asked for meanwhile has ended it already, and such a start hasn't failed.
func StartUnderWay(spaceId string) bool {
	space, err := database.GetInstance().GetSpace(spaceId)
	return err != nil || space.IsPending && !space.StopAsked()
}
