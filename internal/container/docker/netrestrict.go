package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/container/runtime"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// applyRestriction turns spec into a restricted space when it is one (see
// egress.StartRestrictions): no network device, the relay socket directory
// mounted at /run/knot, a resolv.conf naming only 127.0.0.1, and the agent
// told to dial the socket and the space's software to use the agent's
// egress proxy. It reports whether the space is restricted.
func (c *DockerClient) applyRestriction(ctx context.Context, template *model.Template, job string, spec *jobSpec) (bool, error) {
	restrictions, err := egress.StartRestrictions(template, job)
	if err != nil || restrictions == nil {
		return false, err
	}

	// What contradicts having no network.
	switch {
	case spec.Network != "":
		return true, fmt.Errorf("a restricted space cannot set network")
	case len(spec.Ports) > 0:
		return true, fmt.Errorf("a restricted space cannot publish ports")
	case len(spec.DNS) > 0 || len(spec.AddHost) > 0:
		return true, fmt.Errorf("a restricted space cannot set dns or add_host")
	}
	if err := checkRestrictedVolumes(spec.Volumes); err != nil {
		return true, err
	}

	if err := c.checkNetRestrictionSupported(ctx); err != nil {
		return true, err
	}

	cfg := config.GetServerConfig()
	resolvConf, err := container.NetRestrictionResolvConf(cfg.RestrictedSocketDir)
	if err != nil {
		return true, fmt.Errorf("writing resolv.conf for restricted space: %w", err)
	}

	// On SELinux hosts the mounts need relabelling to be usable in the
	// container; it can't be verified safe everywhere, so it's opt-in.
	relabel := ""
	if cfg.RestrictedRelabel {
		relabel = ",z"
	}
	spec.Network = "none"
	spec.DNSSearch = nil
	// The socket directory is shared by every restricted space on this node
	// and mounted read-only: connecting to the socket needs no write
	// access, while a writable mount would let a space replace the socket
	// or create sockets of its own there that other restricted spaces could
	// connect to, a channel between spaces.
	spec.Volumes = append(spec.Volumes,
		cfg.RestrictedSocketDir+":"+netrestrictenv.ContainerDir+":ro"+relabel,
		resolvConf+":"+container.RestrictedResolvConfPath+":ro"+relabel,
	)

	spec.Environment = removeEnv(spec.Environment, container.NetRestrictionEnvNames...)
	spec.Environment = append(spec.Environment, netRestrictionEnv(netrestrictenv.EgressProxyPort())...)
	return true, nil
}

// checkRestrictedVolumes refuses the template's volumes that would break a
// restricted space's start (container.RestrictedVolumeRefusal): one at or
// above the agent binary's path, which the agent is copied into before the
// container starts, and one at the socket directory or resolv.conf mounted
// in. The refusal is the template's, so it is a service.StartRefusedError.
func checkRestrictedVolumes(volumes []string) error {
	if err := container.CheckRestrictedVolumes(model.PlatformDocker, volumes); err != nil {
		return &service.StartRefusedError{Reason: err.Error()}
	}
	return nil
}

// netRestrictionEnv tells the agent to dial the relay socket, and proxy-aware
// software to use the agent's egress proxy (see container.NetRestrictionEnv).
func netRestrictionEnv(proxyPort int) []string {
	return container.NetRestrictionEnv("unix:"+netrestrictenv.ContainerDir+"/"+netrestrictenv.SocketName, proxyPort)
}

// checkNetRestrictionSupported refuses restricted spaces where the relay socket
// can't reach the container: a runtime over TCP (it runs elsewhere), a
// server that isn't on Linux (containers run in a VM), or Docker Desktop,
// which runs a VM on Linux too.
func (c *DockerClient) checkNetRestrictionSupported(ctx context.Context) error {
	rt := c.Runtime
	if rt == "" {
		rt = "docker"
	}
	socket := c.httpClient.UnixSocketPath()
	if socket == "" {
		return fmt.Errorf("restricted spaces need the %s runtime on a local unix socket, not %s", rt, c.httpClient.GetBaseURL())
	}
	if reason := runtime.NetRestrictionUnavailableReason(rt); reason != "" {
		return errors.New(reason)
	}
	if runtime.IsDesktopVMSocket(socket) {
		return fmt.Errorf("restricted spaces cannot run on %s Desktop, which runs containers in a virtual machine", rt)
	}
	if os, err := c.runtimeOS(ctx); err == nil && strings.Contains(strings.ToLower(os), "docker desktop") {
		return fmt.Errorf("restricted spaces cannot run on Docker Desktop, which runs containers in a virtual machine")
	}
	return nil
}

// runtimeOS returns the operating system the runtime reports (/info).
func (c *DockerClient) runtimeOS(ctx context.Context) (string, error) {
	var resp struct {
		OperatingSystem string `json:"OperatingSystem" msgpack:"OperatingSystem"`
	}
	if _, err := c.httpClient.GetJSON(ctx, "/v1.41/info", &resp); err != nil {
		return "", err
	}
	return resp.OperatingSystem, nil
}

func removeEnv(env []string, names ...string) []string {
	return container.RemoveEnv(env, names...)
}

// imageArchitecture returns the image's GOARCH-style architecture.
func (c *DockerClient) imageArchitecture(ctx context.Context, image string) (string, error) {
	escaped := strings.ReplaceAll(url.QueryEscape(image), "%2F", "/")
	var resp struct {
		Architecture string `json:"Architecture" msgpack:"Architecture"`
	}
	code, err := c.httpClient.GetJSON(ctx, "/v1.41/images/"+escaped+"/json", &resp)
	if err != nil {
		return "", fmt.Errorf("inspect image (HTTP %d): %w", code, err)
	}
	switch resp.Architecture {
	case "amd64", "x86_64":
		return "amd64", nil
	case "arm64", "aarch64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("unsupported image architecture %q", resp.Architecture)
	}
}

// copyAgentIntoContainer puts the agent for the image's architecture at
// /usr/local/bin/knot in a created, not yet started container, through the
// runtime's archive API (docker and podman both accept it).
func (c *DockerClient) copyAgentIntoContainer(ctx context.Context, containerID, image string) error {
	arch, err := c.imageArchitecture(ctx, image)
	if err != nil {
		return err
	}
	bin, err := container.AgentBinary(arch)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Name:    "knot",
		Mode:    0o755,
		Size:    int64(len(bin)),
		ModTime: time.Now(),
		Uid:     0,
		Gid:     0,
	}); err != nil {
		return err
	}
	if _, err := tw.Write(bin); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}

	resp, err := c.httpClient.DoRaw(ctx, http.MethodPut,
		"/v1.41/containers/"+containerID+"/archive?path="+url.QueryEscape(path.Dir(container.RestrictedAgentPath)),
		&buf, int64(buf.Len()), map[string]string{"Content-Type": "application/x-tar"})
	if err != nil {
		return fmt.Errorf("copy agent into container: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("copy agent into container (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// checkRestrictedContainer refuses to start again an existing container of a
// restricted space that has a network, and makes the files mounted into it
// again, as the host's restart may have removed them.
func (c *DockerClient) checkRestrictedContainer(ctx context.Context, id string) error {
	if err := c.checkNetRestrictionSupported(ctx); err != nil {
		return err
	}
	inspect, _, err := c.containerInspect(ctx, id)
	if err != nil {
		return err
	}
	if inspect.HostConfig.NetworkMode != "none" {
		return fmt.Errorf("the restricted space's container has a network (%q)", inspect.HostConfig.NetworkMode)
	}
	_, err = container.NetRestrictionResolvConf(config.GetServerConfig().RestrictedSocketDir)
	return err
}
