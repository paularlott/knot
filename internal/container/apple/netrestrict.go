package apple

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"time"

	"github.com/paularlott/knot/internal/agentapi/relay"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/container/runtime"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// Restricted Apple containers. Each Apple container is its own VM: a host
// unix socket bind-mounted into it is not connectable, and `container cp`
// cannot write into a container that has not started. What does work is
// --network none (only lo), single-file bind mounts, and --publish-socket,
// which publishes a socket the container listens on to the host. So a
// restricted Apple container runs with:
//
//   - --network none, and --no-dns with a knot-written resolv.conf
//     (127.0.0.1, the agent's resolver) bind-mounted read-only;
//   - the agent binary, for the architecture the pulled image runs as,
//     bind-mounted at /usr/local/bin/knot from a copy made for this space
//     alone (the image's entrypoint runs setcap on it, which
//     fails on a read-only mount, so the mount is writable: a space can
//     only spoil its own copy, which is rewritten at every start);
//   - --publish-socket <socket dir>/apple/<space id>.sock:/tmp/.knot-agent.sock,
//     on which the agent listens (KNOT_AGENT_DIAL=listen:/tmp/.knot-agent.sock)
//     and which the server's relay dials (relay.ServeReverse);
//   - the proxy variables, as for docker and podman.

// netRestrictedSpec holds what restriction adds to an Apple container's run
// arguments.
type netRestrictedSpec struct {
	hostSocket string
	agentFile  string
	resolvConf string
}

// args returns the run arguments for the restricted space.
func (iso *netRestrictedSpec) args() []string {
	return []string{
		"--no-dns",
		"--publish-socket", iso.hostSocket + ":" + netrestrictenv.ListenSocket,
		"-v", iso.agentFile + ":" + container.RestrictedAgentPath,
		"-v", iso.resolvConf + ":" + container.RestrictedResolvConfPath + ":ro",
	}
}

// checkRestrictedSpec refuses spec options that contradict a restricted
// space having no network, on the resolved spec, and drops DNS search
// domains, which mean nothing without a DNS server.
func checkRestrictedSpec(spec *jobSpec) error {
	switch {
	case spec.Network != "":
		return fmt.Errorf("a restricted space cannot set network")
	case len(spec.Ports) > 0:
		return fmt.Errorf("a restricted space cannot publish ports")
	case len(spec.DNS) > 0 || len(spec.AddHost) > 0:
		return fmt.Errorf("a restricted space cannot set dns or add_host")
	}
	for _, v := range spec.Volumes {
		// Apple publishes the agent's socket only from the container's
		// own filesystem, so nothing may be mounted over it or a
		// directory above it; nor over the agent binary or the
		// resolv.conf mounted in (args), which the volume would replace
		// or hide. A volume with no source is mounted at its one path.
		target := container.VolumeTarget(v)
		switch {
		case container.MountCovers(target, netrestrictenv.ListenSocket):
			return fmt.Errorf("a restricted Apple container cannot mount a volume at %s, where its agent's socket is", target)
		case container.MountCovers(target, container.RestrictedAgentPath):
			return fmt.Errorf("a restricted Apple container cannot mount a volume at %s, where its agent is (%s)", target, container.RestrictedAgentPath)
		case container.MountCovers(target, container.RestrictedResolvConfPath):
			return fmt.Errorf("a restricted Apple container cannot mount a volume at %s, where its resolv.conf is (%s)", target, container.RestrictedResolvConfPath)
		}
	}
	spec.DNSSearch = nil
	return nil
}

// applyRestriction prepares a restricted space (see
// egress.StartRestrictions), and reports whether it is one. The caller adds
// the returned args() to the run arguments.
func applyRestriction(template *model.Template, job string, space *model.Space, spec *jobSpec) (*netRestrictedSpec, error) {
	restrictions, err := egress.StartRestrictions(template, job)
	if err != nil || restrictions == nil {
		return nil, err
	}
	if err := checkRestrictedSpec(spec); err != nil {
		return nil, err
	}
	if reason := runtime.NetRestrictionUnavailableReason(model.PlatformApple); reason != "" {
		return nil, errors.New(reason)
	}

	cfg := config.GetServerConfig()
	dir := relay.ReverseSocketDir(cfg.RestrictedSocketDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the restricted space directory: %w", err)
	}
	out := &netRestrictedSpec{
		hostSocket: relay.ReverseSocketPath(cfg.RestrictedSocketDir, space.Id),
		agentFile:  agentFilePath(cfg.RestrictedSocketDir, space.Id),
	}
	if len(out.hostSocket) > relay.MaxUnixSocketPath {
		return nil, fmt.Errorf("the restricted space's socket path %s is longer than macOS allows (%d bytes); set a shorter server.restricted.socket_dir", out.hostSocket, relay.MaxUnixSocketPath)
	}
	// A socket left by a container that did not shut down cleanly.
	os.Remove(out.hostSocket)
	// The agent binary is written by writeAgent, once the image is pulled.
	os.Remove(out.agentFile)

	out.resolvConf, err = container.NetRestrictionResolvConf(cfg.RestrictedSocketDir)
	if err != nil {
		return nil, fmt.Errorf("writing resolv.conf for restricted space: %w", err)
	}

	spec.Network = "none"
	spec.Environment = container.RemoveEnv(spec.Environment, container.NetRestrictionEnvNames...)
	spec.Environment = append(spec.Environment, container.NetRestrictionEnv(relay.ListenDialSpec(), netrestrictenv.EgressProxyPort())...)
	return out, nil
}

// agentFilePath is the host copy of a restricted space's agent binary.
func agentFilePath(socketDir, spaceId string) string {
	return filepath.Join(relay.ReverseSocketDir(socketDir), spaceId+".knot")
}

// removeNetRestrictionFiles removes what applyRestriction left on the host for the
// space, once its container is gone, and tells the relay to stop dialling.
func removeNetRestrictionFiles(spaceId string) {
	cfg := config.GetServerConfig()
	if cfg == nil || cfg.RestrictedSocketDir == "" || spaceId == "" {
		return
	}
	removed := false
	for _, path := range []string{relay.ReverseSocketPath(cfg.RestrictedSocketDir, spaceId), agentFilePath(cfg.RestrictedSocketDir, spaceId)} {
		if err := os.Remove(path); err == nil {
			removed = true
		}
	}
	if removed {
		relay.KickReverse()
	}
}

// writeAgent writes the restricted space's agent binary, for the
// architecture the image will run as, to the file bind-mounted into the
// container. The architecture is read from the pulled image, so an image not
// yet on the host is pulled first; otherwise the first start of an image
// with no variant for the host would get the host's agent.
func (iso *netRestrictedSpec) writeAgent(ctx context.Context, image string) error {
	bin, err := container.AgentBinary(imageArchitecture(ctx, image))
	if err != nil {
		return fmt.Errorf("the restricted space's agent: %w", err)
	}
	// A fresh file each start: the space could have changed its copy.
	os.Remove(iso.agentFile)
	if err := os.WriteFile(iso.agentFile, bin, 0o755); err != nil {
		return fmt.Errorf("writing the restricted space's agent: %w", err)
	}
	return nil
}

// appleImageCommand runs `container image <args>` and returns its standard
// output; a variable so tests can stand in for the container CLI.
var appleImageCommand = func(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "container", append([]string{"image"}, args...)...).Output()
}

// imageArchitecture returns the linux architecture Apple will run the
// image as: the host's, unless the image has no variant for it, then the
// image's own. An image not on the host is pulled first, as `container run`
// would; if it can't be, the host's is assumed and run reports the error.
func imageArchitecture(ctx context.Context, image string) string {
	inspect := func() ([]byte, error) {
		ictx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return appleImageCommand(ictx, "inspect", image)
	}
	out, err := inspect()
	if err != nil {
		if _, err := appleImageCommand(ctx, "pull", image); err != nil {
			return goruntime.GOARCH
		}
		if out, err = inspect(); err != nil {
			return goruntime.GOARCH
		}
	}
	return archFromInspect(out, goruntime.GOARCH)
}

func archFromInspect(output []byte, host string) string {
	var images []struct {
		Variants []struct {
			Config struct {
				Architecture string `json:"architecture" msgpack:"architecture"`
			} `json:"config" msgpack:"config"`
		} `json:"variants" msgpack:"variants"`
	}
	if err := json.Unmarshal(output, &images); err != nil || len(images) == 0 {
		return host
	}
	var first string
	for _, v := range images[0].Variants {
		arch := normalizeArch(v.Config.Architecture)
		if arch == host {
			return host
		}
		if first == "" && (arch == "amd64" || arch == "arm64") {
			first = arch
		}
	}
	if first != "" {
		return first
	}
	return host
}

func normalizeArch(a string) string {
	switch a {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	}
	return a
}
