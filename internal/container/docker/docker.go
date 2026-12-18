package docker

import (
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/logger"
)

type DockerClient struct {
	httpClient *rest.HTTPClient
	Logger     logger.Logger
	// Runtime is "docker", or "podman" for the embedding podman client.
	Runtime string
}

// SetHTTPClient allows embedding types (e.g. PodmanClient) to override the HTTP client.
func (c *DockerClient) SetHTTPClient(hc *rest.HTTPClient) {
	c.httpClient = hc
}

func NewClient() *DockerClient {
	cfg := config.GetServerConfig()
	hc, err := rest.NewUnixSocketClient(cfg.Docker.Host)
	if err != nil {
		log.WithGroup("docker").Error("failed to create docker client", "error", err)
		return nil
	}
	// Container operations can legitimately take a long time while pulling images.
	// Rely on the caller's context deadline instead of the shared REST default.
	hc.SetTimeout(0)

	return &DockerClient{
		httpClient: hc,
		Logger:     log.WithGroup("docker"),
		Runtime:    "docker",
	}
}
