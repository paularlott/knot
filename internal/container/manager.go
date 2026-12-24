package container

import (
	"context"

	"github.com/paularlott/knot/internal/database/model"
)

type ContainerManager interface {
	// space management
	CreateSpaceJob(user *model.User, template *model.Template, space *model.Space, variables map[string]interface{}) error
	DeleteSpaceJob(space *model.Space, onStopped func()) error
	CreateSpaceVolumes(user *model.User, template *model.Template, space *model.Space, variables map[string]interface{}) error
	DeleteSpaceVolumes(space *model.Space) error
	CleanupSpaceArtifacts(space *model.Space) error
	StopSpaceRuntime(space *model.Space) error

	// volume management
	CreateVolume(vol *model.Volume, variables map[string]interface{}) error
	DeleteVolume(vol *model.Volume, variables map[string]interface{}) error
}

// RuntimeState is what a runtime says of the container or VM of a space.
type RuntimeState int

const (
	RuntimeRunning RuntimeState = iota
	// RuntimeOther is neither running nor plainly stopped, such as paused or
	// being restarted by the runtime. It is left alone.
	RuntimeOther
	// RuntimeStopped exists and is not running.
	RuntimeStopped
	// RuntimeMissing does not exist.
	RuntimeMissing
)

// RuntimeStarter is a ContainerManager that can start the container or VM a
// space already has, as it was created and with what was written in it, for
// when the host restarted and nothing else starts it.
type RuntimeStarter interface {
	SpaceRuntimeState(ctx context.Context, space *model.Space) (RuntimeState, error)
	// StartSpaceRuntime does nothing to one already running.
	StartSpaceRuntime(ctx context.Context, space *model.Space, template *model.Template) error
}
