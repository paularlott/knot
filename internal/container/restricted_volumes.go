package container

import (
	"path"
	"strings"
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
