package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/rest"
)

type SpaceRequest struct {
	Name            string               `json:"name" msgpack:"name"`
	Description     string               `json:"description" msgpack:"description"`
	TemplateId      string               `json:"template_id" msgpack:"template_id"`
	Shell           string               `json:"shell" msgpack:"shell"`
	UserId          string               `json:"user_id" msgpack:"user_id"`
	AltNames        []model.AltNameEntry `json:"alt_names" msgpack:"alt_names"`
	IconURL         string               `json:"icon_url" msgpack:"icon_url"`
	CustomFields    []CustomFieldValue   `json:"custom_fields" msgpack:"custom_fields"`
	SelectedNodeId  string               `json:"selected_node_id,omitempty" msgpack:"selected_node_id,omitempty"`
	StartupScriptId string               `json:"startup_script_id,omitempty" msgpack:"startup_script_id,omitempty"`
	DependsOn       []string             `json:"depends_on" msgpack:"depends_on"`
	Stack           string               `json:"stack" msgpack:"stack"`
	StackPrefix     string               `json:"stack_prefix" msgpack:"stack_prefix"`
	// IPAddress is the KVM space's static IP, chosen from the template's
	// network range at create time. Ignored for other platforms; immutable
	// once the space exists.
	IPAddress string `json:"ip_address,omitempty" msgpack:"ip_address,omitempty"`
	// Buckets grants a restricted template's space buckets as it is created,
	// as set_buckets does, so it never exists without them. Owner only;
	// updates ignore it.
	Buckets []SpaceRestrictBucket `json:"buckets,omitempty" msgpack:"buckets,omitempty"`
}

type CreateSpaceResponse struct {
	Status  bool   `json:"status" msgpack:"status"`
	SpaceID string `json:"space_id" msgpack:"space_id"`
}

type SpaceTransferRequest struct {
	UserId string `json:"user_id" msgpack:"user_id"`
}

type SpaceShareUpdateRequest struct {
	Shares []string `json:"shares,omitempty" msgpack:"shares,omitempty"`
}

type SpaceInfo struct {
	Id            string   `json:"space_id" msgpack:"space_id"`
	Name          string   `json:"name" msgpack:"name"`
	Description   string   `json:"description" msgpack:"description"`
	Note          string   `json:"note" msgpack:"note"`
	TemplateName  string   `json:"template_name" msgpack:"template_name"`
	TemplateId    string   `json:"template_id" msgpack:"template_id"`
	PoolId        string   `json:"pool_id" msgpack:"pool_id"`
	PoolName      string   `json:"pool_name" msgpack:"pool_name"`
	Zone          string   `json:"zone" msgpack:"zone"`
	Username      string   `json:"username" msgpack:"username"`
	UserId        string   `json:"user_id" msgpack:"user_id"`
	Platform      string   `json:"platform" msgpack:"platform"`
	Shares        []string `json:"shares" msgpack:"shares"`
	DependsOn     []string `json:"depends_on" msgpack:"depends_on"`
	HasCodeServer bool     `json:"has_code_server" msgpack:"has_code_server"`
	HasSSH        bool     `json:"has_ssh" msgpack:"has_ssh"`
	HasHttpVNC    bool     `json:"has_http_vnc" msgpack:"has_http_vnc"`
	HasTerminal   bool     `json:"has_terminal" msgpack:"has_terminal"`
	HasJobs       bool     `json:"has_jobs" msgpack:"has_jobs"`
	JobsEnabled   bool     `json:"jobs_enabled" msgpack:"jobs_enabled"`
	Restricted    bool     `json:"restricted" msgpack:"restricted"`
	HasState      bool     `json:"has_state" msgpack:"has_state"`
	IsDeployed    bool     `json:"is_deployed" msgpack:"is_deployed"`
	IsPending     bool     `json:"is_pending" msgpack:"is_pending"`
	StartFailed   bool     `json:"start_failed" msgpack:"start_failed"`
	IsDeleting    bool     `json:"is_deleting" msgpack:"is_deleting"`
	// NetworkRestricted is set for a space its template runs with no network.
	NetworkRestricted bool `json:"network_restricted" msgpack:"network_restricted"`
	// Manual-agent registration key, only present for manual spaces the
	// caller owns or manages: its holder can run the space's agent.
	RegistrationKey string            `json:"registration_key,omitempty" msgpack:"registration_key,omitempty"`
	TcpPorts        map[string]string `json:"tcp_ports" msgpack:"tcp_ports"`
	HttpPorts       map[string]string `json:"http_ports" msgpack:"http_ports"`
	// DefaultHttpPort is the space's default web port, the one its host
	// without a port (<user>--<space>) serves, and DefaultURL that host's
	// URL; both empty when there is none or no wildcard domain.
	DefaultHttpPort string `json:"default_http_port" msgpack:"default_http_port"`
	DefaultURL      string `json:"default_url" msgpack:"default_url"`
	// HttpURLs is the URL of each of HttpPorts, keyed by port number.
	HttpURLs map[string]string `json:"http_urls" msgpack:"http_urls"`
	// UserSubdomains says the space's URLs take the per-user form,
	// <space>.<user>.<user domain>.
	UserSubdomains bool `json:"user_subdomains" msgpack:"user_subdomains"`
	// Template-declared shared ports ("public ports"), the only ports users
	// other than the space's owner may forward to. Keyed by port number as
	// a string, like TcpPorts. Nil when the template declares none.
	SharedPorts     map[string]string `json:"shared_ports,omitempty" msgpack:"shared_ports,omitempty"`
	UpdateAvailable bool              `json:"update_available" msgpack:"update_available"`
	IsRemote        bool              `json:"is_remote" msgpack:"is_remote"`
	HasVSCodeTunnel bool              `json:"has_vscode_tunnel" msgpack:"has_vscode_tunnel"`
	VSCodeTunnel    string            `json:"vscode_tunnel_name" msgpack:"vscode_tunnel_name"`
	StartedAt       time.Time         `json:"started_at" msgpack:"started_at"`
	HasEverStarted  bool              `json:"has_ever_started" msgpack:"has_ever_started"`
	IconURL         string            `json:"icon_url" msgpack:"icon_url"`
	Healthy         bool              `json:"healthy" msgpack:"healthy"`
	HealthKnown     bool              `json:"health_known" msgpack:"health_known"`
	NodeHostname    string            `json:"node_hostname" msgpack:"node_hostname"`
	// NodeOffline says that server is offline or no longer in the cluster.
	NodeOffline bool   `json:"node_offline,omitempty" msgpack:"node_offline,omitempty"`
	IPAddress   string `json:"ip_address,omitempty" msgpack:"ip_address,omitempty"`
	// Exclusive pool-member lease, set while the member is held (or its
	// lease has ended but in-flight work is still draining).
	LeaseId                 string               `json:"lease_id,omitempty" msgpack:"lease_id,omitempty"`
	LeaseExpiresAt          *time.Time           `json:"lease_expires_at,omitempty" msgpack:"lease_expires_at,omitempty"`
	Stack                   string               `json:"stack" msgpack:"stack"`
	StackPrefix             string               `json:"stack_prefix" msgpack:"stack_prefix"`
	ResourceUsage           *SpaceResourceUsage  `json:"resource_usage,omitempty" msgpack:"resource_usage,omitempty"`
	AltNames                []model.AltNameEntry `json:"alt_names" msgpack:"alt_names"`
	CustomFields            []CustomFieldValue   `json:"custom_fields" msgpack:"custom_fields"`
	TemplateHasSSH          bool                 `json:"template_has_ssh" msgpack:"template_has_ssh"`
	TemplateHasTerminal     bool                 `json:"template_has_terminal" msgpack:"template_has_terminal"`
	TemplateHasCodeServer   bool                 `json:"template_has_code_server" msgpack:"template_has_code_server"`
	TemplateHasVSCodeTunnel bool                 `json:"template_has_vscode_tunnel" msgpack:"template_has_vscode_tunnel"`
	TemplateHasVNC          bool                 `json:"template_has_vnc" msgpack:"template_has_vnc"`
}

type SpaceInfoList struct {
	Count  int         `json:"count" msgpack:"count"`
	Spaces []SpaceInfo `json:"spaces" msgpack:"spaces"`
}

type CustomFieldValue struct {
	Name  string `json:"name" msgpack:"name"`
	Value string `json:"value" msgpack:"value"`
}

type SetCustomFieldRequest struct {
	Name  string `json:"name" msgpack:"name"`
	Value string `json:"value" msgpack:"value"`
}

type GetCustomFieldResponse struct {
	Name  string `json:"name" msgpack:"name"`
	Value string `json:"value" msgpack:"value"`
}

type SpaceDefinition struct {
	SpaceId    string   `json:"space_id" msgpack:"space_id"`
	UserId     string   `json:"user_id" msgpack:"user_id"`
	TemplateId string   `json:"template_id" msgpack:"template_id"`
	Shares     []string `json:"shares" msgpack:"shares"`
	DependsOn  []string `json:"depends_on" msgpack:"depends_on"`
	// Agent registration credentials, only returned to the space owner or
	// users with manage permission: the key lets its holder run the space's
	// agent, the fingerprint verifies the zone's agent TLS certificate.
	RegistrationKey    string                       `json:"registration_key,omitempty" msgpack:"registration_key,omitempty"`
	CertFingerprint    string                       `json:"agent_cert_fingerprint,omitempty" msgpack:"agent_cert_fingerprint,omitempty"`
	Name               string                       `json:"name" msgpack:"name"`
	Description        string                       `json:"description" msgpack:"description"`
	Note               string                       `json:"note" msgpack:"note"`
	TemplateName       string                       `json:"template_name" msgpack:"template_name"`
	PoolId             string                       `json:"pool_id" msgpack:"pool_id"`
	PoolName           string                       `json:"pool_name" msgpack:"pool_name"`
	Username           string                       `json:"username" msgpack:"username"`
	Platform           string                       `json:"platform" msgpack:"platform"`
	Shell              string                       `json:"shell" msgpack:"shell"`
	Zone               string                       `json:"zone" msgpack:"zone"`
	AltNames           []model.AltNameEntry         `json:"alt_names" msgpack:"alt_names"`
	IsDeployed         bool                         `json:"is_deployed" msgpack:"is_deployed"`
	IsPending          bool                         `json:"is_pending" msgpack:"is_pending"`
	StartFailed        bool                         `json:"start_failed" msgpack:"start_failed"`
	IsDeleting         bool                         `json:"is_deleting" msgpack:"is_deleting"`
	HasEverStarted     bool                         `json:"has_ever_started" msgpack:"has_ever_started"`
	VolumeData         map[string]model.SpaceVolume `json:"volume_data" msgpack:"volume_data"`
	StartedAt          time.Time                    `json:"started_at" msgpack:"started_at"`
	CreatedAt          time.Time                    `json:"created_at" msgpack:"created_at"`
	CreatedAtFormatted string                       `json:"created_at_formatted" msgpack:"created_at_formatted"`
	IconURL            string                       `json:"icon_url" msgpack:"icon_url"`
	CustomFields       []CustomFieldValue           `json:"custom_fields" msgpack:"custom_fields"`
	StartupScriptId    string                       `json:"startup_script_id" msgpack:"startup_script_id"`
	HasCodeServer      bool                         `json:"has_code_server" msgpack:"has_code_server"`
	HasSSH             bool                         `json:"has_ssh" msgpack:"has_ssh"`
	HasTerminal        bool                         `json:"has_terminal" msgpack:"has_terminal"`
	HasJobs            bool                         `json:"has_jobs" msgpack:"has_jobs"`
	JobsEnabled        bool                         `json:"jobs_enabled" msgpack:"jobs_enabled"`
	Restricted         bool                         `json:"restricted" msgpack:"restricted"`
	HasHttpVNC         bool                         `json:"has_http_vnc" msgpack:"has_http_vnc"`
	HasState           bool                         `json:"has_state" msgpack:"has_state"`
	TcpPorts           map[string]string            `json:"tcp_ports" msgpack:"tcp_ports"`
	HttpPorts          map[string]string            `json:"http_ports" msgpack:"http_ports"`
	// DefaultHttpPort is the space's default web port, the one its host
	// without a port (<user>--<space>) serves, and DefaultURL that host's
	// URL; both empty when there is none or no wildcard domain.
	DefaultHttpPort string `json:"default_http_port" msgpack:"default_http_port"`
	DefaultURL      string `json:"default_url" msgpack:"default_url"`
	// HttpURLs is the URL of each of HttpPorts, keyed by port number.
	HttpURLs map[string]string `json:"http_urls" msgpack:"http_urls"`
	// UserSubdomains says the space's URLs take the per-user form,
	// <space>.<user>.<user domain>.
	UserSubdomains  bool   `json:"user_subdomains" msgpack:"user_subdomains"`
	UpdateAvailable bool   `json:"update_available" msgpack:"update_available"`
	HasVSCodeTunnel bool   `json:"has_vscode_tunnel" msgpack:"has_vscode_tunnel"`
	VSCodeTunnel    string `json:"vscode_tunnel_name" msgpack:"vscode_tunnel_name"`
	Healthy         bool   `json:"healthy" msgpack:"healthy"`
	HealthKnown     bool   `json:"health_known" msgpack:"health_known"`
	IsRemote        bool   `json:"is_remote" msgpack:"is_remote"`
	// Exclusive pool-member lease, set while the member is held (or its
	// lease has ended but in-flight work is still draining).
	LeaseId        string     `json:"lease_id,omitempty" msgpack:"lease_id,omitempty"`
	LeaseExpiresAt *time.Time `json:"lease_expires_at,omitempty" msgpack:"lease_expires_at,omitempty"`
	NodeId         string     `json:"node_id" msgpack:"node_id"`
	NodeHostname   string     `json:"node_hostname" msgpack:"node_hostname"`
	// NodeOffline says that server is offline or no longer in the cluster.
	NodeOffline   bool                `json:"node_offline,omitempty" msgpack:"node_offline,omitempty"`
	IPAddress     string              `json:"ip_address,omitempty" msgpack:"ip_address,omitempty"` // KVM spaces: the VM's static IP
	Stack         string              `json:"stack" msgpack:"stack"`
	StackPrefix   string              `json:"stack_prefix" msgpack:"stack_prefix"`
	ResourceUsage *SpaceResourceUsage `json:"resource_usage,omitempty" msgpack:"resource_usage,omitempty"`
}

type SpaceResourceUsage struct {
	CPUPercent       float64 `json:"cpu_percent" msgpack:"cpu_percent"`                 // share of the CPU the space may use
	CPUCores         float64 `json:"cpu_cores,omitempty" msgpack:"cpu_cores,omitempty"` // CPU in use, in cores; live readings only
	MemoryUsedBytes  uint64  `json:"memory_used_bytes" msgpack:"memory_used_bytes"`
	MemoryLimitBytes uint64  `json:"memory_limit_bytes" msgpack:"memory_limit_bytes"`
	DiskUsedBytes    uint64  `json:"disk_used_bytes" msgpack:"disk_used_bytes"`
	DiskLimitBytes   uint64  `json:"disk_limit_bytes" msgpack:"disk_limit_bytes"`
}

type SpaceActivityUsage struct {
	WriteCount     uint32     `json:"write_count" msgpack:"write_count"`
	CreateCount    uint32     `json:"create_count" msgpack:"create_count"`
	DeleteCount    uint32     `json:"delete_count" msgpack:"delete_count"`
	RenameCount    uint32     `json:"rename_count" msgpack:"rename_count"`
	DistinctPaths  uint32     `json:"distinct_paths" msgpack:"distinct_paths"`
	LastActivityAt *time.Time `json:"last_activity_at,omitempty" msgpack:"last_activity_at,omitempty"`
}

type SpaceUsagePoint struct {
	BucketStart   time.Time           `json:"bucket_start" msgpack:"bucket_start"`
	BucketKind    string              `json:"bucket_kind,omitempty" msgpack:"bucket_kind,omitempty"`
	IsLive        bool                `json:"is_live,omitempty" msgpack:"is_live,omitempty"`
	ResourceUsage *SpaceResourceUsage `json:"resource_usage,omitempty" msgpack:"resource_usage,omitempty"`
	ActivityUsage *SpaceActivityUsage `json:"activity_usage,omitempty" msgpack:"activity_usage,omitempty"`
}

type SpaceUsageHistoryResponse struct {
	SpaceId    string            `json:"space_id" msgpack:"space_id"`
	Range      string            `json:"range,omitempty" msgpack:"range,omitempty"`
	BucketKind string            `json:"bucket_kind,omitempty" msgpack:"bucket_kind,omitempty"`
	Points     []SpaceUsagePoint `json:"points" msgpack:"points"`
}

// RunCommandStatus is how a failed command ended: the error and its exit
// code (124 when it timed out).
type RunCommandStatus struct {
	Error    string `json:"error" msgpack:"error"`
	ExitCode int    `json:"exit_code" msgpack:"exit_code"`
}

type RunCommandRequest struct {
	Command string   `json:"command" msgpack:"command"`
	Args    []string `json:"args,omitempty" msgpack:"args,omitempty"`
	Timeout int      `json:"timeout" msgpack:"timeout"`
	Workdir string   `json:"workdir,omitempty" msgpack:"workdir,omitempty"`
}

type CopyFileRequest struct {
	SourcePath string `json:"source_path" msgpack:"source_path"`
	DestPath   string `json:"dest_path" msgpack:"dest_path"`
	Content    []byte `json:"content,omitempty" msgpack:"content,omitempty"`
	Direction  string `json:"direction" msgpack:"direction"` // "to_space" or "from_space"
	Workdir    string `json:"workdir,omitempty" msgpack:"workdir,omitempty"`
}

type PortForwardRequest struct {
	LocalPort  uint16 `json:"local_port" msgpack:"local_port"`
	Space      string `json:"space" msgpack:"space"`
	RemotePort uint16 `json:"remote_port" msgpack:"remote_port"`
	Persistent bool   `json:"persistent" msgpack:"persistent"`
	Force      bool   `json:"force" msgpack:"force"`
}

type PortListResponse struct {
	Forwards []PortForwardInfo `json:"forwards" msgpack:"forwards"`
}

type PortForwardInfo struct {
	LocalPort   uint16 `json:"local_port" msgpack:"local_port"`
	Space       string `json:"space" msgpack:"space"`
	RemotePort  uint16 `json:"remote_port" msgpack:"remote_port"`
	Persistent  bool   `json:"persistent" msgpack:"persistent"`
	Mode        string `json:"mode" msgpack:"mode"` // "—", "direct" or "relay"; "—" = no connection yet, mode unknown
	LatencyMs   int    `json:"latency_ms" msgpack:"latency_ms"`
	JitterMs    int    `json:"jitter_ms" msgpack:"jitter_ms"`
	BandwidthKB int    `json:"bandwidth_kb" msgpack:"bandwidth_kb"`
	TimeoutMs   int    `json:"timeout_ms" msgpack:"timeout_ms"`
	Down        bool   `json:"down" msgpack:"down"`
}

type PortStopRequest struct {
	LocalPort uint16 `json:"local_port" msgpack:"local_port"`
}

type PortThrottleRequest struct {
	LocalPort   uint16 `json:"local_port" msgpack:"local_port"`
	LatencyMs   int    `json:"latency_ms" msgpack:"latency_ms"`
	JitterMs    int    `json:"jitter_ms" msgpack:"jitter_ms"`
	BandwidthKB int    `json:"bandwidth_kb" msgpack:"bandwidth_kb"`
	TimeoutMs   int    `json:"timeout_ms" msgpack:"timeout_ms"`
	Down        bool   `json:"down" msgpack:"down"`
	Reset       bool   `json:"reset" msgpack:"reset"`
}

type PortApplyRequest struct {
	Forwards []PortForwardRequest `json:"forwards" msgpack:"forwards"`
}

type PortApplyResponse struct {
	Applied []PortForwardInfo `json:"applied" msgpack:"applied"`
	Stopped []PortForwardInfo `json:"stopped" msgpack:"stopped"`
	Errors  []string          `json:"errors,omitempty" msgpack:"errors,omitempty"`
}

type JobRunRequest struct {
	Name string `json:"name" msgpack:"name"`
}

// SpaceJobsRequest replaces the space's job definitions and runner state.
type SpaceJobsRequest struct {
	Jobs    []model.SpaceJob `json:"jobs" msgpack:"jobs"`
	Enabled bool             `json:"enabled" msgpack:"enabled"`
}

type SpaceJobsResponse struct {
	Jobs    []model.SpaceJob `json:"jobs" msgpack:"jobs"`
	Enabled bool             `json:"enabled" msgpack:"enabled"`
}

type JobsListResponse struct {
	Enabled bool      `json:"enabled" msgpack:"enabled"`
	Jobs    []JobInfo `json:"jobs" msgpack:"jobs"`
}
type JobInfo struct {
	Name       string        `json:"name" msgpack:"name"`
	Command    string        `json:"command" msgpack:"command"`
	Schedule   string        `json:"schedule,omitempty" msgpack:"schedule,omitempty"`
	ManualOnly bool          `json:"manual_only" msgpack:"manual_only"`
	Enabled    bool          `json:"enabled" msgpack:"enabled"`
	Running    bool          `json:"running" msgpack:"running"`
	NextRun    *time.Time    `json:"next_run,omitempty" msgpack:"next_run,omitempty"`
	LastRun    *JobRunRecord `json:"last_run,omitempty" msgpack:"last_run,omitempty"`
	Error      string        `json:"error,omitempty" msgpack:"error,omitempty"`
}

type JobRunRecord struct {
	StartedAt  time.Time `json:"started_at" msgpack:"started_at"`
	FinishedAt time.Time `json:"finished_at" msgpack:"finished_at"`
	DurationMs int64     `json:"duration_ms" msgpack:"duration_ms"`
	Status     string    `json:"status" msgpack:"status"`
	Trigger    string    `json:"trigger" msgpack:"trigger"`
	Error      string    `json:"error,omitempty" msgpack:"error,omitempty"`
}

type JobsResponse struct {
	Success bool   `json:"success" msgpack:"success"`
	Error   string `json:"error,omitempty" msgpack:"error,omitempty"`
}

func (c *ApiClient) GetSpaces(ctx context.Context, userId string, allZones bool) (*SpaceInfoList, int, error) {
	response := &SpaceInfoList{}

	url := "/api/spaces?user_id=" + userId
	if allZones {
		url += "&all_zones=true"
	}
	code, err := c.httpClient.Get(ctx, url, &response)
	if err != nil {
		return nil, code, err
	}

	return response, code, nil
}

func (c *ApiClient) GetSpace(ctx context.Context, spaceId string) (*SpaceDefinition, int, error) {
	response := &SpaceDefinition{}

	code, err := c.httpClient.Get(ctx, "/api/spaces/"+spaceId, &response)
	if err != nil {
		return nil, code, err
	}

	return response, code, nil
}

// StackExists reports whether a stack name is already in use for the
// authenticated user (i.e. at least one non-deleted space has that Stack).
func (c *ApiClient) StackExists(ctx context.Context, stackName string) (bool, error) {
	var response struct {
		Exists bool `json:"exists" msgpack:"exists"`
	}
	code, err := c.httpClient.Get(ctx, "/api/stacks/"+stackName+"/exists", &response)
	if err != nil {
		return false, err
	}
	if code != 200 {
		return false, fmt.Errorf("checking whether stack %q exists: %w", stackName, newStatusError(code, "GET", "/api/stacks/"+stackName+"/exists"))
	}
	return response.Exists, nil
}

func (c *ApiClient) UpdateSpace(ctx context.Context, spaceId string, space *SpaceRequest) (int, error) {
	code, err := c.httpClient.Put(ctx, "/api/spaces/"+spaceId, space, nil, 200)
	if err != nil {
		return code, err
	}

	return code, nil
}

func (c *ApiClient) SetSpaceCustomField(ctx context.Context, spaceId string, fieldName string, fieldValue string) (int, error) {
	request := &SetCustomFieldRequest{
		Name:  fieldName,
		Value: fieldValue,
	}

	code, err := c.httpClient.Put(ctx, "/api/spaces/"+spaceId+"/custom-field", request, nil, 200)
	if err != nil {
		return code, err
	}

	return code, nil
}

func (c *ApiClient) GetSpaceCustomField(ctx context.Context, spaceId string, fieldName string) (*GetCustomFieldResponse, int, error) {
	response := &GetCustomFieldResponse{}

	code, err := c.httpClient.Get(ctx, "/api/spaces/"+spaceId+"/custom-field/"+fieldName, response)
	if err != nil {
		return nil, code, err
	}

	return response, code, nil
}

func (c *ApiClient) CreateSpace(ctx context.Context, space *SpaceRequest) (string, int, error) {
	response := &CreateSpaceResponse{}

	code, err := c.httpClient.Post(ctx, "/api/spaces", space, response, 201)
	if err != nil {
		return "", code, err
	}

	return response.SpaceID, code, nil
}

func (c *ApiClient) DeleteSpace(ctx context.Context, spaceId string) (int, error) {
	return c.httpClient.Delete(ctx, "/api/spaces/"+spaceId, nil, nil, 200)
}

func (c *ApiClient) StartSpace(ctx context.Context, spaceId string) (int, error) {
	ctx, cancel := lockWork(ctx)
	defer cancel()
	return c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/start", nil, nil, 200)
}

func (c *ApiClient) StopSpace(ctx context.Context, spaceId string) (int, error) {
	return c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/stop", nil, nil, 200)
}

func (c *ApiClient) RestartSpace(ctx context.Context, spaceId string) (int, error) {
	return c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/restart", nil, nil, 200)
}

func stackAction(c *ApiClient, ctx context.Context, stackName, action string) (int, error) {
	// Stack operations block synchronously on the server (up to 120s per tier).
	// Disable the default 10s client timeout for this call.
	c.httpClient.SetTimeout(0)
	defer c.httpClient.SetTimeout(10 * time.Second)

	code, err := c.httpClient.PostJSON(ctx, "/api/spaces/stacks/"+stackName+"/"+action, nil, nil, 202)
	if err != nil {
		if idx := strings.Index(err.Error(), "{"); idx != -1 {
			var body struct {
				Error string `json:"error" msgpack:"error"`
			}
			if jsonErr := json.Unmarshal([]byte(err.Error()[idx:]), &body); jsonErr == nil && body.Error != "" {
				return code, fmt.Errorf("%s", body.Error)
			}
		}
	}
	return code, err
}

func (c *ApiClient) StartStack(ctx context.Context, stackName string) (int, error) {
	return stackAction(c, ctx, stackName, "start")
}

func (c *ApiClient) StopStack(ctx context.Context, stackName string) (int, error) {
	return stackAction(c, ctx, stackName, "stop")
}

func (c *ApiClient) RestartStack(ctx context.Context, stackName string) (int, error) {
	return stackAction(c, ctx, stackName, "restart")
}

// DeleteStack deletes every space in the named stack. The server validates that
// every space is stoppable before mutating anything, so the call is all-or-
// nothing. Returns when each space has been marked as deleting (actual teardown
// continues asynchronously on the server).
func (c *ApiClient) DeleteStack(ctx context.Context, stackName string) (int, error) {
	// Stack operations block synchronously on the server (up to 120s per tier).
	// Disable the default 10s client timeout for this call.
	c.httpClient.SetTimeout(0)
	defer c.httpClient.SetTimeout(10 * time.Second)

	code, err := c.httpClient.Delete(ctx, "/api/stacks/"+stackName, nil, nil, 202)
	if err != nil {
		if idx := strings.Index(err.Error(), "{"); idx != -1 {
			var body struct {
				Error string `json:"error" msgpack:"error"`
			}
			if jsonErr := json.Unmarshal([]byte(err.Error()[idx:]), &body); jsonErr == nil && body.Error != "" {
				return code, fmt.Errorf("%s", body.Error)
			}
		}
	}
	return code, err
}

func (c *ApiClient) TransferSpace(ctx context.Context, spaceId string, userId string) (int, error) {
	request := &SpaceTransferRequest{
		UserId: userId,
	}

	return c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/transfer", request, nil, 200)
}

func (c *ApiClient) AddShare(ctx context.Context, spaceId string, userId string) (int, error) {
	request := &SpaceShareUpdateRequest{
		Shares: []string{userId},
	}

	return c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/share", request, nil, 200)
}

func (c *ApiClient) RemoveShare(ctx context.Context, spaceId string) (int, error) {
	return c.httpClient.Delete(ctx, "/api/spaces/"+spaceId+"/share", nil, nil, 200)
}

func (c *ApiClient) ForwardPort(ctx context.Context, spaceId string, request *PortForwardRequest) (int, error) {
	return c.httpClient.Post(ctx, "/space-io/"+spaceId+"/port/forward", request, nil, 200)
}

func (c *ApiClient) ListPorts(ctx context.Context, spaceId string) (*PortListResponse, int, error) {
	response := &PortListResponse{}
	code, err := c.httpClient.Get(ctx, "/space-io/"+spaceId+"/port/list", &response)
	if err != nil {
		return nil, code, err
	}
	return response, code, nil
}

func (c *ApiClient) StopPort(ctx context.Context, spaceId string, request *PortStopRequest) (int, error) {
	return c.httpClient.Post(ctx, "/space-io/"+spaceId+"/port/stop", request, nil, 200)
}

func (c *ApiClient) ThrottlePort(ctx context.Context, spaceId string, request *PortThrottleRequest) (int, error) {
	return c.httpClient.Post(ctx, "/space-io/"+spaceId+"/port/throttle", request, nil, 200)
}

func (c *ApiClient) ListJobs(ctx context.Context, spaceId string) (*JobsListResponse, int, error) {
	response := &JobsListResponse{}
	code, err := c.httpClient.Get(ctx, "/space-io/"+spaceId+"/jobs/list", &response)
	if err != nil {
		return nil, code, err
	}
	return response, code, nil
}

func (c *ApiClient) RunJob(ctx context.Context, spaceId string, request *JobRunRequest) (*JobsResponse, int, error) {
	response := &JobsResponse{}
	code, err := c.httpClient.Post(ctx, "/space-io/"+spaceId+"/jobs/run", request, response, 200)
	if err != nil {
		return nil, code, err
	}
	return response, code, nil
}

func (c *ApiClient) GetSpaceJobs(ctx context.Context, spaceId string) (*SpaceJobsResponse, int, error) {
	response := &SpaceJobsResponse{}
	code, err := c.httpClient.Get(ctx, "/api/spaces/"+spaceId+"/jobs", &response)
	if err != nil {
		return nil, code, err
	}
	return response, code, nil
}

func (c *ApiClient) UpdateSpaceJobs(ctx context.Context, spaceId string, request *SpaceJobsRequest) (*SpaceJobsResponse, int, error) {
	response := &SpaceJobsResponse{}
	code, err := c.httpClient.Put(ctx, "/api/spaces/"+spaceId+"/jobs", request, response, 200)
	if err != nil {
		return nil, code, err
	}
	return response, code, nil
}

func (c *ApiClient) ApplyPorts(ctx context.Context, spaceId string, request *PortApplyRequest) (*PortApplyResponse, int, error) {
	response := &PortApplyResponse{}
	code, err := c.httpClient.Post(ctx, "/space-io/"+spaceId+"/port/apply", request, response, 200)
	if err != nil {
		return nil, code, err
	}
	return response, code, nil
}

func (c *ApiClient) GetSpaceByName(ctx context.Context, spaceName string) (*SpaceDefinition, error) {
	spaces, _, err := c.GetSpaces(ctx, "", false)
	if err != nil {
		return nil, err
	}
	for _, s := range spaces.Spaces {
		if s.Name == spaceName {
			space, _, err := c.GetSpace(ctx, s.Id)
			return space, err
		}
	}
	return nil, fmt.Errorf("space not found")
}

// spaceWorkTimeout bounds a call the server answers once a space's agent has
// done file work, which it allows ten minutes, with a minute to spare.
const spaceWorkTimeout = 11 * time.Minute

// spaceWork bounds a call that waits on a space's agent by how long the agent
// may take, not the client's own timeout.
func spaceWork(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(rest.WithoutTimeout(ctx), spaceWorkTimeout)
}

// lockWorkTimeout bounds a call for which the server locks what is changed. It
// waits 15 seconds for the lock before it says why it can't have it.
const lockWorkTimeout = time.Minute

// lockWork bounds a call that waits for a lock by how long that may take, not
// the client's own timeout, which is shorter: the reason would never be seen.
func lockWork(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(rest.WithoutTimeout(ctx), lockWorkTimeout)
}

func (c *ApiClient) RunCommand(ctx context.Context, spaceId string, request *RunCommandRequest) (string, error) {
	var response struct {
		Output  string `json:"output" msgpack:"output"`
		Success bool   `json:"success" msgpack:"success"`
		Error   string `json:"error" msgpack:"error"`
	}

	// The server answers when the command ends, which may take as long as
	// its timeout, 30 seconds when none is given.
	wait := time.Duration(request.Timeout) * time.Second
	if wait <= 0 {
		wait = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(rest.WithoutTimeout(ctx), wait+time.Minute)
	defer cancel()
	_, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/run-command", request, &response, 200)
	if err != nil {
		return "", err
	}

	if !response.Success {
		return response.Output, fmt.Errorf("%s", response.Error)
	}

	return response.Output, nil
}

// readPieceSize is how much of a file ReadSpaceFile asks for at a time.
const readPieceSize = 4 * 1024 * 1024

// ReadSpaceFile reads a whole file from a space, byte for byte, binary or
// text. It reads in pieces, so large files never travel in one reply; a
// server too old to read in pieces sends the whole file as text.
func (c *ApiClient) ReadSpaceFile(ctx context.Context, spaceId string, filePath string) (string, error) {
	var content []byte
	for offset, size := int64(0), int64(-1); size < 0 || offset < size; {
		part, err := c.ReadSpaceFileBytes(ctx, spaceId, filePath, offset, readPieceSize)
		if errors.Is(err, ErrRangedReadUnsupported) {
			text, _, err := c.ReadSpaceFileRange(ctx, spaceId, filePath, 0, 0)
			return text, err
		}
		if err != nil {
			return "", err
		}
		if size < 0 {
			size = part.FileSize
			content = make([]byte, 0, size)
		}
		if len(part.Content) == 0 {
			if offset < size {
				return "", fmt.Errorf("%s changed while it was being read", filePath)
			}
			break
		}
		content = append(content, part.Content...)
		offset += int64(len(part.Content))
	}
	return string(content), nil
}

// ReadSpaceFileRange reads a file or a 1-based line range from a space. offset
// is the 1-based starting line (0 = from the beginning); limit is the maximum
// number of lines to return (0 = no limit). Returns the content, the total
// number of lines in the file, and any error.
func (c *ApiClient) ReadSpaceFileRange(ctx context.Context, spaceId string, filePath string, offset, limit int) (string, int, error) {
	ctx, cancel := spaceWork(ctx)
	defer cancel()
	var request struct {
		Path   string `json:"path" msgpack:"path"`
		Offset int    `json:"offset,omitempty" msgpack:"offset,omitempty"`
		Limit  int    `json:"limit,omitempty" msgpack:"limit,omitempty"`
	}
	request.Path = filePath
	request.Offset = offset
	request.Limit = limit

	var response struct {
		Success    bool   `json:"success" msgpack:"success"`
		Content    string `json:"content" msgpack:"content"`
		Size       int    `json:"size" msgpack:"size"`
		TotalLines int    `json:"total_lines" msgpack:"total_lines"`
		Error      string `json:"error" msgpack:"error"`
	}

	_, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/files/read", request, &response, 200)
	if err != nil {
		return "", 0, err
	}

	if !response.Success {
		return "", 0, fmt.Errorf("%s", response.Error)
	}

	return response.Content, response.TotalLines, nil
}

// ErrRangedReadUnsupported is returned by ReadSpaceFileBytes when the
// server is too old to read part of a file.
var ErrRangedReadUnsupported = errors.New("the server can't read part of a file; update it to knot 0.41 or later")

// SpaceFileRange is part of a file read from a space, with the file's own
// size, mtime and permission bits.
type SpaceFileRange struct {
	Content  []byte
	FileSize int64
	MtimeNs  int64
	FilePerm uint32
}

// ReadSpaceFileBytes reads up to length bytes of a file from offset (the
// space returns at most 8 MB at a time).
func (c *ApiClient) ReadSpaceFileBytes(ctx context.Context, spaceId string, filePath string, offset, length int64) (*SpaceFileRange, error) {
	ctx, cancel := spaceWork(ctx)
	defer cancel()
	request := struct {
		Path       string `json:"path" msgpack:"path"`
		ByteOffset int64  `json:"byte_offset" msgpack:"byte_offset"`
		ByteLength int64  `json:"byte_length" msgpack:"byte_length"`
	}{filePath, offset, length}

	var response struct {
		Success  bool   `json:"success" msgpack:"success"`
		Ranged   bool   `json:"ranged" msgpack:"ranged"`
		Data     []byte `json:"data" msgpack:"data"`
		FileSize int64  `json:"file_size" msgpack:"file_size"`
		MtimeNs  int64  `json:"mtime_ns" msgpack:"mtime_ns"`
		FilePerm uint32 `json:"file_perm" msgpack:"file_perm"`
		Error    string `json:"error" msgpack:"error"`
	}

	if _, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/files/read", request, &response, 200); err != nil {
		return nil, err
	}
	if !response.Success {
		return nil, fmt.Errorf("%s", response.Error)
	}
	if !response.Ranged {
		return nil, ErrRangedReadUnsupported
	}
	return &SpaceFileRange{
		Content:  response.Data,
		FileSize: response.FileSize,
		MtimeNs:  response.MtimeNs,
		FilePerm: response.FilePerm,
	}, nil
}

func (c *ApiClient) WriteSpaceFile(ctx context.Context, spaceId string, filePath string, content string) error {
	return c.WriteSpaceFileMode(ctx, spaceId, filePath, content, "")
}

// WriteSpaceFileMode writes content with a mode: "overwrite" (default),
// "append", or "prepend". The write endpoint's other modes, which carry no
// content, have calls of their own: MakeSpaceDir, ChmodSpaceFile and
// RenameSpaceFile.
func (c *ApiClient) WriteSpaceFileMode(ctx context.Context, spaceId string, filePath string, content string, mode string) error {
	return c.WriteSpaceFileOpts(ctx, spaceId, filePath, content, mode, 0, 0)
}

// WriteSpaceFileOpts is the full-form upload used by sync tools. mtimeNs and
// filePerm are optional (0 = leave alone); when set, the agent applies them
// after the write so the destination matches the source's metadata.
//
// The apiclient uses msgpack for all requests by default (set in
// NewClient/NewMuxClient), so the Content string carries bytes verbatim —
// binary-safe. JSON encoding would have replaced non-UTF-8 bytes with U+FFFD,
// changing the byte count and making mirror re-upload the same files forever.
func (c *ApiClient) WriteSpaceFileOpts(ctx context.Context, spaceId string, filePath string, content string, mode string, mtimeNs int64, filePerm uint32) error {
	ctx, cancel := spaceWork(ctx)
	defer cancel()
	var request struct {
		Path     string `json:"path" msgpack:"path"`
		Content  string `json:"content" msgpack:"content"`
		Mode     string `json:"mode,omitempty" msgpack:"mode,omitempty"`
		MtimeNs  int64  `json:"mtime_ns,omitempty" msgpack:"mtime_ns,omitempty"`
		FilePerm uint32 `json:"file_perm,omitempty" msgpack:"file_perm,omitempty"`
	}
	request.Path = filePath
	request.Content = content
	request.Mode = mode
	request.MtimeNs = mtimeNs
	request.FilePerm = filePerm

	var response struct {
		Success      bool   `json:"success" msgpack:"success"`
		BytesWritten int    `json:"bytes_written" msgpack:"bytes_written"`
		Error        string `json:"error" msgpack:"error"`
	}

	_, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/files/write", request, &response, 200)
	if err != nil {
		return err
	}

	if !response.Success {
		return fmt.Errorf("%s", response.Error)
	}

	return nil
}

// GrepMatch is a single grep match.
type GrepMatch struct {
	File string `json:"file" msgpack:"file"`
	Line int    `json:"line" msgpack:"line"`
	Text string `json:"text" msgpack:"text"`
}

// Grep searches file contents in a running space. Returns matching lines.
func (c *ApiClient) Grep(ctx context.Context, spaceId string, req GrepRequest) (*GrepResponse, error) {
	ctx, cancel := spaceWork(ctx)
	defer cancel()
	var resp GrepResponse
	_, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/files/grep", req, &resp, 200)
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("%s", resp.Error)
	}
	return &resp, nil
}

// GrepRequest mirrors msg.GrepMessage for the HTTP API.
type GrepRequest struct {
	Pattern     string `json:"pattern" msgpack:"pattern"`
	Path        string `json:"path" msgpack:"path"`
	Literal     bool   `json:"literal,omitempty" msgpack:"literal,omitempty"`
	Recursive   bool   `json:"recursive,omitempty" msgpack:"recursive,omitempty"`
	IgnoreCase  bool   `json:"ignore_case,omitempty" msgpack:"ignore_case,omitempty"`
	Glob        string `json:"glob,omitempty" msgpack:"glob,omitempty"`
	FollowLinks bool   `json:"follow_links,omitempty" msgpack:"follow_links,omitempty"`
	MaxSize     int64  `json:"max_size,omitempty" msgpack:"max_size,omitempty"`
	Workdir     string `json:"workdir,omitempty" msgpack:"workdir,omitempty"`
}

type GrepResponse struct {
	Success bool        `json:"success" msgpack:"success"`
	Error   string      `json:"error,omitempty" msgpack:"error,omitempty"`
	Matches []GrepMatch `json:"matches,omitempty" msgpack:"matches,omitempty"`
}

// FindRequest mirrors msg.FindMessage for the HTTP API.
type FindRequest struct {
	Path            string   `json:"path" msgpack:"path"`
	Recursive       bool     `json:"recursive" msgpack:"recursive"`
	Type            string   `json:"type,omitempty" msgpack:"type,omitempty"`
	Name            string   `json:"name,omitempty" msgpack:"name,omitempty"`
	IncludeHidden   bool     `json:"include_hidden,omitempty" msgpack:"include_hidden,omitempty"`
	IncludeMetadata bool     `json:"include_metadata,omitempty" msgpack:"include_metadata,omitempty"`
	IncludeHash     bool     `json:"include_hash,omitempty" msgpack:"include_hash,omitempty"`
	IncludeSymlinks bool     `json:"include_symlinks,omitempty" msgpack:"include_symlinks,omitempty"`
	FollowLinks     bool     `json:"follow_links,omitempty" msgpack:"follow_links,omitempty"`
	MaxDepth        int      `json:"max_depth,omitempty" msgpack:"max_depth,omitempty"`
	MtimeMin        *float64 `json:"mtime_min,omitempty" msgpack:"mtime_min,omitempty"`
	MtimeMax        *float64 `json:"mtime_max,omitempty" msgpack:"mtime_max,omitempty"`
	SizeMin         *int64   `json:"size_min,omitempty" msgpack:"size_min,omitempty"`
	SizeMax         *int64   `json:"size_max,omitempty" msgpack:"size_max,omitempty"`
	Workdir         string   `json:"workdir,omitempty" msgpack:"workdir,omitempty"`
}

// FindResponse is the agent's reply. INVARIANT: exactly one of Paths or
// Entries is populated per response, never both. The agent picks based on
// FindRequest.IncludeMetadata — false (default) populates Paths (cheap, no
// per-entry stat); true populates Entries (every match stat'd). Pick the
// field that matches the flag you set.
type FindResponse struct {
	Success bool        `json:"success" msgpack:"success"`
	Error   string      `json:"error,omitempty" msgpack:"error,omitempty"`
	Paths   []string    `json:"paths,omitempty" msgpack:"paths,omitempty"`
	Entries []FindEntry `json:"entries,omitempty" msgpack:"entries,omitempty"`
}

// FindEntry mirrors msg.FindEntry for the HTTP API.
type FindEntry struct {
	Path       string  `json:"path" msgpack:"path"`
	Size       int64   `json:"size" msgpack:"size"`
	Mtime      float64 `json:"mtime" msgpack:"mtime"`
	IsDir      bool    `json:"is_dir" msgpack:"is_dir"`
	Hash       uint64  `json:"hash,omitempty" msgpack:"hash,omitempty"`
	LinkTarget string  `json:"link_target,omitempty" msgpack:"link_target,omitempty"`
	FilePerm   int     `json:"file_perm,omitempty" msgpack:"file_perm,omitempty"`
}

// Find finds files/directories in a running space.
func (c *ApiClient) Find(ctx context.Context, spaceId string, req FindRequest) (*FindResponse, error) {
	ctx, cancel := spaceWork(ctx)
	defer cancel()
	var resp FindResponse
	_, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/files/find", req, &resp, 200)
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("%s", resp.Error)
	}
	return &resp, nil
}

// SedRequest mirrors msg.SedMessage for the HTTP API.
type SedRequest struct {
	Mode        string `json:"mode" msgpack:"mode"` // "replace", "replace_pattern", "extract"
	Pattern     string `json:"pattern" msgpack:"pattern"`
	Replacement string `json:"replacement,omitempty" msgpack:"replacement,omitempty"`
	Path        string `json:"path" msgpack:"path"`
	Recursive   bool   `json:"recursive,omitempty" msgpack:"recursive,omitempty"`
	IgnoreCase  bool   `json:"ignore_case,omitempty" msgpack:"ignore_case,omitempty"`
	Glob        string `json:"glob,omitempty" msgpack:"glob,omitempty"`
	FollowLinks bool   `json:"follow_links,omitempty" msgpack:"follow_links,omitempty"`
	MaxSize     int64  `json:"max_size,omitempty" msgpack:"max_size,omitempty"`
	Workdir     string `json:"workdir,omitempty" msgpack:"workdir,omitempty"`
}

type ExtractMatch struct {
	File   string   `json:"file" msgpack:"file"`
	Line   int      `json:"line" msgpack:"line"`
	Text   string   `json:"text" msgpack:"text"`
	Groups []string `json:"groups,omitempty" msgpack:"groups,omitempty"`
}

type SedResponse struct {
	Success       bool           `json:"success" msgpack:"success"`
	Error         string         `json:"error,omitempty" msgpack:"error,omitempty"`
	Mode          string         `json:"mode,omitempty" msgpack:"mode,omitempty"`
	FilesModified int64          `json:"files_modified,omitempty" msgpack:"files_modified,omitempty"`
	Matches       []ExtractMatch `json:"matches,omitempty" msgpack:"matches,omitempty"`
}

// Sed performs an in-place edit or extraction in a running space.
func (c *ApiClient) Sed(ctx context.Context, spaceId string, req SedRequest) (*SedResponse, error) {
	ctx, cancel := spaceWork(ctx)
	defer cancel()
	var resp SedResponse
	_, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/files/sed", req, &resp, 200)
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("%s", resp.Error)
	}
	return &resp, nil
}

// EditFileRequest mirrors msg.EditFileMessage for the HTTP API.
type EditFileRequest struct {
	Path    string `json:"path" msgpack:"path"`
	Search  string `json:"search" msgpack:"search"`
	Replace string `json:"replace" msgpack:"replace"`
	Workdir string `json:"workdir,omitempty" msgpack:"workdir,omitempty"`
}

type EditFileResponse struct {
	Success      bool   `json:"success" msgpack:"success"`
	Error        string `json:"error,omitempty" msgpack:"error,omitempty"`
	BytesWritten int    `json:"bytes_written,omitempty" msgpack:"bytes_written,omitempty"`
}

// EditFile performs a targeted search-and-replace on a single file. The search
// text must appear exactly once; fails if 0 or >1 matches.
func (c *ApiClient) EditFile(ctx context.Context, spaceId string, req EditFileRequest) (*EditFileResponse, error) {
	ctx, cancel := spaceWork(ctx)
	defer cancel()
	var resp EditFileResponse
	_, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/files/edit", req, &resp, 200)
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("%s", resp.Error)
	}
	return &resp, nil
}

// DeleteFileRequest mirrors msg.DeleteFileMessage for the HTTP API.
type DeleteFileRequest struct {
	Path      string `json:"path" msgpack:"path"`
	Recursive bool   `json:"recursive,omitempty" msgpack:"recursive,omitempty"`
	Workdir   string `json:"workdir,omitempty" msgpack:"workdir,omitempty"`
}

// CreateSymlinkSpaceFile creates a symlink at filePath pointing to target.
// Uses the same /files/write endpoint with SymlinkTarget set instead of
// Content. The agent removes any existing file at the destination first.
func (c *ApiClient) CreateSymlinkSpaceFile(ctx context.Context, spaceId, filePath, target string) error {
	ctx, cancel := spaceWork(ctx)
	defer cancel()
	var request struct {
		Path          string `json:"path" msgpack:"path"`
		SymlinkTarget string `json:"symlink_target" msgpack:"symlink_target"`
	}
	request.Path = filePath
	request.SymlinkTarget = target

	var response struct {
		Success      bool   `json:"success" msgpack:"success"`
		BytesWritten int    `json:"bytes_written" msgpack:"bytes_written"`
		Error        string `json:"error" msgpack:"error"`
	}

	_, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/files/write", request, &response, 200)
	if err != nil {
		return err
	}
	if !response.Success {
		return fmt.Errorf("%s", response.Error)
	}
	return nil
}

// MakeSpaceDir creates a folder, with its parents, in a running space and,
// when perm is not zero, sets its permission bits.
func (c *ApiClient) MakeSpaceDir(ctx context.Context, spaceId, dirPath string, perm uint32) error {
	return c.writeSpaceOp(ctx, spaceId, map[string]any{"path": dirPath, "mode": "mkdir", "file_perm": perm})
}

// ChmodSpaceFile sets the permission bits of a file or folder in a running
// space, without sending its content.
func (c *ApiClient) ChmodSpaceFile(ctx context.Context, spaceId, filePath string, perm uint32) error {
	return c.writeSpaceOp(ctx, spaceId, map[string]any{"path": filePath, "mode": "chmod", "file_perm": perm})
}

// RenameSpaceFile moves the file at from to filePath in a running space,
// replacing what is there (a symlink is replaced, not written through), then
// applies mtimeNs and filePerm when not zero.
func (c *ApiClient) RenameSpaceFile(ctx context.Context, spaceId, from, filePath string, mtimeNs int64, filePerm uint32) error {
	return c.writeSpaceOp(ctx, spaceId, map[string]any{
		"path": filePath, "mode": "rename", "rename_from": from,
		"mtime_ns": mtimeNs, "file_perm": filePerm,
	})
}

func (c *ApiClient) writeSpaceOp(ctx context.Context, spaceId string, request map[string]any) error {
	ctx, cancel := spaceWork(ctx)
	defer cancel()
	request["content"] = ""
	var response struct {
		Success bool   `json:"success" msgpack:"success"`
		Error   string `json:"error" msgpack:"error"`
	}
	if _, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/files/write", request, &response, 200); err != nil {
		return err
	}
	if !response.Success {
		return fmt.Errorf("%s", response.Error)
	}
	return nil
}

type DeleteFileResponse struct {
	Success bool   `json:"success" msgpack:"success"`
	Error   string `json:"error,omitempty" msgpack:"error,omitempty"`
	Removed int    `json:"removed,omitempty" msgpack:"removed,omitempty"`
}

// DeleteSpaceFile removes a file or directory from a running space. Recursive
// uses os.RemoveAll semantics; non-recursive on a non-empty directory fails.
// Missing paths are treated as success (idempotent) — important for sync tools
// whose delete list was computed against a slightly stale snapshot.
func (c *ApiClient) DeleteSpaceFile(ctx context.Context, spaceId string, req DeleteFileRequest) (*DeleteFileResponse, error) {
	ctx, cancel := spaceWork(ctx)
	defer cancel()
	var resp DeleteFileResponse
	_, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceId+"/files/delete", req, &resp, 200)
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("%s", resp.Error)
	}
	return &resp, nil
}
