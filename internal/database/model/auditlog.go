package model

import (
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/paularlott/knot/internal/config"
)

// Define actor types
const (
	AuditActorSystem = "System"

	AuditActorTypeUser   = "User"
	AuditActorTypeSystem = "System"
	AuditActorTypeMCP    = "MCP"
)

// Define events
const (
	AuditEventSystemStart = "System Start"

	// Auth
	AuditEventAuthFailed  = "Login Failed"
	AuditEventAuthOk      = "Login Success"
	AuditEventAuthBlocked = "Login Blocked"

	// Anomaly detection (Knot Pro) — emitted when a detection rule fires over
	// the audit event stream
	AuditEventAnomalyDetected = "Anomaly Detected"

	// Cluster
	AuditEventServerForget = "Server Forget"

	// Groups
	AuditEventGroupCreate = "Group Create"
	AuditEventGroupUpdate = "Group Update"
	AuditEventGroupDelete = "Group Delete"

	// Roles
	AuditEventRoleCreate = "Role Create"
	AuditEventRoleUpdate = "Role Update"
	AuditEventRoleDelete = "Role Delete"

	// Tunnels
	AuditEventTunnelCreate = "Tunnel Create"
	AuditEventTunnelDelete = "Tunnel Close"

	// Spaces
	AuditEventSpaceCreate    = "Space Create"
	AuditEventSpaceUpdate    = "Space Update"
	AuditEventSpaceDelete    = "Space Delete"
	AuditEventSpaceStart     = "Space Start"
	AuditEventSpaceStop      = "Space Stop"
	AuditEventSpaceRestart   = "Space Restart"
	AuditEventSpaceTransfer  = "Space Transfer"
	AuditEventSpaceShare     = "Space Shared"
	AuditEventSpaceStopShare = "Space Stop Share"
	AuditEventSpaceRestrict  = "Space Restrict"

	// Templates
	AuditEventTemplateCreate = "Template Create"
	AuditEventTemplateUpdate = "Template Update"
	AuditEventTemplateDelete = "Template Delete"

	// Variables
	AuditEventVarCreate = "Variable Create"
	AuditEventVarUpdate = "Variable Update"
	AuditEventVarDelete = "Variable Delete"

	// Users
	AuditEventUserCreate       = "User Create"
	AuditEventUserUpdate       = "User Update"
	AuditEventUserDelete       = "User Delete"
	AuditEventUserLink         = "User Link"
	AuditEventUserUnlink       = "User Unlink"
	AuditEventUserSwitch       = "User Switch"
	AuditEventUserSwitchDenied = "User Switch Denied"
	AuditEventPasskeyAdd       = "Passkey Add"
	AuditEventPasskeyDelete    = "Passkey Delete"

	// Volumes
	AuditEventVolumeCreate = "Volume Create"
	AuditEventVolumeUpdate = "Volume Update"
	AuditEventVolumeDelete = "Volume Delete"

	// File storage buckets
	AuditEventBucketCreate   = "Bucket Create"
	AuditEventBucketDelete   = "Bucket Delete"
	AuditEventBucketShare    = "Bucket Share"
	AuditEventBucketUnshare  = "Bucket Unshare"
	AuditEventBucketTransfer = "Bucket Transfer"
	AuditEventBucketRename   = "Bucket Rename"

	AuditEventBucketSnapshot         = "Bucket Snapshot"
	AuditEventBucketSnapshotRestore  = "Bucket Snapshot Restore"
	AuditEventBucketSnapshotDelete   = "Bucket Snapshot Delete"
	AuditEventBucketSnapshotSchedule = "Bucket Snapshot Schedule"

	// Backup and restore
	AuditEventBackup  = "Backup"
	AuditEventRestore = "Restore"

	// Scripts
	AuditEventScriptCreate  = "Script Create"
	AuditEventScriptUpdate  = "Script Update"
	AuditEventScriptDelete  = "Script Delete"
	AuditEventScriptExecute = "Script Execute"
	// AuditEventAIScriptRun records one run of a script the AI assistant
	// wrote (the run_script MCP tool): mode, purpose, outcome and the code.
	AuditEventAIScriptRun = "AI Script Run"

	// Skills
	AuditEventSkillCreate = "Skill Create"
	AuditEventSkillUpdate = "Skill Update"
	AuditEventSkillDelete = "Skill Delete"

	// Slash Commands
	AuditEventSlashCommandCreate = "Slash Command Create"
	AuditEventSlashCommandUpdate = "Slash Command Update"
	AuditEventSlashCommandDelete = "Slash Command Delete"

	// MCP Servers
	AuditEventMCPServerCreate = "MCP Server Create"
	AuditEventMCPServerUpdate = "MCP Server Update"
	AuditEventMCPServerDelete = "MCP Server Delete"

	// Stack Definitions
	AuditEventStackDefCreate = "Stack Definition Create"
	AuditEventStackDefUpdate = "Stack Definition Update"
	AuditEventStackDefDelete = "Stack Definition Delete"

	// Stacks
	AuditEventStackStart   = "Stack Start"
	AuditEventStackStop    = "Stack Stop"
	AuditEventStackRestart = "Stack Restart"
	AuditEventStackDelete  = "Stack Delete"

	// Event Sinks
	AuditEventEventSinkCreate         = "Event Sink Create"
	AuditEventEventSinkUpdate         = "Event Sink Update"
	AuditEventEventSinkDelete         = "Event Sink Delete"
	AuditEventEventSinkDeliveryFailed = "Event Sink Delivery Failed"
	AuditEventEventSinkScriptFailed   = "Event Sink Script Failed"
	AuditEventEventSinkDropped        = "Event Sink Dropped"

	// Log sinks (Knot Pro) — a space registered to receive the logs of the
	// owner's other spaces
	AuditEventLogSinkRegister   = "Log Sink Register"
	AuditEventLogSinkDeregister = "Log Sink Deregister"

	// Space data access — gated by server.audit.file_operations. Paths and
	// byte counts only; file contents never enter the audit trail.
	AuditEventSpaceFileOp = "Space File Op"

	// Interactive access to a running space — gated by
	// server.audit.space_sessions.
	AuditEventSpaceSessionOpen = "Space Session Open"

	// Outbound connections a restricted space asked its egress proxy for,
	// allowed or denied; repeats are aggregated per minute.
	AuditEventSpaceEgress = "Space Egress"

	// API tokens (user-managed; OAuth flow tokens are not audited)
	AuditEventTokenCreate = "Token Create"
	AuditEventTokenUpdate = "Token Update"
	AuditEventTokenDelete = "Token Delete"

	// Runtime configuration changes
	AuditEventConfigUpdate = "Config Update"
)

type AuditLogFilter struct {
	Query     string
	Actor     string
	ActorType string
	Event     string
	From      *time.Time
	To        *time.Time
}

type AuditLogEntry struct {
	Id         int64                  `json:"audit_log_id" db:"audit_log_id,pk" msgpack:"audit_log_id"`
	Zone       string                 `json:"zone" db:"zone" msgpack:"zone"`
	Actor      string                 `json:"actor" db:"actor" msgpack:"actor"`
	ActorType  string                 `json:"actor_type" db:"actor_type" msgpack:"actor_type"`
	Event      string                 `json:"event" db:"event" msgpack:"event"`
	When       time.Time              `json:"created_at" db:"created_at" msgpack:"created_at"`
	Details    string                 `json:"details" db:"details" msgpack:"details"`
	Properties map[string]interface{} `json:"properties" db:"properties,json" msgpack:"properties"`
}

// AuditHook, when set, is invoked synchronously for every audit event — once
// on the server that emits it and, via cluster gossip, once on every peer
// that receives it — before the entry is routed or stored. It lives here
// (rather than in util/audit) so the service and cluster packages can tap
// the stream without an import cycle. Implementations must be fast, and must
// skip the events they generate themselves (e.g. AuditEventAnomalyDetected)
// or they will recurse. Used by Knot Pro to run anomaly detection over the
// cluster-wide audit stream.
var AuditHook func(entry *AuditLogEntry)

func NewAuditLogEntry(actor, actorType, event, details string, properties *map[string]interface{}) *AuditLogEntry {
	cfg := config.GetServerConfig()

	entry := &AuditLogEntry{
		Zone:      cfg.Zone,
		Actor:     actor,
		ActorType: actorType,
		Event:     event,
		When:      time.Now().UTC(),
		Details:   details,
	}

	if properties != nil {
		entry.Properties = *properties
	}

	return entry
}

// RequestProperties extracts source_ip and user_agent from an HTTP request
// and merges them into an existing properties map, or creates a new one.
func RequestProperties(r *http.Request, properties *map[string]interface{}) *map[string]interface{} {
	if r == nil {
		return properties
	}

	ip := r.Header.Get("X-Forwarded-For")
	if ip == "" {
		ip = r.RemoteAddr
	}
	if strings.Contains(ip, ",") {
		ip = strings.TrimSpace(strings.Split(ip, ",")[0])
	}
	if ipOnly, _, err := net.SplitHostPort(ip); err == nil {
		ip = ipOnly
	}

	ua := r.UserAgent()

	if properties == nil {
		p := map[string]interface{}{}
		properties = &p
	}

	(*properties)["source_ip"] = ip
	(*properties)["user_agent"] = ua
	// Preserve the full forwarding chain — source_ip is only the first hop.
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		(*properties)["x_forwarded_for"] = xff
	}

	return properties
}

// MatchesFilter returns true if the entry matches the given filter criteria.
func (e *AuditLogEntry) MatchesFilter(filter *AuditLogFilter) bool {
	if filter == nil {
		return true
	}
	if filter.Actor != "" && !strings.EqualFold(e.Actor, filter.Actor) {
		return false
	}
	if filter.ActorType != "" && !strings.EqualFold(e.ActorType, filter.ActorType) {
		return false
	}
	if filter.Event != "" && !strings.Contains(strings.ToLower(e.Event), strings.ToLower(filter.Event)) {
		return false
	}
	if filter.From != nil && e.When.Before(*filter.From) {
		return false
	}
	if filter.To != nil && e.When.After(*filter.To) {
		return false
	}
	if filter.Query != "" {
		q := strings.ToLower(filter.Query)
		matched := strings.Contains(strings.ToLower(e.Actor), q) ||
			strings.Contains(strings.ToLower(e.Event), q) ||
			strings.Contains(strings.ToLower(e.Details), q)
		if !matched && e.Properties != nil {
			if propJSON, err := json.Marshal(e.Properties); err == nil {
				matched = strings.Contains(strings.ToLower(string(propJSON)), q)
			}
		}
		if !matched {
			return false
		}
	}
	return true
}
