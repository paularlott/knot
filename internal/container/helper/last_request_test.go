package helper

import (
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// Of the requests that wait for one start to end, as they do on KVM while
// another space downloads the same image, only the last is acted on.
func TestLastRequestDuringStartWins(t *testing.T) {
	e := newExitedTest(t)
	d := newStartFailedDocker(t)
	db := database.GetInstance()
	template := e.template[model.PlatformDocker]
	template.Job = "image: some:latest"
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	user, err := db.GetUser("u")
	if err != nil {
		t.Fatal(err)
	}
	h := NewContainerHelper()

	for requests, runs := range map[string]bool{
		"restart stop":              false,
		"stop restart":              true,
		"stop stop":                 false,
		"restart restart":           true,
		"restart stop restart stop": false,
		"stop stop then start":      true,
		"restart delete":            false,
	} {
		t.Run(requests, func(t *testing.T) {
			for round := range 15 {
				id := e.space(func(s *model.Space) {
					s.TemplateId, s.IsDeployed, s.IsPending, s.ContainerId = template.Id, false, true, ""
				})
				creates := d.creates.Load()
				start := container.BeginStart(id)
				get := func() *model.Space {
					t.Helper()
					space, err := db.GetSpace(id)
					if err != nil {
						t.Fatal(err)
					}
					return space
				}
				for _, request := range strings.Fields(requests) {
					switch request {
					case "stop":
						err = h.StopSpace(get())
					case "restart":
						err = h.RestartSpace(get())
					case "delete":
						h.DeleteSpace(get())
						time.Sleep(5 * time.Millisecond) // to where it waits
					case "then":
						start.GoOn()
						start.End()
						ended(t, id)
					case "start":
						err = h.StartSpace(get(), template, user)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				start.GoOn()
				start.End()
				time.Sleep(100 * time.Millisecond)
				ended(t, id)
				want := int32(0)
				if runs {
					want = 1
				}
				if now := get(); now.IsDeployed != runs || now.StartFailed || d.creates.Load()-creates != want {
					t.Fatalf("round %d: deployed %v, start failed %v, %d containers made; want deployed %v, %d", round, now.IsDeployed, now.StartFailed, d.creates.Load()-creates, runs, want)
				}
			}
		})
	}
}

// A stop that read the space during its start, and gets here once that has
// ended, stops what the start made.
func TestStopReadDuringStart(t *testing.T) {
	e := newExitedTest(t)
	d := newStartFailedDocker(t)
	db := database.GetInstance()
	id := e.space(func(s *model.Space) {
		s.TemplateId, s.IsDeployed, s.IsPending, s.ContainerId = e.template[model.PlatformDocker].Id, false, true, ""
	})
	read, err := db.GetSpace(id)
	if err != nil {
		t.Fatal(err)
	}
	started := *read
	started.IsDeployed, started.IsPending, started.ContainerId = true, false, "made"
	if err := db.SaveSpace(&started, nil); err != nil {
		t.Fatal(err)
	}
	if err := NewContainerHelper().StopSpace(read); err != nil {
		t.Fatal(err)
	}
	if now := ended(t, id); now.IsDeployed || d.removes.Load() != 1 {
		t.Fatalf("deployed %v, %d containers removed", now.IsDeployed, d.removes.Load())
	}
}
