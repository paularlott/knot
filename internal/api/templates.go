package api

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spacejobs"
	"github.com/paularlott/knot/internal/specvalidate"
	"github.com/paularlott/knot/internal/util/audit"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
	"go.yaml.in/yaml/v4"
	"strings"
)

func HandleGetTemplates(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)

	// Get the query parameter user_id if present load the user
	// Supports both UUID and username
	userId := r.URL.Query().Get("user_id")
	if userId != "" {
		if !user.HasPermission(model.PermissionManageSpaces) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "Permission denied"})
			return
		}

		db := database.GetInstance()
		var err error
		var lookupUser *model.User
		// Support lookup by both ID and username
		if validate.UUID(userId) {
			lookupUser, err = db.GetUser(userId)
		} else {
			lookupUser, err = db.GetUserByUsername(userId)
		}
		if err != nil {
			rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
			return
		}
		if lookupUser == nil {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "User not found"})
			return
		}
		user = lookupUser
	}

	templateService := service.GetTemplateService()
	templates, err := templateService.ListTemplates(service.TemplateListOptions{
		User:                 user,
		IncludeInactive:      true,
		IncludeDeleted:       false,
		CheckPermissions:     !user.HasPermission(model.PermissionManageTemplates),
		CheckZoneRestriction: false,
	})
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Build a json array of data to return to the client. The zone's
	// available runtimes are resolved once — per-template availability is
	// then a map lookup.
	availableRuntimes := service.AvailableZoneRuntimes()
	templateResponse := apiclient.TemplateList{
		Count:     0,
		Templates: []apiclient.TemplateInfo{},
	}

	for _, template := range templates {
		templateData := apiclient.TemplateInfo{}

		templateData.Id = template.Id
		templateData.Name = template.Name
		templateData.Description = template.Description
		templateData.Groups = template.Groups
		templateData.Platform = template.Platform
		templateData.IsManaged = template.IsManaged
		templateData.AllowNodeMigration = template.AllowNodeMigration
		templateData.WithVNC = template.WithVNC
		templateData.ComputeUnits = template.ComputeUnits
		templateData.StorageUnits = template.StorageUnits
		templateData.ScheduleEnabled = template.ScheduleEnabled
		templateData.AutoStart = template.AutoStart
		templateData.Zones = template.Zones
		templateData.Active = template.Active
		templateData.MaxUptime = template.MaxUptime
		templateData.MaxUptimeUnit = template.MaxUptimeUnit
		templateData.IdleTimeout = template.IdleTimeout
		templateData.IdleTimeoutUnit = template.IdleTimeoutUnit
		templateData.IconURL = template.IconURL
		templateData.Ports = template.Ports
		templateData.PortForwards = template.PortForwards
		templateData.Jobs = template.Jobs
		templateData.KvmNetworkMode = template.KvmNetworkMode
		templateData.RuntimeAvailable = service.TemplateRuntimeAvailableIn(template, availableRuntimes)
		templateData.KvmNetworkCidr = template.KvmNetworkCidr
		templateData.KvmIPRangeStart = template.KvmIPRangeStart
		templateData.KvmIPRangeEnd = template.KvmIPRangeEnd
		templateData.KvmGateway = template.KvmGateway
		templateData.KvmBridge = template.KvmBridge

		templateData.CustomFields = make([]apiclient.CustomFieldDef, len(template.CustomFields))
		for i, field := range template.CustomFields {
			templateData.CustomFields[i] = apiclient.CustomFieldDef{
				Name:         field.Name,
				Description:  field.Description,
				Type:         field.Type,
				Handler:      field.Handler,
				Language:     field.Language,
				Default:      field.Default,
				Required:     field.Required,
				Options:      field.Options,
				ShowOnCreate: field.ShowOnCreate,
			}
		}

		// If schedule is enabled then return the schedule
		if template.ScheduleEnabled {
			templateData.Schedule = make([]apiclient.TemplateDetailsDay, 7)
			for i, day := range template.Schedule[:min(len(template.Schedule), 7)] {
				templateData.Schedule[i] = apiclient.TemplateDetailsDay{
					Enabled: day.Enabled,
					From:    day.From,
					To:      day.To,
				}
			}
		}

		// Get template usage
		total, deployed, err := templateService.GetTemplateUsage(template.Id)
		if err != nil {
			rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
			return
		}

		templateData.Usage = total
		templateData.Deployed = deployed

		templateResponse.Templates = append(templateResponse.Templates, templateData)
		templateResponse.Count++
	}

	rest.WriteResponse(http.StatusOK, w, r, templateResponse)
}

func HandleUpdateTemplate(w http.ResponseWriter, r *http.Request) {
	updateTemplate(w, r, false)
}

// updateTemplate applies a TemplateUpdateRequest to the template named by the
// template_id path value. A soft-deleted template is treated as not found
// unless restoreDeleted is set, in which case it is undeleted as part of the
// update (used by template import to overwrite a previously deleted template).
func updateTemplate(w http.ResponseWriter, r *http.Request, restoreDeleted bool) {
	templateId := r.PathValue("template_id")

	request := apiclient.TemplateUpdateRequest{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if errs := spacejobs.ValidateJobs(request.Jobs); len(errs) > 0 {
		rest.WriteResponse(http.StatusBadRequest, w, r, JobsErrorResponse{
			Error:     "invalid job definitions: " + summarizeJobErrors(errs),
			JobErrors: errs,
		})
		return
	}

	// A longer schedule has no meaning. A shorter one is padded to 7 days
	// below, but with blank times, so it is only accepted with the schedule
	// disabled: enabled, those days are refused as an invalid time format.
	if len(request.Schedule) > 7 {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "schedule must have 7 days"})
		return
	}

	if request.Platform == model.PlatformManual {
		request.Job = ""
		request.Volumes = ""
		request.ScheduleEnabled = false
		request.MaxUptimeUnit = "disabled"
		request.IdleTimeoutUnit = "disabled"
		request.AllowNodeMigration = false
	}
	if request.Platform == model.PlatformNomad {
		request.AllowNodeMigration = false
	}
	// KVM spaces are pinned to their node's disk; migration between nodes
	// would require moving the VM's disk image.
	if request.Platform == model.PlatformKvm {
		request.AllowNodeMigration = false
		request.Volumes = ""
	} else {
		// The QEMU VNC bridge only applies to KVM templates.
		request.WithVNC = false
	}
	if writeSaveSpecIssues(w, r, request.Platform, request.Job) {
		return
	}

	// Support lookup by both ID and name
	db := database.GetInstance()
	var template *model.Template
	if validate.UUID(templateId) {
		template, err = db.GetTemplate(templateId)
	} else {
		template, err = db.GetTemplateByName(templateId)
	}
	if err != nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if template == nil || (template.IsDeleted && !restoreDeleted) {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "template not found"})
		return
	}
	templateId = template.Id // Use the resolved ID for subsequent operations
	// A template is restricted or ordinary from its creation. A deleted
	// template has no spaces left, so one restored by an import over it is
	// created afresh and may change.
	if !template.IsDeleted && specvalidate.RestrictedChanged(template.Job, request.Job) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: specvalidate.RestrictedFixedMessage})
		return
	}
	template.IsDeleted = false

	user := r.Context().Value("user").(*model.User)

	templateService := service.GetTemplateService()

	// Update template with request data
	template.Name = request.Name
	template.Description = request.Description
	template.Job = request.Job
	template.Volumes = request.Volumes
	template.Platform = request.Platform
	template.Groups = request.Groups
	template.WithTerminal = request.WithTerminal
	template.WithVSCodeTunnel = request.WithVSCodeTunnel
	template.WithCodeServer = request.WithCodeServer
	template.WithSSH = request.WithSSH
	template.WithRunCommand = request.WithRunCommand
	template.WithVNC = request.WithVNC
	template.AllowNodeMigration = request.AllowNodeMigration
	template.StartupScriptId = request.StartupScriptId
	template.ShutdownScriptId = request.ShutdownScriptId
	template.ComputeUnits = request.ComputeUnits
	template.StorageUnits = request.StorageUnits
	template.ScheduleEnabled = request.ScheduleEnabled
	template.AutoStart = request.AutoStart
	template.Active = request.Active
	template.MaxUptime = request.MaxUptime
	template.MaxUptimeUnit = request.MaxUptimeUnit
	template.IdleTimeout = request.IdleTimeout
	template.IdleTimeoutUnit = request.IdleTimeoutUnit
	template.IconURL = request.IconURL
	template.Zones = request.Zones
	template.HealthCheckType = request.HealthCheckType
	template.HealthCheckConfig = request.HealthCheckConfig
	template.HealthCheckSkipSSLVerify = request.HealthCheckSkipSSLVerify
	template.HealthCheckTimeout = request.HealthCheckTimeout
	template.HealthCheckInterval = request.HealthCheckInterval
	template.HealthCheckMaxFailures = request.HealthCheckMaxFailures
	template.HealthCheckAutoRestart = request.HealthCheckAutoRestart
	template.DisableUserActivity = request.DisableUserActivity
	template.DisableFileStorage = request.DisableFileStorage
	template.DisableUserSecrets = request.DisableUserSecrets
	template.Ports = request.Ports
	template.PortForwards = request.PortForwards
	template.Jobs = request.Jobs
	if errStr := deriveKvmTemplateNetwork(template); errStr != "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: errStr})
		return
	}

	// Convert schedule
	template.Schedule = make([]model.TemplateScheduleDays, 7)
	for i, day := range request.Schedule {
		template.Schedule[i] = model.TemplateScheduleDays{
			Enabled: day.Enabled,
			From:    day.From,
			To:      day.To,
		}
	}

	customFields, fieldErr := normalizeCustomFields(request.CustomFields)
	if fieldErr != "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: fieldErr})
		return
	}
	template.CustomFields = customFields

	err = templateService.UpdateTemplate(template, user)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Audit log
	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventTemplateUpdate,
		fmt.Sprintf("Updated template %s", template.Name),
		&map[string]interface{}{
			"template_id":   template.Id,
			"template_name": template.Name,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleCreateTemplate(w http.ResponseWriter, r *http.Request) {
	request := apiclient.TemplateCreateRequest{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if errs := spacejobs.ValidateJobs(request.Jobs); len(errs) > 0 {
		rest.WriteResponse(http.StatusBadRequest, w, r, JobsErrorResponse{
			Error:     "invalid job definitions: " + summarizeJobErrors(errs),
			JobErrors: errs,
		})
		return
	}

	if request.Platform == model.PlatformManual {
		request.Job = ""
		request.Volumes = ""
		request.ScheduleEnabled = false
		request.MaxUptimeUnit = "disabled"
		request.IdleTimeoutUnit = "disabled"
		request.AllowNodeMigration = false
	}
	if request.Platform == model.PlatformNomad {
		request.AllowNodeMigration = false
	}
	// KVM spaces are pinned to their node's disk; migration between nodes
	// would require moving the VM's disk image.
	if request.Platform == model.PlatformKvm {
		request.AllowNodeMigration = false
		request.Volumes = ""
	} else {
		// The QEMU VNC bridge only applies to KVM templates.
		request.WithVNC = false
	}
	if writeSaveSpecIssues(w, r, request.Platform, request.Job) {
		return
	}

	user := r.Context().Value("user").(*model.User)

	// Convert schedule
	var scheduleDays []model.TemplateScheduleDays
	for _, day := range request.Schedule {
		scheduleDays = append(scheduleDays, model.TemplateScheduleDays{
			Enabled: day.Enabled,
			From:    day.From,
			To:      day.To,
		})
	}

	customFields, fieldErr := normalizeCustomFields(request.CustomFields)
	if fieldErr != "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: fieldErr})
		return
	}

	var schedule *[]model.TemplateScheduleDays
	if request.ScheduleEnabled {
		schedule = &scheduleDays
	}

	template := model.NewTemplate(
		request.Name,
		request.Description,
		request.Job,
		request.Volumes,
		user.Id,
		request.Groups,
		request.Platform,
		request.WithTerminal,
		request.WithVSCodeTunnel,
		request.WithCodeServer,
		request.WithSSH,
		request.WithRunCommand,
		request.AllowNodeMigration,
		request.StartupScriptId,
		request.ShutdownScriptId,
		request.ComputeUnits,
		request.StorageUnits,
		request.ScheduleEnabled,
		schedule,
		request.Zones,
		request.AutoStart,
		request.Active,
		request.MaxUptime,
		request.MaxUptimeUnit,
		request.IconURL,
		customFields,
	)
	template.WithVNC = request.WithVNC
	template.HealthCheckType = request.HealthCheckType
	template.HealthCheckConfig = request.HealthCheckConfig
	template.HealthCheckSkipSSLVerify = request.HealthCheckSkipSSLVerify
	template.HealthCheckTimeout = request.HealthCheckTimeout
	template.HealthCheckInterval = request.HealthCheckInterval
	template.HealthCheckMaxFailures = request.HealthCheckMaxFailures
	template.HealthCheckAutoRestart = request.HealthCheckAutoRestart
	template.IdleTimeout = request.IdleTimeout
	template.IdleTimeoutUnit = request.IdleTimeoutUnit
	template.DisableUserActivity = request.DisableUserActivity
	template.DisableFileStorage = request.DisableFileStorage
	template.DisableUserSecrets = request.DisableUserSecrets
	template.Ports = request.Ports
	template.PortForwards = request.PortForwards
	template.Jobs = request.Jobs
	if errStr := deriveKvmTemplateNetwork(template); errStr != "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: errStr})
		return
	}

	templateService := service.GetTemplateService()
	err = templateService.CreateTemplate(template, user)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Audit log
	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventTemplateCreate,
		fmt.Sprintf("Created template %s", template.Name),
		&map[string]interface{}{
			"template_id":   template.Id,
			"template_name": template.Name,
		},
	)

	// Return the ID
	rest.WriteResponse(http.StatusCreated, w, r, &apiclient.TemplateCreateResponse{
		Status: true,
		Id:     template.Id,
	})
}

// SpecErrorResponse is a 400 response refusing a template spec: Error
// summarises the issues, listed as the validate endpoint lists them.
type SpecErrorResponse struct {
	Error  string                      `json:"error" msgpack:"error"`
	Errors []apiclient.ValidationError `json:"errors,omitempty" msgpack:"errors,omitempty"`
}

// writeSaveSpecIssues refuses, with a 400, a template save whose spec has
// a restrictions block the platform can't honour or that is malformed, or
// KVM devices entries virt-install can't resolve, reporting whether it did.
// Only these issues refuse a save: other spec issues are the validate
// endpoint's to report.
func writeSaveSpecIssues(w http.ResponseWriter, r *http.Request, platform, job string) bool {
	text, issues := saveSpecIssues(platform, job)
	if len(issues) == 0 {
		return false
	}
	response := SpecErrorResponse{Error: text, Errors: make([]apiclient.ValidationError, 0, len(issues))}
	for _, issue := range issues {
		response.Errors = append(response.Errors, apiclient.ValidationError{
			Field:   issue.Field,
			Message: issue.Message,
			Line:    issue.Line,
		})
	}
	rest.WriteResponse(http.StatusBadRequest, w, r, response)
	return true
}

// saveSpecIssues returns the spec issues that refuse a template save, and
// a one-line summary of them: restriction issues, else KVM device issues.
func saveSpecIssues(platform, job string) (string, []specvalidate.Issue) {
	if issues := specvalidate.ValidateRestrictions(platform, job); len(issues) > 0 {
		return issuesText("invalid restrictions: ", issues), issues
	}
	if issues := specvalidate.ValidateKvmDevices(platform, job); len(issues) > 0 {
		return issuesText("invalid devices: ", issues), issues
	}
	return "", nil
}

// issuesText summarises spec issues in one line after prefix.
func issuesText(prefix string, issues []specvalidate.Issue) string {
	messages := make([]string, 0, len(issues))
	for _, issue := range issues {
		if issue.Line > 0 {
			messages = append(messages, fmt.Sprintf("line %d: %s", issue.Line, issue.Message))
		} else {
			messages = append(messages, issue.Message)
		}
	}
	return prefix + strings.Join(messages, "; ")
}

func HandleValidateTemplate(w http.ResponseWriter, r *http.Request) {
	request := apiclient.TemplateValidateRequest{}
	if err := rest.DecodeRequestBody(w, r, &request); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	issues := specvalidate.ValidateTemplateSpec(request.Platform, request.Job, request.Volumes)
	response := apiclient.ValidationResponse{
		Valid:  len(issues) == 0,
		Errors: make([]apiclient.ValidationError, 0, len(issues)),
	}

	for _, issue := range issues {
		response.Errors = append(response.Errors, apiclient.ValidationError{
			Field:   issue.Field,
			Message: issue.Message,
			Line:    issue.Line,
		})
	}

	rest.WriteResponse(http.StatusOK, w, r, response)
}

func HandleDeleteTemplate(w http.ResponseWriter, r *http.Request) {
	templateId := r.PathValue("template_id")

	user := r.Context().Value("user").(*model.User)
	templateService := service.GetTemplateService()

	// Support lookup by both ID and name
	db := database.GetInstance()
	var template *model.Template
	var err error
	if validate.UUID(templateId) {
		template, err = db.GetTemplate(templateId)
	} else {
		template, err = db.GetTemplateByName(templateId)
	}
	if err != nil {
		if err.Error() == "sql: no rows in result set" {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Template not found"})
		} else {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		}
		return
	}
	if template.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Template not found"})
		return
	}
	templateName := template.Name
	templateId = template.Id // Use the resolved ID for subsequent operations

	err = templateService.DeleteTemplate(templateId, user)
	if err != nil {
		if err.Error() == "template not found: sql: no rows in result set" {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Template not found"})
		} else if err.Error() == "template is in use by spaces" || err.Error() == "template is in use" {
			rest.WriteResponse(http.StatusLocked, w, r, ErrorResponse{Error: err.Error()})
		} else {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		}
		return
	}

	// Audit log
	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventTemplateDelete,
		fmt.Sprintf("Deleted template %s", templateName),
		&map[string]interface{}{
			"template_id":   templateId,
			"template_name": templateName,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleGetTemplate(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	templateId := r.PathValue("template_id")

	// Support lookup by both ID and name
	var template *model.Template
	var err error
	db := database.GetInstance()

	if validate.UUID(templateId) {
		// Lookup by ID
		template, err = db.GetTemplate(templateId)
	} else {
		// Lookup by name
		template, err = db.GetTemplateByName(templateId)
	}

	if err != nil || template == nil || template.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "template not found"})
		return
	}

	// Now use GetTemplateDetails with the resolved ID
	data, err := api_utils.GetTemplateDetails(template.Id, user)
	if err != nil {
		if err.Error() == "Template not found: sql: no rows in result set" {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Template not found"})
		} else if err.Error() == "No permission to access this template" {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Template not found"})
		} else {
			rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		}
		return
	}

	// Computed the same way as the list handler
	data.RuntimeAvailable = service.TemplateRuntimeAvailable(template)
	data.Restricted = egress.TemplateRestricted(template)

	rest.WriteResponse(http.StatusOK, w, r, data)
}

// templateCustomFieldTypes and templateFieldLanguages are the exact sets
// the template editor offers. Anything else is a load error, not a silent
// downgrade: an unknown type would fall through to the plain-text input on
// the space form. "masked" is the masking input (a browser type="password"
// control) - presentation only, values are stored as plain strings. "bool"
// renders the styled toggle; its value is the string "true" or "false",
// stored as a string like every other type.
var templateCustomFieldTypes = map[string]bool{
	"text": true, "masked": true, "number": true, "bool": true, "select": true, "autocomplete": true, "textarea": true,
}

var templateFieldLanguages = map[string]bool{
	"": true, "scriptling": true, "yaml": true, "toml": true, "json": true, "markdown": true, "shell": true,
}

// pluginHandlerIdRe is the qualified field-handler form
// plugin.<name>.<function> — the same trust posture as roles' plugin
// grants: shape-checked, existence not. A referenced plugin may be absent
// until it is reinstalled (cluster-order independent storage), and the
// options endpoint re-resolves the handler on every fetch.
var pluginHandlerIdRe = regexp.MustCompile(`^plugin\.[a-z0-9_-]+\.[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*$`)

// deriveKvmTemplateNetwork populates the template's structured KVM network
// fields from the `network:` block of its job spec YAML — the YAML is the
// source of truth (the wizard writes it), the fields are the derived form
// used for space IP validation at create time. KVM templates need a complete
// consistent network; other platforms carry no KVM fields at all. Returns a
// human-readable error string, empty when valid.
func deriveKvmTemplateNetwork(template *model.Template) string {
	if template.Platform != model.PlatformKvm {
		template.KvmNetworkMode = ""
		template.KvmNetworkCidr = ""
		template.KvmIPRangeStart = ""
		template.KvmIPRangeEnd = ""
		template.KvmGateway = ""
		template.KvmBridge = ""
		return ""
	}

	var spec struct {
		Network *struct {
			Mode         string `yaml:"mode"`
			Cidr         string `yaml:"cidr"`
			Bridge       string `yaml:"bridge"`
			IPRangeStart string `yaml:"ip_range_start"`
			IPRangeEnd   string `yaml:"ip_range_end"`
			Gateway      string `yaml:"gateway"`
		} `yaml:"network"`
	}
	if err := yaml.Unmarshal([]byte(template.Job), &spec); err != nil {
		return "KVM VM specification is not valid YAML: " + err.Error()
	}
	// A restricted VM has no NIC: no network block, nothing to address.
	if egress.TemplateRestricted(template) {
		if spec.Network != nil {
			return "a restricted KVM template cannot have a network block: the VM has no network device"
		}
		template.KvmNetworkMode = model.KvmNetworkModeNone
		template.KvmNetworkCidr = ""
		template.KvmIPRangeStart = ""
		template.KvmIPRangeEnd = ""
		template.KvmGateway = ""
		template.KvmBridge = ""
		return ""
	}
	if spec.Network == nil {
		return "KVM VM specification must configure a network block (mode, cidr, bridge, ip_range_start, ip_range_end)"
	}

	template.KvmNetworkMode = strings.TrimSpace(spec.Network.Mode)
	if template.KvmNetworkMode == "" {
		template.KvmNetworkMode = model.KvmNetworkModeBridged
	}
	if template.KvmNetworkMode != model.KvmNetworkModeBridged && template.KvmNetworkMode != model.KvmNetworkModeNat {
		return fmt.Sprintf("invalid network mode %q (expected nat or bridged)", template.KvmNetworkMode)
	}

	template.KvmNetworkCidr = strings.TrimSpace(spec.Network.Cidr)
	template.KvmIPRangeStart = strings.TrimSpace(spec.Network.IPRangeStart)
	template.KvmIPRangeEnd = strings.TrimSpace(spec.Network.IPRangeEnd)
	template.KvmGateway = strings.TrimSpace(spec.Network.Gateway)
	template.KvmBridge = strings.TrimSpace(spec.Network.Bridge)

	if template.KvmNetworkMode == model.KvmNetworkModeNat {
		// NAT: the bridge field names the libvirt network (default
		// "default"); no static addressing to derive or validate.
		for _, pair := range []struct{ key, value string }{
			{"cidr", template.KvmNetworkCidr},
			{"ip_range_start", template.KvmIPRangeStart},
			{"ip_range_end", template.KvmIPRangeEnd},
			{"gateway", template.KvmGateway},
		} {
			if pair.value != "" {
				return fmt.Sprintf("network field %q must not be set in nat mode — the VM gets its address from the libvirt network", pair.key)
			}
		}
		if template.KvmBridge == "" {
			template.KvmBridge = "default"
		}
		return ""
	}

	// The bridge defaults to br0 rather than staying blank so the stored
	// value is explicit — an empty bridge resolving differently per node
	// (or silently via libvirt's default NAT network, virbr0) is exactly
	// the ambiguity static-IP spaces cannot tolerate.
	if template.KvmBridge == "" {
		template.KvmBridge = "br0"
	}

	if _, err := model.ParseKvmNetwork(template); err != nil {
		return err.Error()
	}
	return ""
}

// normalizeCustomFields validates custom field declarations on template
// create/update: type must be one the space form renders, an autocomplete
// field must carry a well-formed plugin handler id, and a textarea's
// language must be one the editor offers. Handler and language are cleared
// on the types they do not apply to, so stale config never ships.
func normalizeCustomFields(fields []apiclient.CustomFieldDef) ([]model.TemplateCustomField, string) {
	out := make([]model.TemplateCustomField, 0, len(fields))
	for i, field := range fields {
		// A default becomes a space's value, so it has the values' cap.
		if tooLarge := service.CustomFieldValueTooLarge(field.Name, field.Default); tooLarge != "" {
			return nil, fmt.Sprintf("custom_fields[%d].default: %s", i, tooLarge)
		}
		fieldType := field.Type
		if fieldType == "" {
			fieldType = "text"
		}
		if !templateCustomFieldTypes[fieldType] {
			return nil, fmt.Sprintf("custom_fields[%d].type must be one of text, masked, number, bool, select, autocomplete or textarea", i)
		}
		handler := field.Handler
		language := field.Language
		// select and autocomplete take their options from exactly one
		// source: a plugin field handler, or a manual option list (select
		// renders a dropdown, autocomplete a combobox that only submits
		// picked options).
		// Other types take neither.
		options := field.Options
		if fieldType == "select" || fieldType == "autocomplete" {
			if len(options) > 0 {
				if handler != "" {
					return nil, fmt.Sprintf("custom_fields[%d]: %s takes either a handler or a manual option list, not both", i, fieldType)
				}
				trimmed := make([]string, 0, len(options))
				for _, option := range options {
					if option = strings.TrimSpace(option); option != "" {
						trimmed = append(trimmed, option)
					}
				}
				if len(trimmed) == 0 {
					return nil, fmt.Sprintf("custom_fields[%d].options must have at least one entry", i)
				}
				options = trimmed
				// A default the field can never hold would fail every
				// create once option validation runs, so reject it here.
				// Handler-backed fields are checked at create time instead
				// — their options are only known per request.
				if field.Default != "" && !slices.Contains(options, field.Default) {
					return nil, fmt.Sprintf("custom_fields[%d].default must be one of the options", i)
				}
			} else if !pluginHandlerIdRe.MatchString(handler) {
				return nil, fmt.Sprintf("custom_fields[%d]: %s needs a plugin field handler or a list of options", i, fieldType)
			}
		} else {
			handler = ""
			options = nil
		}
		if fieldType == "textarea" {
			if !templateFieldLanguages[language] {
				return nil, fmt.Sprintf("custom_fields[%d].language must be one of scriptling, yaml, toml, json, markdown, shell or empty", i)
			}
		} else {
			language = ""
		}
		out = append(out, model.TemplateCustomField{
			Name:         field.Name,
			Description:  field.Description,
			Type:         fieldType,
			Handler:      handler,
			Language:     language,
			Default:      field.Default,
			Required:     field.Required,
			Options:      options,
			ShowOnCreate: field.ShowOnCreate && !field.Required,
		})
	}
	return out, ""
}
