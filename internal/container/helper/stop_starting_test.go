package helper

import (
	"testing"
	"time"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// What is asked of a space while it starts holds once the image is there: the
// start that was under way makes no container, nor touches a later start.
func TestStopWhileStarting(t *testing.T) {
	e := newExitedTest(t)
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

	for _, then := range []string{"stop", "stop and start", "restart", "delete", "stop as the container is made"} {
		t.Run(then, func(t *testing.T) {
			d := newStartFailedDocker(t)
			first := make(chan struct{})
			reached := &d.pulls
			if then == "stop as the container is made" {
				d.create, reached = first, &d.creates
			} else {
				d.pull = first
			}
			id := e.space(func(s *model.Space) { s.TemplateId, s.IsDeployed, s.ContainerId = template.Id, false, "" })
			get := func() *model.Space {
				t.Helper()
				space, err := db.GetSpace(id)
				if err != nil {
					t.Fatal(err)
				}
				return space
			}
			start := func(n int32) {
				t.Helper()
				if err := h.StartSpace(get(), template, user); err != nil {
					t.Fatal(err)
				}
				for reached.Load() < n {
					time.Sleep(time.Millisecond)
				}
			}
			// want checks what is made of it, now and once all is over
			want := func(deployed bool, creates int32) {
				t.Helper()
				ended(t, id)
				time.Sleep(200 * time.Millisecond)
				if now := get(); now.IsPending || now.IsDeployed != deployed || now.StartFailed || d.creates.Load() != creates {
					t.Fatalf("pending %v, deployed %v, start failed %v, %d containers made; want deployed %v, %d", now.IsPending, now.IsDeployed, now.StartFailed, d.creates.Load(), deployed, creates)
				}
			}

			start(1)
			switch then {
			case "stop":
				if err := h.StopSpace(get()); err != nil {
					t.Fatal(err)
				}
				want(false, 0)
				close(first)
				want(false, 0)
			case "stop and start":
				if err := h.StopSpace(get()); err != nil {
					t.Fatal(err)
				}
				ended(t, id)
				second := make(chan struct{})
				d.pull = second
				start(2)
				close(first)
				time.Sleep(200 * time.Millisecond)
				if now := get(); !now.IsPending || now.IsDeployed {
					t.Errorf("the first start's end shows on the second: pending %v, deployed %v", now.IsPending, now.IsDeployed)
				}
				close(second)
				want(true, 1)
			case "restart":
				d.pull = nil
				if err := h.RestartSpace(get()); err != nil {
					t.Fatal(err)
				}
				want(true, 1)
				close(first)
				want(true, 1)
			case "delete":
				h.DeleteSpace(get())
				time.Sleep(200 * time.Millisecond)
				close(first)
				time.Sleep(200 * time.Millisecond)
				if n := d.creates.Load(); !get().IsDeleted || n != 0 {
					t.Fatalf("deleted %v, %d containers made", get().IsDeleted, n)
				}
			case "stop as the container is made":
				time.AfterFunc(100*time.Millisecond, func() { close(first) })
				if err := h.StopSpace(get()); err != nil {
					t.Fatal(err)
				}
				want(false, 1)
				if d.removes.Load() == 0 {
					t.Fatal("its container is left")
				}
			}
		})
	}
}
