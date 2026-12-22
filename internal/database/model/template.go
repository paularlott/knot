package model

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"time"
	_ "time/tzdata"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/log"
	"strings"
)

const (
	PlatformManual    = "manual"
	PlatformDocker    = "docker"
	PlatformPodman    = "podman"
	PlatformNomad     = "nomad"
	PlatformApple     = "apple"
	PlatformContainer = "container"
	PlatformKvm       = "kvm"

	KvmNetworkModeBridged = "bridged"
	KvmNetworkModeNat     = "nat"
	// KvmNetworkModeNone is a restricted KVM template's: the VM has no NIC
	// (its agent reaches the server over vsock), so there is nothing to
	// address.
	KvmNetworkModeNone = "none"

	LeafNodeZone = "<leaf-node>"

	HealthCheckNone    = "none"
	HealthCheckAgent   = "agent"
	HealthCheckTCP     = "tcp"
	HealthCheckHTTP    = "http"
	HealthCheckProgram = "program"
	HealthCheckCustom  = "custom"
)

// Template object
type Template struct {
	Id               string   `json:"template_id" db:"template_id,pk" msgpack:"template_id"`
	Name             string   `json:"name" db:"name" msgpack:"name"`
	Description      string   `json:"description" db:"description" msgpack:"description"`
	Hash             string   `json:"hash" db:"hash" msgpack:"hash"`
	Platform         string   `json:"platform" db:"platform" msgpack:"platform"`
	IconURL          string   `json:"icon_url" db:"icon_url" msgpack:"icon_url"`
	Job              string   `json:"job" db:"job" msgpack:"job"`
	Volumes          string   `json:"volumes" db:"volumes" msgpack:"volumes"`
	Groups           []string `json:"groups" db:"groups,json" msgpack:"groups"`
	Active           bool     `json:"active" db:"active" msgpack:"active"`
	WithTerminal     bool     `json:"with_terminal" db:"with_terminal" msgpack:"with_terminal"`
	WithVSCodeTunnel bool     `json:"with_vscode_tunnel" db:"with_vscode_tunnel" msgpack:"with_vscode_tunnel"`
	WithCodeServer   bool     `json:"with_code_server" db:"with_code_server" msgpack:"with_code_server"`
	WithSSH          bool     `json:"with_ssh" db:"with_ssh" msgpack:"with_ssh"`
	WithRunCommand   bool     `json:"with_run_command" db:"with_run_command" msgpack:"with_run_command"`
	// WithVNC exposes the VM's built-in QEMU VNC display (the framebuffer
	// QEMU itself renders — bootloader, console, desktop) in the browser via
	// knot's websocket bridge. KVM-only; nothing is installed in the guest.
	WithVNC                  bool                   `json:"with_vnc" db:"with_vnc" msgpack:"with_vnc"`
	AllowNodeMigration       bool                   `json:"allow_node_migration" db:"allow_node_migration" msgpack:"allow_node_migration"`
	StartupScriptId          string                 `json:"startup_script_id" db:"startup_script_id" msgpack:"startup_script_id"`
	ShutdownScriptId         string                 `json:"shutdown_script_id" db:"shutdown_script_id" msgpack:"shutdown_script_id"`
	ComputeUnits             uint32                 `json:"compute_units" db:"compute_units" msgpack:"compute_units"`
	StorageUnits             uint32                 `json:"storage_units" db:"storage_units" msgpack:"storage_units"`
	ScheduleEnabled          bool                   `json:"schedule_enabled" db:"schedule_enabled" msgpack:"schedule_enabled"`
	AutoStart                bool                   `json:"auto_start" db:"auto_start" msgpack:"auto_start"`
	IsDeleted                bool                   `json:"is_deleted" db:"is_deleted" msgpack:"is_deleted"`
	IsManaged                bool                   `json:"is_managed" db:"is_managed" msgpack:"is_managed"`
	Schedule                 []TemplateScheduleDays `json:"schedule" db:"schedule,json" msgpack:"schedule"`
	Zones                    []string               `json:"zones" db:"zones,json" msgpack:"zones"`
	CustomFields             []TemplateCustomField  `json:"custom_fields" db:"custom_fields,json" msgpack:"custom_fields"`
	MaxUptime                uint32                 `json:"max_uptime" db:"max_uptime" msgpack:"max_uptime"`
	MaxUptimeUnit            string                 `json:"max_uptime_unit" db:"max_uptime_unit" msgpack:"max_uptime_unit"`
	IdleTimeout              uint32                 `json:"idle_timeout" db:"idle_timeout" msgpack:"idle_timeout"`
	IdleTimeoutUnit          string                 `json:"idle_timeout_unit" db:"idle_timeout_unit" msgpack:"idle_timeout_unit"`
	HealthCheckType          string                 `json:"health_check_type" db:"health_check_type" msgpack:"health_check_type"`
	HealthCheckConfig        string                 `json:"health_check_config" db:"health_check_config" msgpack:"health_check_config"`
	HealthCheckSkipSSLVerify bool                   `json:"health_check_skip_ssl_verify" db:"health_check_skip_ssl_verify" msgpack:"health_check_skip_ssl_verify"`
	HealthCheckTimeout       uint32                 `json:"health_check_timeout" db:"health_check_timeout" msgpack:"health_check_timeout"`
	HealthCheckInterval      uint32                 `json:"health_check_interval" db:"health_check_interval" msgpack:"health_check_interval"`
	HealthCheckMaxFailures   uint32                 `json:"health_check_max_failures" db:"health_check_max_failures" msgpack:"health_check_max_failures"`
	HealthCheckAutoRestart   bool                   `json:"health_check_auto_restart" db:"health_check_auto_restart" msgpack:"health_check_auto_restart"`
	DisableUserActivity      bool                   `json:"disable_user_activity" db:"disable_user_activity" msgpack:"disable_user_activity"`
	DisableFileStorage       bool                   `json:"disable_file_storage" db:"disable_file_storage" msgpack:"disable_file_storage"`
	DisableUserSecrets       bool                   `json:"disable_user_secrets" db:"disable_user_secrets" msgpack:"disable_user_secrets"`
	Ports                    []TemplatePort         `json:"ports" db:"ports,json" msgpack:"ports"`
	// Port forwards seeded into every space created from this template, so
	// client spaces connect to their services automatically when they start
	// (the same restore-on-start replay as manually persisted forwards).
	// Entries use target references — bare name, user--name — resolved and
	// authorized per connection. Pro ships the template editor for this;
	// the API accepts it everywhere.
	PortForwards []PortForwardEntry `json:"port_forwards" db:"port_forwards,json" msgpack:"port_forwards"`
	Jobs         []SpaceJob         `json:"jobs" db:"jobs,json" msgpack:"jobs"`
	// KVM network configuration, derived from the job spec's network:
	// block. Bridged mode attaches VMs to a host bridge (or libvirt
	// network) and gives each space a static IP chosen from the
	// kvm_ip_range at create time; NAT mode attaches to a libvirt NAT
	// network (named by the bridge field, default "default") and the VM
	// DHCPs — no addresses to manage.
	KvmNetworkMode  string        `json:"kvm_network_mode,omitempty" db:"kvm_network_mode" msgpack:"kvm_network_mode,omitempty"`
	KvmNetworkCidr  string        `json:"kvm_network_cidr,omitempty" db:"kvm_network_cidr" msgpack:"kvm_network_cidr,omitempty"`
	KvmIPRangeStart string        `json:"kvm_ip_range_start,omitempty" db:"kvm_ip_range_start" msgpack:"kvm_ip_range_start,omitempty"`
	KvmIPRangeEnd   string        `json:"kvm_ip_range_end,omitempty" db:"kvm_ip_range_end" msgpack:"kvm_ip_range_end,omitempty"`
	KvmGateway      string        `json:"kvm_gateway,omitempty" db:"kvm_gateway" msgpack:"kvm_gateway,omitempty"`
	KvmBridge       string        `json:"kvm_bridge,omitempty" db:"kvm_bridge" msgpack:"kvm_bridge,omitempty"`
	CreatedUserId   string        `json:"created_user_id" db:"created_user_id" msgpack:"created_user_id"`
	CreatedAt       time.Time     `json:"created_at" db:"created_at" msgpack:"created_at"`
	UpdatedUserId   string        `json:"updated_user_id" db:"updated_user_id" msgpack:"updated_user_id"`
	UpdatedAt       hlc.Timestamp `json:"updated_at" db:"updated_at" msgpack:"updated_at"`
}

type TemplateScheduleDays struct {
	Enabled bool   `json:"enabled" msgpack:"enabled"`
	From    string `json:"from" msgpack:"from"`
	To      string `json:"to" msgpack:"to"`
}

type TemplateCustomField struct {
	Name        string `json:"name" msgpack:"name"`
	Description string `json:"description" msgpack:"description"`
	// Type controls how the space form renders the field: text (default)
	// or autocomplete. Autocomplete requires Handler - a plugin field
	// handler id (plugin.<name>.<id>) that serves the suggestions.
	Type    string `json:"type,omitempty" msgpack:"type,omitempty"`
	Handler string `json:"handler,omitempty" msgpack:"handler,omitempty"`
	// Language selects the ace mode/completions for textarea fields:
	// yaml, toml, json, markdown, shell or scriptling ("" is plain text).
	Language string `json:"language,omitempty" msgpack:"language,omitempty"`
	// Default is the value a space starts with for this field. It is
	// presence-based: applied only when the create request omits the
	// field entirely, never when the field arrives with an empty value —
	// clearing a prefilled default is an intentional blank.
	Default string `json:"default,omitempty" msgpack:"default,omitempty"`
	// Required marks a field the space form refuses to leave blank (and
	// the space create/update API rejects): absent, empty or
	// whitespace-only values fail. A bool field is never blank.
	Required bool `json:"required,omitempty" msgpack:"required,omitempty"`
	// Options is a select field's manual option list — the alternative to
	// Handler. Values are stored verbatim.
	Options []string `json:"options,omitempty" msgpack:"options,omitempty"`
	// ShowOnCreate shows an optional field on the create-space form with the
	// required ones, instead of behind its "optional fields" toggle. It only
	// changes how the form is laid out, so it is left out of the template
	// hash. Absent (older templates) means false.
	ShowOnCreate bool `json:"show_on_create,omitempty" msgpack:"show_on_create,omitempty"`
}

// hashCustomField is the part of a custom field that feeds the template
// hash: everything but form layout. Its fields and order match the fields
// TemplateCustomField had before layout flags existed, so hashes of existing
// templates are unchanged.
type hashCustomField struct {
	Name        string
	Description string
	Type        string
	Handler     string
	Language    string
	Default     string
	Required    bool
	Options     []string
}

func hashCustomFields(fields []TemplateCustomField) []hashCustomField {
	if fields == nil {
		return nil
	}
	out := make([]hashCustomField, len(fields))
	for i, f := range fields {
		out[i] = hashCustomField{f.Name, f.Description, f.Type, f.Handler, f.Language, f.Default, f.Required, f.Options}
	}
	return out
}

// ApplyCustomFieldDefaults returns provided with the template's default
// value filled in for every custom field the create request did not
// mention. A field present in provided keeps its value verbatim, including
// an empty one, and fields without a default stay absent — both exactly as
// before defaults existed.
func ApplyCustomFieldDefaults(template *Template, provided []SpaceCustomField) []SpaceCustomField {
	if len(template.CustomFields) == 0 {
		return provided
	}
	present := make(map[string]bool, len(provided))
	for _, field := range provided {
		present[field.Name] = true
	}
	for _, field := range template.CustomFields {
		if field.Default == "" || present[field.Name] {
			continue
		}
		provided = append(provided, SpaceCustomField{Name: field.Name, Value: field.Default})
	}
	return provided
}

// MissingRequiredCustomFields returns the names of the template's required
// custom fields the provided values leave blank — absent, empty, or
// whitespace-only. A default can satisfy a requirement, so callers run it
// after ApplyCustomFieldDefaults. A bool field is never blank (it is always
// "true" or "false").
func MissingRequiredCustomFields(template *Template, provided []SpaceCustomField) []string {
	if len(template.CustomFields) == 0 {
		return nil
	}
	values := make(map[string]string, len(provided))
	for _, field := range provided {
		values[field.Name] = field.Value
	}
	var missing []string
	for _, field := range template.CustomFields {
		if !field.Required || field.Type == "bool" {
			continue
		}
		if strings.TrimSpace(values[field.Name]) == "" {
			missing = append(missing, field.Name)
		}
	}
	return missing
}

type TemplatePort struct {
	Name     string `json:"name" msgpack:"name"`
	Port     uint16 `json:"port" msgpack:"port"`
	Protocol string `json:"protocol" msgpack:"protocol"`
	// Default marks the http or https port a space's default web host,
	// <user>--<space>, serves. At most one port is marked.
	Default bool `json:"default,omitempty" msgpack:"default,omitempty" yaml:"default,omitempty"`
}

// IsWeb reports whether the port is an http or https port, one with dev
// URLs under the wildcard domain.
func (p TemplatePort) IsWeb() bool {
	return p.Protocol == "http" || p.Protocol == "https"
}

// DefaultWebPort is the port a space's default web host serves: the web
// port marked default, else the first web port. False when the template
// declares no web ports.
func (t *Template) DefaultWebPort() (uint16, bool) {
	var first uint16
	for _, p := range t.Ports {
		if !p.IsWeb() {
			continue
		}
		if p.Default {
			return p.Port, true
		}
		if first == 0 {
			first = p.Port
		}
	}
	return first, first != 0
}

// IsPortShared reports whether the template declares the given port shared:
// reachable by every user of the server through port forwards, not just the
// space's owner. Only shared-protocol ports are cross-user forward targets;
// every other port is owner-only, same as an undeclared one.
func (t *Template) IsPortShared(port uint16) bool {
	for _, p := range t.Ports {
		if p.Port == port && p.Protocol == "shared" {
			return true
		}
	}
	return false
}

func NewTemplate(
	name string,
	description string,
	job string,
	volumes string,
	userId string,
	groups []string,
	platform string,
	withTerminal bool,
	withVSCodeTunnel bool,
	withCodeServer bool,
	withSSH bool,
	withRunCommand bool,
	allowNodeMigration bool,
	startupScriptId string,
	shutdownScriptId string,
	computeUnits uint32,
	storageUnits uint32,
	scheduleEnabled bool,
	schedule *[]TemplateScheduleDays,
	zones []string,
	autoStart bool,
	active bool,
	maxUptime uint32,
	maxUptimeUnit string,
	iconURL string,
	customFields []TemplateCustomField,
) *Template {
	id, err := uuid.NewV7()
	if err != nil {
		log.Fatal(err.Error())
	}

	template := &Template{
		Id:                 id.String(),
		Name:               name,
		Description:        description,
		Job:                job,
		Volumes:            volumes,
		Groups:             groups,
		Zones:              zones,
		CreatedUserId:      userId,
		Platform:           platform,
		WithTerminal:       withTerminal,
		WithVSCodeTunnel:   withVSCodeTunnel,
		WithCodeServer:     withCodeServer,
		WithSSH:            withSSH,
		WithRunCommand:     withRunCommand,
		AllowNodeMigration: allowNodeMigration,
		StartupScriptId:    startupScriptId,
		ShutdownScriptId:   shutdownScriptId,
		ComputeUnits:       computeUnits,
		StorageUnits:       storageUnits,
		CreatedAt:          time.Now().UTC(),
		UpdatedUserId:      userId,
		UpdatedAt:          hlc.Now(),
		IconURL:            iconURL,
		Active:             active,
		MaxUptime:          maxUptime,
		MaxUptimeUnit:      maxUptimeUnit,
		CustomFields:       customFields,
	}
	template.UpdateHash()

	if !scheduleEnabled || schedule == nil {
		template.ScheduleEnabled = false
		template.Schedule = nil
	} else {
		template.ScheduleEnabled = true
		template.Schedule = *schedule
		template.AutoStart = autoStart
	}

	return template
}

func (template *Template) GetVolumes(space *Space, user *User, variables map[string]interface{}) (*CSIVolumes, error) {
	return LoadVolumesFromYaml(template.Volumes, template, space, user, variables)
}

func (template *Template) UpdateHash() {
	hashInput := template.Job + template.Volumes + template.Platform + fmt.Sprintf("%t%t%t%t%t%t%v", template.WithTerminal, template.WithVSCodeTunnel, template.WithCodeServer, template.WithSSH, template.WithRunCommand, template.AllowNodeMigration, hashCustomFields(template.CustomFields))
	// KVM network fields only feed the hash for KVM templates, so existing
	// templates' hashes are unchanged by the fields existing at all.
	if template.Platform == PlatformKvm {
		hashInput += template.KvmNetworkMode + template.KvmNetworkCidr + template.KvmIPRangeStart + template.KvmIPRangeEnd + template.KvmGateway + template.KvmBridge
	}
	hash := md5.Sum([]byte(hashInput))
	template.Hash = hex.EncodeToString(hash[:])
}

// IdleTimeoutDuration returns the template's idle timeout — how long a
// deployed space may go without user activity before the server stops it —
// or 0 when idle shutdown is disabled. Unlike MaxUptime a value of 0 with a
// unit set also means disabled: an accidentally blank value must never stop
// a space the moment it starts.
func (template *Template) IdleTimeoutDuration() time.Duration {
	if template.IdleTimeoutUnit == "disabled" || template.IdleTimeout == 0 {
		return 0
	}

	switch template.IdleTimeoutUnit {
	case "minute":
		return time.Duration(template.IdleTimeout) * time.Minute
	case "hour":
		return time.Duration(template.IdleTimeout) * time.Hour
	case "day":
		return time.Duration(template.IdleTimeout) * 24 * time.Hour
	default:
		return time.Duration(template.IdleTimeout) * time.Hour // fallback to hour
	}
}

func (template *Template) AllowedBySchedule() bool {
	if !template.ScheduleEnabled {
		return true
	}

	// Get the timezone
	cfg := config.GetServerConfig()
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		log.WithError(err).Error("Error loading timezone:")
		return false
	}

	// Get the current time and adjust for the server timezone
	now := time.Now().In(loc)

	// Get the day of the week
	dayOfWeek := int(now.Weekday())

	// Get the day schedule, if it doesn't exist then return false
	if len(template.Schedule) <= int(dayOfWeek) {
		return false
	}
	daySchedule := template.Schedule[dayOfWeek]
	if !daySchedule.Enabled {
		return false
	}

	from, err := time.Parse("3:04pm", daySchedule.From)
	if err != nil {
		log.WithError(err).Error("Error parsing schedule from time:")
		return false
	}
	to, err := time.Parse("3:04pm", daySchedule.To)
	if err != nil {
		log.WithError(err).Error("Error parsing schedule to time:")
		return false
	}

	// Test if now is between from and to times
	if now.Hour() >= from.Hour() && now.Hour() <= to.Hour() {
		if now.Hour() == from.Hour() && now.Minute() < from.Minute() {
			return false
		} else if now.Hour() == to.Hour() && now.Minute() > to.Minute() {
			return false
		}

		return true
	}

	return false
}

func (template *Template) IsManual() bool {
	return template.Platform == PlatformManual
}

func (template *Template) IsLocalContainer() bool {
	return template.Platform == PlatformDocker || template.Platform == PlatformPodman || template.Platform == PlatformApple || template.Platform == PlatformContainer
}

// BackendEnabled reports whether a platform is offered by the server's
// enabled-backends allowlist. An empty list means everything is offered
// (manual included); a non-empty list must name a platform to offer it,
// manual included. The "container" platform (auto-detect) is offered when
// any container runtime is.
func BackendEnabled(platform string, enabled []string) bool {
	// Empty list means every backend is offered; the cli library guarantees
	// blank entries never arrive from env, command line or config file.
	if len(enabled) == 0 {
		return true
	}
	if platform == PlatformContainer {
		for _, backend := range enabled {
			if backend == PlatformDocker || backend == PlatformPodman || backend == PlatformApple {
				return true
			}
		}
		return false
	}
	for _, backend := range enabled {
		if backend == platform {
			return true
		}
	}
	return false
}

func (template *Template) IsKvm() bool {
	return template.Platform == PlatformKvm
}

// IsKvmNat reports whether KVM spaces of this template attach to a libvirt
// NAT network and DHCP instead of carrying a static IP.
func (template *Template) IsKvmNat() bool {
	return template.Platform == PlatformKvm && template.KvmNetworkMode == KvmNetworkModeNat
}

// IsKvmBridged reports whether KVM spaces of this template carry a static
// IP from the template's network range.
func (template *Template) IsKvmBridged() bool {
	return template.Platform == PlatformKvm && template.KvmNetworkMode != KvmNetworkModeNat && template.KvmNetworkMode != KvmNetworkModeNone
}

// IsKvmNoNetwork reports whether KVM spaces of this template have no NIC
// (a restricted template).
func (template *Template) IsKvmNoNetwork() bool {
	return template.Platform == PlatformKvm && template.KvmNetworkMode == KvmNetworkModeNone
}

// IsNodeRuntime reports whether spaces of this template run directly on a
// cluster node (local container runtimes and KVM virtual machines) rather than
// through an external scheduler. Node-runtime spaces are pinned to a node at
// create time and their requests are forwarded to the owning node.
func (template *Template) IsNodeRuntime() bool {
	return template.IsLocalContainer() || template.IsKvm()
}

// IsValidForZone determines whether the template is valid for deployment in the specified zone.
// The function evaluates zone restrictions based on the template's Zones configuration.
// If no zones are specified, the template is considered valid for all zones.
// Zone names prefixed with '!' are treated as exclusions (negated zones).
// The function first checks for exclusions, then checks for explicit inclusions.
//
// zone is the target zone name to validate against the template's zone restrictions.
//
// Returns true if the template can be deployed in the specified zone, false otherwise.
func (template *Template) IsValidForZone(zone string) bool {
	// If no zones specified, template is valid for all zones
	if len(template.Zones) == 0 {
		return true
	}

	// Check for negated zones first
	for _, z := range template.Zones {
		if len(z) > 0 && z[0] == '!' && z[1:] == zone {
			return false
		}
	}

	// Check for positive zones
	for _, z := range template.Zones {
		if len(z) > 0 && z[0] != '!' && z == zone {
			return true
		}
	}

	return false
}
