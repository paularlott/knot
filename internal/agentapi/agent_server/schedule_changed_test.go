package agent_server_test

import (
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// busyTransport has something happen while a lock is waited for.
type busyTransport struct {
	lockTransport
	mu        sync.Mutex
	meanwhile func(id string)
	held      int
	locked    int
	refuse    error
}

func (b *busyTransport) LockResource(id string) (string, error) {
	b.meanwhile(id)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.locked++
	if b.refuse != nil {
		return "", b.refuse
	}
	b.held++
	return "lock", nil
}

func (b *busyTransport) UnlockResource(string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held--
}

// slowStops has something happen while a space stops.
type slowStops struct {
	*askedContainers
	meanwhile func(stopped *model.Space)
}

func (s *slowStops) StopSpace(space *model.Space) error {
	s.meanwhile(space)
	return s.askedContainers.StopSpace(space)
}

// scheduleFixture gives two spaces of this server, and check, which runs the
// schedule check once with the schedule allowing them to run or not.
func scheduleFixture(t *testing.T) (spaces []*model.Space, containers *askedContainers, check func(allowed bool)) {
	f, other, containers := otherNodeFixture(t)
	db := database.GetInstance()
	template, err := db.GetTemplate(f.space.TemplateId)
	if err != nil {
		t.Fatal(err)
	}
	template.Platform, template.ScheduleEnabled, template.AutoStart = model.PlatformDocker, true, true
	template.MaxUptimeUnit = "disabled"
	other.NodeId = "sakura"
	spaces = []*model.Space{f.space, other}
	return spaces, containers, func(allowed bool) {
		t.Helper()
		template.Schedule = nil
		for range 7 {
			template.Schedule = append(template.Schedule, model.TemplateScheduleDays{Enabled: allowed, From: "12:00am", To: "11:59pm"})
		}
		if err := db.SaveTemplate(template, nil); err != nil {
			t.Fatal(err)
		}
		for _, space := range spaces {
			space.IsDeployed, space.UpdatedAt = !allowed, hlc.Now()
			if err := db.SaveSpace(space, nil); err != nil {
				t.Fatal(err)
			}
		}
		ticks := make(chan time.Time)
		agent_server.CheckSchedules(ticks)
		ticks <- time.Now()
		close(ticks)
		eventually(t, "the schedule checker never ended", func() bool {
			stacks := make([]byte, 1<<20)
			return !strings.Contains(string(stacks[:runtime.Stack(stacks, true)]), "agent_server.checkSchedules")
		})
		containers.asked("") // locks, for the race detector
	}
}

func changeSpace(t *testing.T, id string, edit func(*model.Space)) {
	db := database.GetInstance()
	space, err := db.GetSpace(id)
	if err != nil {
		t.Error(err)
		return
	}
	edit(space)
	space.UpdatedAt = hlc.Now()
	if err := db.SaveSpace(space, nil); err != nil {
		t.Error(err)
	}
}

// The schedule doesn't start a space that was started, moved or deleted while
// its lock was waited for, and lets go of the lock.
func TestScheduleStartAfterWait(t *testing.T) {
	for name, edit := range map[string]func(*model.Space){
		"unchanged": nil,
		"started":   func(s *model.Space) { s.IsDeployed = true },
		"starting":  func(s *model.Space) { s.IsPending = true },
		"deleting":  func(s *model.Space) { s.IsDeleting = true },
		"deleted":   func(s *model.Space) { s.IsDeleted = true },
		"moved":     func(s *model.Space) { s.NodeId = "asgard" },
	} {
		t.Run(name, func(t *testing.T) {
			spaces, containers, check := scheduleFixture(t)
			transport := &busyTransport{meanwhile: func(id string) {
				if edit != nil {
					changeSpace(t, id, edit)
				}
			}}
			service.SetTransport(transport)
			check(true)
			for _, space := range spaces {
				if got := containers.asked("start " + space.Id); got != (edit == nil) {
					t.Errorf("started %v, want %v", got, edit == nil)
				}
			}
			transport.mu.Lock()
			defer transport.mu.Unlock()
			if transport.locked != 2 || transport.held != 0 {
				t.Errorf("locked %d times, %d still held", transport.locked, transport.held)
			}
		})
	}
}

// A space that is being deleted isn't started, which would undo the delete.
func TestScheduleLeavesDeleting(t *testing.T) {
	spaces, containers, check := scheduleFixture(t)
	for _, space := range spaces {
		space.IsDeleting = true
	}
	check(true)
	if len(containers.calls) != 0 {
		t.Errorf("asked to %v", containers.calls)
	}
}

// Stops are made one after the other, and one may take a minute. A space that
// was stopped or moved meanwhile isn't stopped.
func TestScheduleStopAfterWait(t *testing.T) {
	for name, edit := range map[string]func(*model.Space){
		"stopped": func(s *model.Space) { s.IsDeployed = false },
		"moved":   func(s *model.Space) { s.NodeId = "asgard" },
	} {
		t.Run(name, func(t *testing.T) {
			spaces, containers, check := scheduleFixture(t)
			for _, space := range spaces {
				agent_server.AddSession(t, agent_server.NewSession(space.Id, ""))
			}
			service.SetContainerService(&slowStops{containers, func(stopping *model.Space) {
				for _, space := range spaces {
					if space.Id != stopping.Id {
						changeSpace(t, space.Id, edit)
					}
				}
			}})
			check(false)
			stops := slices.DeleteFunc(slices.Clone(containers.calls), func(call string) bool { return !strings.HasPrefix(call, "stop") })
			if len(stops) != 1 {
				t.Errorf("asked to %v, want one stop", stops)
			}
		})
	}
}

// Once the zone gives no locks a check starts nothing more, as each space would
// be waited for, and the next check starts them. One space being locked by
// something else doesn't hold up the others.
func TestScheduleStartWithoutLocks(t *testing.T) {
	for name, tt := range map[string]struct {
		refuse error
		locked int
	}{
		"none": {&service.LocksUnavailableError{Why: service.LocksRecovering}, 1},
		"held": {service.ErrLockHeld, 2},
	} {
		t.Run(name, func(t *testing.T) {
			spaces, containers, check := scheduleFixture(t)
			transport := &busyTransport{meanwhile: func(string) {}, refuse: tt.refuse}
			service.SetTransport(transport)
			check(true)
			transport.mu.Lock()
			if transport.locked != tt.locked {
				t.Errorf("asked for %d locks, want %d", transport.locked, tt.locked)
			}
			transport.refuse = nil
			transport.mu.Unlock()
			for _, space := range spaces {
				if containers.asked("start " + space.Id) {
					t.Error("started a space without its lock")
				}
			}
			check(true)
			for _, space := range spaces {
				if !containers.asked("start " + space.Id) {
					t.Error("the next check did not start a space")
				}
			}
		})
	}
}
