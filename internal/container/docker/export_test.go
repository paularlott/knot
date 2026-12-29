package docker

import "github.com/paularlott/knot/internal/util/rest"

// For the tests that use the podman client too, which imports this package.

func (c *DockerClient) HTTPClientForTest() *rest.HTTPClient { return c.httpClient }

var ImagePull = (*DockerClient).imagePull
