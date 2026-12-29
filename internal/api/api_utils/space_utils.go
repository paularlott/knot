package api_utils

import (
	"fmt"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/health"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/crypt"
	"github.com/paularlott/knot/internal/util/validate"
)

func BuildAPIShares(space *model.Space) []string {
	space.NormalizeShares()

	shares := make([]string, len(space.Shares))
	copy(shares, space.Shares)
	return shares
}

func BuildAPIDependsOn(space *model.Space) []string {
	space.NormalizeDependsOn()

	dependsOn := make([]string, len(space.DependsOn))
	copy(dependsOn, space.DependsOn)
	return dependsOn
}

func GetLatestSpaceResourceUsage(spaceId string) *apiclient.SpaceResourceUsage {
	if spaceId == "" {
		return nil
	}

	now := time.Now().UTC()
	samples, err := database.GetInstance().GetSpaceUsageSamples(spaceId, model.SpaceUsageBucketMinute, now.Add(-model.SpaceUsageMinuteRetention), now)
	if err != nil || len(samples) == 0 {
		return nil
	}

	sample := samples[len(samples)-1]
	return &apiclient.SpaceResourceUsage{
		CPUPercent:       sample.CPUPercent,
		MemoryUsedBytes:  sample.MemoryUsedBytes,
		MemoryLimitBytes: sample.MemoryLimitBytes,
		DiskUsedBytes:    sample.DiskUsedBytes,
		DiskLimitBytes:   sample.DiskLimitBytes,
	}
}

func GetAccessibleSpace(spaceId string, user *model.User) (*model.Space, error) {
	if spaceId == "" {
		return nil, fmt.Errorf("space_id is required")
	}

	if !validate.UUID(spaceId) {
		return nil, fmt.Errorf("Invalid space ID")
	}

	if !user.HasPermission(model.PermissionUseSpaces) {
		return nil, fmt.Errorf("No permission to access spaces")
	}

	db := database.GetInstance()
	space, err := db.GetSpace(spaceId)
	if err != nil || space == nil {
		return nil, fmt.Errorf("Space not found: %v", err)
	}

	if space.UserId != user.Id && !space.IsSharedWith(user.Id) && !user.HasPermission(model.PermissionManageSpaces) {
		return nil, fmt.Errorf("No permission to access this space")
	}

	return space, nil
}

// LocalNodeId returns this server's own node_id.
func LocalNodeId() string {
	if nodeIdCfg, _ := database.GetInstance().GetCfgValue("node_id"); nodeIdCfg != nil {
		return nodeIdCfg.Value
	}
	return ""
}

// NodeHostname returns the hostname of the node a space or volume is on, or ""
// when it is on none. localNodeId is this server's own node_id.
func NodeHostname(nodeId string, localNodeId string) string {
	if nodeId == "" {
		return ""
	}

	if transport := service.GetTransport(); transport != nil {
		if node := transport.GetNodeByIDString(nodeId); node != nil {
			if hostname := node.Metadata.GetString("hostname"); hostname != "" {
				return hostname
			}
		}
	}

	// Without a cluster there are no nodes to look up, not even this one
	if nodeId == localNodeId {
		return config.GetServerConfig().Hostname
	}
	return "Offline Remote Node"
}

// GetSpaceDetails returns detailed space information with permission checks
func GetSpaceDetails(spaceId string, user *model.User) (*apiclient.SpaceDefinition, error) {
	space, err := GetAccessibleSpace(spaceId, user)
	if err != nil {
		return nil, err
	}

	db := database.GetInstance()

	// Get template for additional info
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		return nil, fmt.Errorf("Template not found: %v", err)
	}

	// Get owner username
	owner, err := db.GetUser(space.UserId)
	if err != nil {
		return nil, fmt.Errorf("User not found: %v", err)
	}

	// Format the creation date in the user's timezone
	var createdAtFormatted string
	if user.Timezone != "" {
		if loc, err := time.LoadLocation(user.Timezone); err == nil {
			createdAtFormatted = space.CreatedAt.In(loc).Format("2 / Jan / 2006 3:04:05pm")
		} else {
			createdAtFormatted = space.CreatedAt.UTC().Format("2 / Jan / 2006 3:04:05pm")
		}
	} else {
		createdAtFormatted = space.CreatedAt.UTC().Format("2 / Jan / 2006 3:04:05pm")
	}

	shares := BuildAPIShares(space)
	dependsOn := BuildAPIDependsOn(space)

	// Get agent state
	cfg := config.GetServerConfig()
	state := agent_server.GetSession(space.Id)
	var hasCodeServer, hasSSH, hasTerminal, hasHttpVNC, hasVSCodeTunnel, hasState bool
	var tcpPorts, httpPorts map[string]string
	var vscodeTunnel string

	// Jobs live on the space record, so they are known even when the space
	// is stopped — unlike the agent-reported state below.
	hasJobs := len(space.Jobs) > 0
	jobsEnabled := space.JobsEnabled && hasJobs

	if state == nil {
		hasCodeServer = false
		hasSSH = false
		hasTerminal = false
		hasHttpVNC = false
		tcpPorts = make(map[string]string)
		httpPorts = make(map[string]string)
		hasVSCodeTunnel = false
		vscodeTunnel = ""
		hasState = false
	} else {
		hasCodeServer = state.HasCodeServer
		hasSSH = state.SSHPort > 0
		hasTerminal = state.HasTerminal
		hasHttpVNC = state.VNCHttpPort > 0
		tcpPorts = state.TcpPorts
		hasState = true

		if cfg.WildcardDomain == "" {
			httpPorts = make(map[string]string)
		} else {
			httpPorts = state.HttpPorts
		}

		hasVSCodeTunnel = state.HasVSCodeTunnel
		vscodeTunnel = state.VSCodeTunnelName
	}

	// Check if template has been updated
	var updateAvailable bool
	if template.IsManual() || template.Hash == "" {
		updateAvailable = false
	} else {
		updateAvailable = space.IsDeployed && space.TemplateHash != template.Hash
	}

	// Check if remote
	isRemote := space.Zone != "" && space.Zone != cfg.Zone

	// Health status is zone-local because it is derived from local agent
	// sessions and is intentionally not gossiped as global space state.
	healthy := true
	healthKnown := !isRemote
	if hs := health.Get(space.Id); hs != nil && healthKnown {
		healthy = hs.Healthy
	}

	nodeHostname := NodeHostname(space.NodeId, LocalNodeId())

	// Agent registration credentials: only for the space owner or users with
	// manage permission — the key lets its holder run the space's agent.
	// Remote-zone spaces return nothing: the credentials only work against
	// the owning zone's servers.
	var registrationKey, certFingerprint string
	if !isRemote && (user.Id == space.UserId || user.HasPermission(model.PermissionManageSpaces)) {
		registrationKey = crypt.AgentRegistrationKey(cfg.EncryptionKey, space.Id)
		if fingerprint, err := crypt.AgentTLSCertFingerprint(cfg.EncryptionKey); err == nil {
			certFingerprint = fingerprint
		}
	}

	response := &apiclient.SpaceDefinition{
		RegistrationKey:    registrationKey,
		CertFingerprint:    certFingerprint,
		SpaceId:            space.Id,
		UserId:             space.UserId,
		TemplateId:         space.TemplateId,
		Shares:             shares,
		DependsOn:          dependsOn,
		Name:               space.Name,
		Description:        space.Description,
		Note:               space.Note,
		TemplateName:       template.Name,
		Username:           owner.Username,
		Platform:           template.Platform,
		Shell:              space.Shell,
		Zone:               space.Zone,
		AltNames:           space.AltNames,
		IsDeployed:         space.IsDeployed,
		IsPending:          space.IsPending,
		StartFailed:        space.StartFailed,
		IsDeleting:         space.IsDeleting,
		HasEverStarted:     space.HasEverStarted(template),
		VolumeData:         space.VolumeData,
		StartedAt:          space.StartedAt.UTC(),
		CreatedAt:          space.CreatedAt.UTC(),
		CreatedAtFormatted: createdAtFormatted,
		IconURL:            space.IconURL,
		LeaseId:            space.LeaseId,
		LeaseExpiresAt:     space.LeaseExpiresAt,
		CustomFields:       make([]apiclient.CustomFieldValue, len(space.CustomFields)),
		StartupScriptId:    space.StartupScriptId,
		HasCodeServer:      hasCodeServer,
		HasSSH:             hasSSH,
		HasTerminal:        hasTerminal,
		HasJobs:            hasJobs,
		JobsEnabled:        jobsEnabled,
		Restricted:         space.Restrictions.Active,
		HasHttpVNC:         hasHttpVNC,
		HasState:           hasState,
		TcpPorts:           tcpPorts,
		HttpPorts:          httpPorts,
		UpdateAvailable:    updateAvailable,
		HasVSCodeTunnel:    hasVSCodeTunnel,
		VSCodeTunnel:       vscodeTunnel,
		IsRemote:           isRemote,
		NodeId:             space.NodeId,
		NodeHostname:       nodeHostname,
		NodeOffline:        !isRemote && service.SpaceServerLost(space),
		IPAddress:          space.IPAddress,
		Healthy:            healthy,
		HealthKnown:        healthKnown,
		Stack:              space.Stack,
		StackPrefix:        space.StackPrefix,
		PoolId:             space.PoolId,
		PoolName:           service.PoolNameForSpace(space),
	}

	agentDefault := ""
	if state != nil {
		agentDefault = state.DefaultHttpPort
	}
	links, defaultPort, defaultURL, urls := service.SpaceWebLinks(space, owner, template, state != nil, agentDefault, httpPorts)
	response.UserSubdomains, response.DefaultHttpPort, response.DefaultURL, response.HttpURLs = links.PerUser, defaultPort, defaultURL, urls

	if state != nil {
		response.ResourceUsage = &apiclient.SpaceResourceUsage{
			CPUPercent:       state.CPUPercent,
			CPUCores:         state.CPUCores,
			MemoryUsedBytes:  state.MemoryUsedBytes,
			MemoryLimitBytes: state.MemoryLimitBytes,
			DiskUsedBytes:    state.DiskUsedBytes,
			DiskLimitBytes:   state.DiskLimitBytes,
		}
	} else {
		response.ResourceUsage = GetLatestSpaceResourceUsage(space.Id)
	}

	for i, field := range space.CustomFields {
		response.CustomFields[i] = apiclient.CustomFieldValue{
			Name:  field.Name,
			Value: field.Value,
		}
	}

	return response, nil
}
