package agent_server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/paularlott/knot/internal/util/audit"

	"github.com/paularlott/knot/build"
	agentlogger "github.com/paularlott/knot/internal/agentapi/logger"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/health"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/spaceusage"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/syncproject"
	"github.com/paularlott/knot/internal/tunnel_server"
	"github.com/paularlott/knot/internal/util"
	"github.com/paularlott/knot/internal/util/crypt"
	"github.com/paularlott/knot/internal/util/loglimit"
	"github.com/paularlott/knot/internal/util/netrestrictenv"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/logger"
)

const (
	AGENT_SESSION_LOG_HISTORY = 1000 // Number of lines of log history to keep
)

// handleAgentConnection serves one agent connection; relayed is set when it
// came through the relay, i.e. from a restricted space.
func handleAgentConnection(conn net.Conn, relayed bool) {
	logger := log.WithGroup("agent")
	defer conn.Close()

	// New connection therefore we just wait for the registration message.
	// Nothing about the peer is known yet, so the message is held to the
	// pre-authentication size limit.
	var registerMsg msg.Register
	if err := msg.ReadMessageLimit(conn, &registerMsg, 5*time.Second, msg.MaxPreAuthMessageSize); err != nil {
		if agentRejectedCertificate(err) {
			logger.Warn("an agent rejected this server's agent TLS certificate: the space was started by a server with a different encryption key; every server in a zone must use the same encryption key (server.encrypt / --encrypt)",
				"remote", conn.RemoteAddr().String())
			return
		}
		// Exactly io.EOF: the peer closed before the first byte of the message,
		// as a health check or a port scan does. One cut short is
		// io.ErrUnexpectedEOF.
		if errors.Is(err, io.EOF) {
			logger.WithError(err).Debug("connection closed before registering:", "remote", conn.RemoteAddr().String())
			return
		}
		logger.WithError(err).Error("Error reading register message:")
		return
	}

	// Create response message
	response := msg.RegisterResponse{
		Version:          build.Version,
		Success:          false,
		SSHKeys:          []string{},
		GitHubUsernames:  []string{},
		Shell:            "",
		SSHHostSigner:    "",
		WithTerminal:     false,
		WithVSCodeTunnel: false,
		WithCodeServer:   false,
		WithSSH:          false,
		Freeze:           false,
	}

	// Registration must prove possession of the space's registration key
	// before anything else — not even the live-session check below — so an
	// unauthenticated peer can neither obtain the register response nor
	// evict a connected agent.
	if err := authenticateRegistration(conn, logger, &registerMsg); err != nil {
		logger.Warn("agent registration rejected", "space", registerMsg.SpaceId, "reason", err.Error())
		response.Error = err.Error()
		msg.WriteMessage(conn, &response)
		return
	}

	// Check if the agent is already registered
	session := GetSession(registerMsg.SpaceId)
	if session != nil {

		// Ping the old agent, if it fails then delete and allow the new agent to register
		if session.Ping() {
			logger.Error("Agent already registered:", "agent", registerMsg.SpaceId)
			msg.WriteMessage(conn, &response)
			return
		}

		// Delete the old agent session
		RemoveSession(registerMsg.SpaceId)
	}

	db := database.GetInstance()

	// Load the space from the database
	space, err := db.GetSpace(registerMsg.SpaceId)
	if err != nil {
		logger.Error("unknown space:", "space", registerMsg.SpaceId)
		msg.WriteMessage(conn, &response)
		return
	}

	// Check the version of the agent
	if !compareVersionMajorMinor(registerMsg.Version, build.Version) {
		// A restart whose start would be refused (versionRestartRefusal)
		// would leave the agent frozen and the space as it is, so the
		// agent registers as it is instead, and the refusal is logged.
		if refusal := versionRestartRefusal(space); refusal != nil {
			oversizedLimit.Log(logger.WithError(refusal).Warn, "version restart refused", space.Id,
				"version mismatch, but the space can't be restarted: leaving it running with its agent", "space_id", space.Id, "agent_version", registerMsg.Version, "expected_version", build.Version)
		} else {
			// Ask the agent to freeze while we reboot it
			response.Freeze = true
			msg.WriteMessage(conn, &response)

			// A space on another server is restarted by that one, as its agent
			// registers there too; the agent tries here again after a while
			if elsewhere, _ := service.ShouldForwardToNode(space.NodeId); elsewhere {
				logger.Info("version mismatch, leaving the space to its server", "agent_version", registerMsg.Version, "expected_version", build.Version)
				return
			}
			logger.Info("version mismatch, restarting space", "agent_version", registerMsg.Version, "expected_version", build.Version)

			// Restart the space
			time.Sleep(2 * time.Second)
			if err := service.GetContainerService().RestartSpace(space); err != nil {
				oversizedLimit.Log(logger.WithError(err).Warn, "version restart failed", space.Id,
					"version mismatch, but restarting the space failed", "space_id", space.Id)
			}
			return
		}
	}

	// Load the template from the database
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		logger.Error("unknown template:", "template", space.TemplateId)
		msg.WriteMessage(conn, &response)
		return
	}

	// Taken before the keys are read, so a change since is seen as one
	sshKeySources := SSHKeySources(space)

	// Load the user that owns the space
	user, err := SSHKeyOwner(space)
	if err != nil {
		logger.Error("unknown user:", "agent", space.UserId)
		msg.WriteMessage(conn, &response)
		return
	}

	dropRestrictedOffers(&registerMsg, space, relayed)

	// Create a new session and start listening
	session = NewSession(registerMsg.SpaceId, registerMsg.Version)
	session.SSHKeySources = sshKeySources
	session.UserId = space.UserId
	session.Username = user.Username
	session.SpaceName = space.Name
	session.ViaRelay = relayed
	session.Restricted = relayed || service.SpaceRestrictions(space) != nil
	clearAgentLossFailures(registerMsg.SpaceId)
	addSession(session)
	defer DisconnectSession(registerMsg.SpaceId, session)

	// Return the SSH key and GitHub username
	response.Success = true
	response.Shell = space.Shell
	response.SSHHostSigner = space.SSHHostSigner
	response.WithTerminal = template.WithTerminal
	response.WithVSCodeTunnel = template.WithVSCodeTunnel
	response.WithCodeServer = template.WithCodeServer
	response.WithSSH = template.WithSSH
	response.WithRunCommand = template.WithRunCommand

	if user.SSHPublicKey != "" {
		response.SSHKeys = append(response.SSHKeys, util.SplitSSHPublicKeys(user.SSHPublicKey)...)
	}
	// A restricted space gets the owner's private key only with restrictions
	// ssh_key: true; the public keys always go.
	if service.GivesSSHKey(space, template, relayed) {
		response.SSHPrivateKey = util.DecryptSSHPrivateKey(config.GetServerConfig().EncryptionKey, user.SSHPrivateKey)
	}
	if user.GitHubUsername != "" {
		response.GitHubUsernames = append(response.GitHubUsernames, user.GitHubUsername)
	}

	// If space shared then get the keys from shared users
	for _, sharedUser := range SSHKeyShares(space) {
		if sharedUser.SSHPublicKey != "" {
			response.SSHKeys = append(response.SSHKeys, util.SplitSSHPublicKeys(sharedUser.SSHPublicKey)...)
		}
		if sharedUser.GitHubUsername != "" {
			response.GitHubUsernames = append(response.GitHubUsernames, sharedUser.GitHubUsername)
		}
	}

	// Generate agent token for authentication
	cfg := config.GetServerConfig()
	agentToken, err := crypt.GenerateAgentToken(space.Id, user.Id, cfg.Zone, cfg.EncryptionKey)
	if err != nil {
		logger.WithError(err).Error("failed to generate agent token")
		msg.WriteMessage(conn, &response)
		return
	}
	response.AgentToken = agentToken
	response.Locked = space.Restrictions.Active && space.Restrictions.Locked
	if response.AgentCliToken, err = crypt.GenerateAgentCliToken(space.Id, user.Id, cfg.Zone, cfg.EncryptionKey); err != nil {
		logger.WithError(err).Error("failed to generate agent cli token")
		msg.WriteMessage(conn, &response)
		return
	}
	response.ServerURL = cfg.URL
	response.AgentEndpoint = cfg.AgentEndpoint
	response.HealthCheckType = template.HealthCheckType
	response.HealthCheckConfig = template.HealthCheckConfig
	response.HealthCheckSkipSSLVerify = template.HealthCheckSkipSSLVerify
	response.HealthCheckTimeout = template.HealthCheckTimeout
	response.HealthCheckInterval = template.HealthCheckInterval
	response.HealthCheckMaxFailures = template.HealthCheckMaxFailures
	response.HealthCheckAutoRestart = template.HealthCheckAutoRestart
	// A temporary forward ends with the agent that ran it: an agent
	// registering for the first time since it started runs none of the
	// space's earlier forwards, so their grants go. A reconnect to one
	// server keeps them, the agent still runs them; either way the agent
	// is never asked to restore one.
	if registerMsg.FirstRegistration {
		if err := service.PruneTemporaryForwards(space); err != nil {
			logger.WithError(err).Error("failed to drop temporary port forwards", "space_id", space.Id)
		}
	}

	// Translate port forward space UUIDs to names for the agent
	portForwards := make([]model.PortForwardEntry, 0, len(space.PortForwards))
	for _, pf := range space.PortForwards {
		if pf.Temporary {
			continue
		}
		name := pf.Space
		if targetSpace, err := db.GetSpace(pf.Space); err == nil && targetSpace != nil {
			name = targetSpace.Name
		}
		portForwards = append(portForwards, model.PortForwardEntry{
			LocalPort:  pf.LocalPort,
			Space:      name,
			RemotePort: pf.RemotePort,
		})
	}
	response.PortForwards = portForwards
	response.Jobs = space.Jobs
	response.JobsEnabled = space.JobsEnabled
	response.SyncProject = templateSyncProject(template, space, user, logger)

	// Write the response
	if err := msg.WriteMessage(conn, &response); err != nil {
		logger.WithError(err).Error("Error writing register response:")
		return
	}

	// Open the mux session
	mux, err := yamux.Server(conn, &yamux.Config{
		AcceptBacklog:          256,
		EnableKeepAlive:        true,
		KeepAliveInterval:      30 * time.Second,
		ConnectionWriteTimeout: 30 * time.Second,
		MaxStreamWindowSize:    4 * 1024 * 1024, // 4MB — 256KB default is too small for file transfers
		StreamCloseTimeout:     3 * time.Minute,
		StreamOpenTimeout:      3 * time.Second,
		LogOutput:              nil,
		Logger:                 agentlogger.NewMuxLogger(),
	})
	if err != nil {
		logger.WithError(err).Error("creating mux session:")
		return
	}
	if !session.setConnected(mux) {
		logger.Info("session removed or replaced while its agent registered", "space_id", space.Id)
		mux.Close()
		return
	}

	// Not before, as whoever is told may use the session
	if shouldMarkHealthyOnRegistration(template) {
		prev := health.Get(registerMsg.SpaceId)
		service.SetSpaceHealth(registerMsg.SpaceId, true, 0)
		if prev == nil || !prev.Healthy {
			sse.PublishSpaceChanged(space.Id, space.UserId)
		}
	}

	// If manual template then record spaces start time
	if template.IsManual() {
		space.UpdatedAt = hlc.Now()
		space.StartedAt = time.Now().UTC()
		if err := db.SaveSpace(space, []string{"UpdatedAt", "StartedAt"}); err != nil {
			logger.WithError(err).Error("updating space start time:")
			return
		}
	}

	logger.Debug("session created", "space_name", space.Name)

	// Log sink registration is Pro-only (hook nil in Core); agents advertise
	// a sink via the register message regardless of server edition.
	if registerMsg.LogSinkPort > 0 && LogSinkRegisterHook != nil {
		LogSinkRegisterHook(session, user, registerMsg.LogSinkPort, registerMsg.LogSinkFormat)
	}

	// Loop forever waiting for connections on the mux session
	sentMissed := false
	for {
		// Accept a new connection
		stream, err := session.MuxSession.Accept()
		if err != nil {

			// If error is session shutdown
			if err == yamux.ErrSessionShutdown {
				logger.Info("session shutdown:", "session_id", session.Id)
				return
			}

			if connectionClosed(err) {
				logger.Info("agent disconnected:", "session_id", session.Id)
				return
			}

			logger.WithError(err).Error("accepting connection:")
			return
		}

		// The agent has set itself up from the register response, which may
		// take longer than a stream to it may take to open
		if !sentMissed {
			sentMissed = true
			go session.sendMissedUpdates(&response, space.TemplateId)
		}

		// Handle the connection
		go handleAgentSession(stream, session)
	}
}

// connectionClosed reports whether err, from the agent's mux session or one of
// its streams, only says that the other side or this one closed it, as when a
// space stops. A reset, a missed keepalive or a frame cut short is not that:
// the agent was lost.
func connectionClosed(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, yamux.ErrSessionShutdown) || errors.Is(err, net.ErrClosed)
}

func shouldMarkHealthyOnRegistration(template *model.Template) bool {
	return template != nil &&
		(template.HealthCheckType == "" ||
			template.HealthCheckType == model.HealthCheckNone ||
			template.HealthCheckType == model.HealthCheckAgent)
}

// maxLogMessageSize caps one log message from an agent. The agent's own
// ingest accepts a VictoriaLogs jsonline record of up to 1 MiB, and when the
// record has no message field it sends the raw line as the message as well
// as its fields, so an honest record can approach 2 MiB; the cap leaves
// headroom over that. The session keeps AGENT_SESSION_LOG_HISTORY messages
// whatever their size, so with the general 1 GiB cap (msg.MaxMessageSize)
// an agent in a restricted space could pin about 1 TB; with this one, 4 GB
// at most. A larger message is read and thrown away, and the session goes
// on: the agent would otherwise resend it from its backlog on every
// reconnect and no later log message would get through. Current agents trim
// what they send to stay well under it (msg.TrimLogMessage).
const maxLogMessageSize = msg.MaxLogMessageSize

// maxStateMessageSize caps an agent's state report. It is counters and
// flags plus the space's TCP and HTTP port maps (port number to name); a
// space has a handful of ports, and even every one of the 65,535 with a
// short name fits in 1 MiB.
const maxStateMessageSize = 1 << 20

// maxSpaceVarMessageSize caps a custom field update from an agent: the
// value, at most service.MaxCustomFieldValueSize, the field's name and the
// encoding. A restricted space may send these for the fields its template
// lists, and the value is stored and gossiped.
const maxSpaceVarMessageSize = service.MaxCustomFieldValueSize + msg.MaxSmallMessageSize

// maxEventMessageSize caps an event from an agent; the agent checks an
// event against it before sending (see msg.MaxEventMessageSize).
const maxEventMessageSize = msg.MaxEventMessageSize

// oversizedLimit rate limits the warnings an agent can provoke as fast as it
// likes, per kind and session: oversized messages (a log message dropped, a
// custom field update or event refused) and what a restricted space is
// refused (a command, a custom field read, an event, an egress connection).
var oversizedLimit loglimit.Limiter

func handleAgentSession(stream net.Conn, session *Session) {
	defer stream.Close()

	for {

		// Read the command
		cmd, err := msg.ReadCommand(stream)
		if err != nil {
			if connectionClosed(err) {
				// The normal end of a stream, after its last command
				log.WithError(err).Debug("session stream closed:", "session_id", session.Id)
				return
			}
			log.WithError(err).Error("session reading command:")
			return
		}

		// A restricted space's agent may initiate only what
		// restrictedCommandAllowed lists.
		if !restrictedCommandAllowed(cmd) && sessionRestrictions(session) != nil {
			oversizedLimit.Log(log.Warn, "refused command", session.Id,
				"refused agent command from a restricted space", "space_id", session.Id, "cmd", cmd)
			return
		}

		switch cmd {
		case byte(msg.CmdUpdateState):

			// Read the state message
			var state msg.AgentState
			if err := msg.ReadMessageLimit(stream, &state, 5*time.Second, maxStateMessageSize); err != nil {
				log.WithError(err).Error("reading state message:")
				return
			}

			dropInvalidPorts(state.HttpPorts)

			// Get the session and update the state
			if session != nil {
				// Check if state actually changed
				stateChanged := session.HasCodeServer != state.HasCodeServer ||
					session.SSHPort != state.SSHPort ||
					session.VNCHttpPort != state.VNCHttpPort ||
					session.HasTerminal != state.HasTerminal ||
					session.HasVSCodeTunnel != state.HasVSCodeTunnel ||
					session.VSCodeTunnelName != state.VSCodeTunnelName ||
					!mapsEqual(session.TcpPorts, state.TcpPorts) ||
					!mapsEqual(session.HttpPorts, state.HttpPorts) ||
					session.DefaultHttpPort != state.DefaultHttpPort

				session.HasCodeServer = state.HasCodeServer
				session.SSHPort = state.SSHPort
				session.VNCHttpPort = state.VNCHttpPort
				session.HasTerminal = state.HasTerminal
				session.TcpPorts = state.TcpPorts
				session.HttpPorts = state.HttpPorts
				session.DefaultHttpPort = state.DefaultHttpPort
				session.HasVSCodeTunnel = state.HasVSCodeTunnel
				session.VSCodeTunnelName = state.VSCodeTunnelName
				session.CPUPercent = state.CPUPercent
				session.CPUCores = state.CPUCores
				session.MemoryUsedBytes = state.MemoryUsedBytes
				session.MemoryLimitBytes = state.MemoryLimitBytes
				session.DiskUsedBytes = state.DiskUsedBytes
				session.DiskLimitBytes = state.DiskLimitBytes
				session.ActivityWriteCount = state.ActivityWriteCount
				session.ActivityCreateCount = state.ActivityCreateCount
				session.ActivityDeleteCount = state.ActivityDeleteCount
				session.ActivityRenameCount = state.ActivityRenameCount
				session.ActivityDistinctPaths = state.ActivityDistinctPaths
				session.LastActivityAtUnix = state.LastActivityAtUnix
				now := time.Now().UTC()
				lastStateAt := session.GetLastStateAt()
				if !lastStateAt.IsZero() {
					elapsed := now.Sub(lastStateAt).Seconds()
					if elapsed > 0 {
						session.MethodRPS = float64(deltaCounter(state.MethodCallsTotal, session.MethodCallsTotal)) / elapsed
						session.HTTPRPS = float64(deltaCounter(state.HTTPRequestsTotal, session.HTTPRequestsTotal)) / elapsed
						session.TCPRPS = float64(deltaCounter(state.TCPConnectionsTotal, session.TCPConnectionsTotal)) / elapsed
					}
				}
				session.MethodCallsTotal = state.MethodCallsTotal
				session.HTTPRequestsTotal = state.HTTPRequestsTotal
				session.TCPConnectionsTotal = state.TCPConnectionsTotal
				session.ActiveMethodCalls = state.ActiveMethodCalls
				session.SetLastStateAt(now)
				clearAgentLossFailures(session.Id)

				// Catches a change this server wasn't sent
				spaceconn.SpaceChanged(session.Id)

				db := database.GetInstance()
				space, err := db.GetSpace(session.Id)
				if err == nil && space.UserId != session.UserId {
					// Transferred, here or on another server: the agent
					// connects again by itself, as the new owner's.
					session.logger.Info("space has a new owner, closing its agent's session", "space_id", space.Id)
					DisconnectSession(session.Id, session)
					return
				}
				if err == nil {
					spaceusage.RecordFromAgentState(space.Id, space.UserId, &state)
					session.refreshSSHKeys(space)
				}

				// Update health status if changed
				prev := health.Get(session.Id)
				if prev == nil || prev.Healthy != state.Healthy {
					service.SetSpaceHealth(session.Id, state.Healthy, 0)
					stateChanged = true
				}
				session.setReported()

				// Only send SSE event if state actually changed
				if stateChanged {
					if err == nil {
						sse.PublishSpaceChanged(space.Id, space.UserId)
					}
				}
			}

			// Return the list of agent server endpoints
			reply := msg.AgentStateReply{
				Endpoints: service.GetTransport().GetAgentEndpoints(),
			}
			if err := msg.WriteMessage(stream, &reply); err != nil {
				log.WithError(err).Error("writing agent state reply:")
				return
			}

		case byte(msg.CmdSSHPortAuthResult):
			var authResult msg.SSHAuthResultMessage
			if err := msg.ReadMessageLimit(stream, &authResult, 5*time.Second, msg.MaxSmallMessageSize); err != nil {
				log.WithError(err).Error("reading ssh auth result:")
				return
			}

			session.auditSSHAuth(authResult)

		case byte(msg.CmdLogMessage):
			var logMsg msg.LogMessage
			if err := msg.ReadMessageOrSkip(stream, &logMsg, 5*time.Second, maxLogMessageSize); err != nil {
				if errors.Is(err, msg.ErrMessageSkipped) {
					oversizedLimit.Log(log.WithError(err).Warn, "oversized log message", session.Id,
						"dropped an oversized log message from the agent", "space_id", session.Id)
					continue
				}
				log.WithError(err).Error("reading log message:")
				return
			}

			session.LogHistoryMutex.Lock()
			session.LogHistory = append(session.LogHistory, &logMsg)

			if len(session.LogHistory) > AGENT_SESSION_LOG_HISTORY {
				session.LogHistory = session.LogHistory[len(session.LogHistory)-AGENT_SESSION_LOG_HISTORY:]
			}

			// Notify all log sinks, before the history is unlocked: see
			// RegisterLogListener
			session.LogListenersMutex.RLock()
			for _, c := range session.LogListeners {
				select {
				case c <- &logMsg:
				default:
					// Channel full, skip
				}
			}
			session.LogListenersMutex.RUnlock()
			session.LogHistoryMutex.Unlock()

			// Mirror to the owner's log sinks (Pro; hook nil in Core). The
			// leader gating lives inside the Pro implementation.
			if LogSinkMirrorHook != nil {
				LogSinkMirrorHook(session.Id, session.UserId, session.Username, session.SpaceName, &logMsg)
			}

		case byte(msg.CmdUpdateSpaceNote):
			var spaceNote msg.SpaceNote
			if err := msg.ReadMessage(stream, &spaceNote); err != nil {
				log.WithError(err).Error("reading space note message:")
				return
			}

			// Load the space from the database
			db := database.GetInstance()
			space, err := db.GetSpace(session.Id)
			if err != nil {
				log.Error("unknown space:", "agent", session.Id)
				return
			}

			// Update note and save it
			space.Note = spaceNote.Note
			space.UpdatedAt = hlc.Now()
			if err := db.SaveSpace(space, []string{"Note", "UpdatedAt"}); err != nil {
				log.WithError(err).Error("updating space note:")
				return
			}

			service.GetTransport().GossipSpace(space)

			// Single shot command so done
			return

		case byte(msg.CmdUpdateSpaceVar):
			// The agent waits for the outcome, so knot agent set-field
			// reports what happened.
			reply := func(errText string) {
				msg.WriteMessage(stream, &msg.SpaceVarResponse{Error: errText})
			}
			var spaceVar msg.SpaceVar
			if err := msg.ReadMessageOrSkip(stream, &spaceVar, 5*time.Second, maxSpaceVarMessageSize); err != nil {
				if errors.Is(err, msg.ErrMessageSkipped) {
					oversizedLimit.Log(log.Warn, "oversized custom field update", session.Id,
						"refused an oversized custom field update from the agent", "space_id", session.Id)
					reply(fmt.Sprintf("the custom field value is too large, the limit is %d bytes", service.MaxCustomFieldValueSize))
					return
				}
				log.WithError(err).Error("reading space var message:")
				return
			}
			if refusal := service.CustomFieldValueTooLarge(spaceVar.Name, spaceVar.Value); refusal != "" {
				oversizedLimit.Log(log.Warn, "oversized custom field update", session.Id,
					"refused an oversized custom field update from the agent", "space_id", session.Id, "name", spaceVar.Name)
				reply(refusal)
				return
			}
			if res := sessionRestrictions(session); res != nil && !res.FieldListed(spaceVar.Name) {
				reply(fmt.Sprintf("this space is restricted: custom field %q is not one it may update", spaceVar.Name))
				return
			}

			// Load the space from the database
			db := database.GetInstance()
			space, err := db.GetSpace(session.Id)
			if err != nil {
				log.Error("unknown space:", "agent", session.Id)
				reply("unknown space")
				return
			}

			// Get the template to validate field name
			template, err := db.GetTemplate(space.TemplateId)
			if err != nil {
				log.WithError(err).Error("failed to get template:")
				reply("the space's template cannot be read")
				return
			}

			// Check if field is defined in template
			fieldDefined := false
			for _, field := range template.CustomFields {
				if field.Name == spaceVar.Name {
					fieldDefined = true
					break
				}
			}

			if !fieldDefined {
				log.Error("custom field not defined in template:", "name", spaceVar.Name)
				reply(fmt.Sprintf("custom field %q is not defined in the space's template", spaceVar.Name))
				return
			}

			// Find and update the custom field if it exists, or add it
			found := false
			for i := range space.CustomFields {
				if space.CustomFields[i].Name == spaceVar.Name {
					space.CustomFields[i].Value = spaceVar.Value
					found = true
					break
				}
			}

			if !found {
				space.CustomFields = append(space.CustomFields, model.SpaceCustomField{
					Name:  spaceVar.Name,
					Value: spaceVar.Value,
				})
			}

			// Save the space
			space.UpdatedAt = hlc.Now()
			if err := db.SaveSpace(space, []string{"CustomFields", "UpdatedAt"}); err != nil {
				log.WithError(err).Error("updating space var:")
				reply("the custom field could not be saved")
				return
			}

			service.GetTransport().GossipSpace(space)
			reply("")

			// Single shot command so done
			return

		case byte(msg.CmdGetSpaceVar):
			var spaceGetVar msg.SpaceGetVar
			if err := msg.ReadMessageLimit(stream, &spaceGetVar, 5*time.Second, msg.MaxSmallMessageSize); err != nil {
				log.WithError(err).Error("reading space get var message:")
				return
			}
			if res := sessionRestrictions(session); res != nil && !res.FieldListed(spaceGetVar.Name) {
				oversizedLimit.Log(log.Warn, "refused custom field read", session.Id,
					"refused reading a custom field from a restricted space", "space_id", session.Id, "name", spaceGetVar.Name)
				msg.WriteMessage(stream, &msg.SpaceGetVarResponse{Error: fmt.Sprintf("this space is restricted: custom field %q is not one it may read", spaceGetVar.Name)})
				return
			}

			// Load the space from the database
			db := database.GetInstance()
			space, err := db.GetSpace(session.Id)
			if err != nil {
				log.Error("unknown space:", "agent", session.Id)
				return
			}

			// Get the template to validate field name
			template, err := db.GetTemplate(space.TemplateId)
			if err != nil {
				log.WithError(err).Error("failed to get template:")
				return
			}

			// Check if field is defined in template
			fieldDefined := false
			for _, field := range template.CustomFields {
				if field.Name == spaceGetVar.Name {
					fieldDefined = true
					break
				}
			}

			if !fieldDefined {
				log.Error("custom field not defined in template:", "name", spaceGetVar.Name)
				msg.WriteMessage(stream, &msg.SpaceGetVarResponse{Error: fmt.Sprintf("custom field %q is not defined in the space's template", spaceGetVar.Name)})
				return
			}

			// Find the custom field value (empty string if not set)
			value := ""
			for i := range space.CustomFields {
				if space.CustomFields[i].Name == spaceGetVar.Name {
					value = space.CustomFields[i].Value
					break
				}
			}

			// Send response
			response := msg.SpaceGetVarResponse{
				Value: value,
			}
			if err := msg.WriteMessage(stream, &response); err != nil {
				log.WithError(err).Error("writing get var response:")
				return
			}

			// Single shot command so done
			return

		case byte(msg.CmdTunnelPortConnection):
			var reversePort msg.TcpPort
			if err := msg.ReadMessageLimit(stream, &reversePort, 5*time.Second, msg.MaxSmallMessageSize); err != nil {
				log.WithError(err).Error("reading reverse port message:")
				return
			}

			tunnel_server.TunnelAgentPort(session.Id, reversePort.Port, stream)
			return

		case byte(msg.CmdSpaceStop):
			// Load the space from the database
			db := database.GetInstance()
			space, err := db.GetSpace(session.Id)
			if err != nil {
				log.Error("unknown space:", "agent", session.Id)
				return
			}

			service.GetContainerService().StopSpace(space)

			// Single shot command so done
			return

		case byte(msg.CmdSpaceRestart):
			// Load the space from the database
			db := database.GetInstance()
			space, err := db.GetSpace(session.Id)
			if err != nil {
				log.Error("unknown space:", "agent", session.Id)
				return
			}

			service.GetContainerService().RestartSpace(space)

			// Single shot command so done
			return

		case byte(msg.CmdAddPortForward):
			handleAddPortForward(stream, session)
			return

		case byte(msg.CmdRemovePortForward):
			handleRemovePortForward(stream, session)
			return

		case byte(msg.CmdRegisterMethods):
			handleRegisterMethods(stream, session)
			return

		case byte(msg.CmdUnregisterMethods):
			handleUnregisterMethods(stream, session)
			return

		case byte(msg.CmdEvent):
			handleEvent(stream, session)
			return

		case byte(msg.CmdPeerRequestIntro):
			var req msg.PeerRequestIntro
			if err := msg.ReadMessageLimit(stream, &req, 5*time.Second, msg.MaxSmallMessageSize); err != nil {
				log.WithError(err).Error("reading peer request intro:")
				return
			}
			msg.WriteMessage(stream, &msg.PeerIntroduce{})

		case byte(msg.CmdPortForwardNotify):
			db := database.GetInstance()
			if space, err := db.GetSpace(session.Id); err == nil && space != nil {
				sse.PublishPortForwardChanged(session.Id, space.UserId)
			}

		default:
			if handler := streamHandler(cmd); handler != nil {
				// Personal secrets, answered by Knot Pro's handler, reach a
				// restricted space only with restrictions user_secrets: true.
				if cmd == byte(msg.CmdResolveUserSecret) {
					if res := sessionRestrictions(session); res != nil && !res.UserSecrets {
						refuseUserSecret(stream, session)
						return
					}
				}
				handler(stream, session)
				return
			}
			log.Error("unknown command from agent:", "cmd", cmd)
			return
		}
	}
}

func handleEvent(stream net.Conn, session *Session) {
	var eventMsg msg.Event
	if err := msg.ReadMessageOrSkip(stream, &eventMsg, 5*time.Second, maxEventMessageSize); err != nil {
		if errors.Is(err, msg.ErrMessageSkipped) {
			oversizedLimit.Log(log.Warn, "oversized event", session.Id,
				"refused an oversized event from the agent", "space_id", session.Id)
			msg.WriteMessage(stream, &msg.EventReply{Error: fmt.Sprintf("the event is too large, the limit is %d bytes", maxEventMessageSize)})
			return
		}
		log.WithError(err).Error("reading event message:")
		return
	}

	// A restricted space raises events only with restrictions events: true:
	// an event can run the owner's event scripts.
	if res := sessionRestrictions(session); res != nil && !res.Events {
		oversizedLimit.Log(log.Warn, "refused event", session.Id,
			"refused an event from a restricted space", "space_id", session.Id, "event_type", eventMsg.EventType)
		msg.WriteMessage(stream, &msg.EventReply{Error: netrestrictenv.EventRefusal})
		return
	}

	log.Trace("received event from agent", "event_id", eventMsg.EventId, "event_type", eventMsg.EventType, "space_id", session.Id)

	var payload map[string]interface{}
	if len(eventMsg.Payload) > 0 {
		if err := json.Unmarshal(eventMsg.Payload, &payload); err != nil {
			log.WithError(err).Warn("failed to unmarshal event payload")
			payload = nil
		}
	}

	var userId string
	if space, err := database.GetInstance().GetSpace(session.Id); err == nil {
		userId = space.UserId
	}

	// Processes in a space act as its owner, so the owner raised the event.
	service.RaiseCustomEvent(eventMsg.EventId, eventMsg.EventType, session.Id, userId, userId, payload)

	var reply msg.EventReply
	if err := msg.WriteMessage(stream, &reply); err != nil {
		log.WithError(err).Error("writing event reply:")
		return
	}
}

// versionRestartRefusal returns the refusal a restart of the space would
// meet (service.CheckStart), or nil.
func versionRestartRefusal(space *model.Space) error {
	db := database.GetInstance()
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil || template == nil {
		return nil
	}
	user, err := db.GetUser(space.UserId)
	if err != nil {
		user = nil
	}
	return service.CheckStart(space, template, user)
}

func deltaCounter(current, previous uint64) uint64 {
	if current < previous {
		return current
	}
	return current - previous
}

func compareVersionMajorMinor(version1, version2 string) bool {
	// Split versions by dots
	parts1 := strings.Split(version1, ".")
	parts2 := strings.Split(version2, ".")

	// Need at least 2 parts for major.minor comparison
	if len(parts1) < 2 || len(parts2) < 2 {
		return false
	}

	// Compare major version (first part)
	if parts1[0] != parts2[0] {
		return false
	}

	// Compare minor version (second part)
	if parts1[1] != parts2[1] {
		return false
	}

	return true
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func handleAddPortForward(stream net.Conn, session *Session) {
	var addMsg msg.AddPortForwardMsg
	if err := msg.ReadMessageLimit(stream, &addMsg, 5*time.Second, msg.MaxSmallMessageSize); err != nil {
		log.WithError(err).Error("reading add port forward message:")
		return
	}

	db := database.GetInstance()
	space, err := db.GetSpace(session.Id)
	if err != nil {
		log.Error("unknown space:", "agent", session.Id)
		return
	}

	// Replace existing entry with same LocalPort, or append
	found := false
	for i := range space.PortForwards {
		if space.PortForwards[i].LocalPort == addMsg.LocalPort {
			space.PortForwards[i] = addMsg.PortForwardEntry
			found = true
			break
		}
	}
	if !found {
		space.PortForwards = append(space.PortForwards, addMsg.PortForwardEntry)
	}

	space.UpdatedAt = hlc.Now()
	if err := db.SaveSpace(space, []string{"PortForwards", "UpdatedAt"}); err != nil {
		log.WithError(err).Error("updating space port forwards:")
		return
	}

	service.GetTransport().GossipSpace(space)
	log.Info("added persistent port forward to space", "space_id", session.Id, "local_port", addMsg.LocalPort)
}

func handleRemovePortForward(stream net.Conn, session *Session) {
	var removeMsg msg.RemovePortForwardMsg
	if err := msg.ReadMessageLimit(stream, &removeMsg, 5*time.Second, msg.MaxSmallMessageSize); err != nil {
		log.WithError(err).Error("reading remove port forward message:")
		return
	}

	db := database.GetInstance()
	space, err := db.GetSpace(session.Id)
	if err != nil {
		log.Error("unknown space:", "agent", session.Id)
		return
	}

	filtered := space.PortForwards[:0]
	for _, pf := range space.PortForwards {
		if pf.LocalPort != removeMsg.LocalPort {
			filtered = append(filtered, pf)
		}
	}
	space.PortForwards = filtered

	space.UpdatedAt = hlc.Now()
	if err := db.SaveSpace(space, []string{"PortForwards", "UpdatedAt"}); err != nil {
		log.WithError(err).Error("updating space port forwards:")
		return
	}

	service.GetTransport().GossipSpace(space)
	log.Info("removed persistent port forward from space", "space_id", session.Id, "local_port", removeMsg.LocalPort)
}

// authenticateRegistration runs the registration proof-of-possession
// handshake before any space state is touched. An agent that presents a
// nonce gets a server nonce and must answer with a proof derived from the
// space's registration key. Agents without a nonce are legacy (pre-key
// spaces) and only pass while the space has not been provisioned with a key.
func authenticateRegistration(conn net.Conn, logger logger.Logger, registerMsg *msg.Register) error {
	cfg := config.GetServerConfig()

	if registerMsg.Nonce == "" {
		// Agents are provisioned with their key at container create (manual
		// agents get it shown next to the space id); the TLS-only listener
		// already excludes pre-upgrade agents, so a key-less registration is
		// an impostor or an outdated manual-agent command.
		return fmt.Errorf("registration key required")
	}

	serverNonce, err := crypt.NewAgentNonce()
	if err != nil {
		return fmt.Errorf("nonce generation failed")
	}
	if err := msg.WriteMessage(conn, &msg.RegisterChallenge{ServerNonce: serverNonce}); err != nil {
		return fmt.Errorf("challenge write failed")
	}

	var proofMsg msg.Register
	if err := msg.ReadMessageLimit(conn, &proofMsg, 5*time.Second, msg.MaxPreAuthMessageSize); err != nil {
		return fmt.Errorf("proof read failed")
	}

	key := crypt.AgentRegistrationKey(cfg.EncryptionKey, registerMsg.SpaceId)
	expected := crypt.AgentRegistrationProof(key, registerMsg.SpaceId, registerMsg.Nonce, serverNonce)
	if !crypt.VerifyAgentRegistrationProof(expected, proofMsg.Proof) {
		return fmt.Errorf("invalid registration proof")
	}
	return nil
}

// auditSSHAuth records a public-key authentication attempt against a space's
// agent-managed SSH server when server.audit.space_sessions is enabled. The
// agent reports one result per key offered, so a client trying several keys
// yields a failure per key plus a final success. Only the zone leader emits —
// every server receives the report, but the entry gossips to all stores, so
// leaderless gating keeps one entry per attempt cluster-wide.
func (s *Session) auditSSHAuth(result msg.SSHAuthResultMessage) {
	cfg := config.GetServerConfig()
	if cfg == nil || !cfg.Audit.SpaceSessions {
		return
	}
	if t := service.GetTransport(); t != nil && !t.IsLeader() {
		return
	}

	props := map[string]interface{}{
		"space_id":   s.Id,
		"space_name": s.SpaceName,
		"method":     "ssh",
		"auth":       "failed",
		"key":        result.KeyFingerprint,
	}
	if result.Success {
		props["auth"] = "success"
	}
	if result.RemoteAddr != "" {
		if host, _, err := net.SplitHostPort(result.RemoteAddr); err == nil {
			props["source_ip"] = host
		} else {
			props["source_ip"] = result.RemoteAddr
		}
	}
	// The template answers "what was running" when the space is later gone.
	if db := database.GetInstance(); db != nil {
		if space, err := db.GetSpace(s.Id); err == nil && space != nil {
			if template, err := db.GetTemplate(space.TemplateId); err == nil && template.Name != "" {
				props["template"] = template.Name
			} else {
				props["template"] = space.TemplateId
			}
		}
	}

	details := fmt.Sprintf("SSH login failed for space %s", s.SpaceName)
	if result.Success {
		details = fmt.Sprintf("SSH login succeeded for space %s", s.SpaceName)
	}
	audit.Log(s.Username, model.AuditActorTypeUser, model.AuditEventSpaceSessionOpen,
		details, &props)
}

// templateSyncProject is the sync block of the template's volumes, its
// variables resolved, for the space's agent to run; nil when there is none
// or it cannot be read, which is logged.
func templateSyncProject(template *model.Template, space *model.Space, user *model.User, l logger.Logger) *syncproject.Project {
	if !strings.Contains(template.Volumes, "sync") {
		return nil
	}
	variables, err := database.GetInstance().GetTemplateVars()
	if err != nil {
		l.WithError(err).Warn("template variables unavailable: the template's sync block is not run", "space", space.Name)
		return nil
	}
	volumes, err := model.ResolveVariables(template.Volumes, template, space, user, model.FilterVars(variables))
	if err != nil {
		l.WithError(err).Warn("the template's volumes could not be resolved: its sync block is not run", "space", space.Name)
		return nil
	}
	p, err := syncproject.FromVolumes(volumes)
	if err != nil {
		l.WithError(err).Warn("the template's sync block is not run", "space", space.Name)
		return nil
	}
	return p
}

// restrictedCommandAllowed reports whether a restricted space's agent may
// initiate cmd: what keeps the link and its services working, and what the
// handlers narrow to the template's restrictions (custom fields, personal
// secrets, events) or to relayed sessions (egress). Everything else, and any
// command added later, is refused.
func restrictedCommandAllowed(cmd byte) bool {
	switch msg.CmdType(cmd) {
	case msg.CmdUpdateState, msg.CmdSSHPortAuthResult, msg.CmdLogMessage, msg.CmdPortForwardNotify,
		msg.CmdTunnelPortConnection, msg.CmdEgressConnect,
		msg.CmdUpdateSpaceVar, msg.CmdGetSpaceVar, msg.CmdResolveUserSecret, msg.CmdEvent:
		return true
	}
	return false
}

// dropRestrictedOffers clears what a restricted space's agent may not offer
// at registration: a direct peer port (it has no network for one, and a
// direct path would be network reach) and a log sink (it would receive the
// owner's other spaces' logs). Both are Knot Pro, which reads them after
// this.
func dropRestrictedOffers(reg *msg.Register, space *model.Space, relayed bool) {
	if relayed || service.SpaceRestrictions(space) != nil {
		reg.PeerPort, reg.LogSinkPort = 0, 0
	}
}

// sessionRestrictions returns the restrictions of the session's space, or
// nil when it is not restricted. A session that came through the relay is
// restricted whatever the template says now. A space that can't be loaded
// (a database error, or no longer there: the drivers don't tell them apart)
// is treated as restricted with everything off, so a failed lookup never
// opens the gate.
func sessionRestrictions(session *Session) *egress.Restrictions {
	space, err := database.GetInstance().GetSpace(session.Id)
	if err != nil || space == nil {
		return &egress.Restrictions{}
	}
	if session.ViaRelay {
		return service.RestrictedOrNone(space)
	}
	return service.SpaceRestrictions(space)
}

// UserSecretRefusedHook, set by Knot Pro, audits a personal secret request
// refused because the space's template doesn't give it personal secrets.
var UserSecretRefusedHook func(session *Session, path, refusal string)

// refuseUserSecret answers a personal secret request from a restricted
// space whose template does not give them.
func refuseUserSecret(stream net.Conn, session *Session) {
	var req msg.UserSecretRequest
	if err := msg.ReadMessageLimit(stream, &req, 5*time.Second, msg.MaxSmallMessageSize); err != nil {
		return
	}
	const refusal = "this space is restricted: its template does not give it personal secrets"
	if UserSecretRefusedHook != nil {
		UserSecretRefusedHook(session, req.Path, refusal)
	}
	msg.WriteMessage(stream, &msg.UserSecretResponse{Error: refusal})
}

// agentRejectedCertificate reports whether err is the agent's TLS alert
// refusing this server's certificate: it pins the fingerprint of the
// certificate of the server that started its space, and this server's
// differs.
func agentRejectedCertificate(err error) bool {
	return err != nil && strings.Contains(err.Error(), "remote error: tls: bad certificate")
}
