package cluster

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/codec/shamaton"
	"github.com/paularlott/gossip/compression/snappy"
	"github.com/paularlott/gossip/encryption/aes"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/gossip/leader"
	"github.com/paularlott/gossip/lock"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container/runtime"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/dns"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/startlog"
	"github.com/paularlott/knot/internal/util/crypt"

	"fmt"
	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/logger"
)

type Cluster struct {
	gossipCluster    *gossip.Cluster
	announcer        announcer // file records waiting to be sent
	config           *gossip.Config
	leafSessionMux   sync.RWMutex
	leafSessions     map[uuid.UUID]*leafSession
	spaceMergeMux    sync.Mutex
	spaceAgentMuxes  sync.Map // a mutex for each space whose agent mergeSpaces has updated, by space id
	spaceCleanupMux  sync.Mutex
	spaceCleanupBusy map[string]bool
	spaceCleanupQ    chan *spaceCleanupTask
	endpointsMux     sync.RWMutex // for the two below
	agentEndpoints   []string
	tunnelServers    []string
	sessionGossip    bool
	hasPeers         bool // the peers list has another server than this one
	election         *leader.LeaderElection
	resourceLocksMux sync.RWMutex
	resourceLocks    map[string]*ResourceLock // used without lockPool only
	// lockPool coordinates distributed resource locks through the zone
	// leader; heldLocks maps the opaque unlock tokens handed to callers back
	// to their lock handles.
	lockPool    *lock.Pool
	heldLocksMu sync.Mutex
	heldLocks   map[string]*lock.Lock
	logger      logger.Logger

	// agentCertFingerprint is this server's agent TLS certificate
	// fingerprint; agentCerts tracks the zone members serving another.
	agentCertFingerprint string
	agentCerts           agentCertWatch

	// As spaceMergeMux, for the other record types: the same record can arrive
	// by gossip and by full sync at once, so nothing else may merge between
	// comparing the copies and saving. Don't hold one over anything that waits
	// on an agent, a container runtime or another server.
	userMergeMux            sync.Mutex
	groupMergeMux           sync.Mutex
	roleMergeMux            sync.Mutex
	templateMergeMux        sync.Mutex
	templateVarMergeMux     sync.Mutex
	volumeMergeMux          sync.Mutex
	tokenMergeMux           sync.Mutex
	sessionMergeMux         sync.Mutex
	scriptMergeMux          sync.Mutex
	skillMergeMux           sync.Mutex
	commandMergeMux         sync.Mutex
	stackDefinitionMergeMux sync.Mutex
	eventSinkMergeMux       sync.Mutex
	mcpServerMergeMux       sync.Mutex
	poolMergeMux            sync.Mutex
	conversationMergeMux    sync.Mutex

	serverNames     sync.Map // hostnames by gossip.NodeID, see rememberServer
	forgottenMux    sync.Mutex
	forgotten       map[gossip.NodeID]*forgottenServer // see ForgetServer
	stopCountingMux sync.Mutex
}

func NewCluster(
	clusterKey string,
	advertiseAddr string,
	bindAddr string,
	routes *http.ServeMux,
	compress bool,
	allowLeaf bool,
	tcpOnly bool,
) *Cluster {
	cluster := &Cluster{
		leafSessions:     make(map[uuid.UUID]*leafSession),
		spaceCleanupBusy: make(map[string]bool),
		spaceCleanupQ:    make(chan *spaceCleanupTask, 100),
		agentEndpoints:   []string{},
		tunnelServers:    []string{},
		sessionGossip:    !database.IsSessionDriverShared(),
		resourceLocks:    make(map[string]*ResourceLock),
		heldLocks:        make(map[string]*lock.Lock),
		logger:           log.WithGroup("cluster"),
	}

	go cluster.runSpaceCleanupQueue()

	gossipConfig := gossip.DefaultConfig()
	gossipConfig.Resolver = dns.GetDefaultResolver()
	gossipConfig.DeadNodeTimeout = 10 * time.Second
	cluster.config = gossipConfig

	if advertiseAddr != "" {
		cluster.logger.Info("enabling cluster mode on", "advertiseAddr", advertiseAddr)

		db := database.GetInstance()
		nodeId, err := db.GetCfgValue("node_id")
		if err != nil {
			// Distinguish an unreachable/erroring database from a genuinely
			// unset node_id — a DB outage used to fatal here as "node_id
			// not set", sending the operator hunting the wrong problem.
			cluster.logger.Fatal("failed to read node_id from database", "error", err)
		}
		if nodeId.Value == "" {
			cluster.logger.Fatal("node_id not set")
		}

		gossipConfig.NodeID = nodeId.Value
		gossipConfig.NodeIDIsNew = database.NodeIDIsNew(nodeId.Value)
		gossipConfig.AdvertiseAddr = advertiseAddr

		var httpTransport *gossip.HTTPTransport
		if !strings.HasPrefix(gossipConfig.AdvertiseAddr, "https://") && !strings.HasPrefix(gossipConfig.AdvertiseAddr, "http://") {
			gossipConfig.BindAddr = bindAddr
			gossipConfig.EncryptionKey = []byte(clusterKey)
			gossipConfig.Cipher = aes.New()
			gossipConfig.ForceReliableTransport = tcpOnly
			gossipConfig.Transport = gossip.NewSocketTransport(gossipConfig)

			if compress {
				gossipConfig.Compressor = snappy.New()
			}
		} else {
			cfg := config.GetServerConfig()
			gossipConfig.BearerToken = clusterKey
			gossipConfig.BindAddr = "/cluster"
			gossipConfig.InsecureSkipVerify = cfg.TLS.SkipVerify
			httpTransport = gossip.NewHTTPTransport(gossipConfig)
			gossipConfig.Transport = httpTransport

			url, err := url.Parse(gossipConfig.AdvertiseAddr)
			if err != nil {
				cluster.logger.WithError(err).Fatal("failed to parse advertise URL")
			}

			url.Path = "/cluster"
			gossipConfig.AdvertiseAddr = url.String()
		}

		gossipConfig.Logger = log.GetLogger()
		gossipConfig.MsgCodec = shamaton.New()

		gossipConfig.ApplicationVersion = build.Version
		gossipConfig.ApplicationVersionCheck = func(version string) bool {
			ourParts := strings.Split(build.Version, ".")
			versionParts := strings.Split(version, ".")
			if len(ourParts) < 2 || len(versionParts) < 2 || ourParts[0] != versionParts[0] || ourParts[1] != versionParts[1] {
				return false
			}
			return true
		}

		cluster.gossipCluster, err = gossip.NewCluster(gossipConfig)
		if err != nil {
			cluster.logger.WithError(err).Fatal("failed to create gossip cluster")
		} // If using websockets then add the handler
		if httpTransport != nil {
			routes.HandleFunc("POST /cluster", httpTransport.HandleGossipRequest)
		}

		// Add the handlers
		cluster.gossipCluster.HandleFuncWithReply(GroupFullSyncMsg, cluster.handleGroupFullSync)
		cluster.gossipCluster.HandleFunc(GroupGossipMsg, cluster.handleGroupGossip)
		cluster.gossipCluster.HandleFuncWithReply(RoleFullSyncMsg, cluster.handleRoleFullSync)
		cluster.gossipCluster.HandleFunc(RoleGossipMsg, cluster.handleRoleGossip)
		cluster.gossipCluster.HandleFuncWithReply(SpaceFullSyncMsg, cluster.handleSpaceFullSync)
		cluster.gossipCluster.HandleFunc(SpaceGossipMsg, cluster.handleSpaceGossip)
		cluster.gossipCluster.HandleFuncWithReply(TemplateFullSyncMsg, cluster.handleTemplateFullSync)
		cluster.gossipCluster.HandleFunc(TemplateGossipMsg, cluster.handleTemplateGossip)
		cluster.gossipCluster.HandleFuncWithReply(TemplateVarFullSyncMsg, cluster.handleTemplateVarFullSync)
		cluster.gossipCluster.HandleFunc(TemplateVarGossipMsg, cluster.handleTemplateVarGossip)
		cluster.gossipCluster.HandleFuncWithReply(UserFullSyncMsg, cluster.handleUserFullSync)
		cluster.gossipCluster.HandleFunc(UserGossipMsg, cluster.handleUserGossip)
		cluster.gossipCluster.HandleFuncWithReply(TokenFullSyncMsg, cluster.handleTokenFullSync)
		cluster.gossipCluster.HandleFunc(TokenGossipMsg, cluster.handleTokenGossip)
		cluster.gossipCluster.HandleFuncWithReply(VolumeFullSyncMsg, cluster.handleVolumeFullSync)
		cluster.gossipCluster.HandleFunc(VolumeGossipMsg, cluster.handleVolumeGossip)
		cluster.gossipCluster.HandleFunc(AuditLogGossipMsg, cluster.handleAuditLogGossip)
		cluster.gossipCluster.HandleFunc(AuthFailureGossipMsg, cluster.handleAuthFailureGossip)
		cluster.gossipCluster.HandleFunc(DeviceGrantGossipMsg, cluster.handleDeviceGrantGossip)
		cluster.gossipCluster.HandleFuncWithReply(ScriptFullSyncMsg, cluster.handleScriptFullSync)
		cluster.gossipCluster.HandleFunc(ScriptGossipMsg, cluster.handleScriptGossip)
		cluster.gossipCluster.HandleFuncWithReply(SkillFullSyncMsg, cluster.handleSkillFullSync)
		cluster.gossipCluster.HandleFunc(SkillGossipMsg, cluster.handleSkillGossip)
		cluster.gossipCluster.HandleFuncWithReply(CommandFullSyncMsg, cluster.handleCommandFullSync)
		cluster.gossipCluster.HandleFunc(CommandGossipMsg, cluster.handleCommandGossip)
		cluster.gossipCluster.HandleFuncWithReply(StackDefinitionFullSyncMsg, cluster.handleStackDefinitionFullSync)
		cluster.gossipCluster.HandleFunc(StackDefinitionGossipMsg, cluster.handleStackDefinitionGossip)
		cluster.gossipCluster.HandleFuncWithReply(ResponseFullSyncMsg, cluster.handleResponseFullSync)
		cluster.gossipCluster.HandleFunc(ResponseGossipMsg, cluster.handleResponseGossip)
		cluster.gossipCluster.HandleFuncWithReply(SpaceUsageFullSyncMsg, cluster.handleSpaceUsageFullSync)
		cluster.gossipCluster.HandleFunc(SpaceUsageGossipMsg, cluster.handleSpaceUsageGossip)
		cluster.gossipCluster.HandleFuncWithReply(PoolDefinitionFullSyncMsg, cluster.handlePoolDefinitionFullSync)
		cluster.gossipCluster.HandleFunc(PoolDefinitionGossipMsg, cluster.handlePoolDefinitionGossip)
		cluster.gossipCluster.HandleFunc(PoolDrainMsg, cluster.handlePoolDrain)
		cluster.gossipCluster.HandleFunc(PoolLeaseMsg, cluster.handlePoolLease)
		cluster.gossipCluster.HandleFuncWithReply(EventSinkFullSyncMsg, cluster.handleEventSinkFullSync)
		cluster.gossipCluster.HandleFunc(EventSinkGossipMsg, cluster.handleEventSinkGossip)
		cluster.gossipCluster.HandleFunc(EventBroadcastMsg, cluster.handleEventBroadcast)
		cluster.gossipCluster.HandleFunc(EventDoneMsg, cluster.handleEventDone)
		cluster.gossipCluster.HandleFunc(InFlightStateMsg, cluster.handleInFlightState)
		cluster.gossipCluster.HandleFuncWithReply(ConversationFullSyncMsg, cluster.handleConversationFullSync)
		cluster.gossipCluster.HandleFunc(ConversationGossipMsg, cluster.handleConversationGossip)
		cluster.gossipCluster.HandleFuncWithReply(MCPServerFullSyncMsg, cluster.handleMCPServerFullSync)
		cluster.gossipCluster.HandleFunc(MCPServerGossipMsg, cluster.handleMCPServerGossip)
		cluster.gossipCluster.HandleFuncWithReply(MCPStateKeyFullSyncMsg, cluster.handleMCPStateKeyFullSync)
		cluster.gossipCluster.HandleFunc(MCPStateKeyGossipMsg, cluster.handleMCPStateKeyGossip)
		if cluster.sessionGossip {
			cluster.gossipCluster.HandleFuncWithReply(SessionFullSyncMsg, cluster.handleSessionFullSync)
			cluster.gossipCluster.HandleFunc(SessionGossipMsg, cluster.handleSessionGossip)
		}

		// Capture server state changes and maintain a list of nodes in our zone
		cluster.gossipCluster.HandleNodeStateChangeFunc(func(node *gossip.Node, prevState gossip.NodeState) {
			cluster.rememberServer(node)
			cluster.forgottenStateChange(node, prevState)
			cluster.trackClusterEndpoints()
		})
		cluster.gossipCluster.HandleFunc(ServerForgetMsg, cluster.handleServerForget)
		cluster.gossipCluster.HandleFuncWithReply(StartLogMsg, cluster.handleStartLog)
		startlog.SetZone(cluster.startLogServers)
		cluster.gossipCluster.HandleNodeMetadataChangeFunc(func(node *gossip.Node) {
			cluster.rememberServer(node)
			cluster.trackClusterEndpoints()
		})

		// Periodically gossip the status of the objects
		cluster.gossipCluster.HandleGossipFunc(func() {
			cluster.gossipGroups()
			cluster.gossipRoles()
			cluster.gossipSpaces()
			cluster.gossipTemplates()
			cluster.gossipTemplateVars()
			cluster.gossipUsers()
			cluster.gossipTokens()
			cluster.gossipVolumes()
			cluster.gossipScripts()
			cluster.gossipSkills()
			cluster.gossipCommands()
			cluster.gossipStackDefinitions()
			cluster.gossipResponses()
			cluster.gossipSpaceUsage()
			cluster.gossipPoolDefinitions()
			cluster.gossipEventSinks()
			cluster.gossipInFlight()
			cluster.gossipConversations()
			cluster.gossipMCPServers()
			cluster.gossipMCPStateKey()
			if cluster.sessionGossip {
				cluster.gossipSessions()
			}
		})

		// File storage replication, when this server stores files
		cluster.initFiles()

		cfg := config.GetServerConfig()
		metadata := cluster.gossipCluster.LocalMetadata()
		metadata.SetString("zone", cfg.Zone)
		metadata.SetString("hostname", cfg.Hostname)
		metadata.SetString("api_endpoint", cfg.URL)
		if directURL, err := service.DirectURL(cfg); err == nil {
			metadata.SetString("direct_url", directURL)
		} else if cfg.Cluster.DirectURL != "" {
			cluster.logger.Fatal("invalid server.cluster.direct_url", "error", err)
		} else {
			cluster.logger.Info("no address for servers sharing this one's URL to call it at; if any do, set server.cluster.direct_url", "reason", err)
		}
		metadata.SetString("agent_endpoint", cfg.AgentEndpoint)
		metadata.SetString("tunnel_server", cfg.TunnelServer)
		if fp, err := crypt.AgentTLSCertFingerprint(cfg.EncryptionKey); err == nil {
			cluster.agentCertFingerprint = fp
			metadata.SetString(AgentCertMetadataKey, fp)
		}
		if runtimes := runtime.DetectAllAvailableRuntimesWithKVM(); len(runtimes) > 0 {
			metadata.SetString("runtimes", strings.Join(runtimes, ","))
		}

		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for range ticker.C {
				cluster.RefreshRuntimeMetadata()
			}
		}()

		// Set up leader elections within the locality
		electionCfg := leader.DefaultConfig()
		electionCfg.MetadataCriteria = map[string]string{
			"zone": cfg.Zone,
		}
		electionCfg.MinClusterSize = cfg.Cluster.MinClusterSize
		electionCfg.ExpectedClusterSize = cfg.Cluster.ExpectedClusterSize
		cluster.election = leader.NewLeaderElection(cluster.gossipCluster, electionCfg)

		cluster.election.HandleEventFunc(leader.BecameLeaderEvent, func(_ leader.EventType, _ gossip.NodeID) {
			cluster.logger.Info("became leader, replaying pending event deliveries")
			service.GetEventDispatcher().ReplayPending()
		})
		cluster.announceLeadership()

		// Distributed resource locks, coordinated by the zone's leader and
		// replicated across the zone: grants survive leader failover and carry
		// fencing tokens. The pool name is zone-scoped so gossip for other
		// zones' locks is ignored by nodes that do not hold that pool.
		cluster.lockPool = lock.NewPool(cluster.gossipCluster, cluster.election, &lock.Config{
			Name:          "resources-" + cfg.Zone,
			MinTTL:        time.Second,
			MaxTTL:        ResourceLockTTL, // also bounds how long a new leader may wait before it grants locks
			RetryInterval: resourceLockRetry,
		})
	}

	if allowLeaf {
		cluster.logger.Info("enabling support for leaf nodes")

		// Setup routes for leaf nodes
		routes.HandleFunc("GET /cluster/leaf", middleware.ApiAuth(cluster.HandleLeafServer))
	}

	// Go routine to periodically clean up the resource locks
	go func() {
		interval := time.NewTicker(ResourceLockGCInterval)
		defer interval.Stop()

		for range interval.C {
			cluster.logger.Debug("cleaning up resource locks")
			cluster.resourceLocksMux.Lock()
			for id, lock := range cluster.resourceLocks {
				if lock.ExpiresAfter.Before(time.Now().UTC()) {
					cluster.logger.Debug("removing expired resource lock", "id", id)
					delete(cluster.resourceLocks, id)
				}
			}
			cluster.resourceLocksMux.Unlock()
		}
	}()

	return cluster
}

func (c *Cluster) trackClusterEndpoints() {
	cfg := config.GetServerConfig()

	// gossip calls this from several goroutines: the nodes are looked up under
	// the lock too, so that what is kept is never older than what it replaces.
	c.endpointsMux.Lock()
	nodes := c.gossipCluster.AliveNodes()
	endPoints := []string{}
	tunnelServers := []string{}
	for _, n := range nodes {
		if n.Metadata.GetString("zone") == cfg.Zone {
			if n.Metadata.GetString("agent_endpoint") != "" {
				endPoints = append(endPoints, n.Metadata.GetString("agent_endpoint"))
			}
			if n.Metadata.GetString("tunnel_server") != "" {
				tunnelServers = append(tunnelServers, n.Metadata.GetString("tunnel_server"))
			}
		}
	}
	c.agentEndpoints = endPoints
	c.tunnelServers = tunnelServers
	c.endpointsMux.Unlock()

	c.checkAgentCerts(nodes, cfg.Zone)
}

// sendToZoneMembers sends a gossip message to every alive node in the same zone.
func (c *Cluster) sendToZoneMembers(msgType gossip.MessageType, data interface{}) {
	if c.gossipCluster == nil {
		return
	}
	cfg := config.GetServerConfig()
	for _, node := range c.gossipCluster.AliveNodes() {
		if node.Metadata.GetString("zone") == cfg.Zone {
			c.gossipCluster.SendTo(node, msgType, data)
		}
	}
}

func (c *Cluster) Start(peers []string, originServer string, originToken string) error {
	if c.gossipCluster != nil {
		c.logger.Info("starting gossip cluster")
		// The gossip library signals startup failures (a bound port,
		// mostly) by panicking rather than returning an error; recover
		// here so the server stops with an error instead of a stack
		// trace.
		if err := func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("failed to create cluster listener: %v", r)
				}
			}()
			c.gossipCluster.Start()
			return nil
		}(); err != nil {
			return err
		}

		// Process the peers list, any that start with ws://, wss://, http:// or https:// need the path to be /cluster
		for i, peer := range peers {
			if strings.HasPrefix(peer, "ws://") || strings.HasPrefix(peer, "wss://") || strings.HasPrefix(peer, "http://") || strings.HasPrefix(peer, "https://") {
				url, err := url.Parse(peer)
				if err != nil {
					c.logger.WithError(err).Fatal("failed to parse peer URL")
				}

				url.Path = "/cluster"
				peers[i] = url.String()
			}
		}

		c.hasPeers = hasOtherPeers(peers, c.config.AdvertiseAddr)

		// Join the initial peers. Join fails when there are none but this server,
		// which is then a cluster of one, until another that lists it joins it.
		if c.hasPeers {
			if err := c.gossipCluster.Join(peers); err != nil {
				c.logger.WithError(err).Fatal("failed to join cluster")
			}
		}

		// If the cluster is bigger than us then trigger a full state sync
		if c.gossipCluster.NumAliveNodes() > 1 {
			go func() {
				c.logger.Info("starting full state sync")

				nodes := c.gossipCluster.GetCandidates()

				// Try each node in order until we get a successful response
				for _, node := range nodes {
					if err := c.DoGroupFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync groups with node")
					}

					if err := c.DoRoleFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync roles with node")
					}

					if err := c.DoSpaceFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync spaces with node")
					}

					if err := c.DoTemplateFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync templates with node")
					}

					if err := c.DoTemplateVarFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync template vars with node")
					}

					if err := c.DoUserFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync users with node")
					}

					if err := c.DoTokenFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync tokens with node")
					}

					if err := c.DoVolumeFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync volumes with node")
					}

					if err := c.DoScriptFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync scripts with node")
					}

					if err := c.DoSkillFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync skills with node")
					}

					if err := c.DoCommandFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync commands with node")
					}

					if err := c.DoStackDefinitionFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync stack definitions with node")
					}

					if err := c.DoResponseFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync responses with node")
					}

					if err := c.DoSpaceUsageFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync space usage with node")
					}

					if err := c.DoPoolDefinitionFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync pool definitions with node")
					}

					if err := c.DoEventSinkFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync event sinks with node")
					}

					if err := c.DoConversationFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync conversations with node")
					}

					if err := c.DoMCPServerFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync MCP servers with node")
					}

					if err := c.DoMCPStateKeyFullSync(node); err != nil {
						c.logger.WithError(err).Error("failed to sync the MCP state key with node")
					}

					if c.sessionGossip {
						if err := c.DoSessionFullSync(node); err != nil {
							c.logger.WithError(err).Error("failed to sync sessions with node")
						}
					}
				}

				c.logger.Info("full state sync complete")
			}()
		}

		// Reconcile file storage with the other servers
		c.startFilesSync()

		// Start the leader election process. Until it has a leader, or while
		// fewer than MinClusterSize servers of the zone are seen, this server
		// neither leads nor gets locks.
		c.election.Start()

		c.startHeartbeat()
	} else if originServer != "" && originToken != "" {
		c.runLeafClient(originServer, originToken)
	}

	return nil
}

func (c *Cluster) Stop() {
	c.stopFilesSync()

	if c.gossipCluster != nil {
		c.logger.Info("stopping gossip cluster")

		if c.lockPool != nil {
			c.lockPool.Close()
		}

		if c.election != nil {
			c.election.Stop()
		}

		c.gossipCluster.Stop()
	}
}

func (c *Cluster) Nodes() []*gossip.Node {
	if c.gossipCluster != nil {
		return c.gossipCluster.Nodes()
	}
	return nil
}

func (c *Cluster) GetNodeByIDString(id string) *gossip.Node {
	if c.gossipCluster != nil {
		return c.gossipCluster.GetNodeByIDString(id)
	}
	return nil
}

// This is a duplicate of the gossip payload size calculation, however when gossip isn't running we still need this for sending to leaf nodes
func (c *Cluster) CalcLeafPayloadSize(totalNodes int) int {
	if totalNodes <= 0 {
		return 0
	}

	basePeerCount := math.Ceil(math.Log2(float64(totalNodes))*c.config.StateExchangeMultiplier) + 2
	size := int(math.Max(1, math.Min(basePeerCount, 16.0)))
	if size > totalNodes {
		return totalNodes
	}
	return size
}

func (c *Cluster) GetAgentEndpoints() []string {
	c.endpointsMux.RLock()
	defer c.endpointsMux.RUnlock()
	return c.agentEndpoints
}

func (c *Cluster) GetTunnelServers() []string {
	c.endpointsMux.RLock()
	defer c.endpointsMux.RUnlock()
	return c.tunnelServers
}

func (c *Cluster) GetLocalNodeId() (string, error) {
	if c.gossipCluster != nil {
		return c.gossipCluster.LocalNode().ID.String(), nil
	}
	// Fallback to database
	db := database.GetInstance()
	nodeIdCfg, err := db.GetCfgValue("node_id")
	if err != nil || nodeIdCfg == nil {
		return "", err
	}
	return nodeIdCfg.Value, nil
}

// resourceLockWait is how long LockResource waits for a lock that is held, or
// for the zone to have a leader. Tests shorten it.
var resourceLockWait = 15 * time.Second

// LockResource takes a distributed lock on the given resource. In cluster
// mode the lock is granted by the zone's elected leader and replicated across
// the zone, so it survives leader failover; the returned token is opaque and
// must be passed to UnlockResource. The error is service.ErrLockHeld when it
// stayed held, here or on another server, and a service.LocksUnavailableError
// when the zone can't give locks: it has no leader, or one that doesn't know yet
// which locks a server that went had. A server that sees fewer servers than
// server.cluster.min_cluster_size has no leader, so it gets no locks.
//
// A lock belongs to the call that got it. One that asks again for a resource it
// has already locked waits for itself, and is refused.
//
// Outside cluster mode (leaf nodes, and servers without a cluster address) the
// lock is local to this process, which is sufficient because no other process
// contends for it, and a held lock is refused at once.
func (c *Cluster) LockResource(resourceId string) (string, error) {
	if c.lockPool == nil {
		return c.lockResourceLocally(resourceId)
	}

	ctx, cancel := context.WithTimeout(context.Background(), resourceLockWait)
	defer cancel()

	lk, err := c.lockPool.Acquire(ctx, resourceId, ResourceLockTTL)
	if err != nil {
		err = c.lockRefusal(resourceId)
		c.logger.WithError(err).Debug("failed to lock resource", "resource_id", resourceId)
		return "", err
	}

	token := crypt.CreateKey()
	c.heldLocksMu.Lock()
	c.heldLocks[token] = lk
	c.heldLocksMu.Unlock()
	return token, nil
}

// lockRefusal says why a lock could not be had: the pool only tells that the
// time was up. The leader is asked, as no other server knows whether it gives
// locks, and only its word that something has the lock counts as that.
func (c *Cluster) lockRefusal(resourceId string) error {
	held, owner, token, _, err := c.lockPool.Query(resourceId)
	switch {
	case errors.Is(err, lock.ErrWarmingUp):
		return &service.LocksUnavailableError{Why: service.LocksRecovering}
	case errors.Is(err, lock.ErrNoLeader):
		return &service.LocksUnavailableError{Why: service.LocksNoLeader}
	case err != nil || !held:
		return &service.LocksUnavailableError{Why: service.LocksUnknown}
	}
	// What the try given up here was granted, if too few servers could confirm
	// it, is there until it is cancelled: nothing holds it.
	if owner == c.gossipCluster.LocalNode().ID && !c.holdsLock(token) {
		return &service.LocksUnavailableError{Why: service.LocksUnknown}
	}
	return service.ErrLockHeld
}

// holdsLock reports whether an operation on this server has the lock with the
// pool's token.
func (c *Cluster) holdsLock(token lock.Token) bool {
	c.heldLocksMu.Lock()
	defer c.heldLocksMu.Unlock()
	for _, lk := range c.heldLocks {
		if lk.Token() == token {
			return true
		}
	}
	return false
}

// UnlockResource releases a lock previously granted by LockResource. If the
// zone can't be told at once, as when its leader has just gone, the pool goes on
// trying in the background until the lock would have expired.
func (c *Cluster) UnlockResource(resourceId, unlockToken string) {
	if c.lockPool == nil {
		c.unlockResourceLocally(resourceId, unlockToken)
		return
	}

	c.heldLocksMu.Lock()
	lk, ok := c.heldLocks[unlockToken]
	delete(c.heldLocks, unlockToken)
	c.heldLocksMu.Unlock()
	if !ok {
		return // not a lock given out, or one already released
	}

	if err := lk.Release(); err != nil {
		c.logger.WithError(err).Debug("failed to release resource lock at once", "resource_id", resourceId)
	}
}

func (c *Cluster) lockResourceLocally(resourceId string) (string, error) {
	c.resourceLocksMux.Lock()
	defer c.resourceLocksMux.Unlock()

	if rl, exists := c.resourceLocks[resourceId]; exists {
		if rl.ExpiresAfter.After(time.Now().UTC()) && !rl.IsDeleted {
			return "", service.ErrLockHeld
		}
	}

	rl := &ResourceLock{
		Id:           resourceId,
		UnlockToken:  crypt.CreateKey(),
		UpdatedAt:    hlc.Now(),
		ExpiresAfter: time.Now().UTC().Add(ResourceLockTTL),
	}
	c.resourceLocks[resourceId] = rl

	return rl.UnlockToken, nil
}

func (c *Cluster) unlockResourceLocally(resourceId, unlockToken string) {
	c.resourceLocksMux.Lock()
	defer c.resourceLocksMux.Unlock()

	if rl, exists := c.resourceLocks[resourceId]; exists {
		if rl.UnlockToken == unlockToken {
			rl.IsDeleted = true
			rl.ExpiresAfter = time.Now().UTC().Add(ResourceLockTTL)
			rl.UpdatedAt = hlc.Now()
		}
	}
}

// RefreshRuntimeMetadata re-detects the runtimes this node offers, and
// those it can run restricted spaces on, into its gossip metadata. It runs
// every 30 seconds; the server also calls it once the relay has
// started, so the node advertises restriction without waiting for the tick.
func (c *Cluster) RefreshRuntimeMetadata() {
	if c == nil || c.gossipCluster == nil {
		return
	}
	m := c.gossipCluster.LocalMetadata()
	runtimes := runtime.DetectAllAvailableRuntimesWithKVM()
	if len(runtimes) > 0 {
		m.SetString("runtimes", strings.Join(runtimes, ","))
	} else {
		m.SetString("runtimes", "")
	}
	m.SetString("restricted", strings.Join(runtime.DetectNetRestrictionRuntimes(), ","))
}
