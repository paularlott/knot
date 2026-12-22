package service

import (
	"strings"
	"sync"
	"time"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/hostlabel"
)

// dottedUserRefresh is the least time between reads of all the users, so
// requests for hosts of unknown users can't cause one each.
const dottedUserRefresh = 5 * time.Second

// dottedUsers are the ids of the users with a dot in their username, by the
// form a host's label holds it in.
var dottedUsers struct {
	mu   sync.Mutex
	ids  map[string][]string
	read time.Time
}

// ResolveWebHostUser finds the owner a web host's user part names: by
// username, or by the form a username with a dot takes there (see
// hostlabel.UserPart). Nil when none.
func ResolveWebHostUser(part string) *model.User {
	db := database.GetInstance()
	part = strings.ToLower(part)
	if !hostlabel.DottedUser(part) {
		user, err := db.GetUserByUsername(part)
		if err != nil {
			return nil
		}
		return user
	}

	find := func(ids []string) *model.User {
		// Two usernames that share a form are told apart by neither.
		if len(ids) != 1 {
			return nil
		}
		user, err := db.GetUser(ids[0])
		if err != nil || user == nil || user.IsDeleted || hostlabel.UserPart(user.Username) != part {
			return nil
		}
		return user
	}

	dottedUsers.mu.Lock()
	ids := dottedUsers.ids[part]
	dottedUsers.mu.Unlock()
	if user := find(ids); user != nil {
		return user
	}

	dottedUsers.mu.Lock()
	if time.Since(dottedUsers.read) >= dottedUserRefresh {
		dottedUsers.read = time.Now()
		if users, err := db.GetUsers(); err == nil {
			dottedUsers.ids = map[string][]string{}
			for _, u := range users {
				if !u.IsDeleted && strings.Contains(u.Username, ".") {
					p := hostlabel.UserPart(u.Username)
					dottedUsers.ids[p] = append(dottedUsers.ids[p], u.Id)
				}
			}
		}
	}
	ids = dottedUsers.ids[part]
	dottedUsers.mu.Unlock()
	return find(ids)
}

// ResolveWebHostName finds the space a web host's name part routes to for a
// user: a space or alt name of theirs or shared with them, or a member of
// their pool, by name, or by its shortened form when the whole host would
// be longer than DNS allows (see hostlabel). Nil when none.
func ResolveWebHostName(userId, part string) *model.Space {
	db := database.GetInstance()
	if space, err := db.GetSpaceByName(userId, part); err == nil && space != nil {
		return space
	}
	if space := GetPoolService().PickMemberForRouting(part, userId); space != nil {
		return space
	}
	if !hostlabel.Shortened(part) {
		return nil
	}

	if spaces, err := db.GetSpacesForUser(userId); err == nil {
		for _, s := range spaces {
			if s.IsDeleted || (s.UserId != userId && !s.IsSharedWith(userId)) {
				continue
			}
			if hostlabel.Matches(part, s.Name) {
				return s
			}
			for _, alt := range s.AltNames {
				if hostlabel.Matches(part, alt.Name) {
					return s
				}
			}
		}
	}
	if pools, err := db.GetPoolDefinitions(); err == nil {
		for _, p := range pools {
			if p.IsDeleted || p.CreatedUserId != userId || !hostlabel.Matches(part, p.Name) {
				continue
			}
			if space := GetPoolService().PickMemberForRouting(p.Name, userId); space != nil {
				return space
			}
		}
	}
	return nil
}
