package web

import (
	"net/http"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
)

func checkPermissionUseManageSpaces(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(model.PermissionManageSpaces) && !user.HasPermission(model.PermissionUseSpaces) {
			showPageForbidden(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// checkAdmin requires the authenticated user to be an admin.
func checkAdmin(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.IsAdmin() {
			showPageForbidden(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func checkPermission(next http.HandlerFunc, permission uint16) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(permission) {
			showPageForbidden(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// checkFilesPage admits users who can own buckets or have one shared with
// them; the page is no use to anyone else.
func checkFilesPage(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !filestore.CanUseFilesPage(filestore.Get(), user) {
			showPageForbidden(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func checkPermissionManageVariables(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return checkPermission(next, model.PermissionManageVariables)
}

func checkPermissionManageVolumes(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return checkPermission(next, model.PermissionManageVolumes)
}

func checkPermissionUseTunnels(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionUseTunnels)
}

func checkPermissionViewAuditLogs(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionViewAuditLogs)
}

func checkPermissionManageUsers(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionManageUsers)
}

func checkPermissionManageGroups(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionManageGroups)
}

func checkPermissionManageRoles(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionManageRoles)
}

func checkPermissionViewClusterInfo(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionClusterInfo)
}

func checkPermissionManageScripts(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(model.PermissionManageScripts) && !user.HasPermission(model.PermissionManageOwnScripts) {
			showPageForbidden(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func checkPermissionManageEvents(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(model.PermissionManageEvents) && !user.HasPermission(model.PermissionManageGlobalEvents) {
			showPageForbidden(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func checkPermissionManageSkills(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(model.PermissionManageGlobalSkills) && !user.HasPermission(model.PermissionManageOwnSkills) {
			showPageForbidden(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func checkPermissionManageSlashCommands(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(model.PermissionManageGlobalSlashCommands) && !user.HasPermission(model.PermissionManageOwnSlashCommands) {
			showPageForbidden(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func checkPermissionManageMCPServers(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return checkPermission(next, model.PermissionManageMCPServers)
}

func checkPermissionStacks(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(model.PermissionManageStackDefinitions) &&
			!user.HasPermission(model.PermissionManageOwnStackDefinitions) &&
			!user.HasPermission(model.PermissionUseStackDefinitions) {
			showPageForbidden(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// denyFraming stops another site's page from showing this one in a frame, where
// it could trick the visitor into clicking its approve button.
func denyFraming(w http.ResponseWriter) {
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
}
