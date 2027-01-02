package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/health"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/spaceutil"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/util/audit"
	"github.com/paularlott/knot/internal/util/crypt"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"

	"github.com/paularlott/knot/internal/log"
)

func HandleGetSpaces(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	userId := r.URL.Query().Get("user_id")
	allZones := r.URL.Query().Get("all_zones") == "true"

	spaceData := &apiclient.SpaceInfoList{
		Count:  0,
		Spaces: []apiclient.SpaceInfo{},
	}

	// Without permission to manage spaces, users may only list their own
	// spaces: an omitted user_id means the requester themselves (the CLI
	// and scriptling libraries call it that way), and any other user's id
	// still gets an empty list.
	if !user.HasPermission(model.PermissionManageSpaces) {
		if userId == "" {
			userId = user.Id
		} else if userId != user.Id {
			rest.WriteResponse(http.StatusOK, w, r, spaceData)
			return
		}
	}

	spaceService := service.GetSpaceService()
	spaces, err := spaceService.ListSpaces(service.SpaceListOptions{
		User:           user,
		UserId:         userId,
		IncludeDeleted: false,
		CheckZone:      !allZones,
	})
	if err != nil {
		log.WithError(err).Error("HandleGetSpaces:")
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Build a json array of space data to return to the client
	cfg := config.GetServerConfig()
	db := database.GetInstance()
	localNodeId := api_utils.LocalNodeId()
	for _, space := range spaces {

		var templateName string
		var templatePlatform string

		// Lookup the template
		template, templateErr := db.GetTemplate(space.TemplateId)
		if templateErr != nil {
			templateName = "Unknown"
			templatePlatform = "unknown"
		} else {
			templateName = template.Name
			templatePlatform = template.Platform
		}

		s := apiclient.SpaceInfo{}

		s.Id = space.Id
		s.Name = space.Name
		s.Description = space.Description
		s.Note = space.Note
		s.TemplateName = templateName
		s.TemplateId = space.TemplateId
		s.PoolId = space.PoolId
		s.PoolName = service.PoolNameForSpace(space)
		s.Zone = space.Zone
		s.IsRemote = space.Zone != "" && space.Zone != cfg.Zone
		s.Platform = templatePlatform
		s.IPAddress = space.IPAddress
		s.IconURL = space.IconURL

		// Template-declared capabilities (available whether the space is running or not)
		if template != nil {
			s.TemplateHasSSH = template.WithSSH
			s.TemplateHasTerminal = template.WithTerminal
			s.TemplateHasCodeServer = template.WithCodeServer
			s.TemplateHasVSCodeTunnel = template.WithVSCodeTunnel
			s.TemplateHasVNC = template.WithVNC
			for _, port := range template.Ports {
				if port.Protocol == "shared" {
					if s.SharedPorts == nil {
						s.SharedPorts = make(map[string]string)
					}
					s.SharedPorts[fmt.Sprintf("%d", port.Port)] = port.Name
				}
			}
		}
		if space.AltNames != nil {
			s.AltNames = space.AltNames
		} else {
			s.AltNames = []model.AltNameEntry{}
		}

		s.NodeHostname = api_utils.NodeHostname(space.NodeId, localNodeId)
		s.NodeOffline = !s.IsRemote && service.SpaceServerLost(space)

		s.Stack = space.Stack
		s.StackPrefix = space.StackPrefix

		// Exclusive pool-member lease (pool spaces only).
		s.LeaseId = space.LeaseId
		s.LeaseExpiresAt = space.LeaseExpiresAt

		// Populate custom field values
		s.CustomFields = make([]apiclient.CustomFieldValue, len(space.CustomFields))
		for i, cf := range space.CustomFields {
			s.CustomFields[i] = apiclient.CustomFieldValue{
				Name:  cf.Name,
				Value: cf.Value,
			}
		}

		// Get the user
		u, err := db.GetUser(space.UserId)
		if err != nil {
			log.WithError(err).Error("HandleGetSpaces: GetUser:")
			rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
			return
		}
		s.Username = u.Username
		s.UserId = u.Id

		s.Shares = api_utils.BuildAPIShares(space)
		s.DependsOn = api_utils.BuildAPIDependsOn(space)

		// Get the space state
		s.IsDeployed = space.IsDeployed
		s.IsPending = space.IsPending
		s.StartFailed = space.StartFailed
		s.IsDeleting = space.IsDeleting
		s.StartedAt = space.StartedAt.UTC()
		s.HasEverStarted = space.HasEverStarted(template)

		state := agent_server.GetSession(space.Id)
		if state == nil {
			s.HasCodeServer = false
			s.HasSSH = false
			s.HasTerminal = false
			s.HasHttpVNC = false
			s.TcpPorts = make(map[string]string)
			s.HttpPorts = make(map[string]string)
			s.HasVSCodeTunnel = false
			s.VSCodeTunnel = ""
			s.HasState = false
			s.ResourceUsage = api_utils.GetLatestSpaceResourceUsage(space.Id)

			// A stopped space's default web port comes from its template.
			links, defaultPort, defaultURL, urls := service.SpaceWebLinks(space, u, template, false, "", s.HttpPorts)
			s.UserSubdomains, s.DefaultHttpPort, s.DefaultURL, s.HttpURLs = links.PerUser, defaultPort, defaultURL, urls
		} else {
			s.HasCodeServer = state.HasCodeServer
			s.HasSSH = state.SSHPort > 0
			s.HasTerminal = state.HasTerminal
			s.HasHttpVNC = state.VNCHttpPort > 0
			s.TcpPorts = state.TcpPorts
			s.HasState = true

			// If wildcard domain is set then offer the http ports
			if cfg.WildcardDomain == "" {
				s.HttpPorts = make(map[string]string)
			} else {
				s.HttpPorts = state.HttpPorts
			}

			links, defaultPort, defaultURL, urls := service.SpaceWebLinks(space, u, template, true, state.DefaultHttpPort, s.HttpPorts)
			s.UserSubdomains, s.DefaultHttpPort, s.DefaultURL, s.HttpURLs = links.PerUser, defaultPort, defaultURL, urls

			s.HasVSCodeTunnel = state.HasVSCodeTunnel
			s.VSCodeTunnel = state.VSCodeTunnelName
			s.ResourceUsage = &apiclient.SpaceResourceUsage{
				CPUPercent:       state.CPUPercent,
				CPUCores:         state.CPUCores,
				MemoryUsedBytes:  state.MemoryUsedBytes,
				MemoryLimitBytes: state.MemoryLimitBytes,
				DiskUsedBytes:    state.DiskUsedBytes,
				DiskLimitBytes:   state.DiskLimitBytes,
			}

			// If template is manual then force IsDeployed to true as agent is live
			if template != nil && template.IsManual() {
				s.IsDeployed = true
			}
		}

		// Check if the template has been updated
		if template == nil || template.IsManual() || template.Hash == "" {
			s.UpdateAvailable = false
		} else {
			s.UpdateAvailable = space.IsDeployed && space.TemplateHash != template.Hash
		}

		// Health status is zone-local because it is derived from local agent
		// sessions and is intentionally not gossiped as global space state.
		s.HealthKnown = !s.IsRemote
		if hs := health.Get(space.Id); hs != nil && s.HealthKnown {
			s.Healthy = hs.Healthy
		} else {
			s.Healthy = true
		}

		// Jobs live on the space record, so they are known even when the
		// space is stopped — unlike the agent-reported state above.
		s.HasJobs = len(space.Jobs) > 0
		s.JobsEnabled = space.JobsEnabled && s.HasJobs
		s.Restricted = space.Restrictions.Active
		s.NetworkRestricted = egress.TemplateRestricted(template)

		// Manual agents are started by hand, so their operator needs the
		// registration key next to the space id. Only for the owner or
		// managers: the key lets its holder run the space's agent.
		if !s.IsRemote && template != nil && template.IsManual() &&
			(user.Id == space.UserId || user.HasPermission(model.PermissionManageSpaces)) {
			s.RegistrationKey = crypt.AgentRegistrationKey(cfg.EncryptionKey, space.Id)
		}

		spaceData.Spaces = append(spaceData.Spaces, s)
		spaceData.Count++
	}

	rest.WriteResponse(http.StatusOK, w, r, spaceData)
}

func HandleDeleteSpace(w http.ResponseWriter, r *http.Request) {
	var user *model.User = nil
	spaceId := r.PathValue("space_id")

	db := database.GetInstance()

	if r.Context().Value("user") != nil {
		user = r.Context().Value("user").(*model.User)
	}

	// Support lookup by both ID and name
	var space *model.Space
	var err error
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil || space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: fmt.Sprintf("space %s not found", spaceId)})
		return
	}
	// Sharing a space doesn't let the other user delete it
	if space.UserId != user.Id && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: fmt.Sprintf("space %s not found", spaceId)})
		return
	}
	spaceName := space.Name
	spaceId = space.Id // Use the resolved ID for subsequent operations

	// Check if request should be forwarded to another node
	if shouldForward, nodeId := service.ShouldForwardToNode(space.NodeId); shouldForward {
		if err := service.ForwardToNode(w, r, nodeId); err != nil {
			// A live node keeps what the space has there if it isn't told
			var refused *service.NodeForwardError
			if !service.NodeOffline(nodeId) || (errors.As(err, &refused) && refused.Status == http.StatusConflict) {
				service.WriteForwardError(w, r, err)
				return
			}
			// If forwarding fails, allow delete to proceed (node might be dead)
			log.WithError(err).Warn("failed to forward delete request, proceeding locally")
		} else {
			return
		}
	}

	// API-specific logic for checking if space can be deleted
	cfg := config.GetServerConfig()
	if space.IsDeployed || space.IsPending || deleteUnderWay(space) || (space.Zone != "" && space.Zone != cfg.Zone) {
		rest.WriteResponse(http.StatusLocked, w, r, ErrorResponse{Error: "space cannot be deleted"})
		return
	}

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventSpaceDelete,
		fmt.Sprintf("Deleted space %s", spaceName),
		&map[string]interface{}{
			"space_id":   spaceId,
			"space_name": spaceName,
		},
	)

	// Mark the space as deleting and delete it in the background (API-specific logic)
	space.IsDeleting = true
	space.UpdatedAt = hlc.Now()
	db.SaveSpace(space, []string{"IsDeleting", "UpdatedAt"})
	service.GetTransport().GossipSpace(space)

	// Delete the space in the background
	service.GetContainerService().DeleteSpace(space)

	w.WriteHeader(http.StatusOK)
}

// deleteUnderWay reports whether a space is being deleted. Its server does it,
// so if that is lost the delete must be asked for again.
func deleteUnderWay(space *model.Space) bool {
	return space.IsDeleting && !service.SpaceServerLost(space)
}

// refuseServerLost answers a request to start or restart a space whose server
// is offline or gone, and reports whether it is.
func refuseServerLost(w http.ResponseWriter, r *http.Request, space *model.Space, user *model.User) bool {
	// A forwarded request may have got here before the space's new record
	if service.IsForwarded(r) || !service.SpaceServerLost(space) {
		return false
	}
	if user.Id != space.UserId && !space.IsSharedWith(user.Id) && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return true
	}
	service.WriteForwardError(w, r, service.SpaceServerLostError(space.NodeId))
	return true
}

func removeBlankAndDuplicates(names []model.AltNameEntry, primary string) []model.AltNameEntry {
	encountered := map[string]bool{}
	var newNames []model.AltNameEntry
	for _, name := range names {
		if name.Name != "" && name.Name != primary && !encountered[name.Name] {
			encountered[name.Name] = true
			newNames = append(newNames, name)
		}
	}
	return newNames
}

func resolveSpaceShareUserID(db database.DbDriver, requestedUserId string) (string, error) {
	if validate.UUID(requestedUserId) {
		return requestedUserId, nil
	}

	if strings.Contains(requestedUserId, "@") {
		targetUser, err := db.GetUserByEmail(requestedUserId)
		if err != nil || targetUser == nil {
			return "", fmt.Errorf("user '%s' not found", requestedUserId)
		}
		return targetUser.Id, nil
	}

	targetUser, err := db.GetUserByUsername(requestedUserId)
	if err != nil || targetUser == nil {
		return "", fmt.Errorf("user '%s' not found", requestedUserId)
	}

	return targetUser.Id, nil
}

// selectNodeForSpace is a variable so tests can create a space without a
// node runtime to put it on.
var selectNodeForSpace = service.SelectNodeForSpace

func HandleCreateSpace(w http.ResponseWriter, r *http.Request) {
	request := apiclient.SpaceRequest{}
	user := r.Context().Value("user").(*model.User)

	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		log.WithError(err).Error("HandleCreateSpace:")
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Remove any blank alt names, any that match the primary name, and any duplicates
	request.AltNames = removeBlankAndDuplicates(request.AltNames, request.Name)

	// The caller, before user becomes the space's owner below.
	caller := user

	// If user give and not our ID and no permission to manage spaces then fail
	if request.UserId != "" && request.UserId != user.Id && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "Cannot create space for another user"})
		return
	}

	// If creating for another user, get that user
	if request.UserId != "" {
		db := database.GetInstance()
		var err error
		user, err = db.GetUser(request.UserId)
		if err != nil {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
			return
		}
	}

	// Convert custom fields
	var customFields []model.SpaceCustomField
	for _, field := range request.CustomFields {
		customFields = append(customFields, model.SpaceCustomField{
			Name:  field.Name,
			Value: field.Value,
		})
	}
	// CreateSpace and UpdateSpace refuse this too; checked here before
	// anything else is looked up.
	if err := service.CustomFieldsTooLarge(customFields); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Get template for node selection
	db := database.GetInstance()
	template, err := db.GetTemplate(request.TemplateId)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "template not found"})
		return
	}

	// Fill in template defaults for fields the request didn't mention. A
	// field sent with an empty value keeps it — presence, not emptiness,
	// decides whether a default applies.
	customFields = model.ApplyCustomFieldDefaults(template, customFields)

	// Required fields cannot be left blank — the form enforces this
	// client-side, the API for every caller. A default can satisfy the
	// requirement, hence the order. The error names each field's type and
	// options so callers (LLMs included) can retry correctly.
	if missing := model.MissingRequiredCustomFields(template, customFields); len(missing) > 0 {
		missing = describeMissingRequired(r.Context(), user, template, missing, pluginFieldOptionKeys)
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "missing required custom field(s): " + strings.Join(missing, ", ")})
		return
	}

	// Select and autocomplete values must be one of the field's options —
	// the form restricts picking, the API for every caller.
	if invalid, err := invalidCustomFieldOptions(r.Context(), user, template, customFields, nil, pluginFieldOptionKeys); err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	} else if len(invalid) > 0 {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "invalid value for custom field(s): " + strings.Join(invalid, ", ")})
		return
	}

	// Bridged KVM spaces take a static IP from the template's configured
	// network range. The IP is optional at create (stacks and pools create
	// VMs without one); when given it is validated against the range and
	// the addresses already handed out, and the space cannot start until
	// set. NAT spaces DHCP and carry no IP.
	ipAddress := strings.TrimSpace(request.IPAddress)
	if ipAddress != "" && !template.IsKvmBridged() {
		ipAddress = ""
	}
	if template.IsKvmBridged() && ipAddress != "" {
		if err := service.ValidateKvmSpaceAddress(template, ipAddress, ""); err != nil {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
			return
		}
	}

	// Select node for space
	nodeId, err := selectNodeForSpace(template, request.SelectedNodeId)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Default shell to user's preferred shell if not specified
	shell := request.Shell
	if shell == "" {
		shell = user.PreferredShell
	}

	if err := checkStartupScript(request.StartupScriptId, user, r.Context().Value("user").(*model.User)); err != nil {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Create the space
	space := model.NewSpace(request.Name, request.Description, user.Id, request.TemplateId, shell, &request.AltNames, "", request.IconURL, customFields)
	space.NodeId = nodeId
	space.IPAddress = ipAddress
	space.StartupScriptId = request.StartupScriptId
	space.DependsOn = request.DependsOn
	space.Stack = request.Stack
	space.StackPrefix = request.StackPrefix

	// Buckets are granted as part of the create, checked as set_buckets
	// checks them, and before anything is saved, so a refusal leaves no
	// space behind and a space never exists without its buckets.
	if len(request.Buckets) > 0 {
		if service.RestrictionsFor(space, template) == nil {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "buckets are granted only to a restricted template's space"})
			return
		}
		if caller.Id != user.Id {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "only the space's owner can set its bucket list"})
			return
		}
		grants, err := resolveRestrictBuckets(space, request.Buckets, false)
		if err != nil {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
			return
		}
		space.Restrictions = model.SpaceRestrictions{Active: true, LimitBuckets: true, Buckets: grants}
	}

	spaceService := service.GetSpaceService()
	err = spaceService.CreateSpace(space, user)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventSpaceCreate,
		fmt.Sprintf("Created space %s", space.Name),
		&map[string]interface{}{
			"space_id":    space.Id,
			"space_name":  space.Name,
			"template":    template.Name,
			"template_id": space.TemplateId,
		},
	)
	if len(request.Buckets) > 0 {
		auditRestrictions(r, user, space, fmt.Sprintf("Restricted space %s", space.Name), restrictionsResponse(space))
	}

	// Return the Token ID
	rest.WriteResponse(http.StatusCreated, w, r, struct {
		Status  bool   `json:"status" msgpack:"status"`
		SpaceID string `json:"space_id" msgpack:"space_id"`
		// RequiresIP is true for KVM spaces created without an IP address:
		// they cannot start until one is set via the edit form.
		RequiresIP bool `json:"requires_ip,omitempty" msgpack:"requires_ip,omitempty"`
	}{
		Status:     true,
		SpaceID:    space.Id,
		RequiresIP: template.IsKvmBridged() && ipAddress == "",
	})
}

// auditTemplateName resolves a space's template name for audit entries,
// falling back to the template id when the template has since been deleted.
func auditTemplateName(db database.DbDriver, space *model.Space) string {
	return auditTemplateNameForId(db, space.TemplateId)
}

func auditTemplateNameForId(db database.DbDriver, templateId string) string {
	if template, err := db.GetTemplate(templateId); err == nil && template.Name != "" {
		return template.Name
	}
	return templateId
}

// spaceLockHeld is said of a space that something else has locked.
const spaceLockHeld = "the space is being started or changed by something else, try again shortly"

// writeLockError answers a request that could not have the lock it needs: 503
// when the zone can't do what (such as "start spaces") just now, or status and
// held, which says what something else is doing.
func writeLockError(w http.ResponseWriter, r *http.Request, err error, what string, status int, held string) {
	err = service.LockRefusal(err, what, held)
	if service.LocksUnavailable(err) {
		status = http.StatusServiceUnavailable
	}
	rest.WriteResponse(status, w, r, ErrorResponse{Error: err.Error()})
}

func HandleSpaceStart(w http.ResponseWriter, r *http.Request) {
	logger := log.WithGroup("server")

	var err error
	var space *model.Space

	spaceId := r.PathValue("space_id")

	user := r.Context().Value("user").(*model.User)
	db := database.GetInstance()

	// Support lookup by both ID and name
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		logger.WithError(err).Error("get space failed")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	spaceId = space.Id // Use the resolved ID for subsequent operations

	if refuseServerLost(w, r, space, user) {
		return
	}

	// Check if request should be forwarded to another node; a restricted
	// space is not sent to a node that cannot restrict it.
	if shouldForward, nodeId := service.ShouldForwardToNode(space.NodeId); shouldForward {
		if refusal := service.SpaceNodeNetRestrictionRefusal(space); refusal != "" {
			rest.WriteResponse(http.StatusConflict, w, r, ErrorResponse{Error: refusal})
			return
		}
		if err := service.ForwardToNode(w, r, nodeId); err != nil {
			service.WriteForwardError(w, r, err)
		}
		return
	}

	// Acquire lock after forwarding check
	transport := service.GetTransport()
	if transport != nil {
		unlockToken, err := transport.LockResource(spaceId)
		if err != nil {
			logger.WithError(err).Warn("space not started", "space_id", spaceId)
			writeLockError(w, r, err, "start spaces", http.StatusLocked, spaceLockHeld)
			return
		}
		defer transport.UnlockResource(spaceId, unlockToken)
	}

	// Read again: it may have been started, moved or deleted during the wait
	space, err = db.GetSpace(spaceId)
	if err != nil {
		logger.WithError(err).Error("get space failed")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	// If user doesn't have permission to manage spaces and not their space then fail
	if user.Id != space.UserId && !space.IsSharedWith(user.Id) && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	// If the space is owned by a different user then load the user
	if user.Id != space.UserId {
		user, err = db.GetUser(space.UserId)
		if err != nil {
			logger.WithError(err).Error("get user failed")
			rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
			return
		}
	}

	// If the space is already running or changing state then fail
	if space.IsDeployed || space.IsPending || space.IsDeleting {
		rest.WriteResponse(http.StatusLocked, w, r, ErrorResponse{Error: "space cannot be started"})
		return
	}

	// Not forwarded from here, as its new server would wait for this lock
	if elsewhere, _ := service.ShouldForwardToNode(space.NodeId); elsewhere {
		rest.WriteResponse(http.StatusConflict, w, r, ErrorResponse{Error: "the space has just moved to another server, try again"})
		return
	}

	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		logger.WithError(err).Error("get template")
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// The zone, the quota, the schedule and the address
	release, err := service.ReserveStart(user, []*model.Space{space})
	if err != nil {
		status := stackStartStatus(err)
		if status == http.StatusInternalServerError {
			logger.WithError(err).Error("check of a space's start failed", "space_id", spaceId)
		}
		rest.WriteResponse(status, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	defer release()

	spaceService := service.GetSpaceService()
	if err := spaceService.ValidateDependenciesRunning(space); err != nil {
		rest.WriteResponse(http.StatusLocked, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if err := service.GetContainerService().StartSpace(space, template, user); err != nil {
		rest.WriteResponse(stackStartStatus(err), w, r, ErrorResponse{Error: err.Error()})
		return
	}

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventSpaceStart,
		fmt.Sprintf("Started space %s", space.Name),
		&map[string]interface{}{
			"space_id":    space.Id,
			"space_name":  space.Name,
			"template":    template.Name,
			"template_id": space.TemplateId,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleSpaceStop(w http.ResponseWriter, r *http.Request) {
	var err error
	var space *model.Space

	user := r.Context().Value("user").(*model.User)
	spaceId := r.PathValue("space_id")

	db := database.GetInstance()
	cfg := config.GetServerConfig()

	// Support lookup by both ID and name
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		log.WithError(err).Error("HandleSpaceStop:")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	spaceId = space.Id // Use the resolved ID for subsequent operations

	// If user doesn't have permission to manage spaces and not their space then fail
	if user.Id != space.UserId && !space.IsSharedWith(user.Id) && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	// Check if request should be forwarded to another node
	if shouldForward, nodeId := service.ShouldForwardToNode(space.NodeId); shouldForward {
		if service.NodeOffline(nodeId) {
			if err := spaceutil.MarkSpaceStopped(space); err != nil {
				log.WithError(err).Error("HandleSpaceStop: failed to mark offline-hosted space as stopped")
				rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if err := service.ForwardToNode(w, r, nodeId); err != nil {
			// The node is alive, so the space may well be running
			service.WriteForwardError(w, r, err)
		}
		return
	}

	// If the space is not running or changing state then fail
	if (!space.IsDeployed && !space.IsPending) || space.IsDeleting {
		rest.WriteResponse(http.StatusLocked, w, r, ErrorResponse{Error: "space cannot be stopped"})
		return
	}

	// If the space isn't on this server then fail
	if space.Zone != "" && space.Zone != cfg.Zone {
		rest.WriteResponse(http.StatusNotAcceptable, w, r, ErrorResponse{Error: "space not on this server"})
		return
	}

	err = service.GetContainerService().StopSpace(space)
	if err != nil {
		log.WithError(err).Error("HandleSpaceStop:")
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventSpaceStop,
		fmt.Sprintf("Stopped space %s", space.Name),
		&map[string]interface{}{
			"space_id":    space.Id,
			"space_name":  space.Name,
			"template":    auditTemplateName(db, space),
			"template_id": space.TemplateId,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleSpaceRestart(w http.ResponseWriter, r *http.Request) {
	var err error
	var space *model.Space

	user := r.Context().Value("user").(*model.User)
	spaceId := r.PathValue("space_id")

	db := database.GetInstance()
	cfg := config.GetServerConfig()

	// Support lookup by both ID and name
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		log.WithError(err).Error("HandleSpaceRestart")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	spaceId = space.Id // Use the resolved ID for subsequent operations

	if refuseServerLost(w, r, space, user) {
		return
	}

	// Check if request should be forwarded to another node; a restricted
	// space is not sent to a node that cannot restrict it.
	if shouldForward, nodeId := service.ShouldForwardToNode(space.NodeId); shouldForward {
		if refusal := service.SpaceNodeNetRestrictionRefusal(space); refusal != "" {
			rest.WriteResponse(http.StatusConflict, w, r, ErrorResponse{Error: refusal})
			return
		}
		if err := service.ForwardToNode(w, r, nodeId); err != nil {
			service.WriteForwardError(w, r, err)
		}
		return
	}

	// If user doesn't have permission to manage spaces and not their space then fail
	if user.Id != space.UserId && !space.IsSharedWith(user.Id) && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	// If the space is not running or changing state then fail
	if (!space.IsDeployed && !space.IsPending) || space.IsDeleting {
		rest.WriteResponse(http.StatusLocked, w, r, ErrorResponse{Error: "space cannot be restarted"})
		return
	}

	// If the space isn't on this server then fail
	if space.Zone != "" && space.Zone != cfg.Zone {
		rest.WriteResponse(http.StatusNotAcceptable, w, r, ErrorResponse{Error: "space not on this server"})
		return
	}

	err = service.GetContainerService().RestartSpace(space)
	if err != nil {
		// A refused start is refused before the space is stopped: it keeps
		// running and wasn't restarted.
		status := stackStartStatus(err)
		if status == http.StatusInternalServerError {
			log.WithError(err).Error("HandleSpaceRestart:")
		}
		rest.WriteResponse(status, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventSpaceRestart,
		fmt.Sprintf("Restarted space %s", space.Name),
		&map[string]interface{}{
			"space_id":    space.Id,
			"space_name":  space.Name,
			"template":    auditTemplateName(db, space),
			"template_id": space.TemplateId,
		},
	)

	w.WriteHeader(http.StatusOK)
}

// isSpaceRenameBlocked reports whether renaming the space is blocked because it
// remains part of a stack. A stacked space has a structural name (prefix-key)
// used for inter-container hostnames and template references, so it can't be
// renamed in place. Clearing the stack name detaches the space and frees the name.
func isSpaceRenameBlocked(existing *model.Space, request *apiclient.SpaceRequest) bool {
	return existing.StackPrefix != "" && request.Stack != "" && request.Name != existing.Name
}

// resolvedStackPrefix returns the prefix to persist for a space update. The
// prefix is server-managed: preserved while the space stays in a stack, and
// cleared when the stack name is removed (detaching the space).
func resolvedStackPrefix(existing *model.Space, request *apiclient.SpaceRequest) string {
	if request.Stack == "" {
		return ""
	}
	return existing.StackPrefix
}

func HandleUpdateSpace(w http.ResponseWriter, r *http.Request) {
	var user *model.User = nil
	spaceId := r.PathValue("space_id")

	if r.Context().Value("user") != nil {
		user = r.Context().Value("user").(*model.User)
	}

	db := database.GetInstance()
	// Support lookup by both ID and name
	var space *model.Space
	var err error
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		log.WithError(err).Error("HandleUpdateSpace:")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}
	spaceId = space.Id // Use the resolved ID for subsequent operations

	spaceService := service.GetSpaceService()
	request := apiclient.SpaceRequest{}
	err = rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		log.WithError(err).Error("HandleUpdateSpace:")
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// A space's template is fixed when it is created. A blank template_id
	// means unchanged (the stack deploy sends none); any other must be the
	// space's own. UpdateSpace refuses it too, for every caller.
	if request.TemplateId != "" && request.TemplateId != space.TemplateId {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: service.SpaceTemplateFixedMessage})
		return
	}

	// Remove any blank alt names, any that match the primary name, and any duplicates
	request.AltNames = removeBlankAndDuplicates(request.AltNames, request.Name)

	// A startup script already set may stay, so that the space can still be
	// edited; it is checked again before it runs.
	if request.StartupScriptId != space.StartupScriptId {
		owner := spaceOwner(space)
		if owner == nil {
			owner = user
		}
		if err := checkStartupScript(request.StartupScriptId, owner, user); err != nil {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: err.Error()})
			return
		}
	}

	// Convert custom fields
	var customFields []model.SpaceCustomField
	for _, field := range request.CustomFields {
		customFields = append(customFields, model.SpaceCustomField{
			Name:  field.Name,
			Value: field.Value,
		})
	}
	// CreateSpace and UpdateSpace refuse this too; checked here before
	// anything else is looked up.
	if err := service.CustomFieldsTooLarge(customFields); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Spaces that belong to a stack have structural names (prefix-key) used for
	// inter-container hostnames and template references. Prevent renaming while
	// the space remains in a stack. Clearing the stack name detaches the space
	// (clearing its prefix) and frees the name for editing.
	if isSpaceRenameBlocked(space, &request) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "cannot rename a space that belongs to a stack; remove it from the stack first"})
		return
	}

	// Update the space with request data; its template stays as it is.
	space.Name = request.Name
	space.Description = request.Description
	space.Shell = request.Shell
	space.AltNames = request.AltNames
	space.IconURL = request.IconURL
	// Captured before the overwrite: option validation skips fields whose
	// value is unchanged, so an edit is never blocked by an option list
	// that has moved on since the value was set.
	previousCustomFields := space.CustomFields
	space.CustomFields = customFields
	space.StartupScriptId = request.StartupScriptId
	space.DependsOn = request.DependsOn
	space.Stack = request.Stack
	// The prefix is server-managed: preserved while the space stays in a stack,
	// cleared when the stack name is removed (detaching the space).
	space.StackPrefix = resolvedStackPrefix(space, &request)

	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "template not found"})
		return
	}

	// A KVM space's IP is applied to the VM by cloud-init at boot, so it
	// can be set or changed while the space is stopped (stacks and pools
	// create VMs without one) but not while it runs. A blank IP in the
	// request leaves the stored value untouched — the stack deploy sends
	// none when wiring dependencies. Other platforms carry no IP.
	newIP := strings.TrimSpace(request.IPAddress)
	if template.IsKvmNat() && newIP != "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "NAT virtual machines do not use IP addresses"})
		return
	}
	if template.IsKvmNoNetwork() && newIP != "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "restricted virtual machines have no network device and no IP address"})
		return
	}
	if template.IsKvmBridged() {
		if newIP != "" && newIP != space.IPAddress {
			if space.IsDeployed || space.IsPending || space.IsDeleting {
				rest.WriteResponse(http.StatusLocked, w, r, ErrorResponse{Error: "stop the virtual machine before changing its IP address — the new address is applied at boot"})
				return
			}
			if err := service.ValidateKvmSpaceAddress(template, newIP, space.Id); err != nil {
				rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
				return
			}
			space.IPAddress = newIP
		}
	} else if newIP != "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "a space's IP address cannot be set for this template"})
		return
	} else {
		space.IPAddress = ""
	}

	// Required fields cannot be left blank on edit either.
	if missing := model.MissingRequiredCustomFields(template, customFields); len(missing) > 0 {
		missing = describeMissingRequired(r.Context(), user, template, missing, pluginFieldOptionKeys)
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "missing required custom field(s): " + strings.Join(missing, ", ")})
		return
	}

	// Select and autocomplete values must be one of the field's options;
	// values carried over unchanged from the stored space are not
	// re-validated.
	previousValues := make(map[string]string, len(previousCustomFields))
	for _, field := range previousCustomFields {
		previousValues[field.Name] = field.Value
	}
	if invalid, err := invalidCustomFieldOptions(r.Context(), user, template, customFields, previousValues, pluginFieldOptionKeys); err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	} else if len(invalid) > 0 {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "invalid value for custom field(s): " + strings.Join(invalid, ", ")})
		return
	}

	nodeChanged := false
	var cleanupSpace *model.Space

	// With its server offline or gone, a space may be moved whatever the
	// template and its record say, but only to a server that is named: what
	// was on its volumes stays behind.
	serverLost := template.IsNodeRuntime() && request.SelectedNodeId != "" && !space.IsDeleting && service.SpaceServerLost(space)

	if serverLost && request.SelectedNodeId != space.NodeId {
		// Only knot may be down there, with the space still in use
		left := *space
		if err := agent_server.LeaveLostServer(r.Context(), &left); err != nil {
			service.WriteForwardError(w, r, err)
			return
		}
		// That may have taken a few seconds
		if serverLost = service.SpaceServerLost(space); serverLost {
			*space = left
		}
	}

	if template.IsLocalContainer() || serverLost {
		canChangeNode := serverLost || space.TemplateHash == "" ||
			(template.AllowNodeMigration && !space.IsDeployed && !space.IsPending)
		previousNodeId := space.NodeId
		if request.SelectedNodeId != space.NodeId {
			if !canChangeNode {
				rest.WriteResponse(http.StatusLocked, w, r, ErrorResponse{Error: "space node cannot be changed for this space"})
				return
			}
			nodeId, err := service.SelectNodeForSpace(template, request.SelectedNodeId)
			if err != nil {
				rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
				return
			}
			space.NodeId = nodeId
			nodeChanged = previousNodeId != nodeId
			if nodeChanged && !serverLost && (space.ContainerId != "" || len(space.VolumeData) > 0) {
				cleanupSpace = &model.Space{
					Id:          space.Id,
					UserId:      space.UserId,
					TemplateId:  space.TemplateId,
					Name:        space.Name,
					NodeId:      previousNodeId,
					ContainerId: space.ContainerId,
					VolumeData:  make(model.VolumeDataMap),
				}
				for volumeName, volume := range space.VolumeData {
					cleanupSpace.VolumeData[volumeName] = volume
				}
				space.ContainerId = ""
				if elsewhere, _ := service.ShouldForwardToNode(previousNodeId); !elsewhere {
					container.MarkShared(space.VolumeData)
				}
				space.VolumeData = space.VolumeData.Moved()
			}
		}
	}

	// A restricted template must not be left pinned to a node that cannot
	// restrict it, e.g. after moving the space to another node.
	if template.IsNodeRuntime() {
		if refusal := service.NodeNetRestrictionRefusal(template, space.NodeId); refusal != "" {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: refusal})
			return
		}
	}

	err = spaceService.UpdateSpace(space, user)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventSpaceUpdate,
		fmt.Sprintf("Updated space %s", space.Name),
		&map[string]interface{}{
			"space_id":    space.Id,
			"space_name":  space.Name,
			"template":    auditTemplateName(db, space),
			"template_id": space.TemplateId,
		},
	)

	if cleanupSpace != nil && template.IsLocalContainer() {
		if shouldForward, _ := service.ShouldForwardToNode(cleanupSpace.NodeId); !shouldForward {
			service.GetTransport().EnqueueSpaceCleanup(cleanupSpace)
		}
	}

	// API-specific logic for updating shell on deployed spaces
	template, templateErr := db.GetTemplate(space.TemplateId)
	if templateErr == nil && template != nil && (space.IsDeployed || template.IsManual()) {
		// Get the agent state
		agentState := agent_server.GetSession(space.Id)
		if agentState != nil && agentState.SSHPort > 0 {
			agentState.SendUpdateShell(space.Shell)
		}
	}

	w.WriteHeader(http.StatusOK)
}

func HandleSetSpaceCustomField(w http.ResponseWriter, r *http.Request) {
	var user *model.User = nil
	spaceId := r.PathValue("space_id")

	if r.Context().Value("user") != nil {
		user = r.Context().Value("user").(*model.User)
	}

	request := apiclient.SetCustomFieldRequest{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		log.WithError(err).Error("HandleSetSpaceCustomField:")
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Support lookup by both ID and name
	db := database.GetInstance()
	var space *model.Space
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		log.WithError(err).Error("HandleSetSpaceCustomField:")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}
	spaceId = space.Id // Use the resolved ID for subsequent operations

	// A restricted space updates only the fields its template lists.
	if res := api_utils.RequestRestrictions(r); res != nil && !res.FieldListed(request.Name) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: fmt.Sprintf("this space is restricted: custom field %q is not one it may update", request.Name)})
		return
	}

	spaceService := service.GetSpaceService()
	err = spaceService.SetSpaceCustomField(spaceId, request.Name, request.Value, user)
	if err != nil {
		log.WithError(err).Error("HandleSetSpaceCustomField:")
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Use the space we already looked up for audit logging
	spaceName := space.Name

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventSpaceUpdate,
		fmt.Sprintf("Set custom field '%s' on space %s", request.Name, spaceName),
		&map[string]interface{}{
			"space_id":    spaceId,
			"space_name":  spaceName,
			"field_name":  request.Name,
			"template":    auditTemplateName(db, space),
			"template_id": space.TemplateId,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleGetSpaceCustomField(w http.ResponseWriter, r *http.Request) {
	var user *model.User = nil
	spaceId := r.PathValue("space_id")
	fieldName := r.PathValue("field_name")

	if fieldName == "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Field name is required"})
		return
	}

	if r.Context().Value("user") != nil {
		user = r.Context().Value("user").(*model.User)
	}

	// Support lookup by both ID and name
	db := database.GetInstance()
	var space *model.Space
	var err error
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		log.WithError(err).Error("HandleGetSpaceCustomField:")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}
	spaceId = space.Id // Use the resolved ID for subsequent operations

	spaceService := service.GetSpaceService()
	value, err := spaceService.GetSpaceCustomField(spaceId, fieldName, user)
	if err != nil {
		log.WithError(err).Error("HandleGetSpaceCustomField:")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	rest.WriteResponse(http.StatusOK, w, r, apiclient.GetCustomFieldResponse{
		Name:  fieldName,
		Value: value,
	})
}

func HandleSpaceStopUsersSpaces(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	userId := r.PathValue("user_id")

	db := database.GetInstance()

	// Support lookup by both ID and username
	var targetUser *model.User
	var err error
	if validate.UUID(userId) {
		targetUser, err = db.GetUser(userId)
	} else {
		targetUser, err = db.GetUserByUsername(userId)
	}
	if err != nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "User not found"})
		return
	}
	userId = targetUser.Id // Use the resolved ID for subsequent operations

	// If the user isn't self then check permissions
	if user.Id != userId && !user.HasPermission(model.PermissionManageUsers) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "Cannot stop spaces for another user"})
		return
	}

	// Stop all spaces
	spaces, err := db.GetSpacesForUser(userId)
	if err != nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	cfg := config.GetServerConfig()
	for _, space := range spaces {
		// We skip spaces that have been shared with the user
		if space.UserId == userId && space.IsDeployed && (space.Zone == "" || space.Zone == cfg.Zone) {
			if err := service.GetContainerService().StopSpace(space); err != nil {
				rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
				return
			}
			audit.LogWithRequest(r,
				user.Username,
				model.AuditActorTypeUser,
				model.AuditEventSpaceStop,
				fmt.Sprintf("Stopped space %s", space.Name),
				&map[string]interface{}{
					"space_id":       space.Id,
					"space_name":     space.Name,
					"template":       auditTemplateName(db, space),
					"template_id":    space.TemplateId,
					"target_user_id": targetUser.Id,
				},
			)
		}
	}

	w.WriteHeader(http.StatusOK)
}

func HandleGetSpace(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	spaceId := r.PathValue("space_id")

	// Support lookup by both ID and name
	var space *model.Space
	var err error
	db := database.GetInstance()

	if validate.UUID(spaceId) {
		// Lookup by ID
		space, err = db.GetSpace(spaceId)
	} else {
		// Lookup by name
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}

	if err != nil || space == nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	// A deleted space is gone: the record lingers (renamed to its id) so
	// gossip can propagate the deletion and references stay intact, but the
	// API must not hand it back. Spaces still on the deletion path
	// (is_deleting, state transitions) remain visible.
	if space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	// Now use GetSpaceDetails with the resolved ID
	data, err := api_utils.GetSpaceDetails(space.Id, user)
	if err != nil {
		if err.Error() == "Space not found: sql: no rows in result set" {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Space not found"})
		} else if err.Error() == "No permission to access this space" {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		} else {
			rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		}
		return
	}

	rest.WriteResponse(http.StatusOK, w, r, data)
}

// transferRefusal says why a user can't transfer a space to another as it is now, with
// the status to answer; 0 if they can.
func transferRefusal(space *model.Space, user *model.User, targetUserId string) (int, string) {
	// The route asks for the transfer permission; another user's space also
	// needs the manage permission, else 404
	if space.IsDeleted || (space.UserId != user.Id && !user.HasPermission(model.PermissionManageSpaces)) {
		return http.StatusNotFound, "space not found"
	}

	// If space isn't on this server then fail
	if space.Zone != "" && space.Zone != config.GetServerConfig().Zone {
		return http.StatusNotAcceptable, "space not on this server"
	}

	// It is its pool's, whose owner's units it runs on
	if space.PoolId != "" {
		return http.StatusConflict, "the space belongs to a pool, so it cannot be transferred"
	}

	// If the space is running or changing state then fail
	if space.IsDeployed || space.IsPending || space.IsDeleting {
		return http.StatusLocked, "space cannot be transferred at this time"
	}

	// If the user is transferring to themselves then fail
	if space.UserId == targetUserId {
		return http.StatusBadRequest, "cannot transfer to yourself"
	}
	return 0, ""
}

func HandleSpaceTransfer(w http.ResponseWriter, r *http.Request) {
	var err error
	var space *model.Space

	user := r.Context().Value("user").(*model.User)
	spaceId := r.PathValue("space_id")

	request := apiclient.SpaceTransferRequest{}
	err = rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		log.WithError(err).Error("HandleSpaceTransfer:")
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if request.UserId == "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "user_id is required"})
		return
	}

	db := database.GetInstance()

	// Resolve user_id to UUID (supports UUID, username, or email)
	targetUserId, err := resolveSpaceShareUserID(db, request.UserId)
	if err != nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Support lookup by both ID and name
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		log.WithError(err).Error("HandleSpaceTransfer:")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	spaceId = space.Id // Use the resolved ID for subsequent operations

	refused := func() bool {
		status, reason := transferRefusal(space, user, targetUserId)
		if status != 0 {
			rest.WriteResponse(status, w, r, ErrorResponse{Error: reason})
		}
		return status != 0
	}
	if refused() {
		return
	}

	// Not while the space is being started
	if transport := service.GetTransport(); transport != nil {
		unlockToken, err := transport.LockResource(spaceId)
		if err != nil {
			writeLockError(w, r, err, "transfer spaces", http.StatusLocked, spaceLockHeld)
			return
		}
		defer transport.UnlockResource(spaceId, unlockToken)
	}

	// Read again: it may have been started, moved or deleted during the wait
	if space, err = db.GetSpace(spaceId); err != nil {
		log.WithError(err).Error("HandleSpaceTransfer:")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if refused() {
		return
	}

	// Load the new user
	newUser, err := db.GetUser(targetUserId)
	if err != nil {
		log.WithError(err).Error("HandleSpaceTransfer:")
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// If user not found or not active then fail
	if newUser == nil || !newUser.Active || newUser.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
		return
	}

	// Check the user has space for the transfer
	userQuota, err := database.GetUserQuota(newUser)
	if err != nil {
		log.WithError(err).Error("HandleSpaceTransfer:")
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	userUsage, err := database.GetUserUsage(newUser.Id, "")
	if err != nil {
		log.WithError(err).Error("HandleSpaceTransfer:")
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if userQuota.MaxSpaces > 0 && uint32(userUsage.NumberSpaces) >= userQuota.MaxSpaces {
		rest.WriteResponse(http.StatusInsufficientStorage, w, r, ErrorResponse{Error: "space quota exceeded"})
		return
	}

	// Load the template
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		log.WithError(err).Error("HandleSpaceTransfer:")
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// A KVM space's OS user and network identity are baked into the VM's
	// disk by cloud-init; ownership transfer would leave the previous
	// owner's account inside the machine. Sharing remains available.
	if template.IsKvm() {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "KVM spaces cannot be transferred"})
		return
	}

	// Check the storage quota
	if userQuota.StorageUnits > 0 && userUsage.StorageUnits+template.StorageUnits > userQuota.StorageUnits {
		rest.WriteResponse(http.StatusInsufficientStorage, w, r, ErrorResponse{Error: "storage unit quota exceeded"})
		return
	}

	// If template has groups then check the user is in one or is an admin
	if len(template.Groups) > 0 && !newUser.IsAdmin() {
		if !newUser.HasAnyGroup(&template.Groups) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "user does not have permission to use the space template"})
			return
		}
	}

	// If the volume spec references user.username or user.email then fail
	if strings.Contains(template.Volumes, "user.username") || strings.Contains(template.Volumes, "user.email") {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "template volume spec cannot reference user.username or user.email"})
		return
	}

	// Test if the target user already has a space with the same name
	name := space.Name
	attempt := 1
	for {
		existing, err := db.GetSpaceByName(targetUserId, name)
		if err == nil && existing != nil {
			name = fmt.Sprintf("%s-%d", space.Name, attempt)
			attempt++

			// If we've had 10 attempts then fail
			if attempt > 10 {
				rest.WriteResponse(http.StatusConflict, w, r, ErrorResponse{Error: "user already has a space with the same name"})
				return
			}

			continue
		}

		// Move the space, with the volumes it has
		oldUserId := space.UserId
		moved := *space
		moved.Name = name
		moved.UserId = targetUserId
		if moved.VolumeData, err = service.RenamedVolumeData(space, &moved); err != nil {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
			return
		}
		space = &moved
		space.DependsOn = []string{}
		space.UpdatedAt = hlc.Now()
		err = db.SaveSpace(space, []string{"Name", "UserId", "DependsOn", "VolumeData", "UpdatedAt"})
		if err != nil {
			log.WithError(err).Error("HandleSpaceTransfer:")
			rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
			return
		}

		if err := service.GetSpaceService().RemoveDependencyReferences(space.Id, oldUserId); err != nil {
			log.WithError(err).Error("HandleSpaceTransfer: remove dependency references")
			rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
			return
		}

		service.GetTransport().GossipSpace(space)
		spaceconn.SpaceChanged(space.Id)

		// Publish SSE event with both old and new user IDs
		sse.PublishSpaceChangedWithShares(space.Id, space.UserId, nil, []string{user.Id})

		audit.LogWithRequest(r,
			user.Username,
			model.AuditActorTypeUser,
			model.AuditEventSpaceTransfer,
			fmt.Sprintf("Transfer space %s to user %s", space.Name, request.UserId),
			&map[string]interface{}{
				"space_id":   space.Id,
				"space_name": space.Name,
				"user_id":    request.UserId,
			},
		)

		break
	}

	w.WriteHeader(http.StatusOK)
}

func HandleSpaceAddShare(w http.ResponseWriter, r *http.Request) {
	var err error
	var space *model.Space

	user := r.Context().Value("user").(*model.User)
	spaceId := r.PathValue("space_id")

	if !config.GetServerConfig().LeafNode && !user.HasPermission(model.PermissionShareSpaces) && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to share spaces"})
		return
	}

	request := apiclient.SpaceShareUpdateRequest{}
	err = rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		log.WithError(err).Error("HandleSpaceAddShare:")
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if len(request.Shares) == 0 {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "at least one share is required"})
		return
	}

	db := database.GetInstance()

	// Resolve user_id to UUID (supports UUID, username, or email)
	requestedUserId := request.Shares[0]
	targetUserId, err := resolveSpaceShareUserID(db, requestedUserId)
	if err != nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Support lookup by both ID and name
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		log.WithError(err).Error("HandleSpaceAddShare:")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}
	spaceId = space.Id // Use the resolved ID for subsequent operations

	// If user doesn't own the space and doesn't have manage permission then 404
	if space.UserId != user.Id && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	// If space isn't on this server then fail
	cfg := config.GetServerConfig()
	if space.Zone != "" && space.Zone != cfg.Zone {
		rest.WriteResponse(http.StatusNotAcceptable, w, r, ErrorResponse{Error: "space not on this server"})
		return
	}

	// If the space is deleting or changing state then fail
	if space.IsDeleting {
		rest.WriteResponse(http.StatusLocked, w, r, ErrorResponse{Error: "space cannot be shared at this time"})
		return
	}

	// If the user is sharing with themselves then fail
	if space.UserId == targetUserId {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "cannot share with yourself"})
		return
	}

	// Load the new user
	newUser, err := db.GetUser(targetUserId)
	if err != nil {
		log.WithError(err).Error("HandleSpaceAddShare:")
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// If user not found or not active then fail
	if newUser == nil || !newUser.Active {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
		return
	}

	// Share the space
	space.SetSingleShare(newUser.Id)
	space.UpdatedAt = hlc.Now()
	err = db.SaveSpace(space, []string{"Shares", "SharedWithUserId", "UpdatedAt"})
	if err != nil {
		log.WithError(err).Error("HandleSpaceAddShare:")
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipSpace(space)
	service.GetUserService().UpdateSpaceSSHKeys(space, user)

	// Publish SSE event for both owner and shared user
	sse.PublishSpaceChangedWithShares(space.Id, space.UserId, space.SharedUserIds(), nil)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventSpaceShare,
		fmt.Sprintf("Shared space %s to user %s", space.Name, requestedUserId),
		&map[string]interface{}{
			"space_id":   space.Id,
			"space_name": space.Name,
			"user_id":    requestedUserId,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleSpaceRemoveShare(w http.ResponseWriter, r *http.Request) {
	var err error
	var space *model.Space

	user := r.Context().Value("user").(*model.User)
	spaceId := r.PathValue("space_id")
	targetUserId := r.URL.Query().Get("user_id")

	db := database.GetInstance()

	// Support lookup by both ID and name
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil {
		log.WithError(err).Error("HandleSpaceRemoveShare:")
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}
	spaceId = space.Id // Use the resolved ID for subsequent operations

	// If user doesn't own the space, space not shared with the user, and user doesn't have manage permission then 404
	if space.UserId != user.Id && !space.IsSharedWith(user.Id) && !user.HasPermission(model.PermissionManageSpaces) {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "space not found"})
		return
	}

	// If space isn't on this server then fail
	cfg := config.GetServerConfig()
	if space.Zone != "" && space.Zone != cfg.Zone {
		rest.WriteResponse(http.StatusNotAcceptable, w, r, ErrorResponse{Error: "space not on this server"})
		return
	}

	if len(space.SharedUserIds()) == 0 {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "space is not shared"})
		return
	}

	previousSharedUserIds := space.SharedUserIds()
	if targetUserId == "" {
		if space.UserId == user.Id {
			space.SetSingleShare("")
		} else {
			targetUserId = user.Id
		}
	}
	if targetUserId != "" {
		if space.UserId != user.Id && targetUserId != user.Id {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "cannot remove another user's share"})
			return
		}
		if targetUserId != user.Id {
			targetUserId, err = resolveSpaceShareUserID(db, targetUserId)
			if err != nil {
				rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
				return
			}
		}
		if !space.IsSharedWith(targetUserId) {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "share not found"})
			return
		}
		remainingShares := make([]string, 0, len(space.Shares))
		for _, shareUserId := range space.SharedUserIds() {
			if shareUserId != targetUserId {
				remainingShares = append(remainingShares, shareUserId)
			}
		}
		space.Shares = remainingShares
		space.SharedWithUserId = ""
		space.NormalizeShares()
	}

	space.UpdatedAt = hlc.Now()
	err = db.SaveSpace(space, []string{"Shares", "SharedWithUserId", "UpdatedAt"})
	if err != nil {
		log.WithError(err).Error("HandleSpaceRemoveShare:")
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipSpace(space)
	service.GetUserService().UpdateSpaceSSHKeys(space, user)

	sse.PublishSpaceChangedWithShares(space.Id, space.UserId, space.SharedUserIds(), previousSharedUserIds)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventSpaceStopShare,
		fmt.Sprintf("Stop space share %s", space.Name),
		&map[string]interface{}{
			"space_id":   space.Id,
			"space_name": space.Name,
		},
	)

	w.WriteHeader(http.StatusOK)
}

var ( // variables for the tests
	stackStartTimeout = 120 * time.Second
	stackPollInterval = 2 * time.Second
)

func resolveStackRequest(w http.ResponseWriter, r *http.Request) (*model.User, string, error) {
	stackName := r.PathValue("stack_name")
	if stackName == "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "stack_name is required"})
		return nil, "", fmt.Errorf("missing stack_name")
	}
	user := r.Context().Value("user").(*model.User)
	if userId := r.URL.Query().Get("user_id"); userId != "" {
		if !user.HasPermission(model.PermissionManageSpaces) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "no permission to manage spaces for other users"})
			return nil, "", fmt.Errorf("forbidden")
		}
		db := database.GetInstance()
		targetUser, err := db.GetUser(userId)
		if err != nil || targetUser == nil {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
			return nil, "", fmt.Errorf("user not found")
		}
		user = targetUser
	}
	return user, stackName, nil
}

// stackSpaces returns the user's own spaces in the stack. Spaces shared with
// them belong to their owner's stack, even one of the same name.
func stackSpaces(stackName, userId string) ([]*model.Space, error) {
	db := database.GetInstance()
	all, err := db.GetSpacesForUser(userId)
	if err != nil {
		return nil, fmt.Errorf("failed to load spaces: %w", err)
	}
	var result []*model.Space
	for _, s := range all {
		if !s.IsDeleted && s.UserId == userId && s.Stack == stackName {
			result = append(result, s)
		}
	}
	return result, nil
}

// stackLockRefusal words why a space of a stack could not be locked.
func stackLockRefusal(space *model.Space, err error) error {
	return service.LockRefusal(err, "start spaces", fmt.Sprintf("space %q is being started or changed by something else, try again shortly", space.Name))
}

// reserveStackStart refuses what is known beforehand to keep a space of a stack
// from starting, so that a start leaves nothing half started, and a restart, for
// which every space starts, stops nothing that it then can't start. Until release is
// called the owner's quota has their units taken: see service.ReserveStart.
func reserveStackStart(spaces []*model.Space, user *model.User, restart bool) (release func(), err error) {
	if err := checkStackStartRestrictions(spaces, !restart); err != nil {
		return nil, err
	}
	started := make(map[string]bool)
	var toStart []*model.Space // the quota counts what runs too, which is held to nothing else
	for _, space := range spaces {
		// One that is being stopped is started once it has
		if restart || !space.IsDeployed || space.IsPending {
			toStart = append(toStart, space)
		}
		if !restart && (space.IsDeployed || (space.IsPending && !service.SpaceServerLost(space))) {
			started[space.Id] = true
		} else if _, err := checkStackSpace(space); err != nil {
			return nil, err
		}
	}
	for len(started) < len(spaces) {
		tier, err := nextStackTier(spaces, started, nil)
		if err != nil {
			return nil, err
		}
		if len(tier) == 0 {
			return nil, stackOrderError(spaces[0].Stack)
		}
		for _, s := range tier {
			started[s.Id] = true
		}
	}
	release, err = service.ReserveStart(user, toStart)
	var rule *service.StartRuleError
	if errors.As(err, &rule) && rule.Space != "" {
		return nil, fmt.Errorf("space %q cannot be started: %w", rule.Space, err)
	}
	return release, err
}

// checkStackLocks refuses when a space of the stack can't be locked, as a start
// of it would.
func checkStackLocks(spaces []*model.Space) error {
	transport := service.GetTransport()
	if transport == nil {
		return nil
	}
	for _, space := range spaces {
		unlockToken, err := transport.LockResource(space.Id)
		if err != nil {
			return stackLockRefusal(space, err)
		}
		transport.UnlockResource(space.Id, unlockToken)
	}
	return nil
}

// checkStackSpace refuses to start a space of a stack for what is known before
// it is tried, and returns its template.
func checkStackSpace(space *model.Space) (*model.Template, error) {
	if space.IsDeleted || space.IsDeleting {
		return nil, fmt.Errorf("space %q has been deleted", space.Name)
	}
	tmpl, err := database.GetInstance().GetTemplate(space.TemplateId)
	if err != nil {
		return nil, fmt.Errorf("template not found for space %q: %w", space.Name, err)
	}
	if service.SpaceServerLost(space) {
		return nil, fmt.Errorf("failed to start space %q: %w", space.Name, service.SpaceServerLostError(space.NodeId))
	}
	return tmpl, nil
}

// startStackSpace starts a space of a stack as it is by now, which may be a
// while after the stack was read, unless something else has started it.
func startStackSpace(space *model.Space, user *model.User) error {
	if transport := service.GetTransport(); transport != nil {
		unlockToken, err := transport.LockResource(space.Id)
		if err != nil {
			return stackLockRefusal(space, err)
		}
		defer transport.UnlockResource(space.Id, unlockToken)
	}

	db := database.GetInstance()
	now, err := db.GetSpace(space.Id)
	if err != nil {
		return fmt.Errorf("failed to refresh space %q: %w", space.Name, err)
	}
	if err := service.CheckStartOwnedBy(now, user.Id); err != nil {
		return fmt.Errorf("space %q cannot be started: %w", space.Name, err)
	}
	if !now.IsDeleted && !now.IsDeleting && (now.IsDeployed || (now.IsPending && !service.SpaceServerLost(now))) {
		return nil
	}

	tmpl, err := checkStackSpace(now)
	if err != nil {
		return err
	}
	if err := service.GetContainerService().StartSpace(now, tmpl, user); err != nil {
		return fmt.Errorf("failed to start space %q: %w", space.Name, err)
	}
	return nil
}

func startStackTier(tier []*model.Space, user *model.User) error {
	db := database.GetInstance()
	type result struct {
		name string
		err  error
	}
	results := make(chan result, len(tier))
	for _, s := range tier {
		go func(space *model.Space) {
			if err := startStackSpace(space, user); err != nil {
				results <- result{space.Name, err}
				return
			}
			deadline := time.Now().Add(stackStartTimeout)
			for time.Now().Before(deadline) {
				time.Sleep(stackPollInterval)
				fresh, err := db.GetSpace(space.Id)
				if err != nil {
					results <- result{space.Name, fmt.Errorf("error polling space %q: %w", space.Name, err)}
					return
				}
				if fresh.IsDeployed {
					results <- result{space.Name, nil}
					return
				}
				if !fresh.IsPending && !fresh.IsDeployed {
					results <- result{space.Name, fmt.Errorf("space %q failed to start", space.Name)}
					return
				}
			}
			results <- result{space.Name, fmt.Errorf("timed out waiting for space %q to start", space.Name)}
		}(s)
	}
	for range tier {
		r := <-results
		if r.err != nil {
			return r.err
		}
	}
	return nil
}

// checkStackStartRestrictions refuses, naming the space, when any of the
// spaces would have its start refused (service.CheckStartRestrictions), so
// a stack start or restart refuses before starting or stopping any of them
// rather than leaving part of the stack stopped. With onlyStopped, spaces
// already running are skipped: a start leaves them be.
func checkStackStartRestrictions(spaces []*model.Space, onlyStopped bool) error {
	db := database.GetInstance()
	for _, space := range spaces {
		if onlyStopped && space.IsDeployed {
			continue
		}
		template, err := db.GetTemplate(space.TemplateId)
		if err != nil || template == nil {
			continue // left to the start, which reports it
		}
		owner, err := db.GetUser(space.UserId)
		if err != nil {
			owner = nil
		}
		if err := service.CheckStartRestrictions(space, template, owner); err != nil {
			return &service.StartRefusedError{Reason: fmt.Sprintf("space %q cannot be started: %v", space.Name, err)}
		}
	}
	return nil
}

// nextStackTier returns the spaces of a stack that can start now that those in
// started have: what they depend on runs. Those in pending are left out.
func nextStackTier(spaces []*model.Space, started, pending map[string]bool) ([]*model.Space, error) {
	db := database.GetInstance()
	inStack := make(map[string]bool, len(spaces))
	for _, s := range spaces {
		inStack[s.Id] = true
	}
	var tier []*model.Space
	for _, s := range spaces {
		if started[s.Id] || pending[s.Id] {
			continue
		}
		ready := true
		for _, depId := range s.DependsOn {
			if inStack[depId] {
				if !started[depId] {
					ready = false
					break
				}
			} else {
				dep, err := db.GetSpace(depId)
				if err != nil || dep == nil || !dep.IsDeployed {
					return nil, fmt.Errorf("external dependency %q for space %q is not running", depId, s.Name)
				}
			}
		}
		if ready {
			tier = append(tier, s)
		}
	}
	return tier, nil
}

func stackOrderError(stackName string) error {
	return fmt.Errorf("cannot resolve start order for stack %q: possible dependency cycle or unmet external dependency", stackName)
}

func startStack(stackName string, user *model.User) error {
	spaces, err := stackSpaces(stackName, user.Id)
	if err != nil {
		return err
	}
	if len(spaces) == 0 {
		return fmt.Errorf("no spaces found in stack %q", stackName)
	}
	release, err := reserveStackStart(spaces, user, false)
	if err != nil {
		return err
	}
	defer release()
	return startStackSpaces(stackName, spaces, user)
}

// startStackSpaces starts the spaces of a stack that don't run, each once those that
// it depends on do.
func startStackSpaces(stackName string, spaces []*model.Space, user *model.User) error {
	db := database.GetInstance()
	started := make(map[string]bool)
	var deadline time.Time // for what something else is starting or stopping
	for len(started) < len(spaces) {
		pending := make(map[string]bool)
		fresh := make(map[string]*model.Space, len(spaces))
		for _, s := range spaces {
			fs, err := db.GetSpace(s.Id)
			if err != nil {
				return fmt.Errorf("failed to refresh space %q: %w", s.Name, err)
			}
			fresh[s.Id] = fs
		}
		for _, s := range spaces {
			if fresh[s.Id].IsDeployed {
				started[s.Id] = true
			} else if fresh[s.Id].IsPending && !service.SpaceServerLost(fresh[s.Id]) {
				// What a lost server was doing never ends: starting it says so
				pending[s.Id] = true
			}
		}
		if len(started) == len(spaces) {
			break
		}
		tier, err := nextStackTier(spaces, started, pending)
		if err != nil {
			return err
		}
		if len(tier) == 0 {
			if len(pending) == 0 {
				return stackOrderError(stackName)
			}
			if deadline.IsZero() {
				deadline = time.Now().Add(stackStartTimeout)
			} else if time.Now().After(deadline) {
				for _, s := range spaces {
					if pending[s.Id] {
						return fmt.Errorf("timed out waiting for space %q, which something else is starting or stopping", s.Name)
					}
				}
			}
			time.Sleep(stackPollInterval)
			continue
		}
		deadline = time.Time{}
		if err := startStackTier(tier, user); err != nil {
			return err
		}
		for _, s := range tier {
			started[s.Id] = true
		}
	}
	return nil
}

func stopStack(stackName string, user *model.User) error {
	spaces, err := stackSpaces(stackName, user.Id)
	if err != nil {
		return err
	}
	if len(spaces) == 0 {
		return fmt.Errorf("no spaces found in stack %q", stackName)
	}
	var wg sync.WaitGroup
	errs := make([]error, len(spaces))
	for i, s := range spaces {
		if !s.IsDeployed && !s.IsPending {
			continue
		}
		wg.Add(1)
		go func(idx int, space *model.Space) {
			defer wg.Done()
			errs[idx] = service.GetContainerService().StopSpace(space)
		}(i, s)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func waitStackStopped(stackName string, user *model.User) error {
	spaces, err := stackSpaces(stackName, user.Id)
	if err != nil {
		return err
	}
	db := database.GetInstance()
	deadline := time.Now().Add(stackStartTimeout)
	for time.Now().Before(deadline) {
		allStopped := true
		for _, s := range spaces {
			fresh, err := db.GetSpace(s.Id)
			if err != nil {
				return fmt.Errorf("error polling space %q: %w", s.Name, err)
			}
			if fresh.IsDeployed || fresh.IsPending {
				allStopped = false
				break
			}
		}
		if allStopped {
			return nil
		}
		time.Sleep(stackPollInterval)
	}
	return fmt.Errorf("timed out waiting for stack %q to stop", stackName)
}

// HandleStackExists reports whether a stack name is already in use for the
// requesting user (i.e. there is at least one non-deleted space with that
// Stack). Used by the create-stack flows to refuse reusing an existing stack
// name, which would otherwise mix spaces from different stack instances.
func HandleStackExists(w http.ResponseWriter, r *http.Request) {
	user, stackName, err := resolveStackRequest(w, r)
	if err != nil {
		return
	}
	spaces, err := stackSpaces(stackName, user.Id)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	rest.WriteResponse(http.StatusOK, w, r, struct {
		Exists bool `json:"exists" msgpack:"exists"`
	}{
		Exists: len(spaces) > 0,
	})
}

func HandleStackStart(w http.ResponseWriter, r *http.Request) {
	user, stackName, err := resolveStackRequest(w, r)
	if err != nil {
		return
	}
	if err := startStack(stackName, user); err != nil {
		rest.WriteResponse(stackStartStatus(err), w, r, ErrorResponse{Error: err.Error()})
		return
	}
	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventStackStart,
		fmt.Sprintf("Started stack %s", stackName),
		&map[string]interface{}{
			"stack_name": stackName,
		},
	)
	w.WriteHeader(http.StatusAccepted)
}

func HandleStackStop(w http.ResponseWriter, r *http.Request) {
	user, stackName, err := resolveStackRequest(w, r)
	if err != nil {
		return
	}
	if err := stopStack(stackName, user); err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventStackStop,
		fmt.Sprintf("Stopped stack %s", stackName),
		&map[string]interface{}{
			"stack_name": stackName,
		},
	)
	w.WriteHeader(http.StatusAccepted)
}

func HandleStackRestart(w http.ResponseWriter, r *http.Request) {
	user, stackName, err := resolveStackRequest(w, r)
	if err != nil {
		return
	}
	// Every space restarts, so a start refused for any of them refuses the
	// restart before any is stopped.
	spaces, err := stackSpaces(stackName, user.Id)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	release, err := reserveStackStart(spaces, user, true)
	if err == nil {
		defer release()
		err = checkStackLocks(spaces) // last, as each lock is waited for
	}
	if err != nil {
		rest.WriteResponse(stackStartStatus(err), w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if err := stopStack(stackName, user); err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if err := waitStackStopped(stackName, user); err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if err := startStackSpaces(stackName, spaces, user); err != nil {
		rest.WriteResponse(stackStartStatus(err), w, r, ErrorResponse{Error: fmt.Sprintf("the stack was stopped, but not all of it was started again: %v", err)})
		return
	}
	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventStackRestart,
		fmt.Sprintf("Restarted stack %s", stackName),
		&map[string]interface{}{
			"stack_name": stackName,
		},
	)
	w.WriteHeader(http.StatusAccepted)
}

// stackStartStatus is the status for a failed start of a space or a stack: that of
// the rule it is refused by (service.StartRuleError), 400 for a start
// refused for what a space's template says, 423 for a space on a server that
// is offline or gone or that something else has locked, 503 when the zone can't
// give locks, 500 otherwise.
func stackStartStatus(err error) int {
	var rule *service.StartRuleError
	if errors.As(err, &rule) {
		return rule.Status
	}
	if service.LocksUnavailable(err) {
		return http.StatusServiceUnavailable
	}
	if errors.Is(err, service.ErrLockHeld) {
		return http.StatusLocked
	}
	if service.IsStartRefused(err) {
		return http.StatusBadRequest
	}
	var forward *service.NodeForwardError
	if errors.As(err, &forward) && forward.Status == http.StatusLocked {
		return http.StatusLocked
	}
	return http.StatusInternalServerError
}

// deleteStack validates that every space in the named stack is stoppable on this
// zone, then marks each as deleting and triggers the asynchronous container
// deletion. It does not return until every space has been marked.
func deleteStack(stackName string, user *model.User) error {
	spaces, err := stackSpaces(stackName, user.Id)
	if err != nil {
		return err
	}
	if len(spaces) == 0 {
		return fmt.Errorf("no spaces found in stack %q", stackName)
	}

	cfg := config.GetServerConfig()
	db := database.GetInstance()

	// Validate every space up front so we don't partially mutate a stack.
	for _, space := range spaces {
		if space.IsDeployed || space.IsPending || deleteUnderWay(space) {
			return fmt.Errorf("space %q cannot be deleted (stop the stack first)", space.Name)
		}
		if space.Zone != "" && space.Zone != cfg.Zone {
			return fmt.Errorf("space %q is in zone %q and must be deleted from that zone", space.Name, space.Zone)
		}
	}

	for _, space := range spaces {
		space.IsDeleting = true
		space.UpdatedAt = hlc.Now()
		if err := db.SaveSpace(space, []string{"IsDeleting", "UpdatedAt"}); err != nil {
			return fmt.Errorf("failed to mark space %q as deleting: %w", space.Name, err)
		}
		service.GetTransport().GossipSpace(space)
		service.GetContainerService().DeleteSpace(space)
	}
	return nil
}

func HandleStackDelete(w http.ResponseWriter, r *http.Request) {
	user, stackName, err := resolveStackRequest(w, r)
	if err != nil {
		return
	}
	if err := deleteStack(stackName, user); err != nil {
		rest.WriteResponse(http.StatusLocked, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventStackDelete,
		fmt.Sprintf("Deleted stack %s", stackName),
		&map[string]interface{}{
			"stack_name": stackName,
		},
	)
	w.WriteHeader(http.StatusAccepted)
}
