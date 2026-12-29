package docker

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/startlog"
	"github.com/paularlott/knot/internal/util/rest"
)

func setTimeout(t *testing.T, limit *time.Duration, value time.Duration) {
	t.Helper()
	was := *limit
	*limit = value
	t.Cleanup(func() { *limit = was })
}

// A runtime that takes a request and never answers is given up on, also by the
// calls whose caller sets no limit.
func TestStuckRuntimeIsGivenUpOn(t *testing.T) {
	setTimeout(t, &volumeTimeout, 50*time.Millisecond)
	setTimeout(t, &listTimeout, 50*time.Millisecond)

	dir, err := os.MkdirTemp("/tmp", "knot-stuck")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", dir+"/d.sock") // accepts, and says nothing
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	hc, err := rest.NewUnixSocketClient("unix://" + dir + "/d.sock")
	if err != nil {
		t.Fatal(err)
	}
	hc.SetTimeout(0)
	c := &DockerClient{httpClient: hc, Logger: log.WithGroup("docker")}

	volume := &model.Volume{Definition: "volumes:\n  data:\n"}
	for name, call := range map[string]func() error{
		"create volume": func() error { return c.CreateVolume(volume, nil) },
		"delete volume": func() error { return c.DeleteVolume(volume, nil) },
		"list":          func() error { _, err := c.ListRunningSpaceRuntimeRefs(); return err },
	} {
		done := make(chan error, 1)
		go func() { done <- call() }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s: no error", name)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: still waiting", name)
		}
	}
}

// A pull that runs out of time leaves enough to start from the local image.
func TestPullOutOfTimeUsesTheLocalImage(t *testing.T) {
	env := newRenameEnv(t)
	setTimeout(t, &imagePullTimeout, 50*time.Millisecond)

	dir, err := os.MkdirTemp("/tmp", "knot-slow")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", dir+"/d.sock")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/images/create"):
			w.Write([]byte("{}\n"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case strings.HasSuffix(r.URL.Path, "/images/test/json"):
			json.NewEncoder(w).Encode(map[string]string{"Id": "local"})
		default:
			env.fakeDocker.ServeHTTP(w, r)
		}
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	if env.client.httpClient, err = rest.NewUnixSocketClient("unix://" + dir + "/d.sock"); err != nil {
		t.Fatal(err)
	}
	env.client.httpClient.SetTimeout(0)

	template := env.template("")
	template.Job = "image: test\n"
	space := model.NewSpace("slow", "", env.user.Id, template.Id, "bash", &[]model.AltNameEntry{}, "", "", nil)
	if err := env.db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { env.db.DeleteSpace(space) })
	_, lines, cancel := startlog.Subscribe(space.Id)
	defer cancel()
	if err := env.client.CreateSpaceJob(env.user, template, space, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-env.binds: // the container is made
	case <-time.After(5 * time.Second):
		t.Fatal("no container made from the local image")
	}
	// The fake makes none, which is the end of the start.
	for {
		select {
		case line := <-lines:
			if strings.HasPrefix(line.Message, "Couldn't create the container") {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the start didn't end")
		}
	}
}
