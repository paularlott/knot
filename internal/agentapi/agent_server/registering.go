package agent_server

import (
	"errors"
	"slices"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// addSession adds the session of an agent that is registering. GetSession
// doesn't return it until setConnected.
func addSession(session *Session) {
	sessionMutex.Lock()
	defer sessionMutex.Unlock()

	// Another connection of the agent's may have finished registering since
	// this one looked
	if prev := sessions[session.Id]; prev != nil && prev.MuxSession != nil {
		prev.MuxSession.Close()
	}
	sessions[session.Id] = session
}

// setConnected gives the session its mux, from when GetSession returns it. It
// is false if the session was removed or replaced while the agent registered.
func (s *Session) setConnected(mux *yamux.Session) bool {
	sessionMutex.Lock()
	defer sessionMutex.Unlock()

	if sessions[s.Id] != s {
		return false
	}
	s.MuxSession = mux
	return true
}

// sendMissedUpdates sends the agent what changed after its register response
// was made and before setConnected, when those making the changes found no
// session to send them to. Changed SSH keys are sent by refreshSSHKeys.
func (s *Session) sendMissedUpdates(registered *msg.RegisterResponse, templateId string) {
	if s.libsChanged { // not written since setConnected
		if err := s.SendScriptLibsChanged(); err != nil {
			s.logger.WithError(err).Warn("sending script libs changed notification")
		}
	}

	db := database.GetInstance()
	locked, shell := registered.Locked, registered.Shell
	jobs, jobsEnabled := registered.Jobs, registered.JobsEnabled
	healthConfig := msg.HealthConfig{
		HealthCheckType:          registered.HealthCheckType,
		HealthCheckConfig:        registered.HealthCheckConfig,
		HealthCheckSkipSSLVerify: registered.HealthCheckSkipSSLVerify,
		HealthCheckTimeout:       registered.HealthCheckTimeout,
		HealthCheckInterval:      registered.HealthCheckInterval,
		HealthCheckMaxFailures:   registered.HealthCheckMaxFailures,
		HealthCheckAutoRestart:   registered.HealthCheckAutoRestart,
	}

	// Looks again after a send, as what was sent may have replaced a newer
	// change that found the session
	for changed := true; changed; {
		changed = false
		space, err := db.GetSpace(s.Id)
		if err != nil {
			return
		}
		if now := space.Restrictions.Active && space.Restrictions.Locked; now != locked {
			locked, changed = now, true
			err = errors.Join(err, s.SendUpdateRestrictions(now))
		}
		if space.JobsEnabled != jobsEnabled || !slices.Equal(space.Jobs, jobs) {
			jobs, jobsEnabled, changed = space.Jobs, space.JobsEnabled, true
			err = errors.Join(err, s.SendUpdateJobs(jobs, jobsEnabled))
		}
		if space.Shell != shell {
			shell, changed = space.Shell, true
			err = errors.Join(err, s.SendUpdateShell(shell))
		}
		if template, templateErr := db.GetTemplate(templateId); templateErr == nil && template != nil {
			if now := agentHealthConfig(template); now != healthConfig {
				healthConfig, changed = now, true
				err = errors.Join(err, s.SendUpdateHealthConfig(&now))
			}
		}
		if err != nil {
			s.logger.WithError(err).Warn("couldn't send the agent what changed while it registered", "space_id", s.Id)
			return
		}
	}
}

// hasSession reports whether the space's agent is connected or registering.
func hasSession(spaceId string) bool {
	sessionMutex.RLock()
	defer sessionMutex.RUnlock()

	return sessions[spaceId] != nil
}

// agentHealthConfig is the health check a template has its agents run.
func agentHealthConfig(template *model.Template) msg.HealthConfig {
	return msg.HealthConfig{
		HealthCheckType:          template.HealthCheckType,
		HealthCheckConfig:        template.HealthCheckConfig,
		HealthCheckSkipSSLVerify: template.HealthCheckSkipSSLVerify,
		HealthCheckTimeout:       template.HealthCheckTimeout,
		HealthCheckInterval:      template.HealthCheckInterval,
		HealthCheckMaxFailures:   template.HealthCheckMaxFailures,
		HealthCheckAutoRestart:   template.HealthCheckAutoRestart,
	}
}
