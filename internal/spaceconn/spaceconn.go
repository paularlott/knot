// Package spaceconn tracks the connections people hold open to spaces through
// this server, so that those of someone who loses their access are closed.
package spaceconn

import (
	"context"
	"net/http"
	"sync"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
)

// Check is the access check that a kind of connection is opened with.
type Check func(user *model.User, space *model.Space) bool

// OwnerOrShared allows the space's owner and those it is shared with.
func OwnerOrShared(user *model.User, space *model.Space) bool {
	return space.UserId == user.Id || space.IsSharedWith(user.Id)
}

// standing is what a user is to a space.
type standing int

const (
	none standing = iota
	shared
	owner
)

func standingOf(userId string, space *model.Space) standing {
	switch {
	case space.UserId == userId:
		return owner
	case space.IsSharedWith(userId):
		return shared
	}
	return none
}

type connection struct {
	userId   string
	spaceId  string
	check    Check
	cancel   context.CancelFunc
	standing standing // guarded by mu
}

var (
	mu          sync.Mutex
	connections = map[*connection]struct{}{}
)

// Open runs check and, if it passes, tracks the request as a connection of the
// user's to the space. The context of the returned request ends if the user
// loses their access; a handler that hijacks the connection must close it
// then. release must be called when the connection ends.
func Open(r *http.Request, user *model.User, space *model.Space, check Check) (req *http.Request, release func(), ok bool) {
	if !check(user, space) {
		return r, nil, false
	}

	ctx, cancel := context.WithCancel(r.Context())
	c := &connection{userId: user.Id, spaceId: space.Id, check: check, cancel: cancel, standing: standingOf(user.Id, space)}
	mu.Lock()
	connections[c] = struct{}{}
	mu.Unlock()
	release = func() {
		mu.Lock()
		delete(connections, c)
		mu.Unlock()
		cancel()
	}

	// Access lost since the request began, but before it was tracked
	db := database.GetInstance()
	if now, err := db.GetSpace(space.Id); err == nil && now != nil {
		c.recheck(now)
	}
	if now, err := db.GetUser(user.Id); err == nil && now != nil && (!now.Active || now.IsDeleted) {
		c.close()
	}
	if ctx.Err() != nil {
		release()
		return r, nil, false
	}
	return r.WithContext(ctx), release, true
}

// SpaceChanged closes the connections to a space of those who have lost their
// access to it, after a change of its owner or shares or its deletion. It
// doesn't wait.
func SpaceChanged(spaceId string) {
	open := matching(func(c *connection) bool { return c.spaceId == spaceId })
	if len(open) == 0 {
		return
	}
	go func() {
		if space, err := database.GetInstance().GetSpace(spaceId); err == nil && space != nil {
			for _, c := range open {
				c.recheck(space)
			}
		}
	}()
}

// UserChanged closes all the connections of a user who has been deactivated or
// deleted. It doesn't wait.
func UserChanged(userId string) {
	open := matching(func(c *connection) bool { return c.userId == userId })
	if len(open) == 0 {
		return
	}
	go func() {
		user, err := database.GetInstance().GetUser(userId)
		if err == nil && user != nil && (!user.Active || user.IsDeleted) {
			for _, c := range open {
				c.close()
			}
		}
	}()
}

func matching(match func(*connection) bool) []*connection {
	mu.Lock()
	defer mu.Unlock()
	var found []*connection
	for c := range connections {
		if match(c) {
			found = append(found, c)
		}
	}
	return found
}

// recheck closes the connection if its user is no longer to the space what
// they were, or the space was deleted, and the check it was opened with now
// refuses them.
func (c *connection) recheck(space *model.Space) {
	now := standingOf(c.userId, space)
	mu.Lock()
	same := now == c.standing
	mu.Unlock()
	if same && !space.IsDeleted {
		return
	}

	user, err := database.GetInstance().GetUser(c.userId)
	if err != nil || user == nil {
		return // can't say, so left for the next recheck
	}
	if !c.check(user, space) {
		c.close()
		return
	}
	mu.Lock()
	c.standing = now
	mu.Unlock()
}

func (c *connection) close() {
	log.Info("closing connection to space, the user no longer has access", "space_id", c.spaceId, "user_id", c.userId)
	c.cancel()
}
