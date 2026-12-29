package agent_client

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/methods"
	"github.com/paularlott/knot/internal/syncproject"
)

const (
	maxConnectionAttempts = 5   // Maximum number of connection attempts before giving up
	logChannelBufferSize  = 200 // Size of the log message channel buffer
)

// Variables so that tests can shorten them.
var (
	agentStatePingInterval = 2 * time.Second

	// rediscoverCooldown is how long a server that has been given up on is left
	// alone before the discovery loop is allowed to dial it again, once each
	// time (see reportState). A server that is down but advertised by its peers
	// is then dialled every 4 to 6 seconds, rather than every state ping (~2s),
	// and one that comes back is in use again within that.
	rediscoverCooldown = 3 * time.Second
)

type AgentClient struct {
	defaultServerAddress   string      // Default server address to connect to
	spaceId                string      // Space ID for the agent client
	agentToken             string      // Agent authentication token (same across all servers in zone)
	agentCliToken          string      // the token handed to processes in the space
	locked                 atomic.Bool // the space has locked its processes out of knot
	syncProjectMu          sync.Mutex
	syncProject            *syncproject.Project        // the template's sync project, from the last registration
	syncProjectSeen        bool                        // a registration has said what it is
	syncProjectHook        func(*syncproject.Project)  // runs it
	syncFlushHook          func(context.Context) error // sends the sync projects' local changes, as the space stops
	serverURL              string                      // Server URL for API calls (any server in zone)
	credentialsMutex       sync.RWMutex
	serverListMutex        sync.RWMutex
	serverList             map[string]*agentServer
	knownServerAddresses   map[string]bool
	recentlyGaveUp         map[string]time.Time // address -> time the agent gave up on it (rediscovery cooldown)
	firstRegistrationMutex sync.Mutex
	firstRegistration      bool
	keysMutex              sync.Mutex
	lastPublicSSHKeys      []string
	lastPrivateSSHKey      string
	lastGitHubUsernames    []string
	sshPort                int
	usingInternalSSH       bool
	sshConfirmedLive       bool
	withTerminal           bool
	withVSCodeTunnel       bool
	withCodeServer         bool
	withSSH                bool
	withRunCommand         bool
	httpPortMap            map[string]string
	httpsPortMap           map[string]string
	defaultHttpPort        string // the first http port configured, else the first https port
	tcpPortMap             map[string]string
	logChannel             chan *msg.LogMessage
	logHistory             []*msg.LogMessage // the space's latest log lines: see keepLogMessage
	logHistoryBytes        int
	hadLog                 map[string]bool // addresses of servers given up on that had lines of the log; guarded by serverListMutex

	// Health check config — received from server at registration
	healthCheckMu            sync.RWMutex
	healthCheckType          string
	healthCheckConfig        string
	healthCheckSkipSSLVerify bool
	healthCheckTimeout       uint32
	healthCheckInterval      uint32
	healthCheckMaxFailures   uint32
	healthCheckAutoRestart   bool

	// Current health status — set by health check runner, read by reportState
	healthMu sync.RWMutex
	healthy  bool

	activityMu            sync.RWMutex
	activityWriteCount    uint32
	activityCreateCount   uint32
	activityDeleteCount   uint32
	activityRenameCount   uint32
	activityDistinctPaths uint32
	lastActivityAtUnix    int64
	// lastInteractionUnix is when the user last did something observable:
	// terminal input, a proxied connection or byte, a method call, a
	// run-command, or enough sustained CPU to look like work in progress.
	// Merged into the reported lastActivityAtUnix so the server's idle
	// detection (template idle timeout) sees it; on pro the filesystem
	// watcher feeds the same reported field.
	lastInteractionUnix atomic.Int64
	methodCallsTotal    atomic.Uint64
	httpRequestsTotal   atomic.Uint64
	tcpConnectionsTotal atomic.Uint64
	// activeMethodCalls is the number of method calls currently executing
	// (queued on the serial slot count as active). Reported to the servers
	// so an expiring pool lease can wait for in-flight work to finish.
	activeMethodCalls atomic.Int64

	methodMu     sync.RWMutex
	methodServer *methodServerProcess

	// methodRegMu is held over each change to what the servers have registered
	// and to lastReg, so that they agree: a server that connects while methods
	// are being registered is sent them afterwards, by republishMethods. Take
	// it before methodMu, lastRegMu and serverListMutex.
	methodRegMu sync.Mutex

	// lastReg is the most recently successful method registration. It's
	// re-published to the knot servers whenever the agent (re)connects, so a
	// knot-server restart doesn't lose the space's methods.
	lastRegMu sync.RWMutex
	lastReg   *methods.Registration

	// Log sink advertisement — from KNOT_LOG_SINK_PORT / KNOT_LOG_SINK_FORMAT.
	// 0 means the space is not a log sink. Pro servers mirror the owner's
	// other space logs here as CmdMirrorLog batches. The auth credentials are
	// agent-side only — they are never sent to the server or audited.
	logSinkPort     int
	logSinkFormat   string
	logSinkToken    string
	logSinkUsername string
	logSinkPassword string
}

func NewAgentClient(defaultServerAddress, spaceId string) *AgentClient {
	client := &AgentClient{
		defaultServerAddress: defaultServerAddress,
		spaceId:              spaceId,
		serverList:           make(map[string]*agentServer),
		knownServerAddresses: make(map[string]bool),
		recentlyGaveUp:       make(map[string]time.Time),
		firstRegistration:    true,
		lastPublicSSHKeys:    []string{},
		lastGitHubUsernames:  []string{},
		usingInternalSSH:     false,
		sshConfirmedLive:     false,
		withTerminal:         false,
		withVSCodeTunnel:     false,
		withCodeServer:       false,
		withSSH:              false,
		withRunCommand:       false,
		httpPortMap:          make(map[string]string),
		httpsPortMap:         make(map[string]string),
		tcpPortMap:           make(map[string]string),
		logChannel:           make(chan *msg.LogMessage, logChannelBufferSize),
		hadLog:               make(map[string]bool),
		healthy:              true,
		logSinkFormat:        defaultLogSinkFormat(),
	}
	// A freshly started space is not idle: seed the interaction clock so the
	// first report carries a non-zero activity timestamp.
	client.lastInteractionUnix.Store(time.Now().UTC().Unix())
	if port, err := strconv.Atoi(os.Getenv("KNOT_LOG_SINK_PORT")); err == nil && port > 0 && port < 65536 {
		client.logSinkPort = port
	}
	client.logSinkToken = os.Getenv("KNOT_LOG_SINK_TOKEN")
	client.logSinkUsername = os.Getenv("KNOT_LOG_SINK_USERNAME")
	client.logSinkPassword = os.Getenv("KNOT_LOG_SINK_PASSWORD")
	return client
}

// GetLogSinkPort returns the advertised log sink port (0 = not a sink).
func (c *AgentClient) GetLogSinkPort() int {
	return c.logSinkPort
}

// GetLogSinkFormat returns the format mirrored logs are written in.
func (c *AgentClient) GetLogSinkFormat() string {
	return c.logSinkFormat
}

func defaultLogSinkFormat() string {
	format := strings.ToLower(strings.TrimSpace(os.Getenv("KNOT_LOG_SINK_FORMAT")))
	switch format {
	case "vl", "victorialogs", "loki", "gelf", "json":
		if format == "victorialogs" {
			format = "vl"
		}
		return format
	default:
		return "vl"
	}
}

// markRediscoverCooldownLocked records that the agent has just given up on the
// given addresses so the discovery loop leaves them alone for rediscoverCooldown.
// The caller must hold serverListMutex for writing.
func (c *AgentClient) markRediscoverCooldownLocked(addresses ...string) {
	now := time.Now()
	for _, address := range addresses {
		c.recentlyGaveUp[address] = now
	}
}

// inRediscoverCooldownLocked reports whether the address was given up on
// recently enough that it should not be re-dialled yet. The caller must hold
// serverListMutex (read or write).
func (c *AgentClient) inRediscoverCooldownLocked(address string) bool {
	gaveUpAt, ok := c.recentlyGaveUp[address]
	if !ok {
		return false
	}
	return time.Since(gaveUpAt) < rediscoverCooldown
}

// clearRediscoverCooldownLocked removes any cooldown entry for the address. The
// caller must hold serverListMutex for writing.
func (c *AgentClient) clearRediscoverCooldownLocked(address string) {
	delete(c.recentlyGaveUp, address)
}

// discoverNewServersLocked filters advertised endpoints down to the ones that
// should be dialled as new servers: those not already known and not within the
// post-give-up cooldown. The caller must hold serverListMutex (read or write).
func (c *AgentClient) discoverNewServersLocked(endpoints []string) []string {
	var newServers []string
	for _, reportedServer := range endpoints {
		if c.knownServerAddresses[reportedServer] {
			continue
		}
		if c.inRediscoverCooldownLocked(reportedServer) {
			continue
		}
		if !stringInSlice(reportedServer, newServers) {
			newServers = append(newServers, reportedServer)
		}
	}
	return newServers
}

func (c *AgentClient) ConnectAndServe() {
	cfg := config.GetAgentConfig()
	c.sshPort = cfg.Port.SSH

	// The default web port is the first configured, http before https.
	c.defaultHttpPort = ""
	if len(cfg.Port.HTTPPorts) > 0 {
		c.defaultHttpPort = strings.SplitN(cfg.Port.HTTPPorts[0], "=", 2)[0]
	} else if len(cfg.Port.HTTPSPorts) > 0 {
		c.defaultHttpPort = strings.SplitN(cfg.Port.HTTPSPorts[0], "=", 2)[0]
	}

	// Build a map of available http ports
	ports := cfg.Port.HTTPPorts
	c.httpPortMap = make(map[string]string, len(ports))
	for _, port := range ports {
		var name string
		if strings.Contains(port, "=") {
			parts := strings.Split(port, "=")
			port = parts[0]
			name = parts[1]
		} else {
			name = port
		}

		c.httpPortMap[port] = name
	}

	// Build a map of available https ports
	ports = cfg.Port.HTTPSPorts
	c.httpsPortMap = make(map[string]string, len(ports))
	for _, port := range ports {
		var name string
		if strings.Contains(port, "=") {
			parts := strings.Split(port, "=")
			port = parts[0]
			name = parts[1]
		} else {
			name = port
		}

		c.httpsPortMap[port] = name
	}

	// Build a map of the available tcp ports
	ports = cfg.Port.TCPPorts
	c.tcpPortMap = make(map[string]string, len(ports))
	for _, port := range ports {
		var name string
		if strings.Contains(port, "=") {
			parts := strings.Split(port, "=")
			port = parts[0]
			name = parts[1]
		} else {
			name = port
		}

		c.tcpPortMap[port] = name
	}

	// Connect to the server that started the agent
	c.serverListMutex.Lock()
	connection := NewAgentServer(c.defaultServerAddress, c.spaceId, c)
	c.serverList[connection.address] = connection
	c.knownServerAddresses[connection.address] = true
	connection.ConnectAndServe()

	c.serverListMutex.Unlock()

	// Init log message transport
	go c.initLogMessages()

	// Start periodic status reporting
	go c.reportState()

	// Start health check runner
	go c.RunHealthChecks()
}

func (c *AgentClient) Shutdown() {
	// Stop the method server process before closing the connections. Its
	// methods stay registered until the session drops, when the knot server
	// removes them.
	c.stopMethodServer()

	c.serverListMutex.Lock()
	for _, server := range c.serverList {
		server.Shutdown()
	}
	c.serverList = make(map[string]*agentServer) // Clear the server list
	c.knownServerAddresses = make(map[string]bool)
	c.serverListMutex.Unlock()
}

func (c *AgentClient) GetSpaceId() string {
	return c.spaceId
}

// HasLiveServerConnection reports whether the agent currently has at least one
// knot server connection with a live mux session. Method registration can only
// be published once a session exists (publishMethods fails, without retry, if
// none is connected), so startup registration waits on this.
func (c *AgentClient) HasLiveServerConnection() bool {
	c.serverListMutex.RLock()
	defer c.serverListMutex.RUnlock()
	for _, server := range c.serverList {
		if server.muxSession != nil && !server.muxSession.IsClosed() {
			return true
		}
	}
	return false
}

func (c *AgentClient) GetAgentToken() string {
	c.credentialsMutex.RLock()
	defer c.credentialsMutex.RUnlock()
	return c.agentToken
}

// GetAgentCliToken returns the token for processes in the space, such as
// the knot command and scripts. The agent keeps its own token for the work
// the server asks of it, so the space can lock its processes out without
// stopping that.
func (c *AgentClient) GetAgentCliToken() string {
	c.credentialsMutex.RLock()
	defer c.credentialsMutex.RUnlock()
	return c.agentCliToken
}

// SpaceLocked reports whether the space has locked its processes out of knot
// (knot restrict --lock). The agent then refuses their requests,
// other than restarting or shutting the space down. The server says so in
// each registration response and pushes every change over the agent link.
func (c *AgentClient) SpaceLocked() bool {
	return c.locked.Load()
}

// OnTemplateSyncProject has run called with the template's sync project
// (nil for none) once a registration says what it is, and again on each
// registration after: the template may have changed while the agent was
// away. run decides whether anything changed.
func (c *AgentClient) OnTemplateSyncProject(run func(*syncproject.Project)) {
	c.syncProjectMu.Lock()
	defer c.syncProjectMu.Unlock()
	c.syncProjectHook = run
	if run != nil && c.syncProjectSeen {
		run(c.syncProject)
	}
}

// OnSyncFlush has flush called when the server asks for the sync
// projects' local changes to be sent, as the space is about to stop.
func (c *AgentClient) OnSyncFlush(flush func(context.Context) error) {
	c.syncProjectMu.Lock()
	defer c.syncProjectMu.Unlock()
	c.syncFlushHook = flush
}

// syncFlush runs the hook OnSyncFlush set, if any.
func (c *AgentClient) syncFlush(ctx context.Context) error {
	c.syncProjectMu.Lock()
	flush := c.syncFlushHook
	c.syncProjectMu.Unlock()
	if flush == nil {
		return nil
	}
	return flush(ctx)
}

// setTemplateSyncProject records the template's sync project from a
// registration, and passes it on.
func (c *AgentClient) setTemplateSyncProject(p *syncproject.Project) {
	c.syncProjectMu.Lock()
	defer c.syncProjectMu.Unlock()
	c.syncProject, c.syncProjectSeen = p, true
	if c.syncProjectHook != nil {
		c.syncProjectHook(p)
	}
}

func (c *AgentClient) GetServerURL() string {
	c.credentialsMutex.RLock()
	defer c.credentialsMutex.RUnlock()
	return c.serverURL
}

// MarkActivity records user-visible activity for idle detection. Safe on a
// nil client and cheap enough for per-chunk call sites (an atomic store of a
// unix second).
func (c *AgentClient) MarkActivity() {
	if c == nil {
		return
	}
	c.lastInteractionUnix.Store(time.Now().UTC().Unix())
}

func (c *AgentClient) snapshotActivityState() (uint32, uint32, uint32, uint32, uint32, int64) {
	c.activityMu.RLock()
	lastActivityAtUnix := c.lastActivityAtUnix
	c.activityMu.RUnlock()

	// Interactions and (on pro) filesystem writes both count as activity;
	// report whichever is more recent.
	if interaction := c.lastInteractionUnix.Load(); interaction > lastActivityAtUnix {
		lastActivityAtUnix = interaction
	}

	return c.activityWriteCount,
		c.activityCreateCount,
		c.activityDeleteCount,
		c.activityRenameCount,
		c.activityDistinctPaths,
		lastActivityAtUnix
}
