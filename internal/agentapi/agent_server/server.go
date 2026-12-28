package agent_server

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/health"
	"github.com/paularlott/knot/internal/methods"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceutil"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/util/audit"

	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/logger"
)

const (
	AGENT_SCHEDULE_INTERVAL       = 1 * time.Minute
	AGENT_LIVENESS_CHECK_INTERVAL = 10 * time.Second
	AGENT_LIVENESS_TIMEOUT        = 30 * time.Second
)

var (
	sessionMutex              = sync.RWMutex{}
	sessions                  = make(map[string]*Session)
	disconnectReconcileMutex  = sync.Mutex{}
	disconnectReconcileActive = make(map[string]bool)
	agentLossMutex            = sync.Mutex{}
	agentLossFailures         = make(map[string]uint32)
)

type stopListItem struct {
	space        *model.Space
	reason       string
	templateName string
}

func checkStaleSessions() {
	logger := log.WithGroup("agent")
	logger.Info("starting stale session checker")

	go func() {
		ticker := time.NewTicker(AGENT_LIVENESS_CHECK_INTERVAL)
		defer ticker.Stop()

		for range ticker.C {
			now := time.Now().UTC()
			staleSessions := make([]*Session, 0)

			sessionMutex.RLock()
			for _, session := range sessions {
				if session == nil {
					continue
				}
				lastStateAt := session.GetLastStateAt()
				if lastStateAt.IsZero() {
					continue
				}
				if now.Sub(lastStateAt) > AGENT_LIVENESS_TIMEOUT {
					staleSessions = append(staleSessions, session)
				}
			}
			sessionMutex.RUnlock()

			if len(staleSessions) == 0 {
				continue
			}

			for _, session := range staleSessions {
				if !handleStaleSession(session, now, func(s *Session) bool {
					return s.Ping()
				}, func(s *Session) {
					ExpireSession(s.Id, s)
				}) {
					logger.Debug("agent state stale but mux ping succeeded", "space_id", session.Id)
					continue
				}

				if result := reconcileAgentLoss(session.Id, "stale", logger); result.retry {
					queueDisconnectedSpaceReconcileAfter(session.Id, result.retryAfter)
				}
			}
		}
	}()
}

func handleStaleSession(session *Session, now time.Time, ping func(*Session) bool, expire func(*Session)) bool {
	if session == nil {
		return false
	}

	if ping(session) {
		// Mux is responsive. Per the 0.27.0 fix a successful ping must NOT
		// expire or reconcile the space — that previously caused continual
		// false-positive stops. But ping only proves the mux is up, not that
		// telemetry is flowing, so it must not advance LastStateAt (which is
		// the telemetry-freshness signal used by TelemetryLive / is_live).
		// Track ping freshness separately.
		session.SetLastPingAt(now)
		return false
	}

	expire(session)
	return true
}

func queueDisconnectedSpaceReconcile(spaceId string) {
	queueDisconnectedSpaceReconcileAfter(spaceId, AGENT_LIVENESS_TIMEOUT)
}

func queueDisconnectedSpaceReconcileAfter(spaceId string, initialDelay time.Duration) {
	if spaceId == "" {
		return
	}

	disconnectReconcileMutex.Lock()
	if disconnectReconcileActive[spaceId] {
		disconnectReconcileMutex.Unlock()
		return
	}
	disconnectReconcileActive[spaceId] = true
	disconnectReconcileMutex.Unlock()

	go func() {
		defer func() {
			disconnectReconcileMutex.Lock()
			delete(disconnectReconcileActive, spaceId)
			disconnectReconcileMutex.Unlock()
		}()

		if initialDelay <= 0 {
			initialDelay = AGENT_LIVENESS_TIMEOUT
		}
		time.Sleep(initialDelay)

		for {
			if hasSession(spaceId) {
				return
			}

			result := reconcileAgentLoss(spaceId, "disconnected", log.WithGroup("agent"))
			if !result.retry {
				return
			}
			if result.retryAfter <= 0 {
				result.retryAfter = AGENT_LIVENESS_TIMEOUT
			}
			time.Sleep(result.retryAfter)
		}
	}()
}

type agentLossReconcileResult struct {
	retry      bool
	retryAfter time.Duration
}

func reconcileAgentLoss(spaceId, reason string, logger logger.Logger) agentLossReconcileResult {
	db := database.GetInstance()
	space, err := db.GetSpace(spaceId)
	if err != nil || space == nil || space.IsDeleted || !space.IsDeployed || space.IsPending {
		return agentLossReconcileResult{}
	}

	if space.Zone != "" && space.Zone != config.GetServerConfig().Zone {
		return agentLossReconcileResult{}
	}

	template, err := db.GetTemplate(space.TemplateId)
	if err != nil || template == nil {
		return agentLossReconcileResult{}
	}

	if template.IsManual() {
		if err := spaceutil.MarkSpaceStopped(space); err != nil {
			logger.WithError(err).Error("failed to mark agent-lost manual space stopped", "space_id", space.Id)
		}
		return agentLossReconcileResult{}
	}

	if template.IsNodeRuntime() {
		if nodeIdCfg, err := db.GetCfgValue("node_id"); err == nil && nodeIdCfg != nil && space.NodeId != "" && space.NodeId != nodeIdCfg.Value {
			return agentLossReconcileResult{}
		}
	}

	failures := recordAgentLossFailure(space.Id)
	service.SetSpaceHealth(space.Id, false, failures)

	refs, err := spaceutil.ListRunningRuntimeRefs(template, []*model.Space{space})
	if err != nil {
		logger.WithError(err).Error("failed to list runtime refs for agent-lost space", "space_id", space.Id)
		return agentLossReconcileResult{retry: shouldRestartOnAgentLoss(template), retryAfter: agentLossCheckInterval(template)}
	}

	runtimeRunning := spaceutil.RuntimeRefRunning(space, template, refs)
	if !runtimeRunning {
		if shouldRestartOnAgentLoss(template) {
			logger.Info("agent-lost space runtime missing, restarting space", "space_id", space.Id, "space_name", space.Name, "reason", reason, "failures", failures)
			clearAgentLossFailures(space.Id)
			if err := restartAgentLostSpace(space, template, false); err != nil {
				logger.WithError(err).Error("failed to restart agent-lost missing runtime", "space_id", space.Id)
			}
			return agentLossReconcileResult{}
		}

		logger.Warn("agent session lost and runtime is missing, marking unhealthy", "space_id", space.Id, "space_name", space.Name, "reason", reason, "failures", failures)
		return agentLossReconcileResult{}
	}

	if shouldRestartOnAgentLoss(template) && failures >= agentLossMaxFailures(template) {
		logger.Info("agent health check failure threshold reached, restarting space", "space_id", space.Id, "space_name", space.Name, "reason", reason, "failures", failures)
		clearAgentLossFailures(space.Id)
		if err := restartAgentLostSpace(space, template, true); err != nil {
			logger.WithError(err).Error("failed to restart agent-lost space", "space_id", space.Id)
		}
		return agentLossReconcileResult{}
	}

	logger.Warn("agent session lost, marking unhealthy", "space_id", space.Id, "space_name", space.Name, "reason", reason, "failures", failures, "runtime_running", runtimeRunning, "auto_restart", shouldRestartOnAgentLoss(template))
	return agentLossReconcileResult{
		retry:      shouldRestartOnAgentLoss(template),
		retryAfter: agentLossCheckInterval(template),
	}
}

func restartAgentLostSpace(space *model.Space, template *model.Template, runtimeRunning bool) error {
	if runtimeRunning {
		return service.GetContainerService().RestartSpace(space)
	}

	db := database.GetInstance()
	user, err := db.GetUser(space.UserId)
	if err != nil {
		return err
	}

	oldSpace := *space
	space.IsPending = false
	space.IsDeployed = false
	space.UpdatedAt = hlc.Now()
	if err := db.SaveSpace(space, []string{"IsPending", "IsDeployed", "UpdatedAt"}); err != nil {
		return err
	}
	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)
	service.CheckSpaceLifecycleEvents(&oldSpace, space)

	return service.GetContainerService().StartSpace(space, template, user)
}

// Periodically check to see if the space has a schedule which requires it be stopped,
// at each tick. Only the server a space is on acts on it.
func checkSchedules(ticks <-chan time.Time) {
	logger := log.WithGroup("agent")
	logger.Info("starting schedule checker")

	cfg := config.GetServerConfig()
	go func() {
		for range ticks {
			logger.Debug("checking schedules")

			db := database.GetInstance()

			// This server's ID, read once rather than for each space
			nodeId := ""
			if node, err := db.GetCfgValue("node_id"); err == nil && node != nil {
				nodeId = node.Value
			}
			elsewhere := func(space *model.Space) bool {
				return nodeId != "" && space.NodeId != "" && space.NodeId != nodeId
			}

			sessionStopList := make([]*stopListItem, 0)
			sessionMutex.RLock()
			for _, session := range sessions {
				space, err := db.GetSpace(session.Id)
				if err != nil {
					continue
				}
				if elsewhere(space) {
					continue
				}

				template, err := db.GetTemplate(space.TemplateId)
				if err != nil {
					continue
				}

				var stopReason string
				if !template.AllowedBySchedule() {
					stopReason = "schedule"
				} else if space.MaxUptimeReached(template) && !space.LeaseActive() {
					stopReason = "max uptime"
				} else if space.IdleTimeoutReached(template, session.LastActivityAtUnix) && !space.LeaseActive() {
					logger.Info("space idle, stopping", "space_id", space.Id, "space_name", space.Name, "last_activity_at", session.LastActivityAtUnix)
					stopReason = "idle timeout"
				}

				if stopReason != "" {
					sessionStopList = append(sessionStopList, &stopListItem{
						space:        space,
						reason:       stopReason,
						templateName: template.Name,
					})
				}
			}
			sessionMutex.RUnlock()

			sessionStopList = append(sessionStopList, disabledOwnersSpaces(sessionStopList, elsewhere)...)

			// Stop sessions that need to be stopped
			for _, item := range sessionStopList {
				// Those before it may have taken minutes to stop
				if now, err := db.GetSpace(item.space.Id); err != nil || now.UpdatedAt != item.space.UpdatedAt {
					continue // the next check sees it as it is then
				}
				if item.reason == disabledOwner {
					var disabled *service.StartRuleError
					if !errors.As(service.CheckStartOwner(item.space.UserId), &disabled) {
						continue // enabled again
					}
				}
				logger.Info("stopping session due to policy", "session_id", item.space.Id, "reason", item.reason)
				if err := service.GetContainerService().StopSpace(item.space); err != nil {
					logger.WithError(err).Error("failed to stop space", "space_id", item.space.Id)
					continue
				}

				// Policy stops happen without a request, so record them the
				// way system events are — reason in the details and properties.
				if err := audit.Log("System", model.AuditActorTypeSystem, model.AuditEventSpaceStop,
					fmt.Sprintf("Stopped space %s due to %s", item.space.Name, item.reason),
					&map[string]interface{}{
						"space_id":    item.space.Id,
						"space_name":  item.space.Name,
						"template":    item.templateName,
						"template_id": item.space.TemplateId,
						"reason":      item.reason,
					}); err != nil {
					logger.WithError(err).Error("failed to write stop audit entry", "space_id", item.space.Id)
				}
			}
			sessionStopList = nil

			// Look for spaces that need to be started
			spaces, err := db.GetSpaces()
			if err != nil {
				logger.WithError(err).Error("failed to get spaces")
				continue
			}

			// A refused start is remembered while its space is stopped; one
			// started some other way, or deleted, is forgotten.
			stopped := make(map[string]bool)
			varsVersion := ""
			locksOut := false // the zone gives no locks, which each space would wait for
			for _, space := range spaces {
				if elsewhere(space) || (space.Zone != "" && space.Zone != cfg.Zone) {
					continue
				}
				if !space.IsDeleted && !space.IsDeployed {
					stopped[space.Id] = true
				}
				if !locksOut && !space.IsDeleted && !space.IsDeleting && !space.IsDeployed && !space.IsPending {
					template, err := db.GetTemplate(space.TemplateId)
					if err != nil {
						continue
					}

					if !template.IsManual() && template.ScheduleEnabled && template.AutoStart && template.AllowedBySchedule() {
						// A start refused for this version of the template,
						// the space, the template variables and its stack
						// siblings is not tried again until one changes.
						if varsVersion == "" {
							varsVersion = service.TemplateVarsVersion()
						}
						if scheduledStartRefusals.Skip(space, template, varsVersion) {
							continue
						}

						user, err := db.GetUser(space.UserId)
						if err != nil {
							logger.WithError(err).Error("GetUser")
							continue
						}

						err = startScheduledSpace(space, template, user)
						if service.LocksUnavailable(err) {
							logger.WithError(err).Warn("scheduled starts put off to the next check")
							locksOut = true
							continue
						}
						if errors.Is(err, service.ErrLockHeld) {
							logger.Info("space not started, something else is starting or changing it; it is looked at again at the next check", "space_id", space.Id, "space_name", space.Name)
							continue
						}
						var rule *service.StartRuleError
						if errors.As(err, &rule) {
							// Tried again at the next check, as the quota may allow it then
							if scheduledStartsRuled.Record(space, template, err.Error()) {
								logger.WithError(err).Warn("scheduled start not possible for now", "space_id", space.Id, "space_name", space.Name)
							}
							continue
						}
						if service.IsStartRefused(err) {
							if scheduledStartRefusals.Record(space, template, varsVersion) {
								logger.WithError(err).Warn("scheduled start refused; not retried until the template, the space, the template variables or a stack sibling change", "space_id", space.Id, "space_name", space.Name)
							}
						}
					}
				}
			}
			scheduledStartRefusals.Retain(stopped)
			scheduledStartsRuled.Retain(stopped)
		}
	}()
}

// disabledOwner is the reason for stopping the spaces of disabledOwnersSpaces.
const disabledOwner = "disabled owner"

// disabledOwnersSpaces lists the spaces that run here though their owner is disabled
// or deleted, beside those in listed: one that was starting at that moment, or that
// this server was cut off or down for.
func disabledOwnersSpaces(listed []*stopListItem, elsewhere func(*model.Space) bool) []*stopListItem {
	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		log.WithGroup("agent").WithError(err).Error("failed to get spaces")
		return nil
	}

	var stop []*stopListItem
	disabled := map[string]bool{} // by owner
	for _, space := range spaces {
		if !space.IsDeployed || space.IsPending || space.IsDeleting || space.IsDeleted ||
			(space.Zone != "" && space.Zone != config.GetServerConfig().Zone) || elsewhere(space) ||
			slices.ContainsFunc(listed, func(item *stopListItem) bool { return item.space.Id == space.Id }) {
			continue
		}
		if _, known := disabled[space.UserId]; !known {
			var refused *service.StartRuleError
			disabled[space.UserId] = errors.As(service.CheckStartOwner(space.UserId), &refused)
		}
		if !disabled[space.UserId] {
			continue
		}
		if template, err := db.GetTemplate(space.TemplateId); err == nil && !template.IsManual() {
			stop = append(stop, &stopListItem{space: space, reason: disabledOwner, templateName: template.Name})
		}
	}
	return stop
}

// startScheduledSpace starts a space, unless it was changed since it was read:
// someone else may have started, moved or deleted it. The next check sees it as
// it is then. Without the lock it isn't started, and the error is the lock's.
func startScheduledSpace(space *model.Space, template *model.Template, user *model.User) error {
	release, err := service.ReserveStart(user, []*model.Space{space})
	if err != nil {
		return err
	}
	defer release()
	scheduledStartsRuled.Forget(space.Id)

	transport := service.GetTransport()
	unlockToken, err := transport.LockResource(space.Id)
	if err != nil {
		return err
	}
	defer transport.UnlockResource(space.Id, unlockToken)

	if now, err := database.GetInstance().GetSpace(space.Id); err != nil || now.UpdatedAt != space.UpdatedAt {
		return nil
	}
	log.WithGroup("agent").Info("starting space due to schedule", "space_id", space.Id)
	return service.GetContainerService().StartSpace(space, template, user)
}

func QueueSpaceReconcile(spaceId string) {
	queueDisconnectedSpaceReconcile(spaceId)
	service.SetSpaceHealth(spaceId, false, 0)
}

func shouldRestartOnAgentLoss(template *model.Template) bool {
	return template != nil &&
		template.HealthCheckAutoRestart &&
		template.HealthCheckType != "" &&
		template.HealthCheckType != model.HealthCheckNone &&
		(template.IsNodeRuntime() || template.Platform == model.PlatformNomad)
}

func agentLossMaxFailures(template *model.Template) uint32 {
	if template == nil || template.HealthCheckMaxFailures == 0 {
		return 3
	}
	return template.HealthCheckMaxFailures
}

func agentLossCheckInterval(template *model.Template) time.Duration {
	if template == nil || template.HealthCheckInterval == 0 {
		return 30 * time.Second
	}
	return time.Duration(template.HealthCheckInterval) * time.Second
}

func recordAgentLossFailure(spaceId string) uint32 {
	agentLossMutex.Lock()
	defer agentLossMutex.Unlock()

	agentLossFailures[spaceId]++
	return agentLossFailures[spaceId]
}

func clearAgentLossFailures(spaceId string) {
	agentLossMutex.Lock()
	defer agentLossMutex.Unlock()

	delete(agentLossFailures, spaceId)
}

func ListenAndServe(listen string, tlsConfig *tls.Config) {
	logger := log.WithGroup("agent")
	service.SetPoolSessionProvider(GetPoolSessionState)
	service.SetAgentHealthConfigUpdater(updateAgentHealthConfigForTemplate)
	service.SetJSONRPCCaller(func(spaceId, localMethod string, params json.RawMessage) error {
		session := GetSession(spaceId)
		if session == nil {
			return fmt.Errorf("no active session for space %s", spaceId)
		}
		call := &msg.CallMethodRequest{
			Method: localMethod,
			Params: params,
		}
		resp, err := session.SendCallMethod(call, 30)
		if err != nil {
			return err
		}
		if resp.Response.Error != nil {
			return fmt.Errorf("method error: %s", resp.Response.Error.Message)
		}
		return nil
	})

	// Start the session garbage collector & schedule checker
	checkSchedules(time.NewTicker(AGENT_SCHEDULE_INTERVAL).C)
	checkStaleSessions()

	logger.Info("listening for agents on", "listen", listen)

	go func() {

		// Open the agent listener. TLS only: the channel carries
		// registration secrets and the space owner's credentials, and the
		// registration handshake assumes an authenticated server.
		if tlsConfig == nil {
			logger.Fatal("agent listener requires a TLS configuration")
		}

		listener, err := net.Listen("tcp", listen)
		if err != nil {
			logger.Fatal("Error starting agent listener", "err", err)
		}
		defer listener.Close()

		service.ExpectAgents(agentReturnWindow)

		// Run forever listening for new connections
		for {
			conn, err := listener.Accept()
			if err != nil {
				logger.WithError(err).Error("Error accepting connection")
				continue
			}

			// Start a new goroutine to handle the connection: note whether
			// it came through the relay, then run TLS over it.
			go func(conn net.Conn) {
				raw, relayed, err := readRelayedMarker(conn)
				if err != nil {
					logger.WithError(err).Debug("agent connection closed before TLS")
					conn.Close()
					return
				}
				handleAgentConnection(tls.Server(raw, tlsConfig), relayed)
			}(conn)
		}
	}()
}

func updateAgentHealthConfigForTemplate(template *model.Template) {
	if template == nil {
		return
	}

	db := database.GetInstance()
	spaces, err := db.GetSpacesByTemplateId(template.Id)
	if err != nil {
		log.WithError(err).Error("failed to load spaces for health config update", "template_id", template.Id)
		return
	}

	config := agentHealthConfig(template)

	logger := log.WithGroup("agent")
	for _, space := range spaces {
		if space == nil || space.IsDeleted || !space.IsDeployed || space.IsPending {
			continue
		}

		session := GetSession(space.Id)
		if session == nil {
			continue
		}

		if err := session.SendUpdateHealthConfig(&config); err != nil {
			logger.WithError(err).Error("failed to update live agent health config", "space_id", space.Id, "space_name", space.Name)
			continue
		}

		clearAgentLossFailures(space.Id)
		if template.HealthCheckType == "" || template.HealthCheckType == model.HealthCheckNone || template.HealthCheckType == model.HealthCheckAgent {
			service.SetSpaceHealth(space.Id, true, 0)
			sse.PublishSpaceChanged(space.Id, space.UserId)
		}
	}
}

func removeSession(spaceId string, expected *Session, markUnhealthy bool, queueReconcile bool) {
	var removed bool
	var removedSession *Session
	sessionMutex.Lock()
	if session, ok := sessions[spaceId]; ok {
		if expected != nil && session != expected {
			sessionMutex.Unlock()
			return
		}
		if session.MuxSession != nil {
			session.MuxSession.Close()
		}
		removedSession = session
		removed = true
	}
	delete(sessions, spaceId)
	sessionMutex.Unlock()

	// Unblock any log stream readers so their client WebSockets close (the
	// terminal already closes via the mux session above). Done outside
	// sessionMutex to avoid holding it while taking the listener lock.
	if removedSession != nil {
		removedSession.CloseLogListeners()
	}

	if removed {
		methods.DefaultRegistry().UnregisterSpace(spaceId)
		service.GetEventDispatcher().UnregisterSubscriptions(spaceId)

		// If the space was a log sink (Pro), stop mirroring to it.
		if LogSinkUnregisterHook != nil {
			LogSinkUnregisterHook(spaceId)
		}

		if markUnhealthy || queueReconcile {
			db := database.GetInstance()
			space, err := db.GetSpace(spaceId)
			if err == nil && space != nil {
				if space.IsPending || space.IsDeleting || space.IsDeleted || !space.IsDeployed {
					markUnhealthy = false
					queueReconcile = false
				}
			}
		}

		if markUnhealthy {
			service.SetSpaceHealth(spaceId, false, 0)
		} else {
			health.Delete(spaceId)
		}
		if queueReconcile {
			queueDisconnectedSpaceReconcile(spaceId)
		}
	}
}

func RemoveSession(spaceId string) {
	removeSession(spaceId, nil, false, false)
}

func DisconnectSession(spaceId string, session *Session) {
	removeSession(spaceId, session, true, true)
}

func ExpireSession(spaceId string, session *Session) {
	removeSession(spaceId, session, true, false)
}

// GetSession returns the session of the space's agent, or nil if the agent
// isn't connected. One that is still registering isn't: its session has no
// mux yet to reach it by.
func GetSession(spaceId string) *Session {
	sessionMutex.RLock()
	defer sessionMutex.RUnlock()

	if session, ok := sessions[spaceId]; ok && session.MuxSession != nil {
		return session
	}

	return nil
}

func GetPoolSessionState(spaceId string) *service.PoolSessionState {
	session := GetSession(spaceId)
	if session == nil {
		return nil
	}
	return &service.PoolSessionState{
		CPUPercent:        session.CPUPercent,
		MemoryUsedBytes:   session.MemoryUsedBytes,
		MemoryLimitBytes:  session.MemoryLimitBytes,
		MethodRPS:         session.MethodRPS,
		HTTPRPS:           session.HTTPRPS,
		TCPRPS:            session.TCPRPS,
		ActiveMethodCalls: session.ActiveMethodCalls,
		Reported:          session.hasReported(),
	}
}
