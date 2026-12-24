package sse

// Publish functions for broadcasting events to SSE clients.
// These should be called after data modifications alongside gossip calls.

// PublishGroupsChanged notifies clients that a group has changed
func PublishGroupsChanged(groupId string) {
	GetHub().Broadcast(&Event{
		Type:    EventGroupsChanged,
		Payload: ResourcePayload{Id: groupId},
	})
}

// PublishGroupsDeleted notifies clients that a group was deleted
func PublishGroupsDeleted(groupId string) {
	GetHub().Broadcast(&Event{
		Type:    EventGroupsDeleted,
		Payload: ResourcePayload{Id: groupId},
	})
}

// PublishRolesChanged notifies clients that a role has changed
func PublishRolesChanged(roleId string) {
	GetHub().Broadcast(&Event{
		Type:    EventRolesChanged,
		Payload: ResourcePayload{Id: roleId},
	})
}

// PublishRolesDeleted notifies clients that a role was deleted
func PublishRolesDeleted(roleId string) {
	GetHub().Broadcast(&Event{
		Type:    EventRolesDeleted,
		Payload: ResourcePayload{Id: roleId},
	})
}

// PublishTemplatesChanged notifies clients that a template has changed
func PublishTemplatesChanged(templateId string) {
	GetHub().Broadcast(&Event{
		Type:    EventTemplatesChanged,
		Payload: ResourcePayload{Id: templateId},
	})
}

// PublishTemplatesDeleted notifies clients that a template was deleted
func PublishTemplatesDeleted(templateId string) {
	GetHub().Broadcast(&Event{
		Type:    EventTemplatesDeleted,
		Payload: ResourcePayload{Id: templateId},
	})
}

// PublishTemplateVarsChanged notifies clients that a template variable has changed
func PublishTemplateVarsChanged(templateVarId string) {
	GetHub().Broadcast(&Event{
		Type:    EventTemplateVarsChanged,
		Payload: ResourcePayload{Id: templateVarId},
	})
}

// PublishTemplateVarsDeleted notifies clients that a template variable was deleted
func PublishTemplateVarsDeleted(templateVarId string) {
	GetHub().Broadcast(&Event{
		Type:    EventTemplateVarsDeleted,
		Payload: ResourcePayload{Id: templateVarId},
	})
}

// PublishUsersChanged notifies clients that a user has changed
func PublishUsersChanged(userId string) {
	GetHub().Broadcast(&Event{
		Type:    EventUsersChanged,
		Payload: ResourcePayload{Id: userId},
	})
}

// PublishUsersDeleted notifies clients that a user was deleted
func PublishUsersDeleted(userId string) {
	GetHub().Broadcast(&Event{
		Type:    EventUsersDeleted,
		Payload: ResourcePayload{Id: userId},
	})
}

// PublishTokensChanged notifies clients that a token has changed
func PublishTokensChanged(tokenId string) {
	GetHub().Broadcast(&Event{
		Type:    EventTokensChanged,
		Payload: ResourcePayload{Id: tokenId},
	})
}

// PublishTokensDeleted notifies clients that a token was deleted
func PublishTokensDeleted(tokenId string) {
	GetHub().Broadcast(&Event{
		Type:    EventTokensDeleted,
		Payload: ResourcePayload{Id: tokenId},
	})
}

// PublishVolumesChanged notifies clients that a volume has changed
func PublishVolumesChanged(volumeId string) {
	GetHub().Broadcast(&Event{
		Type:    EventVolumesChanged,
		Payload: ResourcePayload{Id: volumeId},
	})
}

// PublishVolumesDeleted notifies clients that a volume was deleted
func PublishVolumesDeleted(volumeId string) {
	GetHub().Broadcast(&Event{
		Type:    EventVolumesDeleted,
		Payload: ResourcePayload{Id: volumeId},
	})
}

// PublishScriptsChanged notifies clients that a script has changed
func PublishScriptsChanged(scriptId string) {
	GetHub().Broadcast(&Event{
		Type:    EventScriptsChanged,
		Payload: ResourcePayload{Id: scriptId},
	})
}

// PublishScriptsDeleted notifies clients that a script was deleted
func PublishScriptsDeleted(scriptId string) {
	GetHub().Broadcast(&Event{
		Type:    EventScriptsDeleted,
		Payload: ResourcePayload{Id: scriptId},
	})
}

// PublishSkillsChanged notifies clients that a skill has changed
func PublishSkillsChanged(skillId string) {
	GetHub().Broadcast(&Event{
		Type:    EventSkillsChanged,
		Payload: ResourcePayload{Id: skillId},
	})
}

// PublishSkillsDeleted notifies clients that a skill was deleted
func PublishSkillsDeleted(skillId string) {
	GetHub().Broadcast(&Event{
		Type:    EventSkillsDeleted,
		Payload: ResourcePayload{Id: skillId},
	})
}

// PublishSlashCommandsChanged notifies clients that a slash command has changed
func PublishSlashCommandsChanged(commandId string) {
	GetHub().Broadcast(&Event{
		Type:    EventSlashCommandsChanged,
		Payload: ResourcePayload{Id: commandId},
	})
}

// PublishSlashCommandsDeleted notifies clients that a slash command was deleted
func PublishSlashCommandsDeleted(commandId string) {
	GetHub().Broadcast(&Event{
		Type:    EventSlashCommandsDeleted,
		Payload: ResourcePayload{Id: commandId},
	})
}

// PublishStackDefinitionsChanged notifies clients that a stack definition has changed
func PublishStackDefinitionsChanged(defId string) {
	GetHub().Broadcast(&Event{
		Type:    EventStackDefinitionsChanged,
		Payload: ResourcePayload{Id: defId},
	})
}

// PublishStackDefinitionsDeleted notifies clients that a stack definition was deleted
func PublishStackDefinitionsDeleted(defId string) {
	GetHub().Broadcast(&Event{
		Type:    EventStackDefinitionsDeleted,
		Payload: ResourcePayload{Id: defId},
	})
}

// PublishMCPServersChanged notifies clients that an MCP server has changed
func PublishMCPServersChanged(serverId string) {
	GetHub().Broadcast(&Event{
		Type:    EventMCPServersChanged,
		Payload: ResourcePayload{Id: serverId},
	})
}

// PublishMCPServersDeleted notifies clients that an MCP server was deleted
func PublishMCPServersDeleted(serverId string) {
	GetHub().Broadcast(&Event{
		Type:    EventMCPServersDeleted,
		Payload: ResourcePayload{Id: serverId},
	})
}

// PublishSessionsChanged notifies clients that a session has changed
func PublishSessionsChanged(sessionId string) {
	GetHub().Broadcast(&Event{
		Type:    EventSessionsChanged,
		Payload: ResourcePayload{Id: sessionId},
	})
}

// PublishSessionsDeleted notifies clients that a session was deleted
func PublishSessionsDeleted(sessionId string) {
	GetHub().Broadcast(&Event{
		Type:    EventSessionsDeleted,
		Payload: ResourcePayload{Id: sessionId},
	})
}

// PublishAuditLogsChanged notifies clients that audit logs have changed
func PublishAuditLogsChanged() {
	GetHub().Broadcast(&Event{
		Type: EventAuditLogsChanged,
	})
}

// PublishSpaceChanged notifies clients that a space was created, updated, or state changed.
func PublishSpaceChanged(spaceId, userId string) {
	GetHub().Broadcast(&Event{
		Type: EventSpaceChanged,
		Payload: ResourcePayload{
			Id:     spaceId,
			UserId: userId,
		},
	})
}

// PublishSpaceChangedWithShares includes share membership changes for clients that need to
// update filtered lists without a full page refresh.
func PublishSpaceChangedWithShares(spaceId, userId string, sharedWithUserIds []string, previousUserIds []string) {
	GetHub().Broadcast(&Event{
		Type: EventSpaceChanged,
		Payload: ResourcePayload{
			Id:                spaceId,
			UserId:            userId,
			SharedWithUserIds: sharedWithUserIds,
			PreviousUserIds:   previousUserIds,
		},
	})
}

// PublishSpaceDeleted notifies clients that a space was deleted
func PublishSpaceDeleted(spaceId, userId string) {
	GetHub().Broadcast(&Event{
		Type: EventSpaceDeleted,
		Payload: ResourcePayload{
			Id:     spaceId,
			UserId: userId,
		},
	})
}

func PublishEventSinksChanged(sinkId string) {
	GetHub().Broadcast(&Event{
		Type:    EventEventSinksChanged,
		Payload: ResourcePayload{Id: sinkId},
	})
}

func PublishEventSinksDeleted(sinkId string) {
	GetHub().Broadcast(&Event{
		Type:    EventEventSinksDeleted,
		Payload: ResourcePayload{Id: sinkId},
	})
}

// PublishPoolChanged notifies clients that a pool was created, updated, or its
// membership/state changed. Without this, pool changes propagated via gossip
// never trigger a UI refresh (unlike spaces), so other servers' UIs only update
// on their slow poll interval.
func PublishPoolChanged(poolId string) {
	GetHub().Broadcast(&Event{
		Type:    EventPoolChanged,
		Payload: ResourcePayload{Id: poolId},
	})
}

func PublishPoolDeleted(poolId string) {
	GetHub().Broadcast(&Event{
		Type:    EventPoolDeleted,
		Payload: ResourcePayload{Id: poolId},
	})
}

// PublishTunnelsChanged notifies clients that a tunnel was created. The tunnel
// list is per-user (served from the local in-memory session map), so clients
// re-fetch /api/tunnels on receipt.
func PublishTunnelsChanged(userId string) {
	GetHub().Broadcast(&Event{
		Type:    EventTunnelsChanged,
		Payload: ResourcePayload{UserId: userId},
	})
}

// PublishTunnelsDeleted notifies clients that a tunnel was removed. tunnelName
// is the <user>--<name> identifier matching the "name" field in /api/tunnels.
func PublishTunnelsDeleted(tunnelName, userId string) {
	GetHub().Broadcast(&Event{
		Type:    EventTunnelsDeleted,
		Payload: ResourcePayload{Id: tunnelName, UserId: userId},
	})
}

// PublishPortForwardChanged notifies clients that a space's port forwards
// changed (created, stopped, throttled, or toggled down/up).
func PublishPortForwardChanged(spaceId, userId string) {
	GetHub().Broadcast(&Event{
		Type:    EventPortForwardChanged,
		Payload: ResourcePayload{Id: spaceId, UserId: userId},
	})
}

// PublishFilesChanged tells one user that files or buckets they can see
// changed in file storage. Clients refetch what they show; an empty list
// means any bucket. Who may hear of which bucket is decided by the caller.
func PublishFilesChanged(userId string, bucketIds []string, changes []FileChange) {
	GetHub().SendToUser(userId, &Event{
		Type:    EventFilesChanged,
		Payload: FilesPayload{BucketIds: bucketIds, Changes: changes},
	})
}

// PublishFilesChangedTo is PublishFilesChanged for one files-only client.
func PublishFilesChangedTo(client *Client, bucketIds []string, changes []FileChange) {
	GetHub().Broadcast(&Event{
		Type:     EventFilesChanged,
		Payload:  FilesPayload{BucketIds: bucketIds, Changes: changes},
		toClient: client,
	})
}
