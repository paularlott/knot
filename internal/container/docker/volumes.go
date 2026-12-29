package docker

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/paularlott/knot/internal/database/model"
)

type volumeCreateRequest struct {
	Name       string            `json:"Name" msgpack:"Name"`
	Driver     string            `json:"Driver,omitempty" msgpack:"Driver,omitempty"`
	DriverOpts map[string]string `json:"DriverOpts,omitempty" msgpack:"DriverOpts,omitempty"`
}

type volumeCreateResponse struct {
	Name string `json:"Name" msgpack:"Name"`
}

// volumeCreate makes a volume, with the volume driver and options the
// definition gives (e.g. the local driver's nfs type), if any.
func (c *DockerClient) volumeCreate(ctx context.Context, name string, spec model.LocalVolumeEntry) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, volumeTimeout)
	defer cancel()

	var resp volumeCreateResponse
	req := volumeCreateRequest{Name: name, Driver: spec.Driver, DriverOpts: spec.DriverOpts}
	if req.Driver == "" && len(req.DriverOpts) > 0 {
		req.Driver = "local"
	}
	code, err := c.httpClient.PostJSON(ctx, "/v1.41/volumes/create", req, &resp, http.StatusCreated)
	if err != nil {
		return "", fmt.Errorf("volume create failed (HTTP %d): %w", code, err)
	}
	return resp.Name, nil
}

func (c *DockerClient) volumeRemove(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, volumeTimeout)
	defer cancel()

	// ?force=true matches original SDK behaviour (VolumeRemove called with force=true throughout).
	code, err := c.httpClient.Delete(ctx, "/v1.41/volumes/"+url.PathEscape(name)+"?force=true", nil, nil, http.StatusNoContent)
	if err != nil {
		if code == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("volume remove failed (HTTP %d): %w", code, err)
	}
	return nil
}

// volumeDriver returns the driver of a volume, or "" if there is no such volume.
func (c *DockerClient) volumeDriver(ctx context.Context, name string) (string, error) {
	var resp struct {
		Driver string `json:"Driver" msgpack:"Driver"`
	}
	code, err := c.httpClient.GetJSON(ctx, "/v1.41/volumes/"+url.PathEscape(name), &resp)
	if err != nil {
		if code == http.StatusNotFound {
			return "", nil
		}
		return "", fmt.Errorf("volume inspect failed (HTTP %d): %w", code, err)
	}
	if resp.Driver == "" {
		return "", fmt.Errorf("the runtime gave no driver for volume %s", name)
	}
	return resp.Driver, nil
}

func (c *DockerClient) CreateVolume(vol *model.Volume, variables map[string]interface{}) error {
	c.Logger.Debug("creating volume")

	vi, err := model.LoadLocalStorageFromYaml(vol.Definition, nil, nil, nil, variables)
	if err != nil {
		return err
	}

	if len(vi.Volumes) != 1 {
		return fmt.Errorf("volume definition must contain exactly 1 volume")
	}

	for volName, spec := range vi.Volumes {
		c.Logger.Debug("creating volume", "name", volName)
		if _, err := c.volumeCreate(context.Background(), volName, spec); err != nil {
			return err
		}
	}

	c.Logger.Debug("volume created")
	return nil
}

func (c *DockerClient) DeleteVolume(vol *model.Volume, variables map[string]interface{}) error {
	c.Logger.Debug("deleting volume")

	vi, err := model.LoadLocalStorageFromYaml(vol.Definition, nil, nil, nil, variables)
	if err != nil {
		return err
	}

	for volName := range vi.Volumes {
		c.Logger.Debug("deleting volume", "name", volName)
		if err := c.volumeRemove(context.Background(), volName); err != nil {
			return err
		}
	}

	c.Logger.Debug("volume deleted")
	return nil
}
