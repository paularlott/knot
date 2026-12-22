package agent_server

import (
	"slices"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// SSHKeyShares returns the people a space is shared with whose SSH keys its
// agent is given. Those deactivated or deleted can't use knot, so have none.
func SSHKeyShares(space *model.Space) []*model.User {
	db := database.GetInstance()
	var users []*model.User
	for _, userId := range space.SharedUserIds() {
		if userId == space.UserId {
			continue
		}
		if user, err := db.GetUser(userId); err == nil && user != nil && user.Active && !user.IsDeleted {
			users = append(users, user)
		}
	}
	return users
}

// SSHKeyOwner returns a space's owner, without their SSH keys if they are
// deactivated or deleted, as its agent isn't given those.
func SSHKeyOwner(space *model.Space) (*model.User, error) {
	owner, err := database.GetInstance().GetUser(space.UserId)
	if err != nil {
		return nil, err
	}
	if !owner.Active || owner.IsDeleted {
		owner.SSHPublicKey, owner.SSHPrivateKey, owner.GitHubUsername = "", "", ""
	}
	return owner, nil
}

// SSHKeySources returns all that decides the SSH keys a space's agent is
// given: who owns it, who it is shared with, and their keys.
func SSHKeySources(space *model.Space) []string {
	sources := []string{space.UserId}
	if owner, err := SSHKeyOwner(space); err == nil {
		sources = append(sources, owner.SSHPublicKey, owner.SSHPrivateKey, owner.GitHubUsername)
	}
	for _, user := range SSHKeyShares(space) {
		sources = append(sources, user.Id, user.SSHPublicKey, user.GitHubUsername)
	}
	return sources
}

// refreshSSHKeys sends the agent its SSH keys if they aren't those it was last
// sent, as after a change made on another server, or one it missed.
func (s *Session) refreshSSHKeys(space *model.Space) {
	if s.SSHPort == 0 || !s.SSHKeysMux.TryLock() { // locked: being sent now
		return
	}
	changed := !slices.Equal(s.SSHKeySources, SSHKeySources(space))
	s.SSHKeysMux.Unlock()
	if !changed {
		return
	}
	if owner, err := SSHKeyOwner(space); err == nil {
		go service.GetUserService().UpdateSpaceSSHKeys(space, owner)
	}
}
