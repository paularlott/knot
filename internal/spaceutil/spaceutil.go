package spaceutil

import (
	"fmt"
	"github.com/paularlott/knot/internal/egress"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/container/apple"
	"github.com/paularlott/knot/internal/container/docker"
	"github.com/paularlott/knot/internal/container/kvm"
	"github.com/paularlott/knot/internal/container/nomad"
	"github.com/paularlott/knot/internal/container/podman"
	"github.com/paularlott/knot/internal/container/runtime"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/health"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
)

func NormalizeNomadNamespace(namespace string) string {
	if namespace == "" {
		return "default"
	}
	return namespace
}

func NomadRuntimeKey(space *model.Space) string {
	return NormalizeNomadNamespace(space.NomadNamespace) + "\x00" + space.ContainerId
}

func RuntimeRefRunning(space *model.Space, template *model.Template, refs map[string]bool) bool {
	if template == nil || refs == nil {
		return false
	}

	switch template.Platform {
	case model.PlatformNomad:
		return refs[NomadRuntimeKey(space)]
	default:
		return refs[space.ContainerId]
	}
}

// ResolvePlatform returns the runtime that runs (or would run) spaces of
// template on this node: the template's platform, with the generic
// "container" platform resolved to a local runtime. A restricted template
// gets one that can restrict here: on macOS always Apple containers (see
// runtime.ContainerRuntimeFor). "" when there is none.
func ResolvePlatform(template *model.Template) string {
	if template == nil {
		return ""
	}
	if template.Platform != model.PlatformContainer {
		return template.Platform
	}
	return runtime.ContainerRuntimeFor(egress.TemplateRestricted(template))
}

// NoRuntimeError explains why ResolvePlatform found no runtime for template.
func NoRuntimeError(template *model.Template) error {
	if template != nil && egress.TemplateRestricted(template) {
		return fmt.Errorf("no local container runtime here can run restricted spaces: they need docker or podman on Linux, or Apple containers on macOS")
	}
	return fmt.Errorf("no local container runtime detected")
}

func ListRunningRuntimeRefs(template *model.Template, spaces []*model.Space) (map[string]bool, error) {
	if template == nil || template.IsManual() {
		return map[string]bool{}, nil
	}

	platform := ResolvePlatform(template)
	if platform == "" {
		return nil, NoRuntimeError(template)
	}

	switch platform {
	case model.PlatformDocker:
		client := docker.NewClient()
		if client == nil {
			return nil, fmt.Errorf("failed to create docker client")
		}
		return client.ListRunningSpaceRuntimeRefs()
	case model.PlatformPodman:
		client := podman.NewClient()
		if client == nil {
			return nil, fmt.Errorf("failed to create podman client")
		}
		return client.ListRunningSpaceRuntimeRefs()
	case model.PlatformApple:
		client := apple.NewClient()
		if client == nil {
			return nil, fmt.Errorf("failed to create apple client")
		}
		return client.ListRunningSpaceRuntimeRefs()
	case model.PlatformKvm:
		return kvm.NewClient().ListRunningSpaceRuntimeRefs()
	case model.PlatformNomad:
		client, err := nomad.NewClient()
		if err != nil {
			return nil, err
		}

		namespaces := make([]string, 0, len(spaces))
		for _, space := range spaces {
			if space == nil {
				continue
			}
			namespaces = append(namespaces, space.NomadNamespace)
		}
		return client.ListRunningSpaceRuntimeRefs(namespaces)
	default:
		return nil, fmt.Errorf("unsupported platform for runtime listing: %s", platform)
	}
}

func MarkSpaceStopped(space *model.Space) error {
	return markSpaceStopped(database.GetInstance(), space, hlc.Now(), false)
}

// MarkOldSpaceStopped is MarkSpaceStopped for a record that may be out of
// date, with other servers not reached: the change is made the least bit newer
// than the record, so servers that have the same one take it, while whatever
// was recorded elsewhere since, a deletion for one, still wins.
func MarkOldSpaceStopped(space *model.Space) error {
	return markSpaceStopped(database.GetAsIsInstance(), space, space.UpdatedAt+1, false) // keeps that stamp
}

// MarkOldSpaceStartFailed is MarkOldSpaceStopped for a space that this server
// couldn't start, or was starting when it went down.
func MarkOldSpaceStartFailed(space *model.Space) error {
	return markSpaceStopped(database.GetAsIsInstance(), space, space.UpdatedAt+1, true)
}

func markSpaceStopped(db database.DbDriver, space *model.Space, updatedAt hlc.Timestamp, startFailed bool) error {
	oldSpace := *space
	space.IsPending = false
	space.IsDeployed = false
	space.StartFailed = startFailed
	space.UpdatedAt = updatedAt

	// A stopped space's temporary forwards have ended with its agent.
	fields := []string{"IsPending", "IsDeployed", "StartFailed", "UpdatedAt"}
	if space.DropTemporaryForwards() {
		fields = append(fields, "PortForwards")
	}
	if err := db.SaveSpace(space, fields); err != nil {
		return err
	}

	health.Delete(space.Id)

	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)
	service.CheckSpaceLifecycleEvents(&oldSpace, space)

	return nil
}
