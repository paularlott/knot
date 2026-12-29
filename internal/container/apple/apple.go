package apple

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/agentapi/relay"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/startlog"
	"github.com/paularlott/logger"
	"go.yaml.in/yaml/v4"
)

const spaceStartupTimeout = 30 * time.Minute

type AppleClient struct {
	DriverName string
	logger     logger.Logger
}

type authConfig struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type jobSpec struct {
	ContainerName string      `yaml:"container_name,omitempty"`
	Hostname      string      `yaml:"hostname,omitempty"`
	Image         string      `yaml:"image"`
	Auth          *authConfig `yaml:"auth,omitempty"`
	Ports         []string    `yaml:"ports,omitempty"`
	Volumes       []string    `yaml:"volumes,omitempty"`
	Command       []string    `yaml:"command,omitempty"`
	Network       string      `yaml:"network,omitempty"`
	Environment   []string    `yaml:"environment,omitempty"`
	DNS           []string    `yaml:"dns,omitempty"`
	AddHost       []string    `yaml:"add_host,omitempty"`
	DNSSearch     []string    `yaml:"dns_search,omitempty"`
	Memory        string      `yaml:"memory,omitempty"`
	CPUs          string      `yaml:"cpus,omitempty"`
}

type containerInspect struct {
	ID     string `json:"id" msgpack:"id"`
	Status struct {
		State string `json:"state" msgpack:"state"`
	} `json:"status" msgpack:"status"`
}

// appleStatus is a container's state in `container ls --format json`:
// container CLI 1.1 and later report an object ({"state": "running", ...}),
// earlier versions a plain string.
type appleStatus string

func (s *appleStatus) UnmarshalJSON(data []byte) error {
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		*s = appleStatus(str)
		return nil
	}
	var obj struct {
		State string `json:"state" msgpack:"state"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	*s = appleStatus(obj.State)
	return nil
}

type appleListContainer struct {
	Status        appleStatus `json:"status" msgpack:"status"`
	Configuration struct {
		ID string `json:"id" msgpack:"id"`
	} `json:"configuration" msgpack:"configuration"`
}

func normalizeContainerReference(ref string) string {
	ref = strings.ReplaceAll(ref, "\r\n", "\n")
	ref = strings.ReplaceAll(ref, "\r", "\n")

	lines := strings.Split(ref, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return line
		}
	}

	return ""
}

func parseAppleContainerInspect(output []byte) ([]containerInspect, error) {
	var inspectData []containerInspect
	if err := json.Unmarshal(output, &inspectData); err == nil {
		return inspectData, nil
	}

	var inspectItem containerInspect
	if err := json.Unmarshal(output, &inspectItem); err != nil {
		return nil, err
	}
	return []containerInspect{inspectItem}, nil
}

func NewClient() *AppleClient {
	return &AppleClient{
		DriverName: "apple",
		logger:     log.WithGroup("apple"),
	}
}

func (c *AppleClient) CreateSpaceJob(user *model.User, template *model.Template, space *model.Space, variables map[string]interface{}) error {
	c.logger.Debug("creating space job", "space_id", space.Id)

	job, err := model.ResolveVariables(template.Job, template, space, user, variables)
	if err != nil {
		return err
	}

	var spec jobSpec
	err = yaml.Unmarshal([]byte(job), &spec)
	if err != nil {
		return err
	}

	if spec.Image == "" {
		return fmt.Errorf("image must be set")
	}

	if spec.Hostname == "" {
		spec.Hostname = space.Id
	}

	if spec.ContainerName == "" {
		spec.ContainerName = fmt.Sprintf("%s-%s", user.Username, space.Name)
	}
	if err := container.ValidateManagedVolumeBinds(spec.Volumes, space.VolumeData); err != nil {
		return &service.StartRefusedError{Reason: err.Error()}
	}
	spec.Volumes = container.ResolveManagedPathBinds(spec.Volumes, space.VolumeData)

	// A restricted space gets no network: its agent listens on a socket
	// published to the host, which the relay dials, and everything else
	// goes through the agent's egress proxy. See applyRestriction.
	iso, err := applyRestriction(template, job, space, &spec)
	if err != nil {
		return err
	}

	// When agent DNS is enabled, point the container's sole nameserver at the
	// in-container agent resolver (127.0.0.1) and expose KNOT_SERVER_RESOLVE so
	// the entrypoint's agent fetch reaches the server without DNS. If the
	// server can't resolve its own hostname, refuse to start the space.
	// Restricted spaces have nowhere to forward queries to, and get their own
	// resolv.conf.
	if iso == nil {
		agentDNS, err := container.BuildAgentDNSInjection()
		if err != nil {
			return err
		}
		spec.Environment = append(spec.Environment, agentDNS.Env...)
		spec.DNS = append(spec.DNS, agentDNS.DNS...)
	}

	db := database.GetInstance()
	space.IsPending = true
	space.IsDeployed = false
	space.IsDeleting = false
	space.TemplateHash = template.Hash
	space.StartedAt = time.Now().UTC()
	space.UpdatedAt = hlc.Now()
	err = db.SaveSpace(space, []string{"IsPending", "IsDeployed", "IsDeleting", "TemplateHash", "UpdatedAt", "StartedAt"})
	if err != nil {
		c.logger.Error("creating space job error", "space_id", space.Id)
		return err
	}

	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)

	start := container.CurrentStart(space.Id)
	go func() {
		defer start.End()
		// Large image pulls can legitimately take a while; use a long startup window.
		ctx, cancel := context.WithTimeout(context.Background(), spaceStartupTimeout)
		defer cancel()

		succeeded, gaveUp := false, false
		defer func() {
			if gaveUp {
				return
			}
			space.IsPending = false
			space.StartFailed = !succeeded && service.StartUnderWay(space.Id)
			space.UpdatedAt = hlc.Now()
			if err := db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"}); err != nil {
				c.logger.Error("creating space job error", "space_id", space.Id)
			}
			if transport := service.GetTransport(); transport != nil {
				transport.GossipSpace(space)
			}
			// Only publish SSE event if we didn't succeed (error/timeout paths)
			// Success path publishes its own event with IsDeployed=true
			if !succeeded {
				sse.PublishSpaceChanged(space.Id, space.UserId)
			}
		}()

		// Pulled before the container is run, as a stop can give that up. If it
		// can't be, run says why.
		fetchCtx, fetchCancel := start.FetchContext(ctx)
		imageArchitecture(fetchCtx, spec.Image)
		fetchCancel()

		// Stopped while the image was fetched: whoever stopped it records that
		if !start.GoOn() {
			gaveUp = true
			c.logger.Info("start given up", "space_id", space.Id)
			startlog.Info(space.Id, "This start was given up: the space was stopped or restarted")
			return
		}

		// The restricted space's agent must match the architecture the
		// image runs as, known only once the image is pulled.
		if iso != nil {
			if err := iso.writeAgent(ctx, spec.Image); err != nil {
				c.logger.Error("preparing restricted space, error:", "space_id", space.Id, "error", err)
				startlog.Error(space.Id, "Couldn't prepare the restricted space: %s", container.UserError(err, spec.Environment...))
				return
			}
		}

		args := []string{"run", "-d", "--name", spec.ContainerName}

		// Inject port env vars from template, overwriting any existing values
		spec.Environment = container.RemoveExistingPortEnvVars(spec.Environment)
		spec.Environment = append(spec.Environment, container.BuildPortEnvVars(template)...)

		// Provision the agent's registration credentials, and refuse proof-less
		// registration for this space from now on.
		spec.Environment = append(spec.Environment, container.AgentRegistrationEnv(config.GetServerConfig(), space.Id)...)

		for _, env := range spec.Environment {
			args = append(args, "-e", env)
		}

		for _, port := range spec.Ports {
			args = append(args, "-p", port)
		}

		for _, vol := range spec.Volumes {
			args = append(args, "-v", vol)
		}

		if spec.Network != "" {
			args = append(args, "--network", spec.Network)
		}

		for _, dns := range spec.DNS {
			args = append(args, "--dns", dns)
		}

		for _, search := range spec.DNSSearch {
			args = append(args, "--dns-search", search)
		}

		if spec.Memory != "" {
			args = append(args, "--memory", spec.Memory)
		}

		if spec.CPUs != "" {
			args = append(args, "--cpus", spec.CPUs)
		}

		if iso != nil {
			args = append(args, iso.args()...)
		}

		args = append(args, spec.Image)
		args = append(args, spec.Command...)

		// Check if context has been cancelled before running the command
		select {
		case <-ctx.Done():
			c.logger.Warn("container creation cancelled due to timeout", "space_id", space.Id, "container_name", spec.ContainerName, "timeout", spaceStartupTimeout)
			startlog.Error(space.Id, "Gave up: the space didn't start within %s", spaceStartupTimeout)
			return
		default:
		}

		c.logger.Debug("running container", "spec_containername", spec.ContainerName)
		if err := c.removeStoppedContainerByName(ctx, spec.ContainerName); err != nil {
			c.logger.Error("checking existing container, error:", "spec_containername", spec.ContainerName, "error", err)
			startlog.Error(space.Id, "Couldn't remove the old container %s: %s", spec.ContainerName, container.UserError(err, spec.Environment...))
			return
		}

		cmd := exec.CommandContext(ctx, "container", args...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			c.logger.Error("creating container, error:, output:", "spec_containername", spec.ContainerName, "output", string(output))
			startlog.Error(space.Id, "Couldn't start the container: %s", container.UserError(&container.CommandError{Name: "container", Err: err, Output: strings.TrimSpace(string(output))}, spec.Environment...))
			return
		}

		containerID := normalizeContainerReference(string(output))
		if containerID == "" {
			c.logger.Error("creating container returned empty container reference", "spec_containername", spec.ContainerName, "output", string(output))
			startlog.Error(space.Id, "Couldn't start the container: the runtime gave no container")
			return
		}
		c.logger.Debug("container running,", "spec_containername", spec.ContainerName, "containerid", containerID)
		if iso != nil {
			// Start dialling the agent's published socket now rather than
			// at the next scan.
			relay.KickReverse()
		}

		db := database.GetInstance()
		oldSpace := *space
		space.ContainerId = containerID
		space.IsPending = false
		space.IsDeployed = true
		space.UpdatedAt = hlc.Now()
		err = db.SaveSpace(space, []string{"ContainerId", "IsPending", "IsDeployed", "StartFailed", "UpdatedAt"})
		if err != nil {
			c.logger.Error("creating space job error", "space_id", space.Id)
			return
		}
		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		succeeded = true
		sse.PublishSpaceChanged(space.Id, space.UserId)
		service.CheckSpaceLifecycleEvents(&oldSpace, space)
	}()

	return nil
}

func (c *AppleClient) removeStoppedContainerByName(ctx context.Context, name string) error {
	cmd := exec.CommandContext(ctx, "container", "inspect", name)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if isIgnorableAppleCleanupOutput(string(output)) {
			return nil
		}
		return err
	}

	inspectData, err := parseAppleContainerInspect(output)
	if err != nil {
		return err
	}
	if len(inspectData) > 0 && inspectData[0].Status.State == "running" {
		return fmt.Errorf("container %s already exists and is running", name)
	}

	c.logger.Info("removing stopped existing container before create", "name", name)
	cmd = exec.CommandContext(ctx, "container", "rm", name)
	output, err = cmd.CombinedOutput()
	if err != nil && !isIgnorableAppleCleanupOutput(string(output)) {
		return err
	}

	return nil
}

func (c *AppleClient) DeleteSpaceJob(space *model.Space, onStopped func()) error {
	containerRef := normalizeContainerReference(space.ContainerId)
	c.logger.Debug("deleting space job,", "space_id", space.Id, "space_containerid", containerRef)

	if containerRef == "" {
		return fmt.Errorf("space container reference is empty")
	}

	db := database.GetInstance()

	space.IsPending = true
	space.StartFailed = false
	space.UpdatedAt = hlc.Now()
	err := db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"})
	if err != nil {
		return err
	}

	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)

	go func() {
		// Create context with timeout for container operations
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()

		succeeded := false
		defer func() {
			if succeeded {
				return // saved already, and a restart may be starting it by now
			}
			space.IsPending = false
			space.UpdatedAt = hlc.Now()
			if err := db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"}); err != nil {
				c.logger.Error("creating space job error", "space_id", space.Id)
			}
			if transport := service.GetTransport(); transport != nil {
				transport.GossipSpace(space)
			}
			// Only publish SSE event if we didn't succeed (error/timeout paths)
			// Success path publishes its own event with IsDeployed=false
			sse.PublishSpaceChanged(space.Id, space.UserId)
		}()

		// Check if context has been cancelled before stopping the container
		select {
		case <-ctx.Done():
			c.logger.Warn("container stop cancelled due to timeout", "space_id", space.Id, "container_id", space.ContainerId)
			return
		default:
		}

		c.logger.Debug("stopping container", "space_containerid", containerRef)
		cmd := exec.CommandContext(ctx, "container", "stop", containerRef)
		output, err := cmd.CombinedOutput()
		if err != nil {
			outputStr := string(output)
			if !strings.Contains(outputStr, "not found") && !strings.Contains(outputStr, "internalError") {
				c.logger.Error("stopping container error, output:", "space_containerid", containerRef, "output", outputStr)
				return
			}
			if strings.Contains(outputStr, "internalError") {
				c.logger.Warn("stop returned XPC error, will wait for container to stop", "space_containerid", containerRef)
			}
		}

		timeout := time.Now().Add(30 * time.Second)
		for {
			// Check if context has been cancelled
			select {
			case <-ctx.Done():
				c.logger.Warn("container stop cancelled due to timeout", "space_containerid", containerRef)
				return
			default:
			}

			cmd := exec.CommandContext(ctx, "container", "inspect", containerRef)
			output, err := cmd.CombinedOutput()
			if err != nil {
				if strings.Contains(string(output), "not found") {
					break
				}
				c.logger.Error("inspecting container error", "space_containerid", containerRef)
				return
			}

			inspectData, err := parseAppleContainerInspect(output)
			if err != nil {
				c.logger.Error("parsing inspect output error", "space_containerid", containerRef, "error", err)
				return
			}

			if len(inspectData) == 0 || inspectData[0].Status.State != "running" {
				break
			}

			if time.Now().After(timeout) {
				c.logger.Error("timeout waiting for container to stop", "space_containerid", containerRef)
				return
			}

			c.logger.Debug("waiting for container to stop", "space_containerid", containerRef)
			time.Sleep(500 * time.Millisecond)
		}

		// Check if context has been cancelled before removing the container
		select {
		case <-ctx.Done():
			c.logger.Warn("container removal cancelled due to timeout", "space_id", space.Id, "container_id", space.ContainerId)
			return
		default:
		}

		c.logger.Debug("removing container", "space_containerid", containerRef)
		cmd = exec.CommandContext(ctx, "container", "rm", containerRef)
		output, err = cmd.CombinedOutput()
		if err != nil {
			if !strings.Contains(string(output), "not found") {
				c.logger.Error("removing container error, output:", "space_containerid", containerRef, "output", string(output))
				return
			}
		}

		removeNetRestrictionFiles(space.Id)

		oldSpace := *space
		space.IsPending = false
		space.IsDeployed = false
		space.UpdatedAt = hlc.Now()
		// A stopped space's temporary forwards have ended with its agent.
		fields := []string{"IsPending", "IsDeployed", "StartFailed", "UpdatedAt"}
		if space.DropTemporaryForwards() {
			fields = append(fields, "PortForwards")
		}
		err = db.SaveSpace(space, fields)
		if err != nil {
			c.logger.Error("deleting space job error", "space_id", space.Id)
			return
		}

		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		succeeded = true
		sse.PublishSpaceChanged(space.Id, space.UserId)
		service.CheckSpaceLifecycleEvents(&oldSpace, space)

		if onStopped != nil {
			onStopped()
		}
	}()

	return nil
}

func (c *AppleClient) CreateSpaceVolumes(user *model.User, template *model.Template, space *model.Space, variables map[string]interface{}) error {
	volInfo, err := model.LoadLocalStorageFromYaml(template.Volumes, template, space, user, variables)
	if err != nil {
		return err
	}

	if len(volInfo.Volumes) == 0 && len(volInfo.Paths) == 0 && len(space.VolumeData) == 0 {
		c.logger.Debug("no volumes to create")
		return nil
	}

	c.logger.Debug("checking for required volumes")

	// Store initial volume data to detect changes
	initialVolumeData := make(map[string]model.SpaceVolume)
	for k, v := range space.VolumeData {
		initialVolumeData[k] = v
	}

	defer func() {
		// Only save and publish if volumes actually changed
		volumesChanged := false
		if len(initialVolumeData) != len(space.VolumeData) {
			volumesChanged = true
		} else {
			for k, v := range space.VolumeData {
				if initialV, ok := initialVolumeData[k]; !ok || v != initialV {
					volumesChanged = true
					break
				}
			}
		}

		if volumesChanged {
			if err := service.SaveSpaceVolumes(space); err != nil {
				c.logger.WithError(err).Error("saving the volumes of space", "space_id", space.Id)
			}
			if transport := service.GetTransport(); transport != nil {
				transport.GossipSpace(space)
			}
			sse.PublishSpaceChanged(space.Id, space.UserId)
		}
	}()

	if err := service.RecoverSpaceVolumes(space, template, user, variables); err != nil {
		return err
	}

	for volName, spec := range volInfo.Volumes {
		c.logger.Debug("checking volume", "volname", volName)

		if _, ok := space.VolumeData[volName]; !ok && !container.AdoptVolume(space, volName, model.SpaceVolume{Id: volName, Namespace: "_apple"}, volInfo.Volumes) {
			c.logger.Debug("creating volume", "volname", volName)
			if spec.HasDriver() {
				return fmt.Errorf("volume %q: driver and driver_opts are only supported on Docker and Podman", volName)
			}

			realName, err := container.NewVolumeName(space, volName, volName)
			if err != nil {
				return err
			}
			args := []string{"volume", "create"}
			if spec.Size != "" {
				args = append(args, "-s", spec.Size)
			}
			args = append(args, realName)
			cmd := exec.Command("container", args...)
			output, err := cmd.CombinedOutput()
			if err != nil {
				c.logger.Error("creating volume error, output:", "volname", volName, "output", string(output))
				return err
			}

			space.VolumeData[volName] = model.SpaceVolume{
				Id:        realName,
				Namespace: "_apple",
			}
		}
	}

	requiredPaths := make(map[string]bool)
	for _, path := range volInfo.Paths {
		requiredPaths[path] = true
	}
	for _, path := range volInfo.Paths {
		c.logger.Debug("checking path", "path", path)
		if err := container.EnsureManagedPath(space, path, requiredPaths); err != nil {
			return err
		}
	}

	var cleanupErr error
	stays := func(key string) bool {
		if space.VolumeData[key].Type == container.ManagedPathType {
			return requiredPaths[key] || model.IsKept(key)
		}
		_, ok := volInfo.Volumes[key]
		return ok || model.IsKept(key)
	}
	for volName, data := range space.VolumeData {
		if stays(volName) {
			continue
		}
		mine, inside, err := service.ClaimVolume(space, volName, stays)
		if err != nil {
			c.logger.WithError(err).Error("checking for other users of volume", "name", volName)
			if cleanupErr == nil {
				cleanupErr = err
			}
			continue
		}
		if !mine {
			continue
		}
		if data.Type == container.ManagedPathType {
			c.logger.Debug("deleting path", "path", volName)
			if err := container.DeleteManagedPath(data.Id, nil, inside...); err != nil {
				c.logger.WithError(err).Error("deleting managed path", "path", volName)
				if cleanupErr == nil {
					cleanupErr = err
				}
				continue
			}
			delete(space.VolumeData, volName)
			continue
		}

		if _, ok := volInfo.Volumes[volName]; !ok {
			if !c.appleVolumeExists(data.RealName(volName)) {
				c.logger.Debug("volume already deleted", "volname", volName)
				delete(space.VolumeData, volName)
				continue
			}

			c.logger.Debug("deleting volume", "volname", volName)

			cmd := exec.Command("container", "volume", "rm", data.RealName(volName))
			output, err := cmd.CombinedOutput()
			if err != nil && !strings.Contains(string(output), "not found") {
				c.logger.WithError(err).Error("deleting volume error", "volname", volName, "output", string(output))
				if cleanupErr == nil {
					cleanupErr = err
				}
				continue
			}

			delete(space.VolumeData, volName)
		}
	}

	c.logger.Debug("volumes checked")

	return cleanupErr
}

func (c *AppleClient) DeleteSpaceVolumes(space *model.Space) error {
	c.logger.Debug("deleting volumes")

	if len(space.VolumeData) == 0 {
		c.logger.Debug("no volumes to delete")
		return nil
	}

	defer func() {
		if err := service.SaveSpaceVolumes(space); err != nil {
			c.logger.WithError(err).Error("saving the volumes of space", "space_id", space.Id)
		}
		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		sse.PublishSpaceChanged(space.Id, space.UserId)
	}()

	var firstErr error
	for volName, data := range space.VolumeData {
		mine, inside, err := service.ClaimVolume(space, volName, nil)
		if err != nil {
			c.logger.WithError(err).Error("checking for other users of volume", "name", volName)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !mine {
			continue
		}
		if data.Type == container.ManagedPathType {
			c.logger.Debug("deleting path", "path", volName)
			if err := container.DeleteManagedPath(data.Id, nil, inside...); err != nil {
				c.logger.WithError(err).Error("deleting managed path", "path", volName)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			delete(space.VolumeData, volName)
			continue
		}

		if !c.appleVolumeExists(data.RealName(volName)) {
			c.logger.Debug("volume already deleted", "volname", volName)
			delete(space.VolumeData, volName)
			continue
		}

		c.logger.Debug("deleting volume", "volname", volName)

		cmd := exec.Command("container", "volume", "rm", data.RealName(volName))
		output, err := cmd.CombinedOutput()
		if err != nil && !strings.Contains(string(output), "not found") {
			c.logger.WithError(err).Error("deleting volume error", "volname", volName, "output", string(output))
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		delete(space.VolumeData, volName)
	}

	c.logger.Debug("volumes deleted")

	return firstErr
}

// appleVolumeExists reports whether the named volume exists. The volume rm
// subcommand reports a missing volume only as a generic failure ("failed to
// delete one or more volumes"), so volume deletes check existence instead:
// a missing volume is already deleted and must not fail the surrounding
// space delete. An inconclusive check reports true so genuine delete
// failures still surface.
func (c *AppleClient) appleVolumeExists(volName string) bool {
	cmd := exec.Command("container", "volume", "inspect", volName)
	output, err := cmd.CombinedOutput()
	if err == nil {
		return true
	}
	return !strings.Contains(strings.ToLower(string(output)), "volume not found")
}

func isIgnorableAppleCleanupOutput(output string) bool {
	output = strings.ToLower(output)
	return strings.Contains(output, "not found") ||
		strings.Contains(output, "no volume") ||
		strings.Contains(output, "does not exist") ||
		strings.Contains(output, "no such") ||
		strings.Contains(output, "not exist") ||
		strings.Contains(output, "unable to find")
}

func appleCleanupError(action, ref string, err error, output []byte) error {
	outputStr := strings.TrimSpace(string(output))
	if outputStr == "" {
		return fmt.Errorf("%s %s failed: %w", action, ref, err)
	}
	return fmt.Errorf("%s %s failed: %w: %s", action, ref, err, outputStr)
}

func (c *AppleClient) CleanupSpaceArtifacts(space *model.Space) error {
	containerRef := normalizeContainerReference(space.ContainerId)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if containerRef != "" {
		c.logger.Debug("cleaning migrated space container", "space_id", space.Id, "space_containerid", containerRef)

		cmd := exec.CommandContext(ctx, "container", "stop", containerRef)
		output, err := cmd.CombinedOutput()
		if err != nil {
			outputStr := string(output)
			if !isIgnorableAppleCleanupOutput(outputStr) && !strings.Contains(strings.ToLower(outputStr), "internalerror") {
				return appleCleanupError("stop migrated space container", containerRef, err, output)
			}
		}

		timeout := time.Now().Add(30 * time.Second)
		for {
			cmd := exec.CommandContext(ctx, "container", "inspect", containerRef)
			output, err := cmd.CombinedOutput()
			if err != nil {
				if isIgnorableAppleCleanupOutput(string(output)) {
					break
				}
				return appleCleanupError("inspect migrated space container", containerRef, err, output)
			}

			inspectData, err := parseAppleContainerInspect(output)
			if err != nil {
				return err
			}

			if len(inspectData) == 0 || inspectData[0].Status.State != "running" {
				break
			}

			if time.Now().After(timeout) {
				return fmt.Errorf("timeout waiting for migrated container to stop")
			}

			time.Sleep(500 * time.Millisecond)
		}

		cmd = exec.CommandContext(ctx, "container", "rm", containerRef)
		output, err = cmd.CombinedOutput()
		if err != nil && !isIgnorableAppleCleanupOutput(string(output)) {
			return appleCleanupError("remove migrated space container", containerRef, err, output)
		}
	}
	removeNetRestrictionFiles(space.Id)

	for volName, data := range space.VolumeData {
		if data.Type == container.ManagedPathType {
			c.logger.Debug("cleaning migrated space path", "space_id", space.Id, "path", volName)
			if err := container.DeleteMovedPath(data.Id, nil); err != nil {
				return err
			}
			delete(space.VolumeData, volName)
			continue
		}

		c.logger.Debug("cleaning migrated space volume", "space_id", space.Id, "volname", volName)
		cmd := exec.CommandContext(ctx, "container", "volume", "rm", data.RealName(volName))
		output, err := cmd.CombinedOutput()
		if err != nil && !isIgnorableAppleCleanupOutput(string(output)) {
			return appleCleanupError("remove migrated space volume", volName, err, output)
		}
	}

	return nil
}

func (c *AppleClient) StopSpaceRuntime(space *model.Space) error {
	containerRef := normalizeContainerReference(space.ContainerId)
	if containerRef == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, "container", "stop", containerRef)
	output, err := cmd.CombinedOutput()
	if err != nil {
		outputStr := string(output)
		if !isIgnorableAppleCleanupOutput(outputStr) && !strings.Contains(outputStr, "internalError") {
			return err
		}
	}

	timeout := time.Now().Add(30 * time.Second)
	for {
		cmd := exec.CommandContext(ctx, "container", "inspect", containerRef)
		output, err := cmd.CombinedOutput()
		if err != nil {
			if isIgnorableAppleCleanupOutput(string(output)) {
				break
			}
			return err
		}

		inspectData, err := parseAppleContainerInspect(output)
		if err != nil {
			return err
		}

		if len(inspectData) == 0 || inspectData[0].Status.State != "running" {
			break
		}

		if time.Now().After(timeout) {
			return fmt.Errorf("timeout waiting for container to stop")
		}

		time.Sleep(500 * time.Millisecond)
	}

	cmd = exec.CommandContext(ctx, "container", "rm", containerRef)
	output, err = cmd.CombinedOutput()
	if err != nil && !isIgnorableAppleCleanupOutput(string(output)) {
		return err
	}
	removeNetRestrictionFiles(space.Id)

	return nil
}

func (c *AppleClient) ListRunningSpaceRuntimeRefs() (map[string]bool, error) {
	cmd := exec.Command("container", "ls", "--format", "json")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, err
	}

	return parseAppleRunningRefs(output), nil
}

// parseAppleRunningRefs returns the IDs of running containers from
// `container ls --format json` output: a JSON array, or one object per line.
func parseAppleRunningRefs(output []byte) map[string]bool {
	refs := make(map[string]bool)
	add := func(item appleListContainer) {
		if item.Status == "running" && item.Configuration.ID != "" {
			refs[item.Configuration.ID] = true
		}
	}

	var listResponse []appleListContainer
	if err := json.Unmarshal(output, &listResponse); err == nil {
		for _, container := range listResponse {
			add(container)
		}
		return refs
	}

	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var item appleListContainer
		if err := json.Unmarshal([]byte(line), &item); err == nil {
			add(item)
		}
	}
	return refs
}

func (c *AppleClient) CreateVolume(vol *model.Volume, variables map[string]interface{}) error {
	c.logger.Debug("creating volume")

	volInfo, err := model.LoadLocalStorageFromYaml(vol.Definition, nil, nil, nil, variables)
	if err != nil {
		return err
	}

	if len(volInfo.Volumes) != 1 {
		return fmt.Errorf("volume definition must contain exactly 1 volume")
	}

	for volName, spec := range volInfo.Volumes {
		c.logger.Debug("creating volume:", "volname", volName)
		if spec.HasDriver() {
			return fmt.Errorf("volume %q: driver and driver_opts are only supported on Docker and Podman", volName)
		}

		args := []string{"volume", "create"}
		if spec.Size != "" {
			args = append(args, "-s", spec.Size)
		}
		args = append(args, volName)
		cmd := exec.Command("container", args...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			c.logger.Error("creating volume error, output:", "volname", volName, "output", string(output))
			return err
		}
	}

	c.logger.Debug("volume created")

	return nil
}

func (c *AppleClient) DeleteVolume(vol *model.Volume, variables map[string]interface{}) error {
	c.logger.Debug("deleting volume")

	volInfo, err := model.LoadLocalStorageFromYaml(vol.Definition, nil, nil, nil, variables)
	if err != nil {
		return err
	}

	for volName := range volInfo.Volumes {
		if !c.appleVolumeExists(volName) {
			c.logger.Debug("volume already deleted:", "volname", volName)
			continue
		}

		c.logger.Debug("deleting volume:", "volname", volName)

		cmd := exec.Command("container", "volume", "rm", volName)
		output, err := cmd.CombinedOutput()
		if err != nil && !strings.Contains(string(output), "not found") {
			c.logger.Error("deleting volume error, output:", "volname", volName, "output", string(output))
			return err
		}
	}

	c.logger.Debug("volume deleted")

	return nil
}
