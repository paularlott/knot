package service

import (
	"errors"
	"fmt"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// ResolveScriptByName resolves a script by name with user override support
// First checks user scripts, then falls back to global scripts
// Returns nil if script not found, deleted, inactive, or not valid for current zone
// Supports zone-specific overrides - returns the best match for the current zone
func ResolveScriptByName(name string, userId string) (*model.Script, error) {
	db := database.GetInstance()
	cfg := config.GetServerConfig()

	// Try user script first
	if userId != "" {
		scripts, err := db.GetScriptsByNameAndUser(name, userId)
		if err == nil {
			// Filter by zone and return first valid match
			for _, script := range scripts {
				if !script.IsDeleted && script.Active && script.IsValidForZone(cfg.Zone) {
					return script, nil
				}
			}
		}
	}

	// Fall back to global script
	scripts, err := db.GetScriptsByName(name)
	if err != nil {
		return nil, fmt.Errorf("script not found")
	}

	// Filter by zone and return first valid match
	for _, script := range scripts {
		if script.IsDeleted || !script.Active {
			continue
		}

		if !script.IsValidForZone(cfg.Zone) {
			continue
		}

		return script, nil
	}

	return nil, fmt.Errorf("script not found")
}

// ErrStartupScriptDenied is returned when a startup script is set that the
// space's owner, or the user setting it, may not run.
var ErrStartupScriptDenied = errors.New("no permission to use this startup script")

// CanUserUseScriptId reports whether a user may run the script with the given
// ID. No script, or one that no longer exists, is not refused: there is
// nothing to run.
func CanUserUseScriptId(user *model.User, scriptId string) bool {
	if scriptId == "" {
		return true
	}
	script, err := database.GetInstance().GetScript(scriptId)
	if err != nil || script == nil || script.IsDeleted {
		return true
	}
	return CanUserExecuteScript(user, script)
}

// CanUserExecuteScript checks if a user has permission to execute a script
func CanUserExecuteScript(user *model.User, script *model.Script) bool {
	if script.IsUserScript() {
		// User script: only the owner can execute their own scripts
		// Admins with ManageScripts can also execute user scripts for management purposes
		if script.UserId == user.Id {
			return user.HasPermission(model.PermissionExecuteOwnScripts)
		}
		// Non-owners cannot execute other users' scripts
		return false
	}

	// Global script: need ExecuteScripts permission
	if !user.HasPermission(model.PermissionExecuteScripts) {
		return false
	}

	// Check group membership for non-admin users
	if !user.HasPermission(model.PermissionManageScripts) {
		if len(script.Groups) > 0 && !user.HasAnyGroup(&script.Groups) {
			return false
		}
	}

	return true
}
