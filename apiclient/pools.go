package apiclient

import (
	"context"
	"time"

	"github.com/paularlott/knot/internal/util/rest"
)

type PoolRequest struct {
	Name            string `json:"name" msgpack:"name"`
	TemplateId      string `json:"template_id" msgpack:"template_id"`
	StartupScriptId string `json:"startup_script_id" msgpack:"startup_script_id"`
	DesiredCount    int    `json:"desired_count" msgpack:"desired_count"`
	Active          bool   `json:"active" msgpack:"active"`
	// LeaseMaxTime is in seconds: 0 = leases disabled (default), -1 = no
	// timeout, >0 = max duration of one acquire/extend.
	LeaseMaxTime int `json:"lease_max_time" msgpack:"lease_max_time"`
	// LeaseMaxExtensions: 0 = extending forbidden (default), -1 = unlimited,
	// >0 = max extensions per lease.
	LeaseMaxExtensions int `json:"lease_max_extensions" msgpack:"lease_max_extensions"`
	// CustomFields are given to every member; template defaults fill in
	// fields left out.
	CustomFields []CustomFieldValue `json:"custom_fields" msgpack:"custom_fields"`
}

type PoolSetSizeRequest struct {
	DesiredCount int `json:"desired_count" msgpack:"desired_count"`
}

type PoolUpdateRequest struct {
	Name            *string `json:"name,omitempty" msgpack:"name,omitempty"`
	TemplateId      *string `json:"template_id,omitempty" msgpack:"template_id,omitempty"`
	StartupScriptId *string `json:"startup_script_id,omitempty" msgpack:"startup_script_id,omitempty"`
	DesiredCount    *int    `json:"desired_count,omitempty" msgpack:"desired_count,omitempty"`
	Active          *bool   `json:"active,omitempty" msgpack:"active,omitempty"`
	LeaseMaxTime    *int    `json:"lease_max_time,omitempty" msgpack:"lease_max_time,omitempty"`
	// LeaseMaxExtensions: 0 = extending forbidden, -1 = unlimited, >0 = max
	// extensions per lease. The pointer cannot distinguish "set to 0" from
	// "absent" — patch semantics treat absent as unchanged and 0 as
	// "disable extending".
	LeaseMaxExtensions *int `json:"lease_max_extensions,omitempty" msgpack:"lease_max_extensions,omitempty"`
	// CustomFields, when present, replaces the pool's custom field values.
	// Members pick them up when they are next created or started.
	CustomFields *[]CustomFieldValue `json:"custom_fields,omitempty" msgpack:"custom_fields,omitempty"`
}

type PoolLeaseAcquireRequest struct {
	// DurationSeconds: 0 = the pool's maximum (-1 pool: never expires),
	// -1 = never-expiring lease (unlimited pools only), >0 = bounded by the
	// pool maximum.
	DurationSeconds int `json:"duration_seconds" msgpack:"duration_seconds"`
	// WaitSeconds optionally long-polls for a free member (max 300).
	WaitSeconds int `json:"wait_seconds" msgpack:"wait_seconds"`
}

type PoolLeaseExtendRequest struct {
	DurationSeconds int `json:"duration_seconds" msgpack:"duration_seconds"`
}

type PoolUtilization struct {
	CombinedRPS      float64 `json:"combined_rps" msgpack:"combined_rps"`
	MethodRPS        float64 `json:"method_rps" msgpack:"method_rps"`
	HTTPRPS          float64 `json:"http_rps" msgpack:"http_rps"`
	TCPRPS           float64 `json:"tcp_rps" msgpack:"tcp_rps"`
	MethodInflight   int     `json:"method_inflight" msgpack:"method_inflight"`
	AvgCPUPercent    float64 `json:"avg_cpu_percent" msgpack:"avg_cpu_percent"`
	AvgMemoryPercent float64 `json:"avg_memory_percent" msgpack:"avg_memory_percent"`
}

type PoolMemberInfo struct {
	Id             string  `json:"space_id" msgpack:"space_id"`
	Name           string  `json:"name" msgpack:"name"`
	State          string  `json:"state" msgpack:"state"`
	CombinedRPS    float64 `json:"combined_rps" msgpack:"combined_rps"`
	MethodRPS      float64 `json:"method_rps" msgpack:"method_rps"`
	HTTPRPS        float64 `json:"http_rps" msgpack:"http_rps"`
	TCPRPS         float64 `json:"tcprps" msgpack:"tcprps"`
	MethodInflight int     `json:"method_inflight" msgpack:"method_inflight"`
	CPUPercent     float64 `json:"cpu_percent" msgpack:"cpu_percent"`
	MemoryPercent  float64 `json:"memory_percent" msgpack:"memory_percent"`
	Healthy        bool    `json:"healthy" msgpack:"healthy"`
	IsPending      bool    `json:"is_pending" msgpack:"is_pending"`
	StartFailed    bool    `json:"start_failed" msgpack:"start_failed"`
	IsDeleting     bool    `json:"is_deleting" msgpack:"is_deleting"`
	IsDeployed     bool    `json:"is_deployed" msgpack:"is_deployed"`
	// Lease state: "" = free, "active" = exclusively leased,
	// "draining" = lease ended, waiting for in-flight work to finish.
	LeaseState     string     `json:"lease_state,omitempty" msgpack:"lease_state,omitempty"`
	LeaseHolder    string     `json:"lease_holder,omitempty" msgpack:"lease_holder,omitempty"`
	LeaseExpiresAt *time.Time `json:"lease_expires_at,omitempty" msgpack:"lease_expires_at,omitempty"` // null = never expires
}

type PoolInfo struct {
	Id                 string             `json:"pool_id" msgpack:"pool_id"`
	Name               string             `json:"name" msgpack:"name"`
	TemplateId         string             `json:"template_id" msgpack:"template_id"`
	StartupScriptId    string             `json:"startup_script_id" msgpack:"startup_script_id"`
	DesiredCount       int                `json:"desired_count" msgpack:"desired_count"`
	AliveMembers       int                `json:"alive_members" msgpack:"alive_members"`
	Active             bool               `json:"active" msgpack:"active"`
	LeaseMaxTime       int                `json:"lease_max_time" msgpack:"lease_max_time"`
	LeaseMaxExtensions int                `json:"lease_max_extensions" msgpack:"lease_max_extensions"`
	CustomFields       []CustomFieldValue `json:"custom_fields" msgpack:"custom_fields"`
	Utilization        PoolUtilization    `json:"utilization" msgpack:"utilization"`
	Members            []PoolMemberInfo   `json:"members" msgpack:"members"`
}

type PoolList struct {
	Count int        `json:"count" msgpack:"count"`
	Pools []PoolInfo `json:"pools" msgpack:"pools"`
}

// LeaseInfo describes one exclusive member lease. ExpiresAt is null for a
// never-expiring lease; MaxExtensions is -1 for unlimited. The space is the
// lease's identity — the id and name the holder works with.
type LeaseInfo struct {
	PoolName       string     `json:"pool_name" msgpack:"pool_name"`
	SpaceId        string     `json:"space_id" msgpack:"space_id"`
	SpaceName      string     `json:"space_name" msgpack:"space_name"`
	Username       string     `json:"username" msgpack:"username"`
	ExpiresAt      *time.Time `json:"expires_at" msgpack:"expires_at"`
	ExtensionsUsed int        `json:"extensions_used" msgpack:"extensions_used"`
	MaxExtensions  int        `json:"max_extensions" msgpack:"max_extensions"`
	State          string     `json:"state" msgpack:"state"` // active | draining | destroying
}

type PoolLeaseList struct {
	Count  int         `json:"count" msgpack:"count"`
	Leases []LeaseInfo `json:"leases" msgpack:"leases"`
}

type PoolCreateResponse struct {
	Status  bool   `json:"status" msgpack:"status"`
	Id      string `json:"pool_id" msgpack:"pool_id"`
	Message string `json:"message,omitempty" msgpack:"message,omitempty"`
}

// PoolActionResponse answers a start, a change of size or another change of a
// pool: the message says what of it can't be done for now, if anything.
type PoolActionResponse struct {
	Message string `json:"message,omitempty" msgpack:"message,omitempty"`
}

func (c *ApiClient) GetPool(ctx context.Context, idOrName string) (*PoolInfo, int, error) {
	response := &PoolInfo{}
	code, err := c.httpClient.Get(ctx, "/api/pools/"+idOrName, response)
	return response, code, err
}

func (c *ApiClient) GetPools(ctx context.Context) (*PoolList, int, error) {
	response := &PoolList{}
	code, err := c.httpClient.Get(ctx, "/api/pools", response)
	return response, code, err
}

func (c *ApiClient) CreatePool(ctx context.Context, request *PoolRequest) (*PoolCreateResponse, int, error) {
	response := &PoolCreateResponse{}
	code, err := c.httpClient.Post(ctx, "/api/pools", request, response, 201)
	return response, code, err
}

func (c *ApiClient) UpdatePool(ctx context.Context, idOrName string, request *PoolRequest) (int, error) {
	return c.httpClient.Put(ctx, "/api/pools/"+idOrName, request, nil, 200)
}

func (c *ApiClient) PatchPool(ctx context.Context, idOrName string, request *PoolUpdateRequest) (int, error) {
	return c.httpClient.Put(ctx, "/api/pools/"+idOrName, request, nil, 200)
}

func (c *ApiClient) DeletePool(ctx context.Context, idOrName string) (int, error) {
	return c.httpClient.Delete(ctx, "/api/pools/"+idOrName, nil, nil, 200)
}

func (c *ApiClient) SetPoolSize(ctx context.Context, idOrName string, desiredCount int) (*PoolActionResponse, int, error) {
	response := &PoolActionResponse{}
	code, err := c.httpClient.Post(ctx, "/api/pools/"+idOrName+"/size", &PoolSetSizeRequest{DesiredCount: desiredCount}, response, 200)
	return response, code, err
}

func (c *ApiClient) StartPool(ctx context.Context, idOrName string) (*PoolActionResponse, int, error) {
	response := &PoolActionResponse{}
	code, err := c.httpClient.Post(ctx, "/api/pools/"+idOrName+"/start", nil, response, 200)
	return response, code, err
}

func (c *ApiClient) StopPool(ctx context.Context, idOrName string) (int, error) {
	return c.httpClient.Post(ctx, "/api/pools/"+idOrName+"/stop", nil, nil, 200)
}

func (c *ApiClient) AcquirePoolLease(ctx context.Context, idOrName string, request *PoolLeaseAcquireRequest) (*LeaseInfo, int, error) {
	response := &LeaseInfo{}
	// The server long-polls up to wait_seconds before answering, and may then
	// wait for a member's lock, so the default 10s client timeout would cut
	// the wait short.
	wait := time.Duration(max(request.WaitSeconds, 0))*time.Second + lockWorkTimeout
	ctx, cancel := context.WithTimeout(rest.WithoutTimeout(ctx), wait)
	defer cancel()
	code, err := c.httpClient.Post(ctx, "/api/pools/"+idOrName+"/acquire", request, response, 200)
	return response, code, err
}

// ExtendSpaceLease renews the lease held on a space (id or owner-scoped
// name). The space is the lease's identity — a member holds at most one
// lease.
func (c *ApiClient) ExtendSpaceLease(ctx context.Context, spaceIdOrName string, request *PoolLeaseExtendRequest) (*LeaseInfo, int, error) {
	response := &LeaseInfo{}
	ctx, cancel := lockWork(ctx)
	defer cancel()
	code, err := c.httpClient.Post(ctx, "/api/spaces/"+spaceIdOrName+"/lease/extend", request, response, 200)
	return response, code, err
}

// ReleaseSpaceLease ends the lease held on a space (id or owner-scoped
// name). With destroy set, the member is deleted and a fresh replacement is
// created in its place, so the next acquire gets a clean space.
func (c *ApiClient) ReleaseSpaceLease(ctx context.Context, spaceIdOrName string, destroy bool) (*LeaseInfo, int, error) {
	path := "/api/spaces/" + spaceIdOrName + "/lease"
	if destroy {
		path += "?destroy=true"
	}
	response := &LeaseInfo{}
	ctx, cancel := lockWork(ctx)
	defer cancel()
	code, err := c.httpClient.Delete(ctx, path, nil, response, 200)
	return response, code, err
}

func (c *ApiClient) GetPoolLeases(ctx context.Context, idOrName string) (*PoolLeaseList, int, error) {
	response := &PoolLeaseList{}
	code, err := c.httpClient.Get(ctx, "/api/pools/"+idOrName+"/leases", response)
	return response, code, err
}
