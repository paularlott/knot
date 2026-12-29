package docker_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container/docker"
	"github.com/paularlott/knot/internal/container/podman"
)

// A pull may take longer than the REST client's default timeout, with either
// runtime. A client that has a timeout is given a short one, so as not to wait
// for it.
func TestPullOutlivesTheClientTimeout(t *testing.T) {
	const timeout = 100 * time.Millisecond

	dir, err := os.MkdirTemp("/tmp", "knot-pull")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", dir+"/d.sock")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := range 6 {
			fmt.Fprintf(w, "{\"status\":\"Downloading\",\"id\":\"%d\"}\n", i)
			w.(http.Flusher).Flush()
			time.Sleep(timeout / 2)
		}
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	host := "unix://" + dir + "/d.sock"
	config.SetServerConfig(&config.ServerConfig{
		Docker: config.DockerConfig{Host: host},
		Podman: config.PodmanConfig{Host: host},
	})
	for name, c := range map[string]*docker.DockerClient{
		"docker": docker.NewClient(),
		"podman": &podman.NewClient().DockerClient,
	} {
		if hc := c.HTTPClientForTest(); hc.HTTPClient.Timeout != 0 {
			hc.SetTimeout(timeout)
		}
		if err := docker.ImagePull(c, context.Background(), "example.com/big:1", ""); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
