package service

import (
	"sync"

	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/authratelimit"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/devicegrant"
)

type Transport interface {
	GossipGroup(group *model.Group)
	GossipRole(role *model.Role)
	GossipSpace(space *model.Space)
	GossipTemplate(template *model.Template)
	GossipTemplateVar(templateVar *model.TemplateVar)
	GossipUser(user *model.User)
	GossipToken(token *model.Token)
	GossipVolume(volume *model.Volume)
	GossipSpaceUsageSample(sample *model.SpaceUsageSample)
	GossipAuditLog(entry *model.AuditLogEntry)
	GossipAuthFailure(evt *authratelimit.Event)
	GossipDeviceGrant(grant *devicegrant.Grant)
	GossipSession(session *model.Session)
	GossipScript(script *model.Script)
	GossipSkill(skill *model.Skill)
	GossipCommand(command *model.Command)
	GossipEventSink(sink *model.EventSink)
	GossipStackDefinition(stackDef *model.StackDefinition)
	GossipResponse(response *model.Response)
	GossipConversation(conv *model.Conversation)
	GossipMCPServer(server *model.MCPServer)
	GossipPoolDefinition(pool *model.PoolDefinition)
	GossipPoolDrain(spaceID string)
	GossipPoolUndrain(spaceID string)
	GossipPoolLease(spaceID, userId string, expiresAtUnix int64)
	GossipPoolLeaseClear(spaceID string)
	BroadcastEvent(envelope *EventEnvelope)
	NotifyEventDone(eventId string)
	GetAgentEndpoints() []string
	GetTunnelServers() []string
	IsLeader() bool
	ZoneLeaders() map[string]string // by zone, the leader's node id; for display only

	// LockResource gives the token to unlock with. Its error is ErrLockHeld,
	// or a LocksUnavailableError when the zone can't give locks.
	LockResource(resourceId string) (string, error)
	UnlockResource(resourceId, unlockToken string)

	Nodes() []*gossip.Node
	GetNodeByIDString(id string) *gossip.Node
	EnqueueSpaceCleanup(space *model.Space)

	// LostServers are those of this zone that Nodes doesn't have any more, but that are
	// still counted. ForgetServer ends that for a server that is offline, on all servers;
	// its error is ErrServerUnknown or ErrServerNotOffline.
	LostServers() []LostServer
	ForgetServer(id string) error
}

var (
	transport   Transport
	transportMu sync.RWMutex
)

func SetTransport(t Transport) {
	transportMu.Lock()
	transport = t
	transportMu.Unlock()
}

func GetTransport() Transport {
	transportMu.RLock()
	defer transportMu.RUnlock()
	return transport
}
