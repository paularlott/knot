package api

import (
	"net/http"

	"github.com/paularlott/knot/internal/api/api_utils"

	"github.com/paularlott/knot/internal/authratelimit"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/oauth2"
	"github.com/paularlott/knot/internal/plugins"
	"github.com/paularlott/knot/internal/util/rest"
)

func ApiRoutes(router *http.ServeMux) {
	// Core
	router.HandleFunc("GET /api/ping", middleware.ApiAuth(HandlePing))
	router.HandleFunc("GET /api/server-info", middleware.ApiAuth(HandleGetServerInfo))
	router.HandleFunc("GET /api/forward-target", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleForwardTargetCheck)))
	router.HandleFunc("GET /api/search", middleware.ApiAuth(HandleSearch))
	router.HandleFunc("POST /api/auth/logout", middleware.ApiAuth(HandleLogout))

	// Users
	router.HandleFunc("GET /api/users", middleware.ApiAuth(middleware.ApiPermissionManageUsersOrSpaces(HandleGetUsers)))
	router.HandleFunc("POST /api/users", middleware.ApiAuth(middleware.ApiPermissionManageUsers(HandleCreateUser)))
	router.HandleFunc("GET /api/users/whoami", middleware.ApiAuth(HandleWhoAmI))
	router.HandleFunc("PUT /api/users/whoami/ssh-public-key", middleware.ApiAuth(HandleUpdateOwnSSHPublicKey))
	router.HandleFunc("PUT /api/users/whoami/ssh-private-key", middleware.ApiAuth(HandleUpdateOwnSSHPrivateKey))
	router.HandleFunc("GET /api/users/preferences/nav", middleware.ApiAuth(HandleGetOwnNavPreferences))
	router.HandleFunc("PUT /api/users/preferences/nav", middleware.ApiAuth(HandleUpdateOwnNavPreferences))
	router.HandleFunc("GET /api/users/{user_id}", middleware.ApiAuth(middleware.ApiPermissionManageUsersOrSelf(HandleGetUser)))
	router.HandleFunc("PUT /api/users/{user_id}", middleware.ApiAuth(middleware.ApiPermissionManageUsersOrSelf(HandleUpdateUser)))
	router.HandleFunc("DELETE /api/users/{user_id}", middleware.ApiAuth(middleware.ApiPermissionManageUsersOrSelf(HandleDeleteUser)))
	router.HandleFunc("GET /api/users/{user_id}/quota", middleware.ApiAuth(middleware.ApiPermissionManageUsersOrSelf(HandleGetUserQuota)))
	router.HandleFunc("GET /api/users/{user_id}/permissions", middleware.ApiAuth(middleware.ApiPermissionManageUsersOrSelf(HandleGetUserPermissions)))
	router.HandleFunc("GET /api/users/{user_id}/has-permission", middleware.ApiAuth(middleware.ApiPermissionManageUsersOrSelf(HandleGetUserHasPermission)))
	router.HandleFunc("GET /api/users/{user_id}/passkeys", middleware.ApiAuth(middleware.ApiPermissionManageUsersOrSelf(HandleGetUserPasskeys)))
	router.HandleFunc("DELETE /api/users/{user_id}/passkeys/{passkey_id}", middleware.ApiAuth(middleware.ApiPermissionManageUsersOrSelf(HandleDeleteUserPasskey)))
	router.HandleFunc("POST /api/users/whoami/passkeys/begin", middleware.ApiAuth(HandlePasskeyRegisterBegin))
	router.HandleFunc("POST /api/users/whoami/passkeys/finish", middleware.ApiAuth(HandlePasskeyRegisterFinish))
	router.HandleFunc("PUT /api/users/{user_id}/linked-users/{linked_user_id}", middleware.ApiAuth(middleware.ApiPermissionLinkUsers(HandleLinkUser)))
	router.HandleFunc("DELETE /api/users/{user_id}/linked-users/{linked_user_id}", middleware.ApiAuth(middleware.ApiPermissionLinkUsers(HandleUnlinkUser)))

	// Groups
	router.HandleFunc("GET /api/groups", middleware.ApiAuth(HandleGetGroups))
	router.HandleFunc("POST /api/groups", middleware.ApiAuth(middleware.ApiPermissionManageGroups(HandleCreateGroup)))
	router.HandleFunc("PUT /api/groups/{group_id}", middleware.ApiAuth(middleware.ApiPermissionManageGroups(HandleUpdateGroup)))
	router.HandleFunc("DELETE /api/groups/{group_id}", middleware.ApiAuth(middleware.ApiPermissionManageGroups(HandleDeleteGroup)))
	router.HandleFunc("GET /api/groups/{group_id}", middleware.ApiAuth(middleware.ApiPermissionManageGroups(HandleGetGroup)))

	// Permissions
	router.HandleFunc("GET /api/permissions", middleware.ApiAuth(HandleGetPermissions))

	// Methods — scope enforcement is handled globally inside ApiAuth, so
	// scoped tokens can't reach any endpoint outside their allowed paths.
	router.HandleFunc("GET /api/methods", middleware.ApiAuth(HandleGetMethods))
	router.HandleFunc("POST /api/methods/call", middleware.ApiAuth(HandleCallMethod))

	// Icons
	router.HandleFunc("GET /api/icons", middleware.ApiAuth(HandleGetIcons))

	// Plugins — the inventory feeds the admin plugins page and the role
	// editor's plugin-permissions section, so it follows role management.
	// With no plugins loaded the endpoint does not exist; the role form
	// skips the section on a non-200.
	if plugins.GetRegistry().Present() {
		router.HandleFunc("GET /api/plugins", middleware.ApiAuth(middleware.ApiPermissionManageRoles(HandleGetPlugins)))
		router.HandleFunc("GET /api/plugins/field-handlers", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleGetPluginFieldHandlers)))
		router.HandleFunc("GET /api/plugins/field-handlers/{handler_id}", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleGetPluginFieldHandlerOptions)))
	}

	// Roles
	router.HandleFunc("GET /api/roles", middleware.ApiAuth(HandleGetRoles))
	router.HandleFunc("POST /api/roles", middleware.ApiAuth(middleware.ApiPermissionManageRoles(HandleCreateRole)))
	router.HandleFunc("PUT /api/roles/{role_id}", middleware.ApiAuth(middleware.ApiPermissionManageRoles(HandleUpdateRole)))
	router.HandleFunc("DELETE /api/roles/{role_id}", middleware.ApiAuth(middleware.ApiPermissionManageRoles(HandleDeleteRole)))
	router.HandleFunc("GET /api/roles/{role_id}", middleware.ApiAuth(middleware.ApiPermissionManageRoles(HandleGetRole)))

	// Sessions
	router.HandleFunc("GET /api/sessions", middleware.ApiAuth(HandleGetSessions))
	router.HandleFunc("DELETE /api/sessions/{session_id}", middleware.ApiAuth(HandleDeleteSessions))

	// File storage — every handler answers 503 when storage is disabled
	router.HandleFunc("GET /api/files/buckets", middleware.ApiAuth(api_utils.FileStorageAllowed(rest.Gzip(HandleGetFileBuckets))))
	router.HandleFunc("POST /api/files/buckets", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleCreateFileBucket)))
	router.HandleFunc("GET /api/files/buckets/{bucket}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleGetFileBucket)))
	router.HandleFunc("DELETE /api/files/buckets/{bucket}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleDeleteFileBucket)))
	router.HandleFunc("POST /api/files/buckets/{bucket}/share", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleShareFileBucket)))
	router.HandleFunc("POST /api/files/buckets/{bucket}/unshare", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleUnshareFileBucket)))
	router.HandleFunc("POST /api/files/buckets/{bucket}/transfer", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleTransferFileBucket)))
	router.HandleFunc("GET /api/files/usage", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleGetFileUsage)))
	router.HandleFunc("GET /api/backup/info", middleware.ApiAuth(middleware.ApiPermissionBackup(HandleGetBackupInfo)))
	router.HandleFunc("GET /api/backup/content/{sha}", middleware.ApiAuth(middleware.ApiPermissionBackup(HandleBackupContent)))
	router.HandleFunc("GET /api/backup/{kind}", middleware.ApiAuth(middleware.ApiPermissionBackup(rest.Gzip(HandleBackupKind))))
	router.HandleFunc("POST /api/backup/complete", middleware.ApiAuth(middleware.ApiPermissionBackup(HandleBackupComplete)))
	router.HandleFunc("POST /api/restore/content/missing", middleware.ApiAuth(middleware.ApiPermissionRestore(HandleRestoreContentMissing)))
	router.HandleFunc("PUT /api/restore/content/{sha}", middleware.ApiAuth(middleware.ApiPermissionRestore(HandleRestoreContent)))
	router.HandleFunc("POST /api/restore/complete", middleware.ApiAuth(middleware.ApiPermissionRestore(HandleRestoreComplete)))
	router.HandleFunc("POST /api/restore/{kind}", middleware.ApiAuth(middleware.ApiPermissionRestore(HandleRestoreKind)))
	router.HandleFunc("POST /api/files/fsck", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleFilesFsck)))
	router.HandleFunc("GET /api/files/share-targets", middleware.ApiAuth(api_utils.FileStorageAllowed(rest.Gzip(HandleGetFileShareTargets))))
	router.HandleFunc("GET /api/files/list/{bucket}", middleware.ApiAuth(api_utils.FileStorageAllowed(rest.Gzip(HandleListFileObjects))))
	router.HandleFunc("GET /api/files/changes/{bucket}", middleware.ApiAuth(api_utils.FileStorageAllowed(rest.Gzip(HandleListFileChanges))))
	router.HandleFunc("GET /api/files/objects/{bucket}/{key...}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleGetFileObject)))
	router.HandleFunc("PUT /api/files/objects/{bucket}/{key...}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandlePutFileObject)))
	router.HandleFunc("PATCH /api/files/objects/{bucket}/{key...}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandlePatchFileObject)))
	router.HandleFunc("GET /api/files/stat/{bucket}/{key...}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleStatFileObject)))
	router.HandleFunc("POST /api/files/copy", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleCopyFileObject)))
	router.HandleFunc("POST /api/files/uploads/{bucket}/{key...}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleStartFileUpload)))
	router.HandleFunc("PUT /api/files/uploads/{bucket}/{key...}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleUploadFilePart)))
	router.HandleFunc("GET /api/files/uploads/{bucket}/{key...}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleListFileUploadParts)))
	router.HandleFunc("DELETE /api/files/uploads/{bucket}/{key...}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleAbortFileUpload)))
	router.HandleFunc("POST /api/files/move", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleMoveFileObjects)))
	router.HandleFunc("POST /api/files/snapshot", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleSnapshotFileFolder)))
	router.HandleFunc("GET /api/files/snapshots/{bucket}", middleware.ApiAuth(api_utils.FileStorageAllowed(rest.Gzip(HandleListFileSnapshots))))
	router.HandleFunc("POST /api/files/snapshots/{bucket}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleTakeFileSnapshot)))
	router.HandleFunc("POST /api/files/snapshots/{bucket}/restore", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleRestoreFileSnapshot)))
	router.HandleFunc("DELETE /api/files/snapshots/{bucket}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleDeleteFileSnapshot)))
	router.HandleFunc("GET /api/files/snapshot-schedules/{bucket}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleListFileSnapshotSchedules)))
	router.HandleFunc("PUT /api/files/snapshot-schedules/{bucket}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleSetFileSnapshotSchedule)))
	router.HandleFunc("DELETE /api/files/snapshot-schedules/{bucket}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleDeleteFileSnapshotSchedule)))
	router.HandleFunc("DELETE /api/files/objects/{bucket}/{key...}", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleDeleteFileObject)))

	// Tokens
	router.HandleFunc("GET /api/tokens", middleware.ApiAuth(HandleGetTokens))
	router.HandleFunc("POST /api/tokens", middleware.ApiAuth(HandleCreateToken))
	router.HandleFunc("PUT /api/tokens/{token_id}", middleware.ApiAuth(HandleUpdateToken))
	router.HandleFunc("DELETE /api/tokens/{token_id}", middleware.ApiAuth(HandleDeleteToken))

	// Spaces
	router.HandleFunc("GET /api/spaces", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleGetSpaces)))
	router.HandleFunc("POST /api/spaces", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleCreateSpace)))
	router.HandleFunc("PUT /api/spaces/{space_id}", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleUpdateSpace)))
	router.HandleFunc("PUT /api/spaces/{space_id}/custom-field", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleSetSpaceCustomField)))
	router.HandleFunc("GET /api/spaces/{space_id}/custom-field/{field_name}", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleGetSpaceCustomField)))
	router.HandleFunc("DELETE /api/spaces/{space_id}", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleDeleteSpace)))
	router.HandleFunc("GET /api/spaces/{space_id}", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleGetSpace)))
	router.HandleFunc("GET /api/spaces/{space_id}/jobs", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleGetSpaceJobs)))
	router.HandleFunc("PUT /api/spaces/{space_id}/jobs", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleUpdateSpaceJobs)))
	router.HandleFunc("GET /api/spaces/{space_id}/usage/current", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleGetSpaceUsageCurrent)))
	router.HandleFunc("GET /api/spaces/{space_id}/usage/history", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleGetSpaceUsageHistory)))
	router.HandleFunc("POST /api/spaces/{space_id}/start", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleSpaceStart)))
	router.HandleFunc("POST /api/spaces/{space_id}/stop", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleSpaceStop)))
	router.HandleFunc("POST /api/spaces/{space_id}/restrict", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleRestrictSpace)))
	router.HandleFunc("GET /api/spaces/{space_id}/restrictions", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleGetSpaceRestrictions)))
	router.HandleFunc("DELETE /api/spaces/{space_id}/restrictions", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleClearSpaceRestrictions)))
	router.HandleFunc("POST /api/spaces/{space_id}/restart", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleSpaceRestart)))
	router.HandleFunc("POST /api/spaces/{user_id}/stop-for-user", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleSpaceStopUsersSpaces)))
	router.HandleFunc("POST /api/spaces/{space_id}/transfer", middleware.ApiAuth(middleware.ApiPermissionTransferSpaces(HandleSpaceTransfer)))
	router.HandleFunc("POST /api/spaces/{space_id}/share", middleware.ApiAuth(HandleSpaceAddShare))
	router.HandleFunc("DELETE /api/spaces/{space_id}/share", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleSpaceRemoveShare)))
	router.HandleFunc("POST /api/spaces/stacks/{stack_name}/start", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleStackStart)))
	router.HandleFunc("POST /api/spaces/stacks/{stack_name}/stop", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleStackStop)))
	router.HandleFunc("POST /api/spaces/stacks/{stack_name}/restart", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleStackRestart)))
	router.HandleFunc("DELETE /api/stacks/{stack_name}", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleStackDelete)))
	router.HandleFunc("GET /api/stacks/{stack_name}/exists", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleStackExists)))
	router.HandleFunc("POST /api/spaces/{space_id}/files/read", middleware.ApiAuth(middleware.ApiPermissionCopyFiles(HandleReadSpaceFile)))
	router.HandleFunc("POST /api/spaces/{space_id}/files/write", middleware.ApiAuth(middleware.ApiPermissionCopyFiles(HandleWriteSpaceFile)))
	router.HandleFunc("POST /api/spaces/{space_id}/files/grep", middleware.ApiAuth(middleware.ApiPermissionCopyFiles(HandleGrep)))
	router.HandleFunc("POST /api/spaces/{space_id}/files/find", middleware.ApiAuth(middleware.ApiPermissionCopyFiles(HandleFind)))
	router.HandleFunc("POST /api/spaces/{space_id}/files/sed", middleware.ApiAuth(middleware.ApiPermissionCopyFiles(HandleSed)))
	router.HandleFunc("POST /api/spaces/{space_id}/files/edit", middleware.ApiAuth(middleware.ApiPermissionCopyFiles(HandleEditFile)))
	router.HandleFunc("POST /api/spaces/{space_id}/files/delete", middleware.ApiAuth(middleware.ApiPermissionCopyFiles(HandleDeleteSpaceFile)))
	router.HandleFunc("POST /api/spaces/{space_id}/run-command", middleware.ApiAuth(middleware.ApiPermissionRunCommands(HandleRunCommand)))

	// Pools
	router.HandleFunc("GET /api/pools", middleware.ApiAuth(HandleGetPools))
	router.HandleFunc("POST /api/pools", middleware.ApiAuth(middleware.ApiPermissionUsePools(HandleCreatePool)))
	router.HandleFunc("GET /api/pools/{id_or_name}", middleware.ApiAuth(HandleGetPool))
	router.HandleFunc("PUT /api/pools/{id_or_name}", middleware.ApiAuth(middleware.ApiPermissionUsePools(HandleUpdatePool)))
	router.HandleFunc("DELETE /api/pools/{id_or_name}", middleware.ApiAuth(middleware.ApiPermissionUsePools(HandleDeletePool)))
	router.HandleFunc("POST /api/pools/{id_or_name}/size", middleware.ApiAuth(middleware.ApiPermissionUsePools(HandleSetPoolSize)))
	router.HandleFunc("POST /api/pools/{id_or_name}/start", middleware.ApiAuth(middleware.ApiPermissionUsePools(HandlePoolStart)))
	router.HandleFunc("POST /api/pools/{id_or_name}/stop", middleware.ApiAuth(middleware.ApiPermissionUsePools(HandlePoolStop)))
	router.HandleFunc("POST /api/pools/{id_or_name}/acquire", middleware.ApiAuth(middleware.ApiPermissionUsePools(HandlePoolAcquire)))
	router.HandleFunc("GET /api/pools/{id_or_name}/leases", middleware.ApiAuth(middleware.ApiPermissionUsePools(HandleGetPoolLeases)))
	router.HandleFunc("POST /api/spaces/{space_id_or_name}/lease/extend", middleware.ApiAuth(middleware.ApiPermissionUsePools(HandleSpaceLeaseExtend)))
	router.HandleFunc("DELETE /api/spaces/{space_id_or_name}/lease", middleware.ApiAuth(middleware.ApiPermissionUsePools(HandleSpaceLeaseRelease)))

	// Templates
	router.HandleFunc("GET /api/templates", middleware.ApiAuth(HandleGetTemplates))
	router.HandleFunc("GET /api/templates/{template_id}", middleware.ApiAuth(HandleGetTemplate))
	router.HandleFunc("GET /api/templates/{template_id}/nodes", middleware.ApiAuth(HandleGetTemplateNodes))
	router.HandleFunc("POST /api/templates/validate", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleValidateTemplate)))
	router.HandleFunc("POST /api/templates", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleCreateTemplate)))
	router.HandleFunc("PUT /api/templates/{template_id}", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleUpdateTemplate)))
	router.HandleFunc("DELETE /api/templates/{template_id}", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleDeleteTemplate)))
	router.HandleFunc("GET /api/templates/{template_id}/export", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleExportTemplate)))
	router.HandleFunc("POST /api/templates/import", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleImportTemplate)))

	// Template spec wizard (base image catalog + spec parse/build)
	router.HandleFunc("GET /api/base-images", middleware.ApiAuth(HandleGetBaseImages))
	router.HandleFunc("POST /api/base-images/refresh", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleRefreshBaseImages)))
	router.HandleFunc("GET /api/cloud-images", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleGetCloudImages)))
	router.HandleFunc("GET /api/capabilities", middleware.ApiAuth(HandleGetCapabilities))
	router.HandleFunc("POST /api/spec/parse", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleSpecParse)))
	router.HandleFunc("POST /api/spec/build", middleware.ApiAuth(middleware.ApiPermissionManageTemplates(HandleSpecBuild)))

	// Volumes
	router.HandleFunc("GET /api/volumes", middleware.ApiAuth(middleware.ApiPermissionManageVolumes(HandleGetVolumes)))
	router.HandleFunc("POST /api/volumes/validate", middleware.ApiAuth(middleware.ApiPermissionManageVolumes(HandleValidateVolume)))
	router.HandleFunc("POST /api/volumes", middleware.ApiAuth(middleware.ApiPermissionManageVolumes(HandleCreateVolume)))
	router.HandleFunc("GET /api/volumes/nodes", middleware.ApiAuth(middleware.ApiPermissionManageVolumes(HandleGetVolumeNodes)))
	router.HandleFunc("PUT /api/volumes/{volume_id}", middleware.ApiAuth(middleware.ApiPermissionManageVolumes(HandleUpdateVolume)))
	router.HandleFunc("DELETE /api/volumes/{volume_id}", middleware.ApiAuth(middleware.ApiPermissionManageVolumes(HandleDeleteVolume)))
	router.HandleFunc("GET /api/volumes/{volume_id}", middleware.ApiAuth(middleware.ApiPermissionManageVolumes(HandleGetVolume)))
	router.HandleFunc("POST /api/volumes/{volume_id}/start", middleware.ApiAuth(middleware.ApiPermissionManageVolumes(HandleVolumeStart)))
	router.HandleFunc("POST /api/volumes/{volume_id}/stop", middleware.ApiAuth(middleware.ApiPermissionManageVolumes(HandleVolumeStop)))

	// Template Variables
	router.HandleFunc("GET /api/templatevars", middleware.ApiAuth(middleware.ApiPermissionManageVariables(HandleGetTemplateVars)))
	router.HandleFunc("POST /api/templatevars", middleware.ApiAuth(middleware.ApiPermissionManageVariables(HandleCreateTemplateVar)))
	router.HandleFunc("PUT /api/templatevars/{templatevar_id}", middleware.ApiAuth(middleware.ApiPermissionManageVariables(HandleUpdateTemplateVar)))
	router.HandleFunc("DELETE /api/templatevars/{templatevar_id}", middleware.ApiAuth(middleware.ApiPermissionManageVariables(HandleDeleteTemplateVar)))
	router.HandleFunc("GET /api/templatevars/{templatevar_id}", middleware.ApiAuth(middleware.ApiPermissionManageVariables(HandleGetTemplateVar)))

	// Scripts
	router.HandleFunc("GET /api/scripts", middleware.ApiAuth(HandleGetScripts))
	router.HandleFunc("GET /api/scripts/libs.zip", middleware.ApiAuth(HandleGetScriptLibsZip))
	router.HandleFunc("GET /api/scripts/global", middleware.ApiAuth(HandleGetGlobalScripts))
	router.HandleFunc("GET /api/scripts/{script_id}", middleware.ApiAuth(HandleGetScript))
	router.HandleFunc("GET /api/scripts/name/{script_name}", middleware.ApiAuth(HandleGetScriptDetailsByName))
	router.HandleFunc("GET /api/scripts/name/{script_name}/{script_type}", middleware.ApiAuth(HandleGetScriptByName))
	router.HandleFunc("POST /api/scripts", middleware.ApiAuth(middleware.ApiPermissionManageScripts(HandleCreateScript)))
	router.HandleFunc("PUT /api/scripts/{script_id}", middleware.ApiAuth(middleware.ApiPermissionManageScripts(HandleUpdateScript)))
	router.HandleFunc("DELETE /api/scripts/{script_id}", middleware.ApiAuth(middleware.ApiPermissionManageScripts(HandleDeleteScript)))
	router.HandleFunc("POST /api/spaces/{space_id}/execute-script", middleware.ApiAuth(HandleExecuteScript))
	router.HandleFunc("GET /api/spaces/{space_id}/execute-script-stream", middleware.ApiAuth(HandleExecuteScriptStream))

	// Event Sinks
	router.HandleFunc("GET /api/event-sinks", middleware.ApiAuth(HandleGetEventSinks))
	router.HandleFunc("GET /api/event-sinks/{event_sink_id}", middleware.ApiAuth(HandleGetEventSink))
	router.HandleFunc("POST /api/event-sinks", middleware.ApiAuth(HandleCreateEventSink))
	router.HandleFunc("PUT /api/event-sinks/{event_sink_id}", middleware.ApiAuth(HandleUpdateEventSink))
	router.HandleFunc("DELETE /api/event-sinks/{event_sink_id}", middleware.ApiAuth(HandleDeleteEventSink))
	router.HandleFunc("POST /api/spaces/{space_id}/emit-event", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleEmitEvent)))
	router.HandleFunc("POST /api/events/emit", middleware.ApiAuth(middleware.ApiPermissionUseSpaces(HandleEmitUserEvent)))

	// Skills
	router.HandleFunc("GET /api/skill", middleware.ApiAuth(HandleGetSkills))
	router.HandleFunc("GET /api/skill/search", middleware.ApiAuth(HandleSearchSkills))
	router.HandleFunc("GET /api/skill/{skill_id}", middleware.ApiAuth(HandleGetSkill))
	router.HandleFunc("POST /api/skill", middleware.ApiAuth(HandleCreateSkill))
	router.HandleFunc("PUT /api/skill/{skill_id}", middleware.ApiAuth(HandleUpdateSkill))
	router.HandleFunc("DELETE /api/skill/{skill_id}", middleware.ApiAuth(HandleDeleteSkill))

	// Slash Commands
	router.HandleFunc("GET /api/command", middleware.ApiAuth(HandleGetCommands))
	router.HandleFunc("GET /api/command/{command_id}", middleware.ApiAuth(HandleGetCommand))
	router.HandleFunc("POST /api/command", middleware.ApiAuth(HandleCreateCommand))
	router.HandleFunc("PUT /api/command/{command_id}", middleware.ApiAuth(HandleUpdateCommand))
	router.HandleFunc("DELETE /api/command/{command_id}", middleware.ApiAuth(HandleDeleteCommand))

	// MCP Servers
	router.HandleFunc("GET /api/mcp-servers", middleware.ApiAuth(HandleGetMCPServers))
	router.HandleFunc("GET /api/mcp-servers/{mcp_server_id}", middleware.ApiAuth(HandleGetMCPServer))
	router.HandleFunc("POST /api/mcp-servers", middleware.ApiAuth(HandleCreateMCPServer))
	router.HandleFunc("PUT /api/mcp-servers/{mcp_server_id}", middleware.ApiAuth(HandleUpdateMCPServer))
	router.HandleFunc("DELETE /api/mcp-servers/{mcp_server_id}", middleware.ApiAuth(HandleDeleteMCPServer))
	router.HandleFunc("POST /api/mcp-servers/{mcp_server_id}/toggle-tool", middleware.ApiAuth(HandleToggleMCPServerTool))
	router.HandleFunc("GET /api/mcp-servers/{mcp_server_id}/tools", middleware.ApiAuth(HandleListMCPServerTools))
	router.HandleFunc("GET /api/mcp-servers/{mcp_server_id}/protocol", middleware.ApiAuth(HandleGetMCPServerProtocol))

	// Stack Definitions
	router.HandleFunc("GET /api/stack-definitions", middleware.ApiAuth(HandleGetStackDefinitions))
	router.HandleFunc("GET /api/stack-definitions/{stack_definition_id}", middleware.ApiAuth(HandleGetStackDefinition))
	router.HandleFunc("POST /api/stack-definitions/validate", middleware.ApiAuth(HandleValidateStackDefinition))
	router.HandleFunc("POST /api/stack-definitions", middleware.ApiAuth(HandleCreateStackDefinition))
	router.HandleFunc("PUT /api/stack-definitions/{stack_definition_id}", middleware.ApiAuth(HandleUpdateStackDefinition))
	router.HandleFunc("DELETE /api/stack-definitions/{stack_definition_id}", middleware.ApiAuth(HandleDeleteStackDefinition))

	// Tunnels
	router.HandleFunc("GET /api/tunnels", middleware.ApiAuth(middleware.ApiPermissionUseTunnels(HandleGetTunnels)))
	router.HandleFunc("GET /api/tunnels/server-info", middleware.ApiAuth(middleware.ApiPermissionUseTunnels(HandleGetTunnelServerInfo)))
	router.HandleFunc("DELETE /api/tunnels/{tunnel_name}", middleware.ApiAuth(middleware.ApiPermissionUseTunnels(HandleDeleteTunnel)))

	// Audit Logs
	router.HandleFunc("GET /api/audit-logs", middleware.ApiAuth(middleware.ApiPermissionViewAuditLogs(HandleGetAuditLogs)))
	router.HandleFunc("GET /api/audit-logs/export", middleware.ApiAuth(middleware.ApiPermissionDownloadAuditLogs(HandleExportAuditLogs)))

	// Cluster Information
	router.HandleFunc("GET /api/cluster-info", middleware.ApiAuth(middleware.ApiPermissionViewClusterInfo(HandleGetClusterInfo)))
	router.HandleFunc("DELETE /api/cluster-info/{node_id}", middleware.ApiAuth(HandleForgetServer)) // checks for an admin itself
	router.HandleFunc("GET /api/cluster/node", HandleGetClusterNode)

	// Server-Sent Events for real-time updates
	router.HandleFunc("GET /api/events", middleware.ApiAuth(api_utils.FileStorageAllowed(HandleSSE)))

	// Unauthenticated routes
	router.HandleFunc("POST /api/auth", HandleAuthorization)
	router.HandleFunc("POST /api/auth/web", HandleAuthorization)
	router.HandleFunc("GET /api/auth/using-totp", HandleUsingTotp)
	router.HandleFunc("POST /api/auth/passkey/begin", HandlePasskeyLoginBegin)
	router.HandleFunc("POST /api/auth/passkey/finish", HandlePasskeyLoginFinish)
	router.HandleFunc("POST /api/auth/totp/verify", middleware.ApiAuth(HandleVerifyTOTP))
	router.HandleFunc("DELETE /api/auth/blocked", middleware.ApiAuth(middleware.ApiPermissionManageUsers(HandleClearAuthBlocks)))

	// OAuth2 routes
	router.HandleFunc("GET /authorize", middleware.WebAuth(oauth2.HandleAuthorize))
	router.HandleFunc("POST /token", oauth2.HandleToken)
	router.HandleFunc("POST /device_authorization", oauth2.HandleDeviceAuthorization)
	router.HandleFunc("POST /register", oauth2.HandleRegister)

	// OAuth2 Discovery
	router.HandleFunc("GET /.well-known/oauth-authorization-server", oauth2.HandleAuthorizationServerMetadata)
	router.Handle("GET /.well-known/oauth-protected-resource", oauth2.ResourceServer.MetadataHandler())
	router.Handle("GET "+oauth2.ResourceServer.MetadataPath(), oauth2.ResourceServer.MetadataHandler())

	// Start a cleanup job for the rate limiters
	go authratelimit.StartCleanup(nil)
}
