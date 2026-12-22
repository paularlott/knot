package model

import (
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/log"
)

// Permissions
const (
	PermissionManageUsers               = iota // Can Manage Users
	PermissionManageTemplates                  // Can Manage Templates
	PermissionManageSpaces                     // Can Manage Spaces
	PermissionManageVolumes                    // Can Manage Volumes
	PermissionManageGroups                     // Can Manage Groups
	PermissionManageRoles                      // Can Manage Roles
	PermissionManageVariables                  // Can Manage Variables
	PermissionUseSpaces                        // Can Use Spaces
	PermissionUseTunnels                       // Can Use Tunnels
	PermissionViewAuditLogs                    // Can View Audit Logs
	PermissionTransferSpaces                   // Can Transfer Spaces
	PermissionShareSpaces                      // Can Share Spaces
	PermissionClusterInfo                      // Can View Cluster Info
	PermissionUseVNC                           // Can use VNC
	PermissionUseWebTerminal                   // Can use the web terminal
	PermissionUseSSH                           // Can use ssh connections
	PermissionUseCodeServer                    // Can use code-server
	PermissionUseVSCodeTunnel                  // Can use VSCode Tunnel
	PermissionUseLogs                          // Can use the log window
	PermissionRunCommands                      // Can run commands in spaces
	PermissionCopyFiles                        // Can copy files to/from spaces
	PermissionUseMCPServer                     // Can use MCP server
	PermissionUseWebAssistant                  // Can use web-based AI assistant
	PermissionManageScripts                    // Can Manage System/Global Scripts
	PermissionExecuteScripts                   // Can Execute System/Global Scripts
	PermissionManageOwnScripts                 // Can Manage Own Scripts
	PermissionExecuteOwnScripts                // Can Execute Own Scripts
	PermissionManageGlobalSkills               // Can Manage Global Skills
	PermissionManageOwnSkills                  // Can Manage Own Skills
	PermissionSetSpaceDependencies             // Can configure space dependencies in the UI
	PermissionUseSpaceStartupScript            // Can configure user startup script in the space form UI
	PermissionDownloadAuditLogs                // Can Download Audit Logs
	PermissionManageStackDefinitions           // Can create/edit/delete global (system) stack definitions
	PermissionManageOwnStackDefinitions        // Can create/edit/delete personal stack definitions
	PermissionUseStackDefinitions              // Can create instances from stack definitions
	PermissionUseMethods                       // Can use shared space methods
	PermissionUsePools                         // Can use space pools
	PermissionManageEvents                     // Can Manage Own Event Sinks
	PermissionManageGlobalEvents               // Can Manage Global Event Sinks
	PermissionManageGlobalSlashCommands        // Can Manage Global Slash Commands
	PermissionManageOwnSlashCommands           // Can Manage Own Slash Commands
	PermissionManageMCPServers                 // Can Manage MCP Servers
	// PermissionUseLogSinks is enforced only by Knot Pro (spaces registering
	// as log sinks); the constant exists in both editions so the permission
	// ids stay aligned, but Core never grants or checks it.
	PermissionUseLogSinks // Can register a space as a log sink receiving own space logs
	// PermissionEditSpaceJobs gates editing job definitions (and the runner
	// toggle) on the user's own spaces; viewing them is always allowed.
	PermissionEditSpaceJobs // Can edit the scheduled jobs of own spaces
	PermissionViewPlugins   // Can View the plugins inventory
	// PermissionLinkUsers gates granting one user the ability to become
	// another (user manager): the linked accounts join its become-list
	// and its profile menu offers them. One way only. This is
	// impersonation-grade: whoever holds it can link to any account —
	// administrators included — and act as it fully. It is not part of the
	// Admin role, so it is only ever granted deliberately, through a role
	// made for it; links already made keep working without it.
	PermissionLinkUsers // Can link user accounts for fast user switching
	PermissionUseFiles  // Can use file storage: own buckets and buckets shared with them
	// PermissionManageFiles grants full access to every bucket, including
	// transferring a bucket to another owner.
	PermissionManageFiles // Can manage all file storage buckets
	// PermissionShareBuckets lets an owner share their buckets with users,
	// groups or everyone; PermissionTransferBuckets lets an owner give
	// their buckets to another user.
	PermissionShareBuckets    // Can share own buckets
	PermissionTransferBuckets // Can transfer own buckets to another user
	// PermissionBackup lets a user back up everything the server holds, every
	// user's files and credentials included, and restore it. It is root
	// equivalent and is not part of the Admin role: a new server gets a
	// Backup User role carrying it, which its first user is given.
	PermissionBackup // Can back up and restore the server
	// PermissionUseUserSecrets is enforced only by Knot Pro (resolving the
	// user's own 1Password secrets at runtime); the constant exists in both
	// editions so the permission ids stay aligned.
	PermissionUseUserSecrets // Can store a 1Password token and read own secrets
	// PermissionRunAIScripts lets the AI assistant (web chat or an MCP
	// client) write and run its own scripts against the API as the user,
	// through the run_script tool. The script can do no more than the
	// user's other permissions allow; write mode needs their approval. It is
	// not part of the Admin role: an administrator's scripts could change
	// anything on the server, so it is only ever granted deliberately,
	// through a role made for it.
	PermissionRunAIScripts // Can run scripts the AI assistant writes
)

type PermissionName struct {
	Id          int    `json:"id" msgpack:"id"`
	Group       string `json:"group" msgpack:"group"`
	Name        string `json:"name" msgpack:"name"`
	Description string `json:"description" msgpack:"description"`
}

// permissionKeys maps each built-in permission constant to its stable
// snake_case key — the machine identifier plugins check
// (user.has_permission("manage_spaces")). Display names are for humans and
// may be reworded; keys never change. The keysComplete test fails when a
// new permission ships without a key.
// PermissionKey returns the stable snake_case key for a built-in
// permission id, or "" when unknown.
func PermissionKey(id uint16) string {
	return permissionKeys[id]
}

var permissionKeys = map[uint16]string{
	PermissionClusterInfo:               "cluster_info",
	PermissionCopyFiles:                 "copy_files",
	PermissionDownloadAuditLogs:         "download_audit_logs",
	PermissionEditSpaceJobs:             "edit_space_jobs",
	PermissionExecuteOwnScripts:         "execute_own_scripts",
	PermissionExecuteScripts:            "execute_scripts",
	PermissionManageEvents:              "manage_events",
	PermissionManageGlobalEvents:        "manage_global_events",
	PermissionManageGlobalSkills:        "manage_global_skills",
	PermissionManageGlobalSlashCommands: "manage_global_slash_commands",
	PermissionManageGroups:              "manage_groups",
	PermissionManageMCPServers:          "manage_mcp_servers",
	PermissionManageOwnScripts:          "manage_own_scripts",
	PermissionManageOwnSkills:           "manage_own_skills",
	PermissionManageOwnSlashCommands:    "manage_own_slash_commands",
	PermissionManageOwnStackDefinitions: "manage_own_stack_definitions",
	PermissionManageRoles:               "manage_roles",
	PermissionManageScripts:             "manage_scripts",
	PermissionManageSpaces:              "manage_spaces",
	PermissionManageStackDefinitions:    "manage_stack_definitions",
	PermissionManageTemplates:           "manage_templates",
	PermissionManageUsers:               "manage_users",
	PermissionManageVariables:           "manage_variables",
	PermissionManageVolumes:             "manage_volumes",
	PermissionLinkUsers:                 "link_users",
	PermissionUseFiles:                  "use_files",
	PermissionManageFiles:               "manage_files",
	PermissionShareBuckets:              "share_buckets",
	PermissionTransferBuckets:           "transfer_buckets",
	PermissionBackup:                    "backup_server",
	PermissionRunCommands:               "run_commands",
	PermissionSetSpaceDependencies:      "set_space_dependencies",
	PermissionShareSpaces:               "share_spaces",
	PermissionTransferSpaces:            "transfer_spaces",
	PermissionUseCodeServer:             "use_code_server",
	PermissionUseLogSinks:               "use_log_sinks",
	PermissionUseUserSecrets:            "use_user_secrets",
	PermissionRunAIScripts:              "run_ai_scripts",
	PermissionUseLogs:                   "use_logs",
	PermissionUseMCPServer:              "use_mcp_server",
	PermissionUseMethods:                "use_methods",
	PermissionUsePools:                  "use_pools",
	PermissionUseSSH:                    "use_ssh",
	PermissionUseSpaceStartupScript:     "use_space_startup_script",
	PermissionUseSpaces:                 "use_spaces",
	PermissionUseStackDefinitions:       "use_stack_definitions",
	PermissionUseTunnels:                "use_tunnels",
	PermissionUseVNC:                    "use_vnc",
	PermissionUseVSCodeTunnel:           "use_vs_code_tunnel",
	PermissionUseWebAssistant:           "use_web_assistant",
	PermissionUseWebTerminal:            "use_web_terminal",
	PermissionViewAuditLogs:             "view_audit_logs",
	PermissionViewPlugins:               "view_plugins",
}

// PermissionGroupFileStorage is the group of the file storage permissions, which are only
// offered when file storage is turned on.
const PermissionGroupFileStorage = "File Storage"

var PermissionNames = []PermissionName{
	{PermissionViewAuditLogs, "Audit", "View Audit Logs", "View the audit log of system activity."},
	{PermissionDownloadAuditLogs, "Audit", "Download Audit Logs", "Export audit log entries to a file."},

	{PermissionClusterInfo, "System", "View Cluster Info", "View cluster node and topology information."},
	{PermissionViewPlugins, "System", "View Plugins", "View the loaded plugins inventory."},
	{PermissionBackup, "System", "Backup Server", "Back up all of the server's data, including every user's files and credentials, and restore it. Equivalent to full access: not part of the Admin role."},

	{PermissionManageGroups, "User Management", "Manage Groups", "Create, edit, and delete user groups."},
	{PermissionManageRoles, "User Management", "Manage Roles", "Create, edit, and delete roles and their permissions."},
	{PermissionManageUsers, "User Management", "Manage Users", "Create, edit, and delete user accounts."},
	{PermissionLinkUsers, "User Management", "Link Users", "Grant one user the ability to switch into another account from the profile menu. Treat as impersonation-grade."},

	{PermissionManageSpaces, "Resource Management", "Manage Spaces", "Manage any space, including those owned by other users."},
	{PermissionManageTemplates, "Resource Management", "Manage Templates", "Create, edit, and delete space templates."},
	{PermissionManageVariables, "Resource Management", "Manage Variables", "Create, edit, and delete system variables."},
	{PermissionManageVolumes, "Resource Management", "Manage Volumes", "Create, edit, and delete volumes."},

	{PermissionUseFiles, PermissionGroupFileStorage, "Use File Storage", "Create and delete own buckets and manage their files."},
	{PermissionShareBuckets, PermissionGroupFileStorage, "Share Buckets", "Share own buckets with users, groups or everyone."},
	{PermissionTransferBuckets, PermissionGroupFileStorage, "Transfer Buckets", "Transfer own buckets to another user."},
	{PermissionManageFiles, PermissionGroupFileStorage, "Manage File Storage", "Full access to every bucket, including sharing and transferring any bucket."},

	{PermissionUseMCPServer, "AI Tools", "Use MCP Server", "Connect to the knot MCP server."},
	{PermissionUseWebAssistant, "AI Tools", "Use Web Assistant", "Use the built-in web AI assistant."},

	{PermissionManageScripts, "Scripting", "Manage System Scripts", "Create and edit system (global) scripts."},
	{PermissionExecuteScripts, "Scripting", "Execute System Scripts", "Run system (global) scripts."},
	{PermissionManageOwnScripts, "Scripting", "Manage Own Scripts", "Create and edit your own scripts."},
	{PermissionExecuteOwnScripts, "Scripting", "Execute Own Scripts", "Run your own scripts."},

	{PermissionManageEvents, "Events", "Manage Own Event Sinks", "Create and manage your own event sinks."},
	{PermissionManageGlobalEvents, "Events", "Manage Global Event Sinks", "Create and manage global event sinks."},

	{PermissionManageGlobalSkills, "Skills", "Manage Global Skills", "Create and edit global skills."},
	{PermissionManageOwnSkills, "Skills", "Manage Own Skills", "Create and edit your own skills."},

	{PermissionManageGlobalSlashCommands, "Slash Commands", "Manage Global Slash Commands", "Create and edit global slash commands."},
	{PermissionManageOwnSlashCommands, "Slash Commands", "Manage Own Slash Commands", "Create and edit your own slash commands."},

	{PermissionManageMCPServers, "AI Tools", "Manage MCP Servers", "List, switch off and delete other users' MCP servers. Everyone manages their own."},
	{PermissionRunAIScripts, "AI Tools", "Run AI Scripts", "Let the AI assistant write and run scripts against the API as you. Scripts that make changes need your approval."},

	{PermissionManageStackDefinitions, "Stacks", "Manage Global Stack Definitions", "Create, edit, and delete global (system) stack definitions."},
	{PermissionManageOwnStackDefinitions, "Stacks", "Manage Own Stack Definitions", "Create, edit, and delete personal stack definitions."},
	{PermissionUseStackDefinitions, "Stacks", "Use Stack Definitions", "Create spaces from stack definitions."},

	{PermissionUseMethods, "Methods", "Use Space Methods Shared by Others", "Call space methods shared by other users."},

	{PermissionUseTunnels, "Public Tunnels", "Use Tunnels", "Expose a local or space port as a public URL via a knot tunnel."},

	{PermissionUseSpaces, "Space Operations", "Use Spaces", "Create and run spaces."},
	{PermissionUsePools, "Space Operations", "Use Space Pools", "Create and run space pools."},
	{PermissionSetSpaceDependencies, "Space Operations", "Set Space Dependencies", "Configure dependencies between spaces."},
	{PermissionEditSpaceJobs, "Space Operations", "Edit Space Jobs", "Edit the scheduled jobs of your own spaces."},
	{PermissionUseSpaceStartupScript, "Space Operations", "Use User Startup Script", "Set a user startup script that runs when a space starts."},
	{PermissionShareSpaces, "Space Operations", "Share Spaces", "Share your spaces with other users."},
	{PermissionTransferSpaces, "Space Operations", "Transfer Spaces", "Transfer ownership of your spaces to another user."},
	{PermissionUseCodeServer, "Space Operations", "Use Code Server", "Open code-server in a space."},
	{PermissionUseLogs, "Space Operations", "View Logs", "View the log window for a space."},
	{PermissionUseSSH, "Space Operations", "Use SSH", "Connect to spaces over SSH."},
	{PermissionUseVNC, "Space Operations", "Use VNC", "Use the VNC graphical desktop in a space."},
	{PermissionUseVSCodeTunnel, "Space Operations", "Use VSCode Tunnel", "Connect to a space via a VS Code tunnel."},
	{PermissionUseWebTerminal, "Space Operations", "Use Web Terminal", "Use the web terminal in a space."},
	{PermissionRunCommands, "Space Operations", "Run Commands", "Execute commands inside a space."},
	{PermissionCopyFiles, "Space Operations", "Copy Files", "Copy files to and from a space."},
}

// Role
type Role struct {
	Id                string   `json:"role_id" db:"role_id,pk" msgpack:"role_id"`
	Name              string   `json:"name" db:"name" msgpack:"name"`
	Permissions       []uint16 `json:"permissions" db:"permissions,json" msgpack:"permissions"`
	PluginPermissions []string `json:"plugin_permissions" db:"plugin_permissions,json" msgpack:"plugin_permissions"`
	// ExternalName is the name an identity provider gives the role, if
	// it assigns it.
	ExternalName  string        `json:"external_name" db:"external_name" msgpack:"external_name"`
	IsDeleted     bool          `json:"is_deleted" db:"is_deleted" msgpack:"is_deleted"`
	CreatedUserId string        `json:"created_user_id" db:"created_user_id" msgpack:"created_user_id"`
	CreatedAt     time.Time     `json:"created_at" db:"created_at" msgpack:"created_at"`
	UpdatedUserId string        `json:"updated_user_id" db:"updated_user_id" msgpack:"updated_user_id"`
	UpdatedAt     hlc.Timestamp `json:"updated_at" db:"updated_at" msgpack:"updated_at"`
}

// Roles
const (
	RoleAdminUUID = "00000000-0000-0000-0000-000000000000"

	// BackupRoleName is the name of the role a new server creates for backups.
	BackupRoleName = "Backup User"
)

// IsBuiltinRole reports whether a role is built in: it can't be edited or
// deleted.
func IsBuiltinRole(id string) bool {
	return id == RoleAdminUUID
}

var (
	roleCacheMutex = sync.RWMutex{}
	roleCache      = make(map[string]*Role)
)

func SetRoleCache(roles []*Role) {
	logger := log.WithGroup("server")
	logger.Info("loading roles to cache")

	// Create the admin role
	adminTime := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	roleCache[RoleAdminUUID] = &Role{
		Id:   RoleAdminUUID,
		Name: "Admin",
		Permissions: []uint16{
			PermissionManageUsers,
			PermissionManageTemplates,
			PermissionManageSpaces,
			PermissionManageVolumes,
			PermissionManageGroups,
			PermissionManageRoles,
			PermissionManageVariables,
			PermissionUseSpaces,
			PermissionSetSpaceDependencies,
			PermissionEditSpaceJobs,
			PermissionUseSpaceStartupScript,
			PermissionUseTunnels,
			PermissionViewAuditLogs,
			PermissionDownloadAuditLogs,
			PermissionTransferSpaces,
			PermissionShareSpaces,
			PermissionClusterInfo,
			PermissionViewPlugins,
			PermissionUseVNC,
			PermissionUseWebTerminal,
			PermissionUseSSH,
			PermissionUseCodeServer,
			PermissionUseVSCodeTunnel,
			PermissionUseLogs,
			PermissionRunCommands,
			PermissionCopyFiles,
			PermissionUseMCPServer,
			PermissionUseWebAssistant,
			PermissionManageScripts,
			PermissionExecuteScripts,
			PermissionManageOwnScripts,
			PermissionExecuteOwnScripts,
			PermissionManageGlobalSkills,
			PermissionManageOwnSkills,
			PermissionManageGlobalSlashCommands,
			PermissionManageOwnSlashCommands,
			PermissionManageMCPServers,
			PermissionManageStackDefinitions,
			PermissionManageOwnStackDefinitions,
			PermissionUseStackDefinitions,
			PermissionUseMethods,
			PermissionUsePools,
			PermissionManageEvents,
			PermissionManageGlobalEvents,
			PermissionUseFiles,
			PermissionManageFiles,
			PermissionShareBuckets,
			PermissionTransferBuckets,
		},
		CreatedAt: adminTime,
		UpdatedAt: hlc.Timestamp(0),
	}

	roleCacheMutex.Lock()
	defer roleCacheMutex.Unlock()

	for _, role := range roles {
		roleCache[role.Id] = role
	}
}

// GetRoleFromCache returns a role from the cache by id, or nil. Built-in roles
// (Admin) exist only here, never in the database, so any lookup by id must
// consult this first.
func GetRoleFromCache(roleId string) *Role {
	roleCacheMutex.RLock()
	defer roleCacheMutex.RUnlock()

	return roleCache[roleId]
}

func GetRolesFromCache() []*Role {
	roleCacheMutex.RLock()
	defer roleCacheMutex.RUnlock()

	roles := make([]*Role, 0, len(roleCache))
	for _, role := range roleCache {
		roles = append(roles, role)
	}

	return roles
}

func DeleteRoleFromCache(roleId string) {
	roleCacheMutex.Lock()
	defer roleCacheMutex.Unlock()

	delete(roleCache, roleId)
}

func SaveRoleToCache(role *Role) {
	roleCacheMutex.Lock()
	defer roleCacheMutex.Unlock()

	roleCache[role.Id] = role
}

func NewRole(name string, permissions []uint16, userId string) *Role {
	id, err := uuid.NewV7()
	if err != nil {
		log.Fatal(err.Error())
	}

	role := &Role{
		Id:            id.String(),
		Name:          name,
		Permissions:   permissions,
		CreatedUserId: userId,
		CreatedAt:     time.Now().UTC(),
		UpdatedUserId: userId,
		UpdatedAt:     hlc.Now(),
	}

	return role
}

func RoleExists(roleId string) bool {
	_, ok := roleCache[roleId]
	return ok
}

// RoleName resolves a role id to its cached name, falling back to the id for
// unknown roles (e.g. audit entries emitted before the cache was warm).
func RoleName(roleId string) string {
	if role, ok := roleCache[roleId]; ok {
		return role.Name
	}
	return roleId
}

// RoleNames resolves role ids to cached names for audit properties.
func RoleNames(roleIds []string) []string {
	names := make([]string, 0, len(roleIds))
	for _, id := range roleIds {
		names = append(names, RoleName(id))
	}
	return names
}

// GetUserPermissions returns all permission integers for a user (resolves from roles)
func GetUserPermissions(user *User) []uint16 {
	permissions := make(map[uint16]bool)
	for _, role := range user.Roles {
		if r, ok := roleCache[role]; ok {
			for _, p := range r.Permissions {
				permissions[p] = true
			}
		}
	}
	result := make([]uint16, 0, len(permissions))
	for p := range permissions {
		result = append(result, p)
	}
	return result
}
