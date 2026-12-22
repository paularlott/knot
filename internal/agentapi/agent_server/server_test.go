package agent_server

import (
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/database/model"
)

// testMux returns the server's end of a mux, as a connected agent's session has.
func testMux(t *testing.T) *yamux.Session {
	t.Helper()
	c1, c2 := net.Pipe()
	mux, err := yamux.Server(c1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c2.Close()
		mux.Close()
	})
	return mux
}

func TestShouldRestartOnAgentLoss(t *testing.T) {
	tests := []struct {
		name     string
		template *model.Template
		want     bool
	}{
		{
			name: "agent auto restart on local container",
			template: &model.Template{
				Platform:               model.PlatformDocker,
				HealthCheckType:        model.HealthCheckAgent,
				HealthCheckAutoRestart: true,
			},
			want: true,
		},
		{
			name: "agent auto restart on nomad",
			template: &model.Template{
				Platform:               model.PlatformNomad,
				HealthCheckType:        model.HealthCheckAgent,
				HealthCheckAutoRestart: true,
			},
			want: true,
		},
		{
			name: "agent without auto restart",
			template: &model.Template{
				Platform:               model.PlatformDocker,
				HealthCheckType:        model.HealthCheckAgent,
				HealthCheckAutoRestart: false,
			},
			want: false,
		},
		{
			name: "tcp auto restart",
			template: &model.Template{
				Platform:               model.PlatformDocker,
				HealthCheckType:        model.HealthCheckTCP,
				HealthCheckAutoRestart: true,
			},
			want: true,
		},
		{
			name: "none health check with auto restart",
			template: &model.Template{
				Platform:               model.PlatformDocker,
				HealthCheckType:        model.HealthCheckNone,
				HealthCheckAutoRestart: true,
			},
			want: false,
		},
		{
			name: "empty health check with auto restart",
			template: &model.Template{
				Platform:               model.PlatformDocker,
				HealthCheckAutoRestart: true,
			},
			want: false,
		},
		{
			name: "manual template",
			template: &model.Template{
				Platform:               model.PlatformManual,
				HealthCheckType:        model.HealthCheckAgent,
				HealthCheckAutoRestart: true,
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldRestartOnAgentLoss(tt.template); got != tt.want {
				t.Fatalf("shouldRestartOnAgentLoss() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAgentLossDefaults(t *testing.T) {
	if got := agentLossMaxFailures(nil); got != 3 {
		t.Fatalf("agentLossMaxFailures(nil) = %d, want 3", got)
	}

	if got := agentLossMaxFailures(&model.Template{HealthCheckMaxFailures: 5}); got != 5 {
		t.Fatalf("agentLossMaxFailures(template) = %d, want 5", got)
	}

	if got := agentLossCheckInterval(nil); got.String() != "30s" {
		t.Fatalf("agentLossCheckInterval(nil) = %s, want 30s", got)
	}

	if got := agentLossCheckInterval(&model.Template{HealthCheckInterval: 7}); got.String() != "7s" {
		t.Fatalf("agentLossCheckInterval(template) = %s, want 7s", got)
	}
}

func TestAgentLossFailureCounter(t *testing.T) {
	const spaceId = "space-agent-loss-counter"

	clearAgentLossFailures(spaceId)
	if got := recordAgentLossFailure(spaceId); got != 1 {
		t.Fatalf("first failure = %d, want 1", got)
	}
	if got := recordAgentLossFailure(spaceId); got != 2 {
		t.Fatalf("second failure = %d, want 2", got)
	}
	clearAgentLossFailures(spaceId)
	if got := recordAgentLossFailure(spaceId); got != 1 {
		t.Fatalf("failure after clear = %d, want 1", got)
	}
	clearAgentLossFailures(spaceId)
}

func TestDisconnectSessionDoesNotRemoveReplacement(t *testing.T) {
	const spaceId = "space-replacement"

	oldSession := NewSession(spaceId, "0.0.0")
	newSession := NewSession(spaceId, "0.0.0")
	newSession.MuxSession = testMux(t)

	sessionMutex.Lock()
	sessions[spaceId] = newSession
	sessionMutex.Unlock()
	defer RemoveSession(spaceId)

	DisconnectSession(spaceId, oldSession)

	if got := GetSession(spaceId); got != newSession {
		t.Fatalf("replacement session removed by stale disconnect")
	}
}

// An agent that is registering can't be sent anything, but isn't lost either.
func TestRegisteringSession(t *testing.T) {
	const spaceId = "space-registering"
	session := NewSession(spaceId, "0.0.0")
	addSession(session)
	defer RemoveSession(spaceId)

	if GetSession(spaceId) != nil || GetPoolSessionState(spaceId) != nil {
		t.Error("a registering agent is given as connected")
	}
	if !hasSession(spaceId) {
		t.Error("a registering agent is taken as lost")
	}
	if !session.setConnected(testMux(t)) || GetSession(spaceId) != session {
		t.Error("the agent isn't connected once registered")
	}

	// One that finished registering is closed when another takes its place
	addSession(NewSession(spaceId, "0.0.0"))
	if !session.MuxSession.IsClosed() {
		t.Error("the replaced session was left open")
	}
}

func TestRemoveSessionRemovesExpectedCurrentSession(t *testing.T) {
	const spaceId = "space-current-remove"

	session := NewSession(spaceId, "0.0.0")
	session.MuxSession = testMux(t)

	sessionMutex.Lock()
	sessions[spaceId] = session
	sessionMutex.Unlock()

	removeSession(spaceId, session, false, false)

	if got := GetSession(spaceId); got != nil {
		RemoveSession(spaceId)
		t.Fatalf("current session still registered after expected remove")
	}
}

func TestRemoveSessionWithoutExpectedRemovesBySpaceID(t *testing.T) {
	const spaceId = "space-remove-by-id"

	session := NewSession(spaceId, "0.0.0")
	session.MuxSession = testMux(t)

	sessionMutex.Lock()
	sessions[spaceId] = session
	sessionMutex.Unlock()

	RemoveSession(spaceId)

	if got := GetSession(spaceId); got != nil {
		RemoveSession(spaceId)
		t.Fatalf("session still registered after remove by id")
	}
}

func TestShouldMarkHealthyOnRegistration(t *testing.T) {
	tests := []struct {
		name     string
		template *model.Template
		want     bool
	}{
		{name: "nil template", template: nil, want: false},
		{name: "empty health check", template: &model.Template{}, want: true},
		{name: "none health check", template: &model.Template{HealthCheckType: model.HealthCheckNone}, want: true},
		{name: "agent health check", template: &model.Template{HealthCheckType: model.HealthCheckAgent}, want: true},
		{name: "http health check", template: &model.Template{HealthCheckType: model.HealthCheckHTTP}, want: false},
		{name: "tcp health check", template: &model.Template{HealthCheckType: model.HealthCheckTCP}, want: false},
		{name: "program health check", template: &model.Template{HealthCheckType: model.HealthCheckProgram}, want: false},
		{name: "custom health check", template: &model.Template{HealthCheckType: model.HealthCheckCustom}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldMarkHealthyOnRegistration(tt.template); got != tt.want {
				t.Fatalf("shouldMarkHealthyOnRegistration() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandleStaleSessionKeepsAliveWhenPingSucceeds(t *testing.T) {
	session := NewSession("space-stale-ping-ok", "0.0.0")
	oldLastState := time.Now().UTC().Add(-2 * AGENT_LIVENESS_TIMEOUT)
	now := time.Now().UTC()
	session.LastStateAt = oldLastState
	session.LastPingAt = oldLastState
	expired := false

	if got := handleStaleSession(session, now, func(*Session) bool {
		return true
	}, func(*Session) {
		expired = true
	}); got {
		t.Fatalf("handleStaleSession expired session when ping succeeded")
	}

	if expired {
		t.Fatalf("expire callback called when ping succeeded")
	}
	// 0.27.0 invariant: a successful ping must NOT expire/restart the space.
	// But ping only proves the mux is up — it must NOT advance LastStateAt
	// (the telemetry-freshness signal); only a real state report may. Ping
	// freshness moves forward in LastPingAt instead.
	if !session.LastStateAt.Equal(oldLastState) {
		t.Fatalf("LastStateAt = %s, want unchanged %s (ping must not reset telemetry freshness)", session.LastStateAt, oldLastState)
	}
	if session.LastPingAt.Before(now) {
		t.Fatalf("LastPingAt = %s, want >= %s", session.LastPingAt, now)
	}
}

func TestTelemetryLiveRequiresRecentStateReport(t *testing.T) {
	session := NewSession("space-telemetry-live", "0.0.0")

	// A fresh state report means telemetry is live, regardless of ping state.
	session.LastStateAt = time.Now().UTC()
	if !session.TelemetryLive() {
		t.Fatalf("TelemetryLive = false, want true for a fresh state report")
	}

	// The ping-alive wedge scenario: mux still answers pings (LastPingAt is
	// fresh) but no state report has arrived for a long time. TelemetryLive
	// must report false so the usage gauge doesn't show a frozen value as live.
	session.LastStateAt = time.Now().UTC().Add(-2 * AGENT_LIVENESS_TIMEOUT)
	session.LastPingAt = time.Now().UTC()
	if session.TelemetryLive() {
		t.Fatalf("TelemetryLive = true, want false when only ping (not state) is fresh")
	}
}

func TestHandleStaleSessionExpiresWhenPingFails(t *testing.T) {
	session := NewSession("space-stale-ping-fail", "0.0.0")
	oldLastState := time.Now().UTC().Add(-2 * AGENT_LIVENESS_TIMEOUT)
	session.LastStateAt = oldLastState
	expired := false

	if got := handleStaleSession(session, time.Now().UTC(), func(*Session) bool {
		return false
	}, func(*Session) {
		expired = true
	}); !got {
		t.Fatalf("handleStaleSession did not expire session when ping failed")
	}

	if !expired {
		t.Fatalf("expire callback was not called when ping failed")
	}
	if !session.LastStateAt.Equal(oldLastState) {
		t.Fatalf("LastStateAt changed after failed ping")
	}
}
