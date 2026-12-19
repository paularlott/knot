package container

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// RestrictedAgentPath is where a restricted space's agent binary is put in
// its container: copied in (Docker, Podman) or bind-mounted (Apple).
const RestrictedAgentPath = "/usr/local/bin/knot"

// RestrictedResolvConfPath is where a restricted space's resolv.conf,
// naming only its agent's resolver, is mounted.
const RestrictedResolvConfPath = "/etc/resolv.conf"

// VolumeTarget returns the cleaned container path a volume spec
// ("source:target[:options]", or a lone "target") mounts at.
func VolumeTarget(volume string) string {
	parts := strings.Split(volume, ":")
	target := parts[0]
	if len(parts) >= 2 {
		target = parts[1]
	}
	return path.Clean(target)
}

// MountCovers reports whether a mount at target hides p in the container:
// target is p or a directory above it.
func MountCovers(target, p string) bool {
	target, p = path.Clean(target), path.Clean(p)
	return target == p || target == "/" || strings.HasPrefix(p, target+"/")
}

// RestrictedVolumeRefusal returns why a restricted space on platform cannot
// mount volume (a spec's "source:target[:options]" or lone "target"), or ""
// when it can, or when the platform runs no restricted containers. It is
// what a start checks on the resolved spec and a template save checks on
// the entries it can read:
//
//   - Docker and Podman put the agent binary in the container before it
//     starts, so nothing may be mounted at or above it, and mount the
//     socket directory and resolv.conf, so nothing may be mounted at
//     exactly those paths (a duplicate mount point the runtime refuses);
//     mounts above those two are fine, the runtime mounts the deeper path
//     over them.
//   - Apple bind-mounts the agent binary and resolv.conf and publishes the
//     agent's socket from the container's own filesystem, so nothing may be
//     mounted at or above any of the three.
//   - The generic container platform runs on whichever runtime the node
//     has, so it gets both sets of rules.
func RestrictedVolumeRefusal(platform, volume string) string {
	docker := platform == model.PlatformDocker || platform == model.PlatformPodman || platform == model.PlatformContainer
	apple := platform == model.PlatformApple || platform == model.PlatformContainer
	if !docker && !apple {
		return ""
	}
	subject, agentIs := "a restricted space", "is put"
	if !docker {
		subject, agentIs = "a restricted Apple container", "is"
	}
	// On the generic platform, a rule only Apple has says so.
	appleOnly := ""
	if docker && apple {
		appleOnly = " in an Apple container"
	}

	target := VolumeTarget(volume)
	switch {
	case MountCovers(target, RestrictedAgentPath):
		return fmt.Sprintf("%s cannot mount a volume at %s, where its agent %s (%s)", subject, target, agentIs, RestrictedAgentPath)
	case docker && target == path.Clean(netrestrictenv.ContainerDir):
		return fmt.Sprintf("%s cannot mount a volume at %s, where its agent's socket is", subject, target)
	case docker && target == RestrictedResolvConfPath:
		return fmt.Sprintf("%s cannot mount a volume at %s, where its resolv.conf is", subject, target)
	case apple && MountCovers(target, RestrictedResolvConfPath):
		return fmt.Sprintf("%s cannot mount a volume at %s, where its resolv.conf is (%s)%s", subject, target, RestrictedResolvConfPath, appleOnly)
	case apple && MountCovers(target, netrestrictenv.ListenSocket):
		return fmt.Sprintf("%s cannot mount a volume at %s, where its agent's socket is (%s)%s", subject, target, netrestrictenv.ListenSocket, appleOnly)
	}
	return ""
}

// CheckRestrictedVolumes refuses the first of volumes a restricted space on
// platform cannot mount (RestrictedVolumeRefusal).
func CheckRestrictedVolumes(platform string, volumes []string) error {
	for _, v := range volumes {
		if reason := RestrictedVolumeRefusal(platform, v); reason != "" {
			return errors.New(reason)
		}
	}
	return nil
}
