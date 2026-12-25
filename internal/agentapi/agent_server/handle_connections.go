package agent_server

import (
	"encoding/json"
	"fmt"
	"github.com/paularlott/knot/internal/util/audit"
	"net"
	"strings"
	"time"

	"github.com/paularlott/knot/build"
	agentlogger "github.com/paularlott/knot/internal/agentapi/logger"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/health"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/spaceusage"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/syncproject"
	"github.com/paularlott/knot/internal/tunnel_server"
	"github.com/paularlott/knot/internal/util"
	"github.com/paularlott/knot/internal/util/crypt"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/logger"
)

const (
	AGENT_SESSION_LOG_HISTORY = 1000 // Number of lines of log history to keep
)

func handleAgentConnection(conn net.Conn) {
	logger := log.WithGroup("agent")
	defer conn.Close()

	// New connection therefore we just wait for the registration message
	var registerMsg msg.Register
	if err := msg.ReadMessage(conn, &registerMsg); err != nil {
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
		containerService := service.GetContainerService()
		containerService.RestartSpace(space)
		return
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

	// Create a new session and start listening
	session = NewSession(registerMsg.SpaceId, registerMsg.Version)
	session.SSHKeySources = sshKeySources
	session.UserId = space.UserId
	session.Username = user.Username
	session.SpaceName = space.Name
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
	response.SSHPrivateKey = util.DecryptSSHPrivateKey(config.GetServerConfig().EncryptionKey, user.SSHPrivateKey)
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
	// Translate port forward space UUIDs to names for the agent
	portForwards := make([]model.PortForwardEntry, 0, len(space.PortForwards))
	for _, pf := range space.PortForwards {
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

func shouldMarkHealthyOnRegistration(template *model.Template) bool {
	return template != nil &&
		(template.HealthCheckType == "" ||
			template.HealthCheckType == model.HealthCheckNone ||
			template.HealthCheckType == model.HealthCheckAgent)
}

func handleAgentSession(stream net.Conn, session *Session) {
	defer stream.Close()

	for {

		// Read the command
		cmd, err := msg.ReadCommand(stream)
		if err != nil {
			log.WithError(err).Error("session reading command:")
			return
		}

		switch cmd {
		case byte(msg.CmdUpdateState):

			// Read the state message
			var state msg.AgentState
			if err := msg.ReadMessage(stream, &state); err != nil {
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
			if err := msg.ReadMessage(stream, &authResult); err != nil {
				log.WithError(err).Error("reading ssh auth result:")
				return
			}

			session.auditSSHAuth(authResult)

		case byte(msg.CmdLogMessage):
			var logMsg msg.LogMessage
			if err := msg.ReadMessage(stream, &logMsg); err != nil {
				log.WithError(err).Error("reading log message:")
				return
			}

			session.LogHistoryMutex.Lock()
			session.LogHistory = append(session.LogHistory, &logMsg)

			if len(session.LogHistory) > AGENT_SESSION_LOG_HISTORY {
				session.LogHistory = session.LogHistory[len(session.LogHistory)-AGENT_SESSION_LOG_HISTORY:]
			}
			session.LogHistoryMutex.Unlock()

			// Notify all log sinks
			session.LogListenersMutex.RLock()
			for _, c := range session.LogListeners {
				select {
				case c <- &logMsg:
				default:
					// Channel full, skip
				}
			}
			session.LogListenersMutex.RUnlock()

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
			var spaceVar msg.SpaceVar
			if err := msg.ReadMessage(stream, &spaceVar); err != nil {
				log.WithError(err).Error("reading space var message:")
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
				if field.Name == spaceVar.Name {
					fieldDefined = true
					break
				}
			}

			if !fieldDefined {
				log.Error("custom field not defined in template:", "name", spaceVar.Name)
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
				return
			}

			service.GetTransport().GossipSpace(space)

			// Single shot command so done
			return

		case byte(msg.CmdGetSpaceVar):
			var spaceGetVar msg.SpaceGetVar
			if err := msg.ReadMessage(stream, &spaceGetVar); err != nil {
				log.WithError(err).Error("reading space get var message:")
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
			if err := msg.ReadMessage(stream, &reversePort); err != nil {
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
			if err := msg.ReadMessage(stream, &req); err != nil {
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
	if err := msg.ReadMessage(stream, &eventMsg); err != nil {
		log.WithError(err).Error("reading event message:")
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
	if err := msg.ReadMessage(stream, &addMsg); err != nil {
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
	if err := msg.ReadMessage(stream, &removeMsg); err != nil {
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
	if err := msg.ReadMessage(conn, &proofMsg); err != nil {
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
