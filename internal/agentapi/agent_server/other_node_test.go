package agent_server_test

import (
	"errors"
	"io"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/crypt"
)

// askedContainers records what this server asks of its container service.
type askedContainers struct {
	service.Container
	mu    sync.Mutex
	calls []string
}

func (a *askedContainers) call(what string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, what)
	return nil
}

func (a *askedContainers) StartSpace(s *model.Space, _ *model.Template, _ *model.User) error {
	return a.call("start " + s.Id)
}
func (a *askedContainers) StopSpace(s *model.Space) error    { return a.call("stop " + s.Id) }
func (a *askedContainers) RestartSpace(s *model.Space) error { return a.call("restart " + s.Id) }

func (a *askedContainers) asked(call string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Contains(a.calls, call)
}

type lockTransport struct{ keysTransport }

func (lockTransport) LockResource(string) (string, error) { return "lock", nil }
func (lockTransport) UnlockResource(string, string)       {}
func (lockTransport) GossipAuditLog(*model.AuditLogEntry) {}

// otherNodeFixture gives the space and another like it, which is on another
// server.
func otherNodeFixture(t *testing.T) (f *keysFixture, other *model.Space, containers *askedContainers) {
	t.Helper()
	f = newRegisteringFixture(t)
	config.GetServerConfig().Timezone = "UTC"
	config.GetServerConfig().Audit.Routing = "external"
	db := database.GetInstance()
	prevNode, _ := db.GetCfgValue("node_id")
	if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: "sakura"}); err != nil {
		t.Fatal(err)
	}
	prevContainers, prevTransport := service.GetContainerService(), service.GetTransport()
	containers = &askedContainers{}
	service.SetContainerService(containers)
	service.SetTransport(lockTransport{})
	t.Cleanup(func() {
		service.SetContainerService(prevContainers)
		service.SetTransport(prevTransport)
		if prevNode != nil {
			db.SaveCfgValue(prevNode)
		}
	})

	f.space.NodeId = "sakura"
	copied := *f.space
	other = &copied
	other.Id, other.Name, other.NodeId = model.NewSpace("x", "", f.owner.Id, f.space.TemplateId, "bash", &[]model.AltNameEntry{}, "zone", "", nil).Id, "other", "asgard"
	f.saveSpace(t)
	if err := db.SaveSpace(other, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteSpace(other) })
	return f, other, containers
}

// Only the server a space is on stops and starts it by its schedule.
func TestSchedulesOfOtherServers(t *testing.T) {
	f, other, containers := otherNodeFixture(t)
	db := database.GetInstance()
	template, err := db.GetTemplate(f.space.TemplateId)
	if err != nil {
		t.Fatal(err)
	}
	template.Platform, template.ScheduleEnabled, template.AutoStart = model.PlatformDocker, true, true
	template.MaxUptimeUnit = "disabled"
	set := func(enabled, deployed bool) {
		t.Helper()
		template.Schedule = nil
		for range 7 {
			template.Schedule = append(template.Schedule, model.TemplateScheduleDays{Enabled: enabled, From: "12:00am", To: "11:59pm"})
		}
		if err := db.SaveTemplate(template, nil); err != nil {
			t.Fatal(err)
		}
		for _, space := range []*model.Space{f.space, other} {
			space.IsDeployed, space.IsPending = deployed, false
			if err := db.SaveSpace(space, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	ticks := make(chan time.Time)
	agent_server.CheckSchedules(ticks)
	defer func() {
		close(ticks)
		eventually(t, "the schedule checker never ended", func() bool {
			stacks := make([]byte, 1<<20)
			return !strings.Contains(string(stacks[:runtime.Stack(stacks, true)]), "agent_server.checkSchedules")
		})
		containers.asked("") // locks, so the race detector knows it is after the checker's last use
	}()

	for _, space := range []*model.Space{f.space, other} {
		agent_server.AddSession(t, agent_server.NewSession(space.Id, ""))
	}
	set(false, true)
	ticks <- time.Now()
	ticks <- time.Now() // the first is done with
	if !containers.asked("stop "+f.space.Id) || containers.asked("stop "+other.Id) {
		t.Errorf("out of schedule: %v", containers.calls)
	}
	set(true, false)
	ticks <- time.Now()
	ticks <- time.Now()
	if !containers.asked("start "+f.space.Id) || containers.asked("start "+other.Id) {
		t.Errorf("in schedule: %v", containers.calls)
	}
}

// An agent of another version is told to wait by every server, and its space
// is restarted by the one it is on.
func TestVersionMismatchOnOtherServer(t *testing.T) {
	f, other, containers := otherNodeFixture(t)
	for _, space := range []*model.Space{other, f.space} {
		server, conn := net.Pipe()
		served := make(chan struct{})
		go func() { defer close(served); agent_server.HandleAgentConnection(server) }()
		register := msg.Register{SpaceId: space.Id, Version: "999.0.0", Nonce: "nonce"}
		var challenge msg.RegisterChallenge
		var response msg.RegisterResponse
		if err := errors.Join(msg.WriteMessage(conn, &register), msg.ReadMessage(conn, &challenge)); err != nil {
			t.Fatal(err)
		}
		key := crypt.AgentRegistrationKey(config.GetServerConfig().EncryptionKey, space.Id)
		register.Proof = crypt.AgentRegistrationProof(key, space.Id, register.Nonce, challenge.ServerNonce)
		if err := errors.Join(msg.WriteMessage(conn, &register), msg.ReadMessage(conn, &response)); err != nil {
			t.Fatal(err)
		}
		if !response.Freeze {
			t.Errorf("space on %s: the agent was not told to wait", space.NodeId)
		}
		<-served
		conn.Close()
		if got, want := containers.asked("restart "+space.Id), space == f.space; got != want {
			t.Errorf("space on %s: restarted %v, want %v", space.NodeId, got, want)
		}
	}
}

// What an agent asks for its space goes to the container service, which sends
// it on.
func TestStopAndRestartFromSpace(t *testing.T) {
	_, other, containers := otherNodeFixture(t)
	agent := newKeysAgent(t, other)
	for cmd, want := range map[msg.CmdType]string{msg.CmdSpaceStop: "stop ", msg.CmdSpaceRestart: "restart "} {
		stream, err := agent.mux.Open()
		if err != nil {
			t.Fatal(err)
		}
		if err := msg.WriteCommand(stream, cmd); err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, stream)
		eventually(t, "never asked to "+want, func() bool { return containers.asked(want + other.Id) })
	}
}
