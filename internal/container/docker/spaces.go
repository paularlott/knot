package docker

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/startlog"
	"go.yaml.in/yaml/v4"
)

// spaceStartupTimeout is more than imagePullTimeout, so that there is time to
// start the space from the local image when the pull runs out of its own.
const spaceStartupTimeout = 35 * time.Minute

// Limits for calls to the runtime, whose client has none of its own. They are
// variables for the tests.
var (
	imagePullTimeout = 30 * time.Minute
	// volumeTimeout is for making or removing one volume: removing a large one
	// is slow.
	volumeTimeout = 5 * time.Minute
	listTimeout   = 30 * time.Second
)

// ---- job spec (parsed from template YAML) ----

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
	Privileged    bool        `yaml:"privileged,omitempty"`
	Network       string      `yaml:"network,omitempty"`
	Environment   []string    `yaml:"environment,omitempty"`
	CapAdd        []string    `yaml:"cap_add,omitempty"`
	CapDrop       []string    `yaml:"cap_drop,omitempty"`
	Devices       []string    `yaml:"devices,omitempty"`
	DNS           []string    `yaml:"dns,omitempty"`
	AddHost       []string    `yaml:"add_host,omitempty"`
	DNSSearch     []string    `yaml:"dns_search,omitempty"`
	Memory        string      `yaml:"memory,omitempty"`
	CPUs          string      `yaml:"cpus,omitempty"`
}

// ---- Docker REST API request/response types ----

type portBinding struct {
	HostIP   string `json:"HostIp" msgpack:"HostIp"`
	HostPort string `json:"HostPort" msgpack:"HostPort"`
}

type deviceMapping struct {
	PathOnHost        string `json:"PathOnHost" msgpack:"PathOnHost"`
	PathInContainer   string `json:"PathInContainer" msgpack:"PathInContainer"`
	CgroupPermissions string `json:"CgroupPermissions" msgpack:"CgroupPermissions"`
}

type restartPolicy struct {
	Name string `json:"Name" msgpack:"Name"`
}

type containerHostConfig struct {
	Binds         []string                 `json:"Binds,omitempty" msgpack:"Binds,omitempty"`
	PortBindings  map[string][]portBinding `json:"PortBindings,omitempty" msgpack:"PortBindings,omitempty"`
	Privileged    bool                     `json:"Privileged,omitempty" msgpack:"Privileged,omitempty"`
	NetworkMode   string                   `json:"NetworkMode,omitempty" msgpack:"NetworkMode,omitempty"`
	CapAdd        []string                 `json:"CapAdd,omitempty" msgpack:"CapAdd,omitempty"`
	CapDrop       []string                 `json:"CapDrop,omitempty" msgpack:"CapDrop,omitempty"`
	Devices       []deviceMapping          `json:"Devices,omitempty" msgpack:"Devices,omitempty"`
	DNS           []string                 `json:"Dns,omitempty" msgpack:"Dns,omitempty"`
	ExtraHosts    []string                 `json:"ExtraHosts,omitempty" msgpack:"ExtraHosts,omitempty"`
	DNSSearch     []string                 `json:"DnsSearch,omitempty" msgpack:"DnsSearch,omitempty"`
	Memory        int64                    `json:"Memory,omitempty" msgpack:"Memory,omitempty"`
	NanoCPUs      int64                    `json:"NanoCpus,omitempty" msgpack:"NanoCpus,omitempty"`
	RestartPolicy restartPolicy            `json:"RestartPolicy" msgpack:"RestartPolicy"`
	AutoRemove    bool                     `json:"AutoRemove,omitempty" msgpack:"AutoRemove,omitempty"`
	ReadOnly      bool                     `json:"ReadonlyRootfs,omitempty" msgpack:"ReadonlyRootfs,omitempty"`
	Mounts        []mount                  `json:"Mounts,omitempty" msgpack:"Mounts,omitempty"`
}

type containerCreateRequest struct {
	Image        string              `json:"Image" msgpack:"Image"`
	Hostname     string              `json:"Hostname" msgpack:"Hostname"`
	Env          []string            `json:"Env,omitempty" msgpack:"Env,omitempty"`
	Cmd          []string            `json:"Cmd,omitempty" msgpack:"Cmd,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty" msgpack:"ExposedPorts,omitempty"`
	HostConfig   containerHostConfig `json:"HostConfig" msgpack:"HostConfig"`
	User         string              `json:"User,omitempty" msgpack:"User,omitempty"`
	WorkingDir   string              `json:"WorkingDir,omitempty" msgpack:"WorkingDir,omitempty"`
	Entrypoint   []string            `json:"Entrypoint,omitempty" msgpack:"Entrypoint,omitempty"`
	Healthcheck  *healthcheck        `json:"Healthcheck,omitempty" msgpack:"Healthcheck,omitempty"`
}

type containerCreateResponse struct {
	ID string `json:"Id" msgpack:"Id"`
}

type containerInspectResponse struct {
	State *struct {
		Running bool   `json:"Running" msgpack:"Running"`
		Status  string `json:"Status" msgpack:"Status"`
	} `json:"State" msgpack:"State"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode" msgpack:"NetworkMode"`
	} `json:"HostConfig" msgpack:"HostConfig"`
}

type containerListResponse struct {
	ID    string   `json:"Id" msgpack:"Id"`
	Names []string `json:"Names" msgpack:"Names"`
}

// ---- helpers ----

func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

// toPortKey ensures a port string has a protocol suffix, e.g. "8080" -> "8080/tcp"
func toPortKey(port string) string {
	if !strings.Contains(port, "/") {
		return port + "/tcp"
	}
	return port
}

func parseMemory(memStr string) (int64, error) {
	if memStr == "" {
		return 0, nil
	}
	if strings.HasSuffix(memStr, "m") || strings.HasSuffix(memStr, "M") {
		val, err := strconv.ParseInt(memStr[:len(memStr)-1], 10, 64)
		if err != nil {
			return 0, err
		}
		return val * 1024 * 1024, nil
	} else if strings.HasSuffix(memStr, "g") || strings.HasSuffix(memStr, "G") {
		val, err := strconv.ParseInt(memStr[:len(memStr)-1], 10, 64)
		if err != nil {
			return 0, err
		}
		return val * 1024 * 1024 * 1024, nil
	}
	return strconv.ParseInt(memStr, 10, 64)
}

func parseCPUs(cpusStr string) (int64, error) {
	if cpusStr == "" {
		return 0, nil
	}
	cpus, err := strconv.ParseFloat(cpusStr, 64)
	if err != nil {
		return 0, err
	}
	return int64(cpus * 1e9), nil
}

// registryAuthHeader base64-encodes a JSON auth config for the X-Registry-Auth header.
func registryAuthHeader(username, password string) (string, error) {
	b, err := json.Marshal(map[string]string{
		"username": username,
		"password": password,
	})
	if err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(b), nil
}

// ---- Docker API calls ----

// imageExists reports whether the image is already in the daemon's local
// store. Space starts skip the registry pull when it is: pulling on every
// create costs a registry round-trip per boot, and against caches that
// require credentials the daemon doesn't hold, the pull of an image that is
// already local would fail outright.
func (c *DockerClient) imageExists(ctx context.Context, image string) bool {
	// '/' must not be encoded in image references (see imagePull).
	escaped := strings.ReplaceAll(url.QueryEscape(image), "%2F", "/")
	code, err := c.httpClient.GetJSON(ctx, "/v1.41/images/"+escaped+"/json", &struct{}{})
	return err == nil && code == http.StatusOK
}

// imagePull calls POST /images/create and scans the streaming response for errors.
// Docker returns HTTP 200 immediately and streams JSON progress objects; auth failures
// and other errors appear as {"error":"..."} objects in the stream, not as HTTP error codes.
func (c *DockerClient) imagePull(ctx context.Context, image string, authHeader string) error {
	// Parse image into name + tag.
	// Use raw query string construction to avoid url.Values encoding '/' as '%2F'
	// in registry hostnames (e.g. hub.example.com/library/image).
	name := image
	tag := "latest"
	if idx := strings.LastIndex(image, ":"); idx != -1 && !strings.Contains(image[idx:], "/") {
		name = image[:idx]
		tag = image[idx+1:]
	}

	hc := c.httpClient

	// Build URL for imagePull.
	// fromImage contains a registry path (e.g. registry.example.com:5000/my/image)
	// where '/' must NOT be encoded. We use url.QueryEscape then restore '/' so that
	// only truly unsafe query chars (spaces, &, #, +, etc.) are encoded.
	escapedName := strings.ReplaceAll(url.QueryEscape(name), "%2F", "/")
	rawURL := hc.GetBaseURL() + "/v1.41/images/create?fromImage=" + escapedName + "&tag=" + url.QueryEscape(tag)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("X-Registry-Auth", authHeader)
	}

	resp, err := hc.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("image pull failed with status %d: %s", resp.StatusCode, string(body))
	}

	// Scan the streaming response for error objects.
	// Docker streams newline-delimited JSON; errors appear as {"error":"message"}.
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		var obj struct {
			Error string `json:"error" msgpack:"error"`
		}
		if json.Unmarshal(scanner.Bytes(), &obj) == nil && obj.Error != "" {
			return fmt.Errorf("image pull error: %s", obj.Error)
		}
	}
	return scanner.Err()
}

func (c *DockerClient) containerCreate(ctx context.Context, name string, req containerCreateRequest) (string, error) {
	var resp containerCreateResponse
	code, err := c.httpClient.PostJSON(ctx, "/v1.41/containers/create?name="+url.QueryEscape(name), req, &resp, http.StatusCreated)
	if err != nil {
		return "", fmt.Errorf("container create failed (HTTP %d): %w", code, err)
	}
	return resp.ID, nil
}

func (c *DockerClient) containerStart(ctx context.Context, id string) error {
	code, err := c.httpClient.PostJSON(ctx, fmt.Sprintf("/v1.41/containers/%s/start", id), nil, nil, http.StatusNoContent)
	if err != nil {
		if code == http.StatusNotModified { // already running
			return nil
		}
		return fmt.Errorf("container start failed (HTTP %d): %w", code, err)
	}
	return nil
}

func (c *DockerClient) containerStop(ctx context.Context, id string) error {
	// POST /containers/{id}/stop blocks for the container's grace period
	// before Docker sends SIGKILL and responds. Space entrypoints run as PID 1
	// under a shell that ignores SIGTERM, so the default 10s grace always
	// elapses in full; t=2 caps it without cutting short any entrypoint that
	// does trap and exit promptly. We need a client with no timeout so only
	// the caller's context deadline applies. Build a separate http.Client that
	// shares the same transport (connection pool) but has Timeout=0, avoiding
	// any mutation of the shared client and the data race that would cause.
	blockingClient := &http.Client{
		Transport: c.httpClient.HTTPClient.Transport,
		Timeout:   0,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.httpClient.GetBaseURL()+fmt.Sprintf("/v1.41/containers/%s/stop?t=2", id), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := blockingClient.Do(req)
	if err != nil {
		return fmt.Errorf("container stop failed: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	// 204 = stopped, 304 = already stopped, 404 = not found — all acceptable
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("container stop failed (HTTP %d)", resp.StatusCode)
}

func (c *DockerClient) containerRemove(ctx context.Context, id string) error {
	// No ?force=true — matches original SDK behaviour (RemoveOptions{} defaults to force=false).
	// Callers must ensure the container is stopped before calling this.
	// v=true removes the container's anonymous volumes (an image's VOLUME
	// paths): the next container gets fresh ones, so without it each stop
	// left one behind. Named volumes are kept.
	code, err := c.httpClient.Delete(ctx, fmt.Sprintf("/v1.41/containers/%s?v=true", id), nil, nil, http.StatusNoContent)
	if err != nil {
		if code == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("container remove failed (HTTP %d): %w", code, err)
	}
	return nil
}

func (c *DockerClient) containerInspect(ctx context.Context, id string) (*containerInspectResponse, int, error) {
	var resp containerInspectResponse
	code, err := c.httpClient.GetJSON(ctx, fmt.Sprintf("/v1.41/containers/%s/json", id), &resp)
	if err != nil {
		return nil, code, err
	}
	return &resp, code, nil
}

func (c *DockerClient) removeStoppedContainerByName(ctx context.Context, name string) error {
	inspect, code, err := c.containerInspect(ctx, name)
	if err != nil {
		if code == http.StatusNotFound {
			return nil
		}
		return err
	}

	if inspect != nil && inspect.State != nil && inspect.State.Running {
		return fmt.Errorf("container %s already exists and is running", name)
	}

	c.Logger.Info("removing stopped existing container before create", "name", name)
	return c.containerRemove(ctx, name)
}

// ---- ContainerManager implementation ----

func (c *DockerClient) CreateSpaceJob(user *model.User, template *model.Template, space *model.Space, variables map[string]interface{}) error {
	c.Logger.Debug("creating space job", "space_id", space.Id)

	job, err := model.ResolveVariables(template.Job, template, space, user, variables)
	if err != nil {
		return err
	}

	var spec jobSpec
	if err = yaml.Unmarshal([]byte(job), &spec); err != nil {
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
	if !contains(spec.CapAdd, "CAP_AUDIT_WRITE") {
		spec.CapAdd = append(spec.CapAdd, "CAP_AUDIT_WRITE")
	}
	if err := container.ValidateManagedVolumeBinds(spec.Volumes, space.VolumeData); err != nil {
		return &service.StartRefusedError{Reason: err.Error()}
	}
	spec.Volumes = container.ResolveManagedPathBinds(spec.Volumes, space.VolumeData)

	// Build request structs
	exposedPorts := map[string]struct{}{}
	portBindings := map[string][]portBinding{}
	for _, port := range spec.Ports {
		parts := strings.Split(port, ":")
		if len(parts) != 2 {
			return fmt.Errorf("port must be in the format hostPort:containerPort, got %s", port)
		}
		key := toPortKey(parts[1])
		exposedPorts[key] = struct{}{}
		portBindings[key] = []portBinding{{HostIP: "0.0.0.0", HostPort: parts[0]}}
	}

	devices := []deviceMapping{}
	for _, device := range spec.Devices {
		parts := strings.Split(device, ":")
		if len(parts) != 2 {
			return fmt.Errorf("device must be in the format hostPath:containerPath, got %s", device)
		}
		devices = append(devices, deviceMapping{
			PathOnHost:        parts[0],
			PathInContainer:   parts[1],
			CgroupPermissions: "rwm",
		})
	}

	var memBytes int64
	if spec.Memory != "" {
		if memBytes, err = parseMemory(spec.Memory); err != nil {
			return err
		}
	}

	var nanoCPUs int64
	if spec.CPUs != "" {
		if nanoCPUs, err = parseCPUs(spec.CPUs); err != nil {
			return err
		}
	}

	// Inject port env vars from template, overwriting any existing values
	spec.Environment = container.RemoveExistingPortEnvVars(spec.Environment)
	spec.Environment = append(spec.Environment, container.BuildPortEnvVars(template)...)

	// Provision the agent's registration credentials, and refuse proof-less
	// registration for this space from now on.
	spec.Environment = append(spec.Environment, container.AgentRegistrationEnv(config.GetServerConfig(), space.Id)...)

	// A restricted space gets no network device: its agent reaches the
	// server over the relay socket and everything else goes through the
	// egress proxy. See applyRestriction.
	restrictCtx, restrictCancel := context.WithTimeout(context.Background(), 10*time.Second)
	netRestricted, err := c.applyRestriction(restrictCtx, template, job, &spec)
	restrictCancel()
	if err != nil {
		return err
	}

	// When agent DNS is enabled, point the container's sole nameserver at the
	// in-container agent resolver (127.0.0.1) and expose KNOT_SERVER_RESOLVE so
	// the entrypoint's agent fetch reaches the server without DNS. If the
	// server can't resolve its own hostname, refuse to start the space.
	// Restricted spaces have nowhere to forward queries to, and get their own
	// resolv.conf instead.
	if !netRestricted {
		agentDNS, err := container.BuildAgentDNSInjection()
		if err != nil {
			return err
		}
		spec.Environment = append(spec.Environment, agentDNS.Env...)
		spec.DNS = append(spec.DNS, agentDNS.DNS...)
	}

	createReq := containerCreateRequest{
		Image:        spec.Image,
		Hostname:     spec.Hostname,
		Env:          spec.Environment,
		Cmd:          spec.Command,
		ExposedPorts: exposedPorts,
		HostConfig: containerHostConfig{
			Binds:         spec.Volumes,
			PortBindings:  portBindings,
			Privileged:    spec.Privileged,
			NetworkMode:   spec.Network,
			CapAdd:        spec.CapAdd,
			CapDrop:       spec.CapDrop,
			Devices:       devices,
			DNS:           spec.DNS,
			ExtraHosts:    spec.AddHost,
			DNSSearch:     spec.DNSSearch,
			Memory:        memBytes,
			NanoCPUs:      nanoCPUs,
			RestartPolicy: restartPolicy{Name: "unless-stopped"},
		},
	}

	// Build registry auth header if needed
	var authHeader string
	if spec.Auth != nil {
		if authHeader, err = registryAuthHeader(spec.Auth.Username, spec.Auth.Password); err != nil {
			return err
		}
	}

	// Record deploying
	db := database.GetInstance()
	cfg := config.GetServerConfig()
	space.IsPending = true
	space.IsDeployed = false
	space.IsDeleting = false
	space.TemplateHash = template.Hash
	space.Zone = cfg.Zone
	space.StartedAt = time.Now().UTC()
	space.UpdatedAt = hlc.Now()
	if err = db.SaveSpace(space, []string{"IsPending", "IsDeployed", "IsDeleting", "TemplateHash", "Zone", "UpdatedAt", "StartedAt"}); err != nil {
		c.Logger.Error("creating space job error", "space_id", space.Id)
		return err
	}

	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)

	start := container.CurrentStart(space.Id)
	go func() {
		defer start.End()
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
				c.Logger.Error("creating space job error", "space_id", space.Id)
			}
			if transport := service.GetTransport(); transport != nil {
				transport.GossipSpace(space)
			}
			if !succeeded {
				sse.PublishSpaceChanged(space.Id, space.UserId)
			}
		}()

		select {
		case <-ctx.Done():
			c.Logger.Warn("image pull cancelled due to timeout", "space_id", space.Id, "image", spec.Image, "timeout", spaceStartupTimeout)
			startlog.Error(space.Id, "Gave up: the space didn't start within %s", spaceStartupTimeout)
			return
		default:
		}

		c.Logger.Debug("pulling image", "image", spec.Image)
		startlog.Info(space.Id, "Pulling image %s", spec.Image)
		fetchCtx, fetchCancel := start.FetchContext(ctx)
		pullCtx, pullCancel := context.WithTimeout(fetchCtx, imagePullTimeout)
		err := c.imagePull(pullCtx, spec.Image, authHeader)
		pullCancel()
		fetchCancel()

		// Stopped while the image was fetched: whoever stopped it records that
		if !start.GoOn() {
			gaveUp = true
			c.Logger.Info("start given up", "space_id", space.Id)
			startlog.Info(space.Id, "This start was given up: the space was stopped or restarted")
			return
		}
		if err != nil {
			// A failed pull is fatal only when the image isn't available
			// locally: the registry may be unreachable or refuse the
			// daemon's credentials, and a present image (possibly a
			// slightly older tag) beats a space that can't start at all.
			if !c.imageExists(ctx, spec.Image) {
				c.Logger.Error("pulling image error", "image", spec.Image, "error", err)
				startlog.Error(space.Id, "Couldn't pull image %s: %s", spec.Image, container.UserError(err, spec.Environment...))
				return
			}
			c.Logger.Warn("image pull failed, using local image", "image", spec.Image, "error", err)
			startlog.Info(space.Id, "Couldn't pull image %s, so using the local copy: %s", spec.Image, container.UserError(err, spec.Environment...))
		}

		select {
		case <-ctx.Done():
			c.Logger.Warn("container creation cancelled due to timeout", "space_id", space.Id, "timeout", spaceStartupTimeout)
			startlog.Error(space.Id, "Gave up: the space didn't start within %s", spaceStartupTimeout)
			return
		default:
		}

		if err := c.removeStoppedContainerByName(ctx, spec.ContainerName); err != nil {
			c.Logger.Error("checking existing container error", "name", spec.ContainerName, "error", err)
			startlog.Error(space.Id, "Couldn't remove the old container %s: %s", spec.ContainerName, container.UserError(err, spec.Environment...))
			return
		}

		c.Logger.Debug("creating container", "name", spec.ContainerName)
		startlog.Info(space.Id, "Creating container %s", spec.ContainerName)
		containerID, err := c.containerCreate(ctx, spec.ContainerName, createReq)
		if err != nil {
			c.Logger.Error("creating container error", "name", spec.ContainerName, "error", err)
			startlog.Error(space.Id, "Couldn't create the container: %s", container.UserError(err, spec.Environment...))
			return
		}

		// The restricted space can't download its agent, so copy it in
		// before the container starts.
		if netRestricted {
			startlog.Info(space.Id, "Copying the knot agent into the restricted space")
			if err := c.copyAgentIntoContainer(ctx, containerID, spec.Image); err != nil {
				c.containerRemove(ctx, containerID)
				c.Logger.Error("copying agent into container", "name", spec.ContainerName, "error", err)
				startlog.Error(space.Id, "Couldn't copy the knot agent into the space: %s", container.UserError(err, spec.Environment...))
				return
			}
		}

		select {
		case <-ctx.Done():
			c.Logger.Warn("container start cancelled due to timeout", "space_id", space.Id, "timeout", spaceStartupTimeout)
			startlog.Error(space.Id, "Gave up: the space didn't start within %s", spaceStartupTimeout)
			c.containerRemove(ctx, containerID)
			return
		default:
		}

		c.Logger.Debug("starting container", "name", spec.ContainerName, "id", containerID)
		if err := c.containerStart(ctx, containerID); err != nil {
			c.containerRemove(ctx, containerID)
			c.Logger.Error("starting container error", "name", spec.ContainerName, "error", err)
			startlog.Error(space.Id, "Couldn't start the container: %s", container.UserError(err, spec.Environment...))
			return
		}

		c.Logger.Debug("container running", "name", spec.ContainerName, "id", containerID)
		startlog.Info(space.Id, "Container started")

		oldSpace := *space
		space.ContainerId = containerID
		space.IsPending = false
		space.IsDeployed = true
		space.UpdatedAt = hlc.Now()
		if err := db.SaveSpace(space, []string{"ContainerId", "IsPending", "IsDeployed", "StartFailed", "UpdatedAt"}); err != nil {
			c.Logger.Error("creating space job error", "space_id", space.Id)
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

func (c *DockerClient) DeleteSpaceJob(space *model.Space, onStopped func()) error {
	c.Logger.Debug("deleting space job", "space_id", space.Id, "container_id", space.ContainerId)

	db := database.GetInstance()

	space.IsPending = true
	space.StartFailed = false
	space.UpdatedAt = hlc.Now()
	if err := db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"}); err != nil {
		return err
	}

	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)

	go func() {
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
				c.Logger.Error("deleting space job error", "space_id", space.Id)
			}
			if transport := service.GetTransport(); transport != nil {
				transport.GossipSpace(space)
			}
			sse.PublishSpaceChanged(space.Id, space.UserId)
		}()

		select {
		case <-ctx.Done():
			c.Logger.Warn("container stop cancelled due to timeout", "space_id", space.Id)
			return
		default:
		}

		c.Logger.Debug("stopping container", "container_id", space.ContainerId)
		if err := c.containerStop(ctx, space.ContainerId); err != nil {
			c.Logger.Error("stopping container error", "container_id", space.ContainerId, "error", err)
			return
		}

		// Poll until stopped (max 30s)
		deadline := time.Now().Add(30 * time.Second)
		for {
			select {
			case <-ctx.Done():
				c.Logger.Warn("container stop poll cancelled", "container_id", space.ContainerId)
				return
			default:
			}

			inspect, code, err := c.containerInspect(ctx, space.ContainerId)
			if err != nil {
				if code == http.StatusNotFound {
					break
				}
				c.Logger.Error("inspecting container error", "container_id", space.ContainerId, "error", err)
				return
			}
			if inspect.State != nil && !inspect.State.Running {
				break
			}
			if time.Now().After(deadline) {
				c.Logger.Error("timeout waiting for container to stop", "container_id", space.ContainerId)
				return
			}
			c.Logger.Debug("waiting for container to stop", "container_id", space.ContainerId)
			time.Sleep(500 * time.Millisecond)
		}

		select {
		case <-ctx.Done():
			c.Logger.Warn("container removal cancelled due to timeout", "space_id", space.Id)
			return
		default:
		}

		c.Logger.Debug("removing container", "container_id", space.ContainerId)
		if err := c.containerRemove(ctx, space.ContainerId); err != nil {
			c.Logger.Error("removing container error", "container_id", space.ContainerId, "error", err)
			return
		}

		oldSpace := *space
		space.IsPending = false
		space.IsDeployed = false
		space.UpdatedAt = hlc.Now()
		// A stopped space's temporary forwards have ended with its agent.
		fields := []string{"IsPending", "IsDeployed", "StartFailed", "UpdatedAt"}
		if space.DropTemporaryForwards() {
			fields = append(fields, "PortForwards")
		}
		if err := db.SaveSpace(space, fields); err != nil {
			c.Logger.Error("deleting space job error", "space_id", space.Id)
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

func (c *DockerClient) CreateSpaceVolumes(user *model.User, template *model.Template, space *model.Space, variables map[string]interface{}) error {
	vi, err := model.LoadLocalStorageFromYaml(template.Volumes, template, space, user, variables)
	if err != nil {
		return err
	}

	if len(vi.Volumes) == 0 && len(vi.Paths) == 0 && len(space.VolumeData) == 0 {
		c.Logger.Debug("no volumes to create")
		return nil
	}

	c.Logger.Debug("checking for required volumes")

	initialVolumeData := make(map[string]model.SpaceVolume)
	for k, v := range space.VolumeData {
		initialVolumeData[k] = v
	}

	defer func() {
		volumesChanged := len(initialVolumeData) != len(space.VolumeData)
		if !volumesChanged {
			for k, v := range space.VolumeData {
				if initialV, ok := initialVolumeData[k]; !ok || v != initialV {
					volumesChanged = true
					break
				}
			}
		}
		if volumesChanged {
			if err := service.SaveSpaceVolumes(space); err != nil {
				c.Logger.WithError(err).Error("saving the volumes of space", "space_id", space.Id)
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

	for volName, spec := range vi.Volumes {
		c.Logger.Debug("checking volume", "name", volName)
		if _, ok := space.VolumeData[volName]; !ok && !container.AdoptVolume(space, volName, model.SpaceVolume{Id: volName, Namespace: "_docker"}, vi.Volumes) {
			realName, err := container.NewVolumeName(space, volName, volName)
			if err != nil {
				return err
			}
			c.Logger.Debug("creating volume", "name", volName, "real_name", realName)
			name, err := c.volumeCreate(context.Background(), realName, spec)
			if err != nil {
				return err
			}
			space.VolumeData[volName] = model.SpaceVolume{Id: name, Namespace: "_docker"}
		}
	}

	requiredPaths := make(map[string]bool)
	for _, path := range vi.Paths {
		requiredPaths[path] = true
	}
	for _, path := range vi.Paths {
		c.Logger.Debug("checking path", "path", path)
		if err := container.EnsureManagedPath(space, path, requiredPaths); err != nil {
			return err
		}
	}

	var cleanupErr error
	stays := func(key string) bool {
		if space.VolumeData[key].Type == container.ManagedPathType {
			return requiredPaths[key] || model.IsKept(key)
		}
		_, ok := vi.Volumes[key]
		return ok || model.IsKept(key)
	}
	for volName, data := range space.VolumeData {
		if stays(volName) {
			continue
		}
		mine, inside, err := service.ClaimVolume(space, volName, stays)
		if err != nil {
			c.Logger.WithError(err).Error("checking for other users of volume", "name", volName)
			if cleanupErr == nil {
				cleanupErr = err
			}
			continue
		}
		if !mine {
			continue
		}
		if data.Type == container.ManagedPathType {
			c.Logger.Debug("deleting path", "path", volName)
			if err := container.DeleteManagedPath(data.Id, c.emptyAsRoot(space), inside...); err != nil {
				c.Logger.WithError(err).Error("deleting managed path", "path", volName)
				if cleanupErr == nil {
					cleanupErr = err
				}
				continue
			}
			delete(space.VolumeData, volName)
			continue
		}

		if _, ok := vi.Volumes[volName]; !ok {
			c.Logger.Debug("deleting volume", "name", volName)
			if err := c.volumeRemove(context.Background(), data.RealName(volName)); err != nil {
				c.Logger.WithError(err).Error("deleting volume", "name", volName)
				if cleanupErr == nil {
					cleanupErr = err
				}
				continue
			}
			delete(space.VolumeData, volName)
		}
	}

	c.Logger.Debug("volumes checked")
	return cleanupErr
}

func (c *DockerClient) DeleteSpaceVolumes(space *model.Space) error {
	c.Logger.Debug("deleting volumes")

	if len(space.VolumeData) == 0 {
		c.Logger.Debug("no volumes to delete")
		return nil
	}

	defer func() {
		if err := service.SaveSpaceVolumes(space); err != nil {
			c.Logger.WithError(err).Error("saving the volumes of space", "space_id", space.Id)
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
			c.Logger.WithError(err).Error("checking for other users of volume", "name", volName)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !mine {
			continue
		}
		if data.Type == container.ManagedPathType {
			c.Logger.Debug("deleting path", "path", volName)
			if err := container.DeleteManagedPath(data.Id, c.emptyAsRoot(space), inside...); err != nil {
				c.Logger.WithError(err).Error("deleting managed path", "path", volName)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			delete(space.VolumeData, volName)
			continue
		}

		c.Logger.Debug("deleting volume", "name", volName)
		if err := c.volumeRemove(context.Background(), data.RealName(volName)); err != nil {
			c.Logger.WithError(err).Error("deleting volume", "name", volName)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		delete(space.VolumeData, volName)
	}

	c.Logger.Debug("volumes deleted")
	return firstErr
}

func (c *DockerClient) CleanupSpaceArtifacts(space *model.Space) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if space.ContainerId != "" {
		c.Logger.Debug("cleaning migrated space container", "space_id", space.Id, "container_id", space.ContainerId)
		if err := c.containerStop(ctx, space.ContainerId); err != nil {
			return err
		}

		deadline := time.Now().Add(30 * time.Second)
		for {
			inspect, code, err := c.containerInspect(ctx, space.ContainerId)
			if err != nil {
				if code == http.StatusNotFound {
					break
				}
				return err
			}
			if inspect.State != nil && !inspect.State.Running {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("timeout waiting for migrated container to stop")
			}
			time.Sleep(500 * time.Millisecond)
		}

		if err := c.containerRemove(ctx, space.ContainerId); err != nil {
			return err
		}
	}

	for volName, data := range space.VolumeData {
		if data.Type == container.ManagedPathType {
			c.Logger.Debug("cleaning migrated space path", "space_id", space.Id, "path", volName)
			if err := container.DeleteMovedPath(data.Id, c.emptyAsRoot(space)); err != nil {
				return err
			}
			delete(space.VolumeData, volName)
			continue
		}

		c.Logger.Debug("cleaning migrated space volume", "space_id", space.Id, "volume", volName)
		driver, err := c.volumeDriver(ctx, data.RealName(volName))
		if err != nil {
			return err
		}
		if driver != "" && driver != "local" {
			c.Logger.Info("volume of a moved space left, its driver may share it", "space_id", space.Id, "volume", data.RealName(volName), "driver", driver)
			continue
		}
		if err := c.volumeRemove(ctx, data.RealName(volName)); err != nil {
			return err
		}
	}

	return nil
}

func (c *DockerClient) ListRunningSpaceRuntimeRefs() (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), listTimeout)
	defer cancel()

	var response []containerListResponse
	code, err := c.httpClient.GetJSON(ctx, "/v1.41/containers/json", &response)
	if err != nil {
		return nil, fmt.Errorf("container list failed (HTTP %d): %w", code, err)
	}

	refs := make(map[string]bool)
	for _, container := range response {
		if container.ID != "" {
			refs[container.ID] = true
		}
		for _, name := range container.Names {
			name = strings.TrimPrefix(name, "/")
			if name != "" {
				refs[name] = true
			}
		}
	}

	return refs, nil
}

func (c *DockerClient) StopSpaceRuntime(space *model.Space) error {
	if space.ContainerId == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if err := c.containerStop(ctx, space.ContainerId); err != nil {
		return err
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		inspect, code, err := c.containerInspect(ctx, space.ContainerId)
		if err != nil {
			if code == http.StatusNotFound {
				break
			}
			return err
		}
		if inspect.State != nil && !inspect.State.Running {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for container to stop")
		}
		time.Sleep(500 * time.Millisecond)
	}

	return c.containerRemove(ctx, space.ContainerId)
}

// SpaceRuntimeState reports the state of the space's container.
func (c *DockerClient) SpaceRuntimeState(ctx context.Context, space *model.Space) (container.RuntimeState, error) {
	inspect, code, err := c.containerInspect(ctx, space.ContainerId)
	if err != nil {
		if code == http.StatusNotFound {
			return container.RuntimeMissing, nil
		}
		return container.RuntimeOther, err
	}
	if inspect.State == nil {
		return container.RuntimeOther, fmt.Errorf("the runtime gave no state for container %s", space.ContainerId)
	}
	switch inspect.State.Status {
	case "running":
		return container.RuntimeRunning, nil
	case "exited", "stopped", "created", "configured":
		return container.RuntimeStopped, nil
	}
	return container.RuntimeOther, nil
}

// StartSpaceRuntime starts the space's existing container. Its network,
// ports, devices and mounts are part of the container, so the runtime sets
// them up again.
func (c *DockerClient) StartSpaceRuntime(ctx context.Context, space *model.Space, template *model.Template) error {
	if egress.TemplateRestricted(template) {
		if err := c.checkRestrictedContainer(ctx, space.ContainerId); err != nil {
			return err
		}
	}
	return c.containerStart(ctx, space.ContainerId)
}
