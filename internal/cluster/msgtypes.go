package cluster

import "github.com/paularlott/gossip"

const (
	GroupFullSyncMsg gossip.MessageType = iota + gossip.UserMsg
	GroupGossipMsg
	RoleFullSyncMsg
	RoleGossipMsg
	SpaceFullSyncMsg
	SpaceGossipMsg
	TemplateFullSyncMsg
	TemplateGossipMsg
	TemplateVarFullSyncMsg
	TemplateVarGossipMsg
	UserFullSyncMsg
	UserGossipMsg
	TokenFullSyncMsg
	TokenGossipMsg
	SessionFullSyncMsg
	SessionGossipMsg
	VolumeFullSyncMsg
	VolumeGossipMsg
	AuditLogGossipMsg
	ScriptFullSyncMsg
	ScriptGossipMsg
	SkillFullSyncMsg
	SkillGossipMsg
	CommandFullSyncMsg
	CommandGossipMsg
	StackDefinitionFullSyncMsg
	StackDefinitionGossipMsg
	ResponseFullSyncMsg
	ResponseGossipMsg
	SpaceUsageFullSyncMsg
	SpaceUsageGossipMsg
	SpaceMigrationStartMsg
	PoolDefinitionFullSyncMsg
	PoolDefinitionGossipMsg
	PoolDrainMsg
	EventSinkFullSyncMsg
	EventSinkGossipMsg
	EventBroadcastMsg
	EventDoneMsg
	InFlightStateMsg
	ConversationFullSyncMsg
	ConversationGossipMsg
	MCPServerFullSyncMsg
	MCPServerGossipMsg
	AuthFailureGossipMsg
	PoolLeaseMsg
	FilesUpdateMsg
	FilesDigestMsg
	FilesPageMsg
	FilesPushMsg
	FilesContentMsg
	FilesSlotsMsg
	FilesContentBatchMsg
	DeviceGrantGossipMsg
	MCPStateKeyFullSyncMsg
	MCPStateKeyGossipMsg
	ServerForgetMsg
	StartLogMsg
)
