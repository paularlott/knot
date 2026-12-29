package podman

import (
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container/docker"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util/rest"
)

type PodmanClient struct {
	docker.DockerClient
}

func NewClient() *PodmanClient {
	cfg := config.GetServerConfig()

	hc, err := rest.NewUnixSocketClient(cfg.Podman.Host)
	if err != nil {
		log.WithGroup("podman").Error("failed to create podman client", "error", err)
		return nil
	}
	// As for docker: pulling an image can take long, so the caller's context
	// is the limit instead of the shared REST default.
	hc.SetTimeout(0)

	c := &PodmanClient{}
	c.SetHTTPClient(hc)
	c.Logger = log.WithGroup("podman")
	c.Runtime = "podman"
	return c
}
