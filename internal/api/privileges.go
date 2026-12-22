package api

import (
	"fmt"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// Nobody can grant what they don't hold. Only the Admin role is above the
// rule: an admin may give out any role, including the ones the Admin role
// leaves out, such as Backup Server.

// permissionName names a permission for an error message.
func permissionName(id uint16) string {
	for _, p := range model.PermissionNames {
		if uint16(p.Id) == id {
			return p.Name
		}
	}
	return fmt.Sprintf("%d", id)
}

// missingPermission returns the first of the permissions the user doesn't
// hold, by name, or "" when they hold them all.
func missingPermission(user *model.User, permissions []uint16, pluginPermissions []string) string {
	if user.IsAdmin() {
		return ""
	}
	for _, p := range permissions {
		if !user.HasPermission(p) {
			return permissionName(p)
		}
	}
	for _, p := range pluginPermissions {
		if !user.HasPluginPermission(p) {
			return p
		}
	}
	return ""
}

// checkRoleGrant returns an error when the roles include one the user may
// not give out: the Admin role, or one with a permission they lack.
func checkRoleGrant(user *model.User, roleIds []string) error {
	if user.IsAdmin() {
		return nil
	}
	for _, id := range roleIds {
		if id == model.RoleAdminUUID {
			return fmt.Errorf("only an admin can give the Admin role")
		}
		role := model.GetRoleFromCache(id)
		if role == nil {
			continue
		}
		if missing := missingPermission(user, role.Permissions, role.PluginPermissions); missing != "" {
			return fmt.Errorf("cannot give the role %s: you don't have its permission %s", role.Name, missing)
		}
	}
	return nil
}

// canControlAccount reports whether the user may take actions that would let
// them sign in as target, or shut target out: always on their own account,
// otherwise only when they hold everything target does.
func canControlAccount(user, target *model.User) bool {
	if user.Id == target.Id || user.IsAdmin() {
		return true
	}
	return !target.IsAdmin() && missingPermission(user, model.GetUserPermissions(target), target.GrantedPluginPermissions()) == ""
}

const accountControlDenied = "This user has permissions you don't have, so only an admin can do this"

// addedTo returns the items of updated that existing lacks.
func addedTo[T comparable](existing, updated []T) []T {
	had := make(map[T]bool, len(existing))
	for _, item := range existing {
		had[item] = true
	}
	var added []T
	for _, item := range updated {
		if !had[item] {
			added = append(added, item)
		}
	}
	return added
}

// existingRoles drops the roles that are no longer in the system.
func existingRoles(roleIds []string) []string {
	roles := []string{}
	for _, id := range roleIds {
		if model.RoleExists(id) {
			roles = append(roles, id)
		}
	}
	return roles
}

// checkStartupScript returns an error when a script about to be set as a
// startup script can't be run by the space's owner, or by the user setting
// it, who could otherwise read it in the space. Someone who manages scripts
// can read them all.
func checkStartupScript(scriptId string, owner, user *model.User) error {
	if !service.CanUserUseScriptId(owner, scriptId) ||
		(user.Id != owner.Id && !user.HasPermission(model.PermissionManageScripts) && !service.CanUserUseScriptId(user, scriptId)) {
		return service.ErrStartupScriptDenied
	}
	return nil
}
