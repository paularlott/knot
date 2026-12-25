package docker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database/model"
)

type mount struct {
	Type        string       `json:"Type" msgpack:"Type"`
	Source      string       `json:"Source" msgpack:"Source"`
	Target      string       `json:"Target" msgpack:"Target"`
	ReadOnly    bool         `json:"ReadOnly,omitempty" msgpack:"ReadOnly,omitempty"`
	BindOptions *bindOptions `json:"BindOptions,omitempty" msgpack:"BindOptions,omitempty"`
}

type bindOptions struct {
	NonRecursive bool `json:"NonRecursive" msgpack:"NonRecursive"`
}

type healthcheck struct {
	Test []string `json:"Test" msgpack:"Test"`
}

// emptyAsRoot gives the container.EmptyAsRoot for a space's folders. The image is
// one that is here, as only knot's own program is run. The container removes
// itself. One left running by a knot that was stopped is removed by the next for
// the space.
func (c *DockerClient) emptyAsRoot(space *model.Space) container.EmptyAsRoot {
	return func(folder, binary string, args []string) error {
		ctx, cancel := context.WithTimeout(context.Background(), container.EmptyLimit)
		defer cancel()

		var images []struct {
			ID string `json:"Id" msgpack:"Id"`
		}
		if code, err := c.httpClient.GetJSON(ctx, "/v1.41/images/json", &images); err != nil {
			return runtimeError(fmt.Errorf("image list failed (HTTP %d): %w", code, err))
		}

		name := "knot-delete-" + space.Id
		remove := func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			for { // until it has gone, as its name is used again
				code, err := c.httpClient.Delete(ctx, "/v1.41/containers/"+name+"?force=true&v=true", nil, nil, http.StatusNoContent)
				if code == http.StatusNotFound {
					return nil
				}
				if err != nil && code != http.StatusConflict { // being removed
					return runtimeError(fmt.Errorf("container remove failed (HTTP %d): %w", code, err))
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		if err := remove(); err != nil {
			return err
		}

		req := containerCreateRequest{
			User:        "0:0",
			WorkingDir:  "/",
			Entrypoint:  []string{container.EmptyBinaryMount},
			Cmd:         args,
			Healthcheck: &healthcheck{Test: []string{"NONE"}},
			HostConfig: containerHostConfig{
				NetworkMode: "none",
				CapDrop:     []string{"ALL"},
				CapAdd:      []string{"DAC_OVERRIDE", "FOWNER"},
				AutoRemove:  true,
				ReadOnly:    true,
				Mounts: []mount{
					{Type: "bind", Source: folder, Target: container.EmptyFolderMount, BindOptions: &bindOptions{NonRecursive: true}},
					{Type: "bind", Source: binary, Target: container.EmptyBinaryMount, ReadOnly: true},
				},
			},
		}
		err := errors.New("no image to use")
		for _, image := range images[:min(3, len(images))] {
			req.Image = image.ID
			if _, err = c.containerCreate(ctx, name, req); err == nil {
				err = c.containerStart(ctx, name)
				break
			}
		}
		defer func() {
			if err := remove(); err != nil {
				c.Logger.WithError(err).Warn("removing container", "name", name)
			}
		}()
		if err != nil {
			return runtimeError(err)
		}
		for {
			state, code, err := c.containerInspect(ctx, name)
			if code == http.StatusNotFound {
				return nil
			}
			if err != nil {
				return runtimeError(fmt.Errorf("container inspect failed (HTTP %d): %w", code, err))
			}
			if state.State != nil && !state.State.Running {
				return nil
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
}

// runtimeError makes err container.ErrNoRuntime too if there was no answer.
func runtimeError(err error) error {
	var noAnswer *url.Error
	if errors.As(err, &noAnswer) && !noAnswer.Timeout() {
		return fmt.Errorf("%w: %w", container.ErrNoRuntime, err)
	}
	return err
}
